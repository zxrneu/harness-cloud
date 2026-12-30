package httputil

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]any{
		"ok":    true,
		"count": 3,
	})

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want %q", got, "application/json; charset=utf-8")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want %q", got, "no-store")
	}
	raw := rec.Body.String()
	if !strings.HasSuffix(raw, "\n") {
		t.Fatalf("expected trailing newline from json.Encoder, got %q", raw)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("invalid JSON output %q: %v", raw, err)
	}
	if decoded["ok"] != true || decoded["count"] != float64(3) {
		t.Fatalf("unexpected decoded payload: %#v", decoded)
	}
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Name  string `json:"name"`
		Force bool   `json:"force"`
	}

	t.Run("valid payload", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"alice","force":true,"extra":1}`))
		var dst payload
		if err := DecodeJSON(rec, req, 1024, &dst); err != nil {
			t.Fatalf("DecodeJSON unexpected error: %v", err)
		}
		if dst.Name != "alice" || !dst.Force {
			t.Fatalf("unexpected decoded payload: %+v", dst)
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":`))
		var dst payload
		err := DecodeJSON(rec, req, 1024, &dst)
		if err == nil {
			t.Fatal("expected error for malformed json")
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF, got %T: %v", err, err)
		}

		req2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`not-json`))
		err2 := DecodeJSON(rec, req2, 1024, &dst)
		var synErr *json.SyntaxError
		if !errors.As(err2, &synErr) {
			t.Fatalf("expected *json.SyntaxError, got %T: %v", err2, err2)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
		var dst payload
		if err := DecodeJSON(rec, req, 1024, &dst); !errors.Is(err, io.EOF) {
			t.Fatalf("expected io.EOF, got %v", err)
		}
	})

	t.Run("nil request or nil body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		var dst payload
		if err := DecodeJSON(rec, nil, 1024, &dst); !errors.Is(err, io.EOF) {
			t.Fatalf("nil req: expected io.EOF, got %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Body = nil
		if err := DecodeJSON(rec, req, 1024, &dst); !errors.Is(err, io.EOF) {
			t.Fatalf("nil body: expected io.EOF, got %v", err)
		}
	})

	t.Run("oversized body returns MaxBytesError", func(t *testing.T) {
		rec := httptest.NewRecorder()
		body := `{"name":"` + strings.Repeat("a", 128) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var dst payload
		err := DecodeJSON(rec, req, 32, &dst)
		var maxErr *http.MaxBytesError
		if !errors.As(err, &maxErr) {
			t.Fatalf("expected *http.MaxBytesError, got %T: %v", err, err)
		}
	})

	t.Run("non-positive maxBytes disables limit", func(t *testing.T) {
		rec := httptest.NewRecorder()
		body := `{"name":"` + strings.Repeat("x", 256) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var dst payload
		if err := DecodeJSON(rec, req, 0, &dst); err != nil {
			t.Fatalf("unexpected error with maxBytes=0: %v", err)
		}
		if len(dst.Name) != 256 {
			t.Fatalf("decoded length = %d, want 256", len(dst.Name))
		}
	})
}

