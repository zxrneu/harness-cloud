package sandboxbroker

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
)

const (
	BrokerTenantHeader    = "X-DSH-Tenant-ID"
	BrokerSignatureHeader = "X-DSH-Broker-Signature"
	BrokerTimestampHeader = "X-DSH-Timestamp"

	DefaultHMACMaxSkew = 5 * time.Minute
)

var (
	ErrBrokerUnauthenticated = errors.New("missing or invalid broker credentials")
	ErrBrokerForbidden       = errors.New("cross-tenant broker access forbidden")
)

// BrokerTokenRecord stores metadata for one per-tenant dsh_bt_* Bearer token (Solution 1 Slim Host auth).
type BrokerTokenRecord struct {
	TenantID    string
	InstanceKey string
	Token       string
	IssuedAt    time.Time
	ExpiresAt   time.Time
}

// BrokerAuthenticator verifies per-tenant dsh_bt_* Bearer tokens (Solution 1) and HMAC-SHA256
// X-DSH-Tenant-ID + X-DSH-Broker-Signature headers (Solution 2) on /internal/sandbox/v1/*.
type BrokerAuthenticator struct {
	mu          sync.RWMutex
	byToken     map[[32]byte]BrokerTokenRecord
	byInstance  map[string][32]byte              // "<tenantID>:<instanceKey>" -> sha256(token)
	byTenant    map[string]map[[32]byte]struct{} // tenantID -> active token hashes
	hmacSecrets [][]byte
	maxSkew     time.Duration
	nowFn       func() time.Time
}

// NewBrokerAuthenticator initializes a BrokerAuthenticator with optional initial HMAC secrets.
func NewBrokerAuthenticator(hmacSecrets ...string) *BrokerAuthenticator {
	a := &BrokerAuthenticator{
		byToken:    make(map[[32]byte]BrokerTokenRecord),
		byInstance: make(map[string][32]byte),
		byTenant:   make(map[string]map[[32]byte]struct{}),
		maxSkew:    DefaultHMACMaxSkew,
		nowFn:      time.Now,
	}
	a.SetHMACSecrets(hmacSecrets...)
	return a
}

// SetHMACSecrets updates the accepted HMAC signing secrets atomically.
func (a *BrokerAuthenticator) SetHMACSecrets(secrets ...string) {
	var parsed [][]byte
	for _, s := range secrets {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			parsed = append(parsed, []byte(trimmed))
		}
	}
	a.mu.Lock()
	a.hmacSecrets = parsed
	a.mu.Unlock()
}

func (a *BrokerAuthenticator) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn().UTC()
	}
	return time.Now().UTC()
}

// IssueBrokerToken mints a tenant-bound dsh_bt_* Bearer token with optional ttl (<=0 means non-expiring until revoked).
func (a *BrokerAuthenticator) IssueBrokerToken(tenantID string, ttl time.Duration) (string, error) {
	return a.IssueBrokerTokenForInstance(tenantID, "", ttl)
}

