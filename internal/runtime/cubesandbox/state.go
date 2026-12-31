package cubesandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DiskUsageCache stores the last observed /home/harness + /workspace disk consumption recorded before pausing a tenant.
type DiskUsageCache struct {
	UsedBytes  int64     `json:"usedBytes"`
	FileCount  int       `json:"fileCount"`
	Exists     bool      `json:"exists"`
	RecordedAt time.Time `json:"recordedAt"`
}

// TenantState persists the mapping between a dsh-cloud tenant and its CubeSandbox instance on disk.
type TenantState struct {
	TenantID              string          `json:"tenantId"`
	SandboxID             string          `json:"sandboxId"`
	TemplateID            string          `json:"templateId,omitempty"`
	Domain                string          `json:"domain,omitempty"`
	EnvdAccessToken       string          `json:"envdAccessToken,omitempty"`
	LastDiskUsage         *DiskUsageCache `json:"lastDiskUsage,omitempty"`
	FrozenDSH             bool            `json:"frozenDsh,omitempty"`
	PausedAt              time.Time       `json:"pausedAt,omitempty"`
	CachedLLMPatchHash    string          `json:"cachedLlmPatchHash,omitempty"`
	CachedBootFingerprint string          `json:"cachedBootFingerprint,omitempty"`
	GuestPIDStartTime     string          `json:"guestPidStartTime,omitempty"`
	UpdatedAt             time.Time       `json:"updatedAt"`
}

type stateStore struct {
	mu  sync.Mutex
	dir string
}

func newStateStore(dataDir string) *stateStore {
	return &stateStore{
		dir: filepath.Join(dataDir, "cubesandbox", "tenants"),
	}
}

func (s *stateStore) ensureDir() error {
	return os.MkdirAll(s.dir, 0o700)
}

func (s *stateStore) filePath(tenantID string) (string, error) {
	if strings.TrimSpace(tenantID) == "" || strings.ContainsAny(tenantID, "/\\") || strings.Contains(tenantID, "..") {
		return "", fmt.Errorf("cubesandbox: invalid tenant id %q", tenantID)
	}
	root := filepath.Clean(s.dir)
	target := filepath.Clean(filepath.Join(root, tenantID+".json"))
	if !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return "", fmt.Errorf("cubesandbox: state path escapes store dir")
	}
	return target, nil
}

func (s *stateStore) Get(tenantID string) (TenantState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, err := s.filePath(tenantID)
	if err != nil {
		return TenantState{}, false, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TenantState{}, false, nil
		}
		return TenantState{}, false, err
	}
	var st TenantState
	if err := json.Unmarshal(raw, &st); err != nil {
		return TenantState{}, false, fmt.Errorf("cubesandbox: parse tenant state %s: %w", tenantID, err)
	}
	return st, true, nil
}

func (s *stateStore) Save(st TenantState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureDir(); err != nil {
		return err
	}
	p, err := s.filePath(st.TenantID)
	if err != nil {
		return err
	}
	st.UpdatedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(s.dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return err
	}
	_ = os.Chmod(p, 0o600)
	ok = true
	return nil
}

func (s *stateStore) Delete(tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, err := s.filePath(tenantID)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
