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
// Plaintext token bytes are intentionally never retained in memory; only their SHA-256 digest is stored.
type SandboxTokenRecord struct {
	TenantID  string
	SessionID string
	SandboxID string
	LeaseID   string
	Scopes    []string
	tokenHash [32]byte
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// MemoryEgressTokenManager is an in-memory constant-time dsh_st_* token registry implementing EgressTokenManager.
type MemoryEgressTokenManager struct {
	mu        sync.RWMutex
	byHash    map[[32]byte]SandboxTokenRecord
	byLease   map[string][32]byte
	bySandbox map[string]map[string]struct{} // sandboxID -> set(leaseID)
	lastSweep time.Time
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

func (m *MemoryEgressTokenManager) deleteRecordLocked(hash [32]byte, rec SandboxTokenRecord) {
	delete(m.byHash, hash)
	if curHash, ok := m.byLease[rec.LeaseID]; ok && curHash == hash {
		delete(m.byLease, rec.LeaseID)
	}
	if sset := m.bySandbox[rec.SandboxID]; sset != nil {
		delete(sset, rec.LeaseID)
		if len(sset) == 0 {
			delete(m.bySandbox, rec.SandboxID)
		}
	}
}

func (m *MemoryEgressTokenManager) purgeExpiredLocked(now time.Time) int {
	removed := 0
	for hash, rec := range m.byHash {
		if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
			m.deleteRecordLocked(hash, rec)
			removed++
		}
	}
	m.lastSweep = now
	return removed
}

// PurgeExpired removes all expired dsh_st_* token records from memory and returns the count evicted.
func (m *MemoryEgressTokenManager) PurgeExpired() int {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.purgeExpiredLocked(now)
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

	now := m.now()
	rec := SandboxTokenRecord{
		TenantID:  req.TenantID,
		SessionID: req.SessionID,
		SandboxID: req.SandboxID,
		LeaseID:   req.LeaseID,
		Scopes:    scopesCopy,
		tokenHash: hash,
		IssuedAt:  now,
		ExpiresAt: req.ExpiresAt.UTC(),
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.byHash) > 0 && (m.lastSweep.IsZero() || now.Sub(m.lastSweep) >= time.Minute) {
		m.purgeExpiredLocked(now)
	}

	if prevHash, existed := m.byLease[req.LeaseID]; existed {
		if prevRec, ok := m.byHash[prevHash]; ok {
			m.deleteRecordLocked(prevHash, prevRec)
		} else {
			delete(m.byLease, req.LeaseID)
		}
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
		m.deleteRecordLocked(hash, rec)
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

// VerifySandboxToken performs constant-time hash verification and expiry enforcement of a candidate dsh_st_* token,
// proactively evicting expired entries so leaked leases do not accumulate in memory.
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
	if subtle.ConstantTimeCompare(rec.tokenHash[:], hash[:]) != 1 {
		return SandboxTokenRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
		m.mu.Lock()
		if cur, exists := m.byHash[hash]; exists && !cur.ExpiresAt.IsZero() && now.After(cur.ExpiresAt) {
			m.deleteRecordLocked(hash, cur)
		}
		m.mu.Unlock()
		return SandboxTokenRecord{}, false
	}
	return rec, true
}