// IssueBrokerTokenForInstance mints a tenant-bound dsh_bt_* Bearer token and atomically replaces any prior token
// issued for the same (tenantID, instanceKey) when instanceKey is non-empty.
func (a *BrokerAuthenticator) IssueBrokerTokenForInstance(tenantID, instanceKey string, ttl time.Duration) (string, error) {
	tenantID = strings.TrimSpace(tenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := "dsh_bt_" + base64.RawURLEncoding.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(tok))
	now := a.now()
	var exp time.Time
	if ttl != 0 {
		exp = now.Add(ttl)
	}

	rec := BrokerTokenRecord{
		TenantID:    tenantID,
		InstanceKey: strings.TrimSpace(instanceKey),
		Token:       tok,
		IssuedAt:    now,
		ExpiresAt:   exp,
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if rec.InstanceKey != "" {
		instSlot := tenantID + ":" + rec.InstanceKey
		if prevHash, existed := a.byInstance[instSlot]; existed {
			delete(a.byToken, prevHash)
			if tset := a.byTenant[tenantID]; tset != nil {
				delete(tset, prevHash)
			}
		}
		a.byInstance[instSlot] = hash
	}
	a.byToken[hash] = rec
	tset := a.byTenant[tenantID]
	if tset == nil {
		tset = make(map[[32]byte]struct{})
		a.byTenant[tenantID] = tset
	}
	tset[hash] = struct{}{}
	return tok, nil
}

// RevokeBrokerToken immediately invalidates a single dsh_bt_* token.
func (a *BrokerAuthenticator) RevokeBrokerToken(rawToken string) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return
	}
	hash := sha256.Sum256([]byte(rawToken))
	a.mu.Lock()
	defer a.mu.Unlock()
	rec, ok := a.byToken[hash]
	if !ok {
		return
	}
	delete(a.byToken, hash)
	if tset := a.byTenant[rec.TenantID]; tset != nil {
		delete(tset, hash)
		if len(tset) == 0 {
			delete(a.byTenant, rec.TenantID)
		}
	}
	if rec.InstanceKey != "" {
		instSlot := rec.TenantID + ":" + rec.InstanceKey
		if cur, exists := a.byInstance[instSlot]; exists && cur == hash {
			delete(a.byInstance, instSlot)
		}
	}
}

// RevokeTenantBrokerTokens immediately invalidates every dsh_bt_* token issued to tenantID.
func (a *BrokerAuthenticator) RevokeTenantBrokerTokens(tenantID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tset, ok := a.byTenant[tenantID]
	if !ok {
		return
	}
	for hash := range tset {
		if rec, exists := a.byToken[hash]; exists && rec.InstanceKey != "" {
			delete(a.byInstance, rec.TenantID+":"+rec.InstanceKey)
		}
		delete(a.byToken, hash)
	}
	delete(a.byTenant, tenantID)
}

