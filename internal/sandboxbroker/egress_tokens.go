package sandboxbroker

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"
)

// EgressTokenIssueRequest matches M1 SCOPE.md § 4.1 verbatim.
type EgressTokenIssueRequest struct {
	TenantID  string
	SessionID string
	SandboxID string
	LeaseID   string
	Scopes    []string
	ExpiresAt time.Time
}

// EgressTokenManager matches M1 SCOPE.md § 4.1 verbatim so llmproxy.Proxy can implement it directly in M1B.
type EgressTokenManager interface {
	IssueSandboxToken(req EgressTokenIssueRequest) (string, error)
	ExtendLeaseToken(leaseID string, newExpiresAt time.Time)
	RevokeLeaseToken(leaseID string)
	RevokeSandboxTokens(sandboxID string)
}

// SandboxTokenRecord captures the lease-bound metadata associated with a short-lived dsh_st_* egress token.
type SandboxTokenRecord struct {
	TenantID  string
	SessionID string
	SandboxID string
	LeaseID   string
	Scopes    []string
	Token     string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// MemoryEgressTokenManager is an in-memory constant-time dsh_st_* token registry implementing EgressTokenManager.
type MemoryEgressTokenManager struct {
	mu        sync.RWMutex
	byHash    map[[32]byte]SandboxTokenRecord
	byLease   map[string][32]byte
	bySandbox map[string]map[string]struct{} // sandboxID -> set(leaseID)
	nowFn     func() time.Time
}

// NewMemoryEgressTokenManager constructs a thread-safe in-memory dsh_st_* egress token manager.
func NewMemoryEgressTokenManager() *MemoryEgressTokenManager {
	return &MemoryEgressTokenManager{
		byHash:    make(map[[32]byte]SandboxTokenRecord),
		byLease:   make(map[string][32]byte),
		bySandbox: make(map[string]map[string]struct{}),
		nowFn:     time.Now,
	}
}

func (m *MemoryEgressTokenManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn().UTC()
	}
	return time.Now().UTC()
}

// IssueSandboxToken mints a cryptographically random dsh_st_* token bound to (tenantID, sandboxID, leaseID, scopes, expiresAt).
func (m *MemoryEgressTokenManager) IssueSandboxToken(req EgressTokenIssueRequest) (string, error) {
	if strings.TrimSpace(req.TenantID) == "" || strings.TrimSpace(req.SandboxID) == "" || strings.TrimSpace(req.LeaseID) == "" {
		return "", errors.New("sandboxbroker: tenantId, sandboxId, and leaseId are required for dsh_st_* token")
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := "dsh_st_" + base64.RawURLEncoding.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(tok))

	scopesCopy := make([]string, 0, len(req.Scopes))
	for _, sc := range req.Scopes {
		trimmed := strings.TrimSpace(sc)
		if trimmed != "" {
			scopesCopy = append(scopesCopy, trimmed)
		}
	}

	rec := SandboxTokenRecord{
		TenantID:  req.TenantID,
		SessionID: req.SessionID,
		SandboxID: req.SandboxID,
		LeaseID:   req.LeaseID,
		Scopes:    scopesCopy,
		Token:     tok,
		IssuedAt:  m.now(),
		ExpiresAt: req.ExpiresAt.UTC(),
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if prevHash, existed := m.byLease[req.LeaseID]; existed {
		if prevRec, ok := m.byHash[prevHash]; ok {
			if sset := m.bySandbox[prevRec.SandboxID]; sset != nil {
				delete(sset, req.LeaseID)
				if len(sset) == 0 {
					delete(m.bySandbox, prevRec.SandboxID)
				}
			}
		}
		delete(m.byHash, prevHash)
	}

	m.byHash[hash] = rec
	m.byLease[req.LeaseID] = hash
	sset := m.bySandbox[req.SandboxID]
	if sset == nil {
		sset = make(map[string]struct{})
		m.bySandbox[req.SandboxID] = sset
	}
	sset[req.LeaseID] = struct{}{}
	return tok, nil
}

// ExtendLeaseToken extends the expiry timestamp of an active lease-bound dsh_st_* token.
func (m *MemoryEgressTokenManager) ExtendLeaseToken(leaseID string, newExpiresAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hash, ok := m.byLease[leaseID]
	if !ok {
		return
	}
	rec, ok := m.byHash[hash]
	if !ok {
		return
	}
	rec.ExpiresAt = newExpiresAt.UTC()
	m.byHash[hash] = rec
}

// RevokeLeaseToken synchronously invalidates the dsh_st_* token bound to leaseID.
func (m *MemoryEgressTokenManager) RevokeLeaseToken(leaseID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hash, ok := m.byLease[leaseID]
	if !ok {
		return
	}
	delete(m.byLease, leaseID)
	if rec, exists := m.byHash[hash]; exists {
		delete(m.byHash, hash)
		if sset := m.bySandbox[rec.SandboxID]; sset != nil {
			delete(sset, leaseID)
			if len(sset) == 0 {
				delete(m.bySandbox, rec.SandboxID)
			}
		}
	}
}

// RevokeSandboxTokens synchronously invalidates all dsh_st_* tokens bound to sandboxID (called on Pause and Destroy).
func (m *MemoryEgressTokenManager) RevokeSandboxTokens(sandboxID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sset, ok := m.bySandbox[sandboxID]
	if !ok {
		return
	}
	for leaseID := range sset {
		if hash, exists := m.byLease[leaseID]; exists {
			delete(m.byHash, hash)
			delete(m.byLease, leaseID)
		}
	}
	delete(m.bySandbox, sandboxID)
}

// VerifySandboxToken performs constant-time lookup and expiry verification of a candidate dsh_st_* token.
func (m *MemoryEgressTokenManager) VerifySandboxToken(candidate string) (SandboxTokenRecord, bool) {
	candidate = strings.TrimSpace(candidate)
	if !strings.HasPrefix(candidate, "dsh_st_") {
		return SandboxTokenRecord{}, false
	}
	hash := sha256.Sum256([]byte(candidate))
	now := m.now()

	m.mu.RLock()
	rec, ok := m.byHash[hash]
	m.mu.RUnlock()
	if !ok {
		return SandboxTokenRecord{}, false
	}
	if len(rec.Token) != len(candidate) || subtle.ConstantTimeCompare([]byte(rec.Token), []byte(candidate)) != 1 {
		return SandboxTokenRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
		return SandboxTokenRecord{}, false
	}
	return rec, true
}
