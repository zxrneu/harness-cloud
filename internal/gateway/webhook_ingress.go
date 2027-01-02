package gateway

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	maxWebhookBodyBytes = 2 << 20 // 2 MiB
	webhookDedupTTL     = 10 * time.Minute
	webhookDedupMaxSize = 4096
	feishuMaxClockSkew  = 5 * time.Minute
)

// ServeSuperAgentWebhook handles POST /webhooks/superagent/{tenant}/{source} (github | feishu).
// It verifies platform signatures on the control plane, deduplicates deliveries, responds
// immediately (avoiding GitHub's 10s webhook timeout), and wakes the target Super-agent instance
// asynchronously so its native checkpointed Source catches up on all new events.
func (p *Proxy) ServeSuperAgentWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}

	tenantID := strings.TrimSpace(r.PathValue("tenant"))
	source := strings.ToLower(strings.TrimSpace(r.PathValue("source")))
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.NotFound(w, r)
		return
	}
	if source != "github" && source != "gitlab" && source != "feishu" {
		http.NotFound(w, r)
		return
	}

	clientIP := p.auth.ClientIP(r)
	if ok, retryAfter := p.webhookLimiter.Allow(clientIP + ":" + tenantID); !ok {
		sec := int(retryAfter.Seconds())
		if sec < 1 {
			sec = 10
		}
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		httputil.WriteAPIError(w, http.StatusTooManyRequests, httputil.ErrCodeRateLimited, "too many webhook deliveries")
		return
	}

	if !p.manager.SuperAgentAvailable() {
		http.NotFound(w, r)
		return
	}

	settings, err := p.manager.GetSuperAgentSettings(r.Context(), tenantID)
	if err != nil || !settings.WebhookEnabled {
		// Return 404 uniformly so external probes cannot enumerate tenants or webhook state.
		http.NotFound(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, "webhook payload exceeds limit")
			return
		}
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "failed to read webhook body")
		return
	}

	switch source {
	case "github":
		p.handleGitHubWebhook(w, r, tenantID, settings, body)
	case "gitlab":
		p.handleGitLabWebhook(w, r, tenantID, settings, body)
	case "feishu":
		p.handleFeishuWebhook(w, r, tenantID, settings, body)
	}
}

func (p *Proxy) handleGitHubWebhook(w http.ResponseWriter, r *http.Request, tenantID string, settings store.SuperAgentSettingsRecord, body []byte) {
	secret := strings.TrimSpace(settings.GitHubWebhookSecret)
	if secret == "" {
		http.NotFound(w, r)
		return
	}
	sigHeader := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	if !verifyGitHubSignature256(secret, body, sigHeader) {
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid github webhook signature")
		return
	}

	event := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	if event == "" {
		event = "unknown"
	}
	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))

	// Respond to GitHub ping checks immediately without cold-starting the container.
	if strings.EqualFold(event, "ping") {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"event":  "ping",
			"tenant": tenantID,
		})
		return
	}

	if deliveryID != "" && p.hasSeenWebhook("gh:"+tenantID+":"+deliveryID) {
		httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
			"accepted":  true,
			"duplicate": true,
			"event":     event,
		})
		return
	}

	state, err := p.manager.WakeSuperAgentFromWebhook(r.Context(), tenantID, "github", event)
	if err != nil {
		if errors.Is(err, orchestrator.ErrMaxRunningInstancesReached) {
			w.Header().Set("Retry-After", "15")
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	if deliveryID != "" {
		p.markWebhookSeen("gh:" + tenantID + ":" + deliveryID)
	}
	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
		"accepted": true,
		"source":   "github",
		"event":    event,
		"state":    state,
	})
}