func TestDecodeOptionalJSON(t *testing.T) {
	type payload struct {
		Force bool `json:"force"`
	}

	t.Run("valid json", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"force":true}`))
		var dst payload
		decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst)
		if err != nil || !decoded || !dst.Force {
			t.Fatalf("got decoded=%v err=%v dst=%+v, want decoded=true err=nil force=true", decoded, err, dst)
		}
	})

	t.Run("empty object is decoded", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		var dst payload
		decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst)
		if err != nil || !decoded {
			t.Fatalf("got decoded=%v err=%v, want decoded=true err=nil", decoded, err)
		}
	})

	t.Run("nil request or nil body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		var dst payload
		if decoded, err := DecodeOptionalJSON(rec, nil, 1024, &dst); decoded || err != nil {
			t.Fatalf("nil req: got decoded=%v err=%v, want false, nil", decoded, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Body = nil
		if decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst); decoded || err != nil {
			t.Fatalf("nil body: got decoded=%v err=%v, want false, nil", decoded, err)
		}
	})

	t.Run("empty or whitespace-only body", func(t *testing.T) {
		for _, raw := range []string{"", "   \n\t  "} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(raw))
			var dst payload
			decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst)
			if decoded || err != nil {
				t.Fatalf("body %q: got decoded=%v err=%v, want false, nil", raw, decoded, err)
			}
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`invalid`))
		var dst payload
		decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst)
		if decoded || err == nil {
			t.Fatalf("got decoded=%v err=%v, want false, non-nil err", decoded, err)
		}
	})

	t.Run("truncated json", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{`))
		var dst payload
		decoded, err := DecodeOptionalJSON(rec, req, 1024, &dst)
		if decoded || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("got decoded=%v err=%v, want false, io.ErrUnexpectedEOF", decoded, err)
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		body := `{"force":true,"pad":"` + strings.Repeat("z", 128) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var dst payload
		decoded, err := DecodeOptionalJSON(rec, req, 32, &dst)
		var maxErr *http.MaxBytesError
		if decoded || !errors.As(err, &maxErr) {
			t.Fatalf("got decoded=%v err=%T(%v), want false, *http.MaxBytesError", decoded, err, err)
		}
	})

	t.Run("trailing garbage and second json object rejected", func(t *testing.T) {
		for _, body := range []string{`{"force":true}garbage`, `{"force":true}{"force":false}`} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			var dst payload
			if err := DecodeJSON(rec, req, 1024, &dst); err == nil {
				t.Fatalf("DecodeJSON(%q) returned nil, want error", body)
			}
			rec2 := httptest.NewRecorder()
			req2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			var dst2 payload
			if decoded, err := DecodeOptionalJSON(rec2, req2, 1024, &dst2); decoded || err == nil {
				t.Fatalf("DecodeOptionalJSON(%q) = (%v, %v), want (false, err)", body, decoded, err)
			}
		}
	})

	t.Run("trailing bytes exceeding maxBytes preserves MaxBytesError", func(t *testing.T) {
		rec := httptest.NewRecorder()
		body := `{"force":true}` + strings.Repeat(" ", 64) + `garbage`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var dst payload
		err := DecodeJSON(rec, req, 32, &dst)
		var maxErr *http.MaxBytesError
		if !errors.As(err, &maxErr) {
			t.Fatalf("DecodeJSON oversized trailing: got %T(%v), want *http.MaxBytesError", err, err)
		}
	})
}

