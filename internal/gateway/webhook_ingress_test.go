package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/store"
)

func signGitHub(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func encryptFeishu(encryptKey string, plain []byte) string {
	key := sha256.Sum256([]byte(encryptKey))
	block, _ := aes.NewCipher(key[:])
	iv := bytes.Repeat([]byte{0x11}, aes.BlockSize)
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	dst := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(dst, padded)
	return base64.StdEncoding.EncodeToString(append(iv, dst...))
}

func TestSuperAgentWebhookGitHubAndFeishu(t *testing.T) {
	proxy, mgr, _, st, cleanup := setupSuperAgentGatewayTest(t)
	defer cleanup()

	ctx := context.Background()
	if _, err := mgr.ProvisionTenantForAgent(ctx, "repo-bot", store.AgentSuperAgent, nil, nil, false); err != nil {
		t.Fatalf("ProvisionTenantForAgent: %v", err)
	}
	if _, err := mgr.UpdateSuperAgentSettings(ctx, store.SuperAgentSettingsRecord{
		TenantID:                "repo-bot",
		KeepAlive:               false,
		WebhookEnabled:          true,
		GitHubWebhookSecret:     "gh-super-secret",
		GitLabWebhookSecret:     "gl-super-token",
		FeishuVerificationToken: "fs-verify-token",
		FeishuEncryptKey:        "fs-encrypt-key",
	}, false); err != nil {
		t.Fatalf("UpdateSuperAgentSettings: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks/superagent/{tenant}/{source}", proxy.ServeSuperAgentWebhook)

	// 1. Unknown tenant / disabled webhook returns 404 (no tenant enumeration).
	reqUnknown := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/alice/github", bytes.NewReader([]byte(`{}`)))
	recUnknown := httptest.NewRecorder()
	mux.ServeHTTP(recUnknown, reqUnknown)
	if recUnknown.Code != http.StatusNotFound {
		t.Fatalf("disabled tenant webhook = %d, want 404", recUnknown.Code)
	}

	// 2. Bad GitHub signature returns 401.
	ghBody := []byte(`{"action":"opened"}`)
	reqBadSig := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/github", bytes.NewReader(ghBody))
	reqBadSig.Header.Set("X-Hub-Signature-256", "sha256=0000")
	reqBadSig.Header.Set("X-GitHub-Event", "issues")
	recBadSig := httptest.NewRecorder()
	mux.ServeHTTP(recBadSig, reqBadSig)
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("bad github sig = %d, want 401", recBadSig.Code)
	}

	// 3. GitHub ping returns 200 without waking stopped container.
	reqPing := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/github", bytes.NewReader(ghBody))
	reqPing.Header.Set("X-Hub-Signature-256", signGitHub("gh-super-secret", ghBody))
	reqPing.Header.Set("X-GitHub-Event", "ping")
	recPing := httptest.NewRecorder()
	mux.ServeHTTP(recPing, reqPing)
	if recPing.Code != http.StatusOK {
		t.Fatalf("github ping = %d body=%s", recPing.Code, recPing.Body.String())
	}
	if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); running {
		t.Fatalf("ping should not wake stopped container")
	}

	// 4. Valid GitHub issues event returns 202 and wakes container asynchronously.
	reqIssue := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/github", bytes.NewReader(ghBody))
	reqIssue.Header.Set("X-Hub-Signature-256", signGitHub("gh-super-secret", ghBody))
	reqIssue.Header.Set("X-GitHub-Event", "issues")
	reqIssue.Header.Set("X-GitHub-Delivery", "deliv-1")
	recIssue := httptest.NewRecorder()
	mux.ServeHTTP(recIssue, reqIssue)
	if recIssue.Code != http.StatusAccepted {
		t.Fatalf("github issues = %d body=%s", recIssue.Code, recIssue.Body.String())
	}

	// Duplicate delivery ID is acknowledged as duplicate.
	reqDup := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/github", bytes.NewReader(ghBody))
	reqDup.Header.Set("X-Hub-Signature-256", signGitHub("gh-super-secret", ghBody))
	reqDup.Header.Set("X-GitHub-Event", "issues")
	reqDup.Header.Set("X-GitHub-Delivery", "deliv-1")
	recDup := httptest.NewRecorder()
	mux.ServeHTTP(recDup, reqDup)
	var dupResp map[string]any
	_ = json.Unmarshal(recDup.Body.Bytes(), &dupResp)
	if recDup.Code != http.StatusAccepted || dupResp["duplicate"] != true {
		t.Fatalf("expected duplicate ack, got %d %v", recDup.Code, dupResp)
	}

	// Wait briefly for async wake to finish.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); running {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); !running {
		t.Fatalf("expected github webhook to wake super-agent container")
	}

	// 5. Feishu encrypted url_verification challenge returns exact challenge.
	innerChallenge := []byte(`{"type":"url_verification","token":"fs-verify-token","challenge":"chal-xyz"}`)
	encPayload, _ := json.Marshal(map[string]string{"encrypt": encryptFeishu("fs-encrypt-key", innerChallenge)})
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "nonce-123"
	h := sha256.New()
	h.Write([]byte(ts))
	h.Write([]byte(nonce))
	h.Write([]byte("fs-encrypt-key"))
	h.Write(encPayload)
	sig := hex.EncodeToString(h.Sum(nil))

	reqFS := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/feishu", bytes.NewReader(encPayload))
	reqFS.Header.Set("X-Lark-Request-Timestamp", ts)
	reqFS.Header.Set("X-Lark-Request-Nonce", nonce)
	reqFS.Header.Set("X-Lark-Signature", sig)
	recFS := httptest.NewRecorder()
	mux.ServeHTTP(recFS, reqFS)
	if recFS.Code != http.StatusOK {
		t.Fatalf("feishu challenge = %d body=%s", recFS.Code, recFS.Body.String())
	}
	var chalResp map[string]string
	_ = json.Unmarshal(recFS.Body.Bytes(), &chalResp)
	if chalResp["challenge"] != "chal-xyz" {
		t.Fatalf("unexpected feishu challenge response: %+v", chalResp)
	}

	// 6. GitLab webhook rejects invalid X-Gitlab-Token with 401.
	glBody := []byte(`{"object_kind":"note","project":{"path_with_namespace":"dipeak/ask-bi"}}`)
	reqGLBad := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/gitlab", bytes.NewReader(glBody))
	reqGLBad.Header.Set("X-Gitlab-Token", "wrong-token")
	reqGLBad.Header.Set("X-Gitlab-Event", "Note Hook")
	recGLBad := httptest.NewRecorder()
	mux.ServeHTTP(recGLBad, reqGLBad)
	if recGLBad.Code != http.StatusUnauthorized {
		t.Fatalf("bad gitlab token = %d, want 401", recGLBad.Code)
	}

	// 7. Valid GitLab webhook returns 202 and deduplicates repeated UUID.
	reqGL := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/gitlab", bytes.NewReader(glBody))
	reqGL.Header.Set("X-Gitlab-Token", "gl-super-token")
	reqGL.Header.Set("X-Gitlab-Event", "Note Hook")
	reqGL.Header.Set("X-Gitlab-Event-UUID", "gl-uuid-1")
	recGL := httptest.NewRecorder()
	mux.ServeHTTP(recGL, reqGL)
	if recGL.Code != http.StatusAccepted {
		t.Fatalf("valid gitlab webhook = %d body=%s", recGL.Code, recGL.Body.String())
	}

	reqGLDup := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/gitlab", bytes.NewReader(glBody))
	reqGLDup.Header.Set("X-Gitlab-Token", "gl-super-token")
	reqGLDup.Header.Set("X-Gitlab-Event", "Note Hook")
	reqGLDup.Header.Set("X-Gitlab-Event-UUID", "gl-uuid-1")
	recGLDup := httptest.NewRecorder()
	mux.ServeHTTP(recGLDup, reqGLDup)
	var glDupResp map[string]any
	_ = json.Unmarshal(recGLDup.Body.Bytes(), &glDupResp)
	if recGLDup.Code != http.StatusAccepted || glDupResp["duplicate"] != true {
		t.Fatalf("expected gitlab duplicate ack, got %d %v", recGLDup.Code, glDupResp)
	}

	// 8. ListAllSuperAgentSettings includes gitlab_webhook_secret.
	allSettings, err := st.ListAllSuperAgentSettings(ctx)
	if err != nil {
		t.Fatalf("ListAllSuperAgentSettings: %v", err)
	}
	if allSettings["repo-bot"].GitLabWebhookSecret != "gl-super-token" {
		t.Fatalf("ListAllSuperAgentSettings gitlab secret = %q, want %q", allSettings["repo-bot"].GitLabWebhookSecret, "gl-super-token")
	}

	// 9. When FeishuEncryptKey is configured:
	//    - Plaintext unsigned requests MUST be rejected with 401.
	//    - Encrypted url_verification without X-Lark-Signature (real Feishu console handshake) succeeds with 200.
	//    - Encrypted url_verification with an invalid X-Lark-Signature MUST be rejected with 401.
	//    - Encrypted non-challenge events without X-Lark-Signature MUST be rejected with 401.
	if _, err := st.UpsertSuperAgentSettings(ctx, store.SuperAgentSettingsRecord{
		TenantID:                "repo-bot",
		WebhookEnabled:          true,
		GitHubWebhookSecret:     "gh-super-secret",
		GitLabWebhookSecret:     "gl-super-token",
		FeishuVerificationToken: "fs-verify-token",
		FeishuEncryptKey:        "fs-encrypt-key-secret",
	}); err != nil {
		t.Fatalf("enable feishu encrypt key: %v", err)
	}
	unsignedBody := []byte(`{"type":"url_verification","token":"fs-verify-token","challenge":"chal-xyz"}`)
	reqFSUnsigned := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/feishu", bytes.NewReader(unsignedBody))
	recFSUnsigned := httptest.NewRecorder()
	mux.ServeHTTP(recFSUnsigned, reqFSUnsigned)
	if recFSUnsigned.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned plaintext feishu webhook with encrypt key = %d, want 401", recFSUnsigned.Code)
	}

	encChallengeNoSig, _ := json.Marshal(map[string]string{
		"encrypt": encryptFeishu("fs-encrypt-key-secret", []byte(`{"type":"url_verification","token":"fs-verify-token","challenge":"chal-nosig"}`)),
	})
	reqFSNoSigChal := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/feishu", bytes.NewReader(encChallengeNoSig))
	recFSNoSigChal := httptest.NewRecorder()
	mux.ServeHTTP(recFSNoSigChal, reqFSNoSigChal)
	if recFSNoSigChal.Code != http.StatusOK {
		t.Fatalf("unsigned encrypted feishu url_verification = %d, want 200 body=%s", recFSNoSigChal.Code, recFSNoSigChal.Body.String())
	}
	var noSigChalResp map[string]string
	_ = json.Unmarshal(recFSNoSigChal.Body.Bytes(), &noSigChalResp)
	if noSigChalResp["challenge"] != "chal-nosig" {
		t.Fatalf("unexpected unsigned encrypted challenge response: %+v", noSigChalResp)
	}

	reqFSBadSigChal := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/feishu", bytes.NewReader(encChallengeNoSig))
	reqFSBadSigChal.Header.Set("X-Lark-Signature", "deadbeef")
	recFSBadSigChal := httptest.NewRecorder()
	mux.ServeHTTP(recFSBadSigChal, reqFSBadSigChal)
	if recFSBadSigChal.Code != http.StatusUnauthorized {
		t.Fatalf("bad-sig encrypted feishu url_verification = %d, want 401", recFSBadSigChal.Code)
	}

	encEventNoSig, _ := json.Marshal(map[string]string{
		"encrypt": encryptFeishu("fs-encrypt-key-secret", []byte(`{"schema":"2.0","header":{"event_id":"ev-nosig","event_type":"im.message.receive_v1","token":"fs-verify-token"}}`)),
	})
	reqFSNoSigEvent := httptest.NewRequest(http.MethodPost, "/webhooks/superagent/repo-bot/feishu", bytes.NewReader(encEventNoSig))
	recFSNoSigEvent := httptest.NewRecorder()
	mux.ServeHTTP(recFSNoSigEvent, reqFSNoSigEvent)
	if recFSNoSigEvent.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned encrypted feishu event = %d, want 401 body=%s", recFSNoSigEvent.Code, recFSNoSigEvent.Body.String())
	}
}