func (p *Proxy) handleGitLabWebhook(w http.ResponseWriter, r *http.Request, tenantID string, settings store.SuperAgentSettingsRecord, body []byte) {
	secret := strings.TrimSpace(settings.GitLabWebhookSecret)
	if secret == "" {
		http.NotFound(w, r)
		return
	}
	tokHeader := strings.TrimSpace(r.Header.Get("X-Gitlab-Token"))
	if tokHeader == "" || subtle.ConstantTimeCompare([]byte(tokHeader), []byte(secret)) != 1 {
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid gitlab webhook token")
		return
	}

	event := strings.TrimSpace(r.Header.Get("X-Gitlab-Event"))
	if event == "" {
		event = "unknown"
	}
	dedupKey := strings.TrimSpace(r.Header.Get("X-Gitlab-Event-UUID"))
	if dedupKey == "" {
		sum := sha256.Sum256(body)
		dedupKey = hex.EncodeToString(sum[:16])
	}
	if p.hasSeenWebhook("gl:" + tenantID + ":" + dedupKey) {
		httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
			"accepted":  true,
			"duplicate": true,
			"source":    "gitlab",
			"event":     event,
		})
		return
	}

	state, err := p.manager.WakeSuperAgentFromWebhook(r.Context(), tenantID, "gitlab", event)
	if err != nil {
		if errors.Is(err, orchestrator.ErrMaxRunningInstancesReached) {
			w.Header().Set("Retry-After", "15")
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	p.markWebhookSeen("gl:" + tenantID + ":" + dedupKey)
	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
		"accepted": true,
		"source":   "gitlab",
		"event":    event,
		"state":    state,
	})
}