// SignBrokerHMAC computes the canonical hex-encoded HMAC-SHA256 signature for Solution 2 broker requests.
func SignBrokerHMAC(secret, tenantID, timestamp, method, reqPath string) string {
	var msg string
	if strings.TrimSpace(timestamp) != "" {
		msg = tenantID + "\n" + strings.TrimSpace(timestamp) + "\n" + strings.ToUpper(method) + "\n" + reqPath
	} else {
		msg = tenantID + "\n" + strings.ToUpper(method) + "\n" + reqPath
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

// AuthenticateRequest authenticates an /internal/sandbox/v1/* HTTP request and returns the cryptographically
// verified tenantID, returning ErrBrokerUnauthenticated (401) or ErrBrokerForbidden (403).
func (a *BrokerAuthenticator) AuthenticateRequest(r *http.Request) (string, error) {
	if a == nil || r == nil {
		return "", ErrBrokerUnauthenticated
	}

	authVals := r.Header.Values("Authorization")
	if len(authVals) > 1 {
		return "", ErrBrokerUnauthenticated
	}
	if len(authVals) == 1 && strings.TrimSpace(authVals[0]) != "" {
		rawAuth := strings.TrimSpace(authVals[0])
		if len(rawAuth) <= 7 || !strings.EqualFold(rawAuth[:7], "Bearer ") {
			return "", ErrBrokerUnauthenticated
		}
		tok := strings.TrimSpace(rawAuth[7:])
		if !strings.HasPrefix(tok, "dsh_bt_") {
			return "", ErrBrokerUnauthenticated
		}
		hash := sha256.Sum256([]byte(tok))
		now := a.now()

		a.mu.RLock()
		rec, ok := a.byToken[hash]
		a.mu.RUnlock()
		if !ok {
			return "", ErrBrokerUnauthenticated
		}
		if len(rec.Token) != len(tok) || subtle.ConstantTimeCompare([]byte(rec.Token), []byte(tok)) != 1 {
			return "", ErrBrokerUnauthenticated
		}
		if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
			return "", ErrBrokerUnauthenticated
		}

		// Confused-deputy & multi-header smuggling guard:
		// 1. If any X-DSH-Tenant-ID header value conflicts with the token's owner, return 403 FORBIDDEN.
		// 2. If multiple X-DSH-Tenant-ID (or HMAC signature/timestamp) headers are supplied, return 401 UNAUTHORIZED.
		tenantVals := r.Header.Values(BrokerTenantHeader)
		for _, rawVal := range tenantVals {
			if hdrTenant := strings.TrimSpace(rawVal); hdrTenant != "" && hdrTenant != rec.TenantID {
				return "", ErrBrokerForbidden
			}
		}
		if len(tenantVals) > 1 || len(r.Header.Values(BrokerSignatureHeader)) > 1 || len(r.Header.Values(BrokerTimestampHeader)) > 1 {
			return "", ErrBrokerUnauthenticated
		}
		return rec.TenantID, nil
	}

	tenantVals := r.Header.Values(BrokerTenantHeader)
	sigVals := r.Header.Values(BrokerSignatureHeader)
	tsVals := r.Header.Values(BrokerTimestampHeader)
	if len(tenantVals) > 1 || len(sigVals) > 1 || len(tsVals) > 1 {
		return "", ErrBrokerUnauthenticated
	}
	if len(tenantVals) == 0 && len(sigVals) == 0 {
		return "", ErrBrokerUnauthenticated
	}
	tenantID := strings.TrimSpace(r.Header.Get(BrokerTenantHeader))
	sigRaw := strings.TrimSpace(r.Header.Get(BrokerSignatureHeader))
	if tenantID == "" || sigRaw == "" {
		return "", ErrBrokerUnauthenticated
	}
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", ErrBrokerUnauthenticated
	}

	sigBytes, ok := decodeHMACSignature(sigRaw)
	if !ok {
		return "", ErrBrokerUnauthenticated
	}

	a.mu.RLock()
	secrets := append([][]byte(nil), a.hmacSecrets...)
	maxSkew := a.maxSkew
	a.mu.RUnlock()
	if len(secrets) == 0 {
		return "", ErrBrokerUnauthenticated
	}
	if maxSkew <= 0 {
		maxSkew = DefaultHMACMaxSkew
	}

	tsRaw := strings.TrimSpace(r.Header.Get(BrokerTimestampHeader))
	method := strings.ToUpper(r.Method)
	reqPath := r.URL.Path

	var candidates []string
	if tsRaw != "" {
		parsedTS, ok := parseBrokerTimestamp(tsRaw)
		if !ok {
			return "", ErrBrokerUnauthenticated
		}
		skew := a.now().Sub(parsedTS)
		if skew < 0 {
			skew = -skew
		}
		if skew > maxSkew {
			return "", ErrBrokerUnauthenticated
		}
		candidates = []string{
			tenantID + "\n" + tsRaw + "\n" + method + "\n" + reqPath,
			tenantID + ":" + tsRaw + ":" + method + ":" + reqPath,
			tenantID + "\n" + tsRaw,
			tenantID + ":" + tsRaw,
		}
	} else {
		candidates = []string{
			tenantID + "\n" + method + "\n" + reqPath,
			tenantID + ":" + method + ":" + reqPath,
			tenantID,
		}
	}

	matched := false
	for _, secret := range secrets {
		for _, cand := range candidates {
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(cand))
			expected := mac.Sum(nil)
			if hmac.Equal(sigBytes, expected) {
				matched = true
			}
		}
	}
	if !matched {
		return "", ErrBrokerUnauthenticated
	}
	return tenantID, nil
}

func decodeHMACSignature(raw string) ([]byte, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "sha256=") {
		trimmed = strings.TrimSpace(trimmed[7:])
	}
	if len(trimmed) == 64 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == 32 {
			return decoded, true
		}
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil && len(decoded) == 32 {
		return decoded, true
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(decoded) == 32 {
		return decoded, true
	}
	return nil, false
}

func parseBrokerTimestamp(raw string) (time.Time, bool) {
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n).UTC(), true
		}
		return time.Unix(n, 0).UTC(), true
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}