func TestSameOriginURL(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{"identical", "https://api.deepseek.com/v1", "https://api.deepseek.com/v1", true},
		{"different path query trailing slash", "https://api.deepseek.com/v1?a=1", "https://api.deepseek.com/v2/#frag", true},
		{"case insensitive scheme and host", "HTTPS://API.DeepSeek.COM/v1", "https://api.deepseek.com/v2", true},
		{"leading and trailing whitespace", "  https://api.deepseek.com/v1  ", "\thttps://api.deepseek.com\n", true},
		{"userinfo rejected", "https://user:pass@api.deepseek.com/v1", "https://api.deepseek.com/v1", false},
		{"non-http scheme rejected", "ftp://api.deepseek.com/v1", "ftp://api.deepseek.com/v2", false},
		{"ipv6 brackets and hex case", "http://[2001:DB8::1]:8080/a", "http://[2001:db8::1]:8080/b", true},
		{"different scheme", "http://api.deepseek.com/v1", "https://api.deepseek.com/v1", false},
		{"different host", "https://api.deepseek.com/v1", "https://evil.example.com/v1", false},
		{"different port", "http://127.0.0.1:8080/v1", "http://127.0.0.1:8081/v1", false},
		{"explicit default https port vs implicit", "https://api.deepseek.com:443/v1", "https://api.deepseek.com/v1", true},
		{"explicit default http port vs implicit", "http://api.deepseek.com:80/v1", "http://api.deepseek.com/v1", true},
		{"both empty", "", "", false},
		{"relative paths", "/v1", "/v2", false},
		{"scheme only without host", "https://", "https://", false},
		{"malformed url", "://bad", "https://api.deepseek.com", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameOriginURL(tc.a, tc.b); got != tc.want {
				t.Fatalf("SameOriginURL(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestWriteAPIError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteAPIError(rec, http.StatusConflict, ErrCodeMaintenanceInProgress, "maintenance active")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var got APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Code != ErrCodeMaintenanceInProgress || got.Error != "maintenance active" {
		t.Fatalf("got %+v", got)
	}
}

func TestSanitizeLogs(t *testing.T) {
	raw := strings.Join([]string{
		"boot ok path=/srv/secret-data/tenants/alice",
		"key=sk-demo-redaction-test-1234567890",
		"tok=dsh_vt_abc123XYZ",
		"btok=dsh_bt_brokerSecretToken789",
		"stok=dsh_st_sandboxEgressToken456",
		"Authorization: Bearer superSecretBearerToken12345",
		"Authorization: Basic dXNlcjpwYXNzMTIzNDU=",
		"x-dsh-cloud-gateway-secret: gwsec_12345",
		"x-dsh-broker-signature: brokersig_999888",
		`{"x-api-key": "jsonHeaderSecret99", "x-dsh-cloud-gateway-secret": "jsonGwSecret88"}`,
		"DEEPSEEK_API_KEY=plain_env_secret",
		"HARNESS_CLOUD_AUTH_SECRET=hc_auth_secret_99",
		"HARNESS_CLOUD_ADMIN_PASSWORD=hc_admin_pass_99",
		"HARNESS_CLOUD_MASTER_KEY=hc_master_key_77",
		"OPENAI_API_KEY=openai_env_secret_99",
		"GET /v1/models?key=querySecretKey123&foo=bar",
		"proxy=http://proxyuser:proxypass@10.0.0.5:3128",
	}, "\n")

	// Without hostDirs (admin logs): secrets redacted, host path preserved.
	adminClean := SanitizeLogs(raw)
	for _, secret := range []string{
		"sk-demo-redaction-test-1234567890",
		"dsh_vt_abc123XYZ",
		"dsh_bt_brokerSecretToken789",
		"dsh_st_sandboxEgressToken456",
		"superSecretBearerToken12345",
		"dXNlcjpwYXNzMTIzNDU=",
		"gwsec_12345",
		"brokersig_999888",
		"jsonHeaderSecret99",
		"jsonGwSecret88",
		"plain_env_secret",
		"hc_auth_secret_99",
		"hc_admin_pass_99",
		"hc_master_key_77",
		"openai_env_secret_99",
		"querySecretKey123",
		"proxyuser:proxypass",
	} {
		if strings.Contains(adminClean, secret) {
			t.Fatalf("SanitizeLogs leaked secret %q in:\n%s", secret, adminClean)
		}
	}
	if !strings.Contains(adminClean, "dsh_bt_[REDACTED]") || !strings.Contains(adminClean, "dsh_st_[REDACTED]") {
		t.Fatalf("expected dsh_bt_[REDACTED] and dsh_st_[REDACTED], got:\n%s", adminClean)
	}
	if !strings.Contains(adminClean, "/srv/secret-data/tenants/alice") {
		t.Fatalf("expected host path preserved when no hostDirs passed, got:\n%s", adminClean)
	}

	// With hostDirs (portal logs): host path also masked.
	portalClean := SanitizeLogs(raw, "/srv/secret-data")
	if strings.Contains(portalClean, "/srv/secret-data") || !strings.Contains(portalClean, "<data-dir>/tenants/alice") {
		t.Fatalf("expected host dir masked in portal logs, got:\n%s", portalClean)
	}
}