func (p *Proxy) handleFeishuWebhook(w http.ResponseWriter, r *http.Request, tenantID string, settings store.SuperAgentSettingsRecord, rawBody []byte) {
	verifyTok := strings.TrimSpace(settings.FeishuVerificationToken)
	encryptKey := strings.TrimSpace(settings.FeishuEncryptKey)
	if verifyTok == "" && encryptKey == "" {
		http.NotFound(w, r)
		return
	}

	sig := strings.TrimSpace(r.Header.Get("X-Lark-Signature"))
	tsHeader := strings.TrimSpace(r.Header.Get("X-Lark-Request-Timestamp"))
	nonce := strings.TrimSpace(r.Header.Get("X-Lark-Request-Nonce"))

	var encEnv struct {
		Encrypt string `json:"encrypt"`
	}
	hasEncryptedBody := json.Unmarshal(rawBody, &encEnv) == nil && strings.TrimSpace(encEnv.Encrypt) != ""
	hasSigHeaders := sig != "" || tsHeader != "" || nonce != ""
	unsignedEncryptedChallengeOnly := false

	// Whenever encryptKey is configured:
	// - Plaintext requests are always rejected (Feishu always encrypts when Encrypt Key is set).
	// - Signed requests must pass X-Lark-Signature + clock skew + nonce replay checks before decryption.
	// - Unsigned encrypted requests are only allowed for Feishu's console `url_verification` handshake
	//   (which omits X-Lark-Signature headers in Feishu Open Platform); all non-challenge events still
	//   require a valid signature, and every failure returns the same 401 to avoid padding-oracle signals.
	if encryptKey != "" {
		if !hasEncryptedBody {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
			return
		}
		if hasSigHeaders {
			if !verifyFeishuSignature(tsHeader, nonce, encryptKey, rawBody, sig) {
				httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
				return
			}
			nonceKey := "fs-nonce:" + tenantID + ":" + tsHeader + ":" + nonce
			if p.hasSeenWebhook(nonceKey) {
				httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "replayed feishu webhook request")
				return
			}
			p.markWebhookSeen(nonceKey)
		} else {
			unsignedEncryptedChallengeOnly = true
		}
	} else if hasEncryptedBody {
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
		return
	}

	payloadBytes := rawBody
	if hasEncryptedBody {
		decrypted, decErr := decryptFeishuPayload(encryptKey, encEnv.Encrypt)
		if decErr != nil {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
			return
		}
		payloadBytes = decrypted
	}

	var evt struct {
		Type      string `json:"type"`
		UUID      string `json:"uuid"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
		Header    struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
			Token     string `json:"token"`
		} `json:"header"`
	}
	if err := json.Unmarshal(payloadBytes, &evt); err != nil {
		if hasEncryptedBody {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
			return
		}
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid feishu webhook JSON")
		return
	}

	// Verify token when configured.
	if verifyTok != "" {
		gotTok := strings.TrimSpace(evt.Token)
		if gotTok == "" {
			gotTok = strings.TrimSpace(evt.Header.Token)
		}
		if subtle.ConstantTimeCompare([]byte(gotTok), []byte(verifyTok)) != 1 {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
			return
		}
	}

	// Handle Feishu URL verification handshake immediately without waking the container.
	if evt.Type == "url_verification" {
		httputil.WriteJSON(w, http.StatusOK, map[string]string{
			"challenge": evt.Challenge,
		})
		return
	}
	if unsignedEncryptedChallengeOnly {
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid feishu webhook authentication")
		return
	}

	eventType := strings.TrimSpace(evt.Header.EventType)
	if eventType == "" {
		eventType = strings.TrimSpace(evt.Type)
	}
	if eventType == "" {
		eventType = "event"
	}

	eventDedupID := strings.TrimSpace(evt.Header.EventID)
	if eventDedupID == "" {
		eventDedupID = strings.TrimSpace(evt.UUID)
	}
	if eventDedupID != "" && p.hasSeenWebhook("fs:"+tenantID+":"+eventDedupID) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"duplicate": true,
		})
		return
	}

	state, err := p.manager.WakeSuperAgentFromWebhook(r.Context(), tenantID, "feishu", eventType)
	if err != nil {
		if errors.Is(err, orchestrator.ErrMaxRunningInstancesReached) {
			w.Header().Set("Retry-After", "15")
		}
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	if eventDedupID != "" {
		p.markWebhookSeen("fs:" + tenantID + ":" + eventDedupID)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"source": "feishu",
		"event":  eventType,
		"state":  state,
	})
}

func verifyGitHubSignature256(secret string, body []byte, sigHeader string) bool {
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	gotHex := strings.TrimPrefix(sigHeader, "sha256=")
	gotBytes, err := hex.DecodeString(gotHex)
	if err != nil || len(gotBytes) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := mac.Sum(nil)
	return hmac.Equal(gotBytes, expected)
}

func verifyFeishuSignature(timestamp, nonce, encryptKey string, body []byte, sigHex string) bool {
	if timestamp == "" || nonce == "" || sigHex == "" {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	skew := math.Abs(time.Since(time.Unix(ts, 0)).Seconds())
	if skew > feishuMaxClockSkew.Seconds() {
		return false
	}
	h := sha256.New()
	h.Write([]byte(timestamp))
	h.Write([]byte(nonce))
	h.Write([]byte(encryptKey))
	h.Write(body)
	expected := hex.EncodeToString(h.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(sigHex)), []byte(expected)) == 1
}

// decryptFeishuPayload decrypts a Feishu AES-256-CBC base64 envelope (key = sha256(encryptKey), IV = first 16 bytes).
func decryptFeishuPayload(encryptKey, encoded string) ([]byte, error) {
	cipherText, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, err
	}
	if len(cipherText) < aes.BlockSize*2 || len(cipherText)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext block length")
	}
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	iv := cipherText[:aes.BlockSize]
	src := cipherText[aes.BlockSize:]
	plain := make([]byte, len(src))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, src)
	// Strip PKCS#7 padding in constant time over the final AES block to avoid timing side-channels.
	padLen := int(plain[len(plain)-1])
	validPad := subtle.ConstantTimeLessOrEq(1, padLen) & subtle.ConstantTimeLessOrEq(padLen, aes.BlockSize)
	blockStart := len(plain) - aes.BlockSize
	for i := 0; i < aes.BlockSize; i++ {
		distFromEnd := aes.BlockSize - i // 16..1
		inPad := subtle.ConstantTimeLessOrEq(distFromEnd, padLen)
		byteOK := subtle.ConstantTimeByteEq(plain[blockStart+i], byte(padLen))
		// If inPad == 1, byteOK must be 1; if inPad == 0, ignore byteOK.
		validPad &= (1 - inPad) | byteOK
	}
	if validPad != 1 {
		return nil, errors.New("invalid pkcs7 padding")
	}
	return plain[:len(plain)-padLen], nil
}

func (p *Proxy) hasSeenWebhook(key string) bool {
	now := time.Now()
	p.webhookDedupMu.Lock()
	defer p.webhookDedupMu.Unlock()
	exp, ok := p.webhookDedup[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(p.webhookDedup, key)
		return false
	}
	return true
}

func (p *Proxy) markWebhookSeen(key string) {
	now := time.Now()
	p.webhookDedupMu.Lock()
	defer p.webhookDedupMu.Unlock()
	if len(p.webhookDedup) >= webhookDedupMaxSize {
		for k, exp := range p.webhookDedup {
			if !now.Before(exp) {
				delete(p.webhookDedup, k)
			}
		}
		if len(p.webhookDedup) >= webhookDedupMaxSize {
			clear(p.webhookDedup)
		}
	}
	p.webhookDedup[key] = now.Add(webhookDedupTTL)
}
