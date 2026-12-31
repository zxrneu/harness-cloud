package sandboxbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	defaultHotWindow     = 75 * time.Second
	defaultDestroyTTL    = 2 * time.Hour
	defaultHardTTL       = 30 * time.Minute
	defaultLeaseTTL      = 300 * time.Second
	maxLeaseTTL          = 3600 * time.Second
	maxRetainedLeaseHist = 65536
)

type sessionKey struct {
	tenantID  string
	sessionID string
}

type transitionKind uint8

const (
	transNone transitionKind = iota
	transPausing
	transDestroying
)

type activationMeta struct {
	fromWarmPool      bool
	resumedFromPaused bool
	coldRebuilt       bool
}

type acquireFlight struct {
	done chan struct{}
	sbx  *managedSandbox
	meta activationMeta
	err  error
}

type leaseHistoryEntry struct {
	tenantID  string
	sandboxID string
}

type managedSandbox struct {
	id                 string
	backendRuntimeID   string
	endpoint           string
	envdAccessToken    string
	state              SandboxState
	taintedTenantID    string // "" ONLY in StateWarmPool; write-once irreversible!
	sessionID          string
	imageDigest        string
	skillManifestHash  string
	workspaceDir       string
	activeLeases       int
	activatingRefs     int
	inFlightExecs      int
	idleSince          time.Time
	pausedAt           time.Time
	destroyedAt        time.Time
	createdAt          time.Time
	claimedAt          time.Time
	lastActiveAt       time.Time
	updatedAt          time.Time
	pendingColdRebuild bool
	hostWorkspaceDirty bool
	transition         transitionKind
	transitionCh       chan struct{}
	keepaliveCancel    context.CancelFunc
	shell              *shellContext
}

// BrokerOptions configures a SandboxBroker instance and its persistence, artifact, egress, and auth seams.
type BrokerOptions struct {
	Config        BrokerConfig
	Backend       SandboxBackend
	Store         SandboxStore
	Artifacts     *artifactstore.Store
	EgressTokens  EgressTokenManager
	Authenticator *BrokerAuthenticator
}

// Broker manages the Warm Pool, irreversible Single-Tenant Taint, 4-State Tool Lease State Machine
// (WarmPool -> Active -> Paused -> Destroyed), dual-path WorkspaceCoordinator, and /internal/sandbox/v1/* API.
type Broker struct {
	cfgMu             sync.RWMutex
	cfg               BrokerConfig
	skillManifestHash string
	extraBlockedPorts map[int]struct{}

	backend       SandboxBackend
	store         SandboxStore
	artifacts     *artifactstore.Store
	egressTokens  EgressTokenManager
	authenticator *BrokerAuthenticator
	workspace     *WorkspaceCoordinator

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	bgWG           sync.WaitGroup
	replenishCh    chan struct{}
	reaperResetCh  chan struct{}

	mu                 sync.Mutex
	shuttingDown       bool
	creatingWarmCount  int
	activatingSlots    int
	activatingByTenant map[string]int
	warmQueue          []*managedSandbox
	sandboxes          map[string]*managedSandbox
	bySession          map[sessionKey]*managedSandbox
	flights            map[sessionKey]*acquireFlight
	leases             map[string]*Lease
	leaseHistory       map[string]leaseHistoryEntry
	leaseHistoryOrder  []string
}

// NewBroker constructs and starts a SandboxBroker.
func NewBroker(opts BrokerOptions) (*Broker, error) {
	if strings.TrimSpace(opts.Config.DataDir) == "" {
		return nil, errors.New("sandboxbroker: Config.DataDir is required")
	}
	if opts.Backend == nil {
		return nil, errors.New("sandboxbroker: Backend is required")
	}
	cfg := normalizeBrokerConfig(opts.Config)
	skillHash, err := ComputeSkillManifestHash(cfg.SkillsDir)
	if err != nil {
		return nil, err
	}

	egressMgr := opts.EgressTokens
	if egressMgr == nil {
		egressMgr = NewMemoryEgressTokenManager()
	}
	authn := opts.Authenticator
	if authn == nil {
		authn = NewBrokerAuthenticator()
	}

	shutCtx, shutCancel := context.WithCancel(context.Background())
	b := &Broker{
		cfg:                cfg,
		skillManifestHash:  skillHash,
		extraBlockedPorts:  buildBlockedPortSet(cfg.ExtraBlockedPreviewPorts),
		backend:            opts.Backend,
		store:              opts.Store,
		artifacts:          opts.Artifacts,
		egressTokens:       egressMgr,
		authenticator:      authn,
		shutdownCtx:        shutCtx,
		shutdownCancel:     shutCancel,
		replenishCh:        make(chan struct{}, 1),
		reaperResetCh:      make(chan struct{}, 1),
		activatingByTenant: make(map[string]int),
		sandboxes:          make(map[string]*managedSandbox),
		bySession:          make(map[sessionKey]*managedSandbox),
		flights:            make(map[sessionKey]*acquireFlight),
		leases:             make(map[string]*Lease),
		leaseHistory:       make(map[string]leaseHistoryEntry),
	}
	b.workspace = NewWorkspaceCoordinator(cfg.DataDir, cfg.ChownUID, cfg.ChownGID, b)

	b.bgWG.Add(2)
	go b.warmPoolLoop()
	go b.reaperLoop()
	b.nudgeReplenish()

	return b, nil
}

func normalizeBrokerConfig(cfg BrokerConfig) BrokerConfig {
	if cfg.HotWindow <= 0 {
		cfg.HotWindow = defaultHotWindow
	}
	if cfg.DestroyTTL <= 0 {
		cfg.DestroyTTL = defaultDestroyTTL
	}
	if cfg.HardTTL <= 0 {
		cfg.HardTTL = defaultHardTTL
	}
	if cfg.DefaultLeaseTTL <= 0 {
		cfg.DefaultLeaseTTL = defaultLeaseTTL
	}
	if cfg.MaxRunningSandboxes == 0 {
		cfg.MaxRunningSandboxes = 32
	}
	if cfg.MaxPerTenant == 0 {
		cfg.MaxPerTenant = 2
	}
	if cfg.ChownUID == 0 && cfg.ChownGID == 0 {
		cfg.ChownUID = -1
		cfg.ChownGID = -1
	}
	return cfg
}

func buildBlockedPortSet(ports []int) map[int]struct{} {
	m := make(map[int]struct{}, len(ports))
	for _, p := range ports {
		if p > 0 {
			m[p] = struct{}{}
		}
	}
	return m
}

// Config returns a thread-safe snapshot of the current BrokerConfig.
func (b *Broker) Config() BrokerConfig {
	b.cfgMu.RLock()
	cfg := b.cfg
	b.cfgMu.RUnlock()
	return cfg
}

// UpdateConfig hot-reloads pool size, hot-window, destroy-TTL, and concurrency caps at runtime.
func (b *Broker) UpdateConfig(next BrokerConfig) error {
	next = normalizeBrokerConfig(next)
	skillHash, err := ComputeSkillManifestHash(next.SkillsDir)
	if err != nil {
		return err
	}
	b.cfgMu.Lock()
	b.cfg = next
	b.skillManifestHash = skillHash
	b.extraBlockedPorts = buildBlockedPortSet(next.ExtraBlockedPreviewPorts)
	b.cfgMu.Unlock()

	targetWarm := next.WarmPoolSize
	if targetWarm < 0 {
		targetWarm = 0
	}
	var evicted []*managedSandbox
	now := time.Now().UTC()
	b.mu.Lock()
	for len(b.warmQueue) > targetWarm {
		lastIdx := len(b.warmQueue) - 1
		victim := b.warmQueue[lastIdx]
		b.warmQueue = b.warmQueue[:lastIdx]
		delete(b.sandboxes, victim.id)
		if victim.keepaliveCancel != nil {
			victim.keepaliveCancel()
			victim.keepaliveCancel = nil
		}
		victim.state = StateDestroyed
		victim.destroyedAt = now
		victim.updatedAt = now
		evicted = append(evicted, victim)
	}
	b.mu.Unlock()

	for _, victim := range evicted {
		b.persistSandboxSnapshot(b.shutdownCtx, b.snapshotStoreRecordLocked(victim, next))
		_ = b.backend.Destroy(b.shutdownCtx, victim.id)
	}

	b.nudgeReplenish()
	select {
	case b.reaperResetCh <- struct{}{}:
	default:
	}
	return nil
}

// Authenticator returns the Broker's internal request authenticator.
func (b *Broker) Authenticator() *BrokerAuthenticator { return b.authenticator }

// EgressTokens returns the Broker's dsh_st_* EgressTokenManager.
func (b *Broker) EgressTokens() EgressTokenManager { return b.egressTokens }

// WorkspaceCoordinator returns the dual-path WorkspaceCoordinator bound to this Broker.
func (b *Broker) WorkspaceCoordinator() *WorkspaceCoordinator { return b.workspace }

func (b *Broker) nudgeReplenish() {
	select {
	case b.replenishCh <- struct{}{}:
	default:
	}
}

func mintPrefixedID(prefix string) (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func (b *Broker) runningCountLocked() int {
	running := b.creatingWarmCount + b.activatingSlots
	for _, sbx := range b.sandboxes {
		if sbx.state == StateWarmPool || sbx.state == StateActive {
			running++
		}
	}
	return running
}

func (b *Broker) tenantActiveCountLocked(tenantID string) int {
	cnt := b.activatingByTenant[tenantID]
	for _, sbx := range b.sandboxes {
		if sbx.taintedTenantID == tenantID && sbx.state == StateActive {
			cnt++
		}
	}
	return cnt
}

func (b *Broker) recordLeaseHistoryLocked(leaseID, tenantID, sandboxID string) {
	if _, existed := b.leaseHistory[leaseID]; !existed {
		if len(b.leaseHistoryOrder) >= maxRetainedLeaseHist {
			evict := b.leaseHistoryOrder[0]
			b.leaseHistoryOrder = b.leaseHistoryOrder[1:]
			if _, stillLive := b.leases[evict]; !stillLive {
				delete(b.leaseHistory, evict)
			}
		}
		b.leaseHistoryOrder = append(b.leaseHistoryOrder, leaseID)
	}
	b.leaseHistory[leaseID] = leaseHistoryEntry{tenantID: tenantID, sandboxID: sandboxID}
}

func (b *Broker) persistSandboxSnapshot(ctx context.Context, rec store.SandboxRecord) {
	if b.store == nil {
		return
	}
	_, _ = b.store.UpsertSandbox(ctx, rec)
}

func (b *Broker) snapshotStoreRecordLocked(sbx *managedSandbox, cfg BrokerConfig) store.SandboxRecord {
	var claimedPtr, pausedPtr, destroyedPtr *time.Time
	if !sbx.claimedAt.IsZero() {
		t := sbx.claimedAt
		claimedPtr = &t
	}
	if !sbx.pausedAt.IsZero() {
		t := sbx.pausedAt
		pausedPtr = &t
	}
	if !sbx.destroyedAt.IsZero() {
		t := sbx.destroyedAt
		destroyedPtr = &t
	}
	return store.SandboxRecord{
		SandboxID:              sbx.id,
		Backend:                b.backend.Name(),
		RuntimeID:              sbx.backendRuntimeID,
		State:                  store.SandboxState(sbx.state),
		TaintedTenantID:        sbx.taintedTenantID,
		SessionID:              sbx.sessionID,
		NodeID:                 cfg.NodeID,
		Endpoint:               sbx.endpoint,
		EnvdAccessToken:        sbx.envdAccessToken,
		ImageDigest:            sbx.imageDigest,
		SkillManifestHash:      sbx.skillManifestHash,
		WorkspacePath:          sbx.workspaceDir,
		ActiveLeases:           sbx.activeLeases,
		ColdRebuilt:            sbx.pendingColdRebuild,
		RecreatedNoticePending: sbx.pendingColdRebuild,
		CreatedAt:              sbx.createdAt,
		ClaimedAt:              claimedPtr,
		LastActiveAt:           sbx.lastActiveAt,
		PausedAt:               pausedPtr,
		DestroyedAt:            destroyedPtr,
		UpdatedAt:              sbx.updatedAt,
	}
}

// AcquireLease claims a pre-warmed sandbox (<200ms), resumes a paused session sandbox, or cold-creates
// a dedicated sandbox for (req.TenantID, req.SessionID), irreversibly taints it to TenantID, and mints
// a scoped Tool Lease + short-lived dsh_st_* egress token.
func (b *Broker) AcquireLease(ctx context.Context, req AcquireRequest) (AcquireResponse, error) {
	tenantID := strings.TrimSpace(req.TenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AcquireResponse{}, fmt.Errorf("%w: %v", ErrInvalidSandboxPath, err)
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = "default"
	}

	wsDir, err := b.workspace.EnsureHostWorkspaceDir(tenantID)
	if err != nil {
		return AcquireResponse{}, err
	}

	cfg := b.Config()
	ttl := req.TTL
	if ttl <= 0 {
		if req.TTLSeconds > 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
		} else {
			ttl = cfg.DefaultLeaseTTL
		}
	}
	if ttl > maxLeaseTTL {
		ttl = maxLeaseTTL
	}

	sbx, meta, err := b.ensureSessionSandboxActive(ctx, sessionKey{tenantID: tenantID, sessionID: sessionID}, wsDir)
	if err != nil {
		return AcquireResponse{}, err
	}

	releasePin := true
	defer func() {
		if releasePin {
			b.mu.Lock()
			if sbx.activatingRefs > 0 {
				sbx.activatingRefs--
			}
			if sbx.activeLeases == 0 && sbx.activatingRefs == 0 && sbx.idleSince.IsZero() {
				sbx.idleSince = time.Now().UTC()
			}
			b.mu.Unlock()
		}
	}()

	leaseID, err := mintPrefixedID("lease_")
	if err != nil {
		return AcquireResponse{}, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(ttl)

	egressTok, err := b.egressTokens.IssueSandboxToken(EgressTokenIssueRequest{
		TenantID:  tenantID,
		SessionID: sessionID,
		SandboxID: sbx.id,
		LeaseID:   leaseID,
		Scopes:    req.Scopes,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		return AcquireResponse{}, err
	}

	b.mu.Lock()
	if sbx.taintedTenantID != tenantID {
		b.mu.Unlock()
		b.egressTokens.RevokeLeaseToken(leaseID)
		return AcquireResponse{}, ErrTaintViolation
	}
	if sbx.state != StateActive {
		b.mu.Unlock()
		b.egressTokens.RevokeLeaseToken(leaseID)
		return AcquireResponse{}, ErrSandboxNotActive
	}
	if sbx.activatingRefs > 0 {
		sbx.activatingRefs--
	}
	releasePin = false
	sbx.activeLeases++
	sbx.idleSince = time.Time{}
	sbx.lastActiveAt = now
	sbx.updatedAt = now

	coldRebuilt := meta.coldRebuilt
	if sbx.pendingColdRebuild {
		coldRebuilt = true
		sbx.pendingColdRebuild = false
	}

	lease := &Lease{
		LeaseID:     leaseID,
		TenantID:    tenantID,
		SessionID:   sessionID,
		SandboxID:   sbx.id,
		Scopes:      append([]string(nil), req.Scopes...),
		EgressToken: egressTok,
		IssuedAt:    now,
		ExpiresAt:   expiresAt,
	}
	b.leases[leaseID] = lease
	b.recordLeaseHistoryLocked(leaseID, tenantID, sbx.id)
	storeRec := b.snapshotStoreRecordLocked(sbx, cfg)
	imgDigest := sbx.imageDigest
	skillHash := sbx.skillManifestHash
	sbxID := sbx.id
	b.mu.Unlock()

	b.persistSandboxSnapshot(ctx, storeRec)

	driftNotice := ""
	if coldRebuilt {
		driftNotice = DefaultStateDriftNotice
	}
	return AcquireResponse{
		LeaseID:           leaseID,
		SandboxID:         sbxID,
		State:             string(StateActive),
		FromWarmPool:      meta.fromWarmPool,
		ResumedFromPaused: meta.resumedFromPaused,
		ColdRebuilt:       coldRebuilt,
		StateDriftNotice:  driftNotice,
		EgressToken:       egressTok,
		ImageDigest:       imgDigest,
		SkillManifestHash: skillHash,
		ExpiresAt:         expiresAt.Format(time.RFC3339Nano),
	}, nil
}

func (b *Broker) ensureSessionSandboxActive(ctx context.Context, key sessionKey, wsDir string) (*managedSandbox, activationMeta, error) {
	for {
		cfg := b.Config()
		b.cfgMu.RLock()
		skillHash := b.skillManifestHash
		b.cfgMu.RUnlock()

		b.mu.Lock()
		if b.shuttingDown {
			b.mu.Unlock()
			return nil, activationMeta{}, ErrBrokerShuttingDown
		}

		existing := b.bySession[key]
		if existing != nil && existing.transition != transNone {
			waitCh := existing.transitionCh
			b.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, activationMeta{}, ctx.Err()
			}
		}

		if existing != nil && existing.state == StateActive {
			if existing.taintedTenantID != key.tenantID {
				b.mu.Unlock()
				return nil, activationMeta{}, ErrTaintViolation
			}
			existing.activatingRefs++
			existing.idleSince = time.Time{}
			existing.lastActiveAt = time.Now().UTC()
			b.mu.Unlock()
			return existing, activationMeta{}, nil
		}

		if flight, inflight := b.flights[key]; inflight {
			b.mu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil {
					return nil, activationMeta{}, flight.err
				}
				b.mu.Lock()
				if flight.sbx != nil && flight.sbx.state == StateActive && flight.sbx.taintedTenantID == key.tenantID {
					flight.sbx.activatingRefs++
					flight.sbx.idleSince = time.Time{}
					meta := flight.meta
					// Only the first caller reports transient coldRebuilt drift notice; or all coalesced callers on the rebuild turn see meta.
					b.mu.Unlock()
					return flight.sbx, meta, nil
				}
				b.mu.Unlock()
				continue
			case <-ctx.Done():
				return nil, activationMeta{}, ctx.Err()
			}
		}

		// Check per-tenant active sandbox cap before claiming/resuming/creating a new active sandbox.
		if cfg.MaxPerTenant > 0 && b.tenantActiveCountLocked(key.tenantID) >= cfg.MaxPerTenant {
			b.mu.Unlock()
			return nil, activationMeta{}, ErrMaxPerTenantReached
		}

		now := time.Now().UTC()

		// Path A: Resume existing Paused sandbox for (tenantID, sessionID).
		if existing != nil && existing.state == StatePaused {
			if existing.taintedTenantID != key.tenantID {
				b.mu.Unlock()
				return nil, activationMeta{}, ErrTaintViolation
			}
			var evictedWarm *managedSandbox
			if cfg.MaxRunningSandboxes > 0 && b.runningCountLocked() >= cfg.MaxRunningSandboxes {
				if len(b.warmQueue) == 0 {
					b.mu.Unlock()
					return nil, activationMeta{}, ErrMaxRunningSandboxesReached
				}
				evictedWarm = b.warmQueue[0]
				b.warmQueue = b.warmQueue[1:]
				delete(b.sandboxes, evictedWarm.id)
				if evictedWarm.keepaliveCancel != nil {
					evictedWarm.keepaliveCancel()
				}
			}

			flight := &acquireFlight{done: make(chan struct{})}
			b.flights[key] = flight
			b.activatingSlots++
			b.activatingByTenant[key.tenantID]++
			dirty := existing.hostWorkspaceDirty
			b.mu.Unlock()

			if evictedWarm != nil {
				evictedWarm.state = StateDestroyed
				evictedWarm.destroyedAt = now
				evictedWarm.updatedAt = now
				b.persistSandboxSnapshot(b.shutdownCtx, b.snapshotStoreRecordLocked(evictedWarm, cfg))
				_ = b.backend.Destroy(b.shutdownCtx, evictedWarm.id)
			}

			actCtx, actCancel := context.WithTimeout(b.shutdownCtx, 60*time.Second)
			unlockWS := b.workspace.LockTransition(key.tenantID)
			resumeErr := b.backend.Resume(actCtx, existing.id, wsDir, dirty)
			var rebuiltInfo BackendSandboxInfo
			wasRebuilt := false
			var newID string
			if errors.Is(resumeErr, ErrBackendSandboxMissing) {
				// Underlying paused VM/container vanished externally: rebuild transparently while preserving /workspace!
				newID, _ = mintPrefixedID("sbx_")
				rebuiltInfo, resumeErr = b.backend.CreateForTenant(actCtx, newID, key.tenantID, wsDir)
				wasRebuilt = true
			}
			unlockWS()
			actCancel()

			var persistRec store.SandboxRecord
			b.mu.Lock()
			b.activatingSlots--
			b.activatingByTenant[key.tenantID]--
			if b.activatingByTenant[key.tenantID] <= 0 {
				delete(b.activatingByTenant, key.tenantID)
			}
			delete(b.flights, key)

			if resumeErr != nil {
				flight.err = resumeErr
				close(flight.done)
				b.mu.Unlock()
				b.nudgeReplenish()
				return nil, activationMeta{}, resumeErr
			}

			target := existing
			if wasRebuilt {
				existing.state = StateDestroyed
				existing.destroyedAt = now
				existing.updatedAt = now
				oldRec := b.snapshotStoreRecordLocked(existing, cfg)
				delete(b.sandboxes, existing.id)

				target = &managedSandbox{
					id:                newID,
					backendRuntimeID:  rebuiltInfo.BackendRuntimeID,
					endpoint:          rebuiltInfo.Endpoint,
					envdAccessToken:   rebuiltInfo.EnvdAccessToken,
					state:             StateActive,
					taintedTenantID:   key.tenantID,
					sessionID:         key.sessionID,
					imageDigest:       rebuiltInfo.ImageDigest,
					skillManifestHash: skillHash,
					workspaceDir:      wsDir,
					activatingRefs:    1,
					createdAt:         now,
					claimedAt:         now,
					lastActiveAt:      now,
					updatedAt:         now,
					shell:             newShellContext(),
				}
				b.sandboxes[target.id] = target
				b.bySession[key] = target
				b.startKeepaliveLocked(target)
				persistRec = b.snapshotStoreRecordLocked(target, cfg)
				flight.sbx = target
				flight.meta = activationMeta{coldRebuilt: true}
				close(flight.done)
				b.mu.Unlock()
				b.persistSandboxSnapshot(b.shutdownCtx, oldRec)
				b.persistSandboxSnapshot(b.shutdownCtx, persistRec)
				b.nudgeReplenish()
				return target, flight.meta, nil
			}

			target.state = StateActive
			target.pausedAt = time.Time{}
			target.hostWorkspaceDirty = false
			target.workspaceDir = wsDir
			target.activatingRefs = 1
			target.idleSince = time.Time{}
			target.lastActiveAt = now
			target.updatedAt = now
			b.startKeepaliveLocked(target)
			persistRec = b.snapshotStoreRecordLocked(target, cfg)
			flight.sbx = target
			flight.meta = activationMeta{resumedFromPaused: true}
			close(flight.done)
			b.mu.Unlock()

			b.persistSandboxSnapshot(b.shutdownCtx, persistRec)
			b.nudgeReplenish()
			return target, flight.meta, nil
		}

		wasDestroyed := existing != nil && (existing.state == StateDestroyed || existing.pendingColdRebuild)

		// Path B: Claim an untainted standby from WarmPool (<200ms).
		if len(b.warmQueue) > 0 {
			claimed := b.warmQueue[0]
			b.warmQueue = b.warmQueue[1:]
			if claimed.taintedTenantID != "" {
				b.mu.Unlock()
				return nil, activationMeta{}, ErrTaintViolation
			}
			// Irreversibly taint under b.mu BEFORE unlocking!
			claimed.taintedTenantID = key.tenantID
			claimed.sessionID = key.sessionID
			claimed.workspaceDir = wsDir
			claimed.claimedAt = now
			claimed.lastActiveAt = now
			claimed.updatedAt = now
			claimed.skillManifestHash = skillHash
			delete(b.sandboxes, claimed.id) // slot transferred to activatingSlots during BindTenant

			flight := &acquireFlight{done: make(chan struct{})}
			b.flights[key] = flight
			b.activatingSlots++
			b.activatingByTenant[key.tenantID]++
			preBindRec := b.snapshotStoreRecordLocked(claimed, cfg)
			preBindRec.State = store.SandboxStateActive
			b.mu.Unlock()

			b.nudgeReplenish()
			// Persist irreversible taint to SQLite BEFORE mounting tenant workspace!
			b.persistSandboxSnapshot(b.shutdownCtx, preBindRec)

			actCtx, actCancel := context.WithTimeout(b.shutdownCtx, 30*time.Second)
			unlockWS := b.workspace.LockTransition(key.tenantID)
			bindErr := b.backend.BindTenant(actCtx, claimed.id, key.tenantID, wsDir)
			unlockWS()
			actCancel()

			if bindErr != nil {
				// NEVER wash or return a tainted sandbox to warmQueue on error — destroy permanently!
				if claimed.keepaliveCancel != nil {
					claimed.keepaliveCancel()
				}
				_ = b.backend.Destroy(b.shutdownCtx, claimed.id)
				b.mu.Lock()
				b.activatingSlots--
				b.activatingByTenant[key.tenantID]--
				if b.activatingByTenant[key.tenantID] <= 0 {
					delete(b.activatingByTenant, key.tenantID)
				}
				delete(b.flights, key)
				claimed.state = StateDestroyed
				claimed.destroyedAt = time.Now().UTC()
				claimed.updatedAt = claimed.destroyedAt
				failedRec := b.snapshotStoreRecordLocked(claimed, cfg)
				flight.err = bindErr
				close(flight.done)
				b.mu.Unlock()

				b.persistSandboxSnapshot(b.shutdownCtx, failedRec)
				b.nudgeReplenish()
				return nil, activationMeta{}, bindErr
			}

			b.mu.Lock()
			b.activatingSlots--
			b.activatingByTenant[key.tenantID]--
			if b.activatingByTenant[key.tenantID] <= 0 {
				delete(b.activatingByTenant, key.tenantID)
			}
			delete(b.flights, key)

			claimed.state = StateActive
			claimed.activatingRefs = 1
			claimed.hostWorkspaceDirty = false
			claimed.pendingColdRebuild = false
			b.sandboxes[claimed.id] = claimed
			b.bySession[key] = claimed
			b.startKeepaliveLocked(claimed)
			activeRec := b.snapshotStoreRecordLocked(claimed, cfg)
			flight.sbx = claimed
			flight.meta = activationMeta{fromWarmPool: true, coldRebuilt: wasDestroyed}
			close(flight.done)
			b.mu.Unlock()

			b.persistSandboxSnapshot(b.shutdownCtx, activeRec)
			return claimed, flight.meta, nil
		}

		// Path C: Cold Create when WarmPool is empty (or WarmPoolSize == 0).
		if cfg.MaxRunningSandboxes > 0 && b.runningCountLocked() >= cfg.MaxRunningSandboxes {
			b.mu.Unlock()
			return nil, activationMeta{}, ErrMaxRunningSandboxesReached
		}

		flight := &acquireFlight{done: make(chan struct{})}
		b.flights[key] = flight
		b.activatingSlots++
		b.activatingByTenant[key.tenantID]++
		b.mu.Unlock()

		sbxID, err := mintPrefixedID("sbx_")
		if err != nil {
			b.mu.Lock()
			b.activatingSlots--
			b.activatingByTenant[key.tenantID]--
			delete(b.flights, key)
			flight.err = err
			close(flight.done)
			b.mu.Unlock()
			return nil, activationMeta{}, err
		}

		actCtx, actCancel := context.WithTimeout(b.shutdownCtx, 60*time.Second)
		unlockWS := b.workspace.LockTransition(key.tenantID)
		info, createErr := b.backend.CreateForTenant(actCtx, sbxID, key.tenantID, wsDir)
		unlockWS()
		actCancel()

		b.mu.Lock()
		b.activatingSlots--
		b.activatingByTenant[key.tenantID]--
		if b.activatingByTenant[key.tenantID] <= 0 {
			delete(b.activatingByTenant, key.tenantID)
		}
		delete(b.flights, key)

		if createErr != nil {
			flight.err = createErr
			close(flight.done)
			b.mu.Unlock()
			return nil, activationMeta{}, createErr
		}

		createdNow := time.Now().UTC()
		coldSbx := &managedSandbox{
			id:                sbxID,
			backendRuntimeID:  info.BackendRuntimeID,
			endpoint:          info.Endpoint,
			envdAccessToken:   info.EnvdAccessToken,
			state:             StateActive,
			taintedTenantID:   key.tenantID,
			sessionID:         key.sessionID,
			imageDigest:       info.ImageDigest,
			skillManifestHash: skillHash,
			workspaceDir:      wsDir,
			activatingRefs:    1,
			createdAt:         createdNow,
			claimedAt:         createdNow,
			lastActiveAt:      createdNow,
			updatedAt:         createdNow,
			shell:             newShellContext(),
		}
		b.sandboxes[sbxID] = coldSbx
		b.bySession[key] = coldSbx
		b.startKeepaliveLocked(coldSbx)
		storeRec := b.snapshotStoreRecordLocked(coldSbx, cfg)
		flight.sbx = coldSbx
		flight.meta = activationMeta{fromWarmPool: false, coldRebuilt: wasDestroyed}
		close(flight.done)
		b.mu.Unlock()

		b.persistSandboxSnapshot(b.shutdownCtx, storeRec)
		b.nudgeReplenish()
		return coldSbx, flight.meta, nil
	}
}

// RenewLease extends the expiration time of an active lease owned by authedTenantID.
// Cross-tenant leaseIds return ErrLeaseTenantMismatch (403); unknown/expired/released leaseIds return ErrLeaseNotFound (404).
func (b *Broker) RenewLease(_ context.Context, authedTenantID string, req RenewRequest) (RenewResponse, error) {
	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID == "" {
		return RenewResponse{}, ErrInvalidSandboxPath
	}
	cfg := b.Config()
	ttl := req.TTL
	if ttl <= 0 {
		if req.TTLSeconds > 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
		} else {
			ttl = cfg.DefaultLeaseTTL
		}
	}
	if ttl > maxLeaseTTL {
		ttl = maxLeaseTTL
	}
	now := time.Now().UTC()

	b.mu.Lock()
	hist, known := b.leaseHistory[leaseID]
	if !known {
		b.mu.Unlock()
		return RenewResponse{}, ErrLeaseNotFound
	}
	if authedTenantID != "" && hist.tenantID != authedTenantID {
		b.mu.Unlock()
		return RenewResponse{}, ErrLeaseTenantMismatch
	}
	lease, active := b.leases[leaseID]
	if !active {
		b.mu.Unlock()
		return RenewResponse{}, ErrLeaseNotFound
	}
	if now.After(lease.ExpiresAt) {
		b.expireLeaseLocked(leaseID, lease, now)
		b.mu.Unlock()
		b.egressTokens.RevokeLeaseToken(leaseID)
		return RenewResponse{}, ErrLeaseNotFound
	}
	sbx := b.sandboxes[lease.SandboxID]
	if sbx == nil || sbx.state != StateActive {
		b.mu.Unlock()
		return RenewResponse{}, ErrLeaseNotFound
	}

	newExp := now.Add(ttl)
	lease.ExpiresAt = newExp
	sbx.lastActiveAt = now
	sbx.updatedAt = now
	b.mu.Unlock()

	b.egressTokens.ExtendLeaseToken(leaseID, newExp)
	return RenewResponse{
		LeaseID:   leaseID,
		ExpiresAt: newExp.Format(time.RFC3339Nano),
	}, nil
}

// ReleaseLease releases a Tool Lease and synchronously revokes its bound dsh_st_* egress token.
// Repeated calls on an already-released/expired lease owned by authedTenantID succeed idempotently (200 OK).
// Cross-tenant leaseIds return ErrLeaseTenantMismatch (403); completely unknown leaseIds return ErrLeaseNotFound (404).
func (b *Broker) ReleaseLease(ctx context.Context, authedTenantID, leaseID string) (ReleaseResponse, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return ReleaseResponse{}, ErrInvalidSandboxPath
	}
	cfg := b.Config()
	now := time.Now().UTC()

	b.mu.Lock()
	hist, known := b.leaseHistory[leaseID]
	if !known {
		b.mu.Unlock()
		return ReleaseResponse{}, ErrLeaseNotFound
	}
	if authedTenantID != "" && hist.tenantID != authedTenantID {
		b.mu.Unlock()
		return ReleaseResponse{}, ErrLeaseTenantMismatch
	}

	lease, active := b.leases[leaseID]
	var storeRec *store.SandboxRecord
	curLeases := 0
	curState := string(StateDestroyed)

	if active {
		delete(b.leases, leaseID)
		if sbx := b.sandboxes[lease.SandboxID]; sbx != nil {
			if sbx.activeLeases > 0 {
				sbx.activeLeases--
			}
			if sbx.activeLeases == 0 && sbx.activatingRefs == 0 {
				sbx.idleSince = now
			}
			sbx.updatedAt = now
			curLeases = sbx.activeLeases
			curState = string(sbx.state)
			rec := b.snapshotStoreRecordLocked(sbx, cfg)
			storeRec = &rec
		}
	} else {
		if sbx := b.sandboxes[hist.sandboxID]; sbx != nil {
			curLeases = sbx.activeLeases
			curState = string(sbx.state)
		}
	}
	b.mu.Unlock()

	// Synchronous dsh_st_* revocation BEFORE returning!
	b.egressTokens.RevokeLeaseToken(leaseID)
	if storeRec != nil {
		b.persistSandboxSnapshot(ctx, *storeRec)
	}

	return ReleaseResponse{
		Released:     true,
		ActiveLeases: curLeases,
		SandboxState: curState,
	}, nil
}

func (b *Broker) expireLeaseLocked(leaseID string, lease *Lease, now time.Time) {
	delete(b.leases, leaseID)
	if sbx := b.sandboxes[lease.SandboxID]; sbx != nil {
		if sbx.activeLeases > 0 {
			sbx.activeLeases--
		}
		if sbx.activeLeases == 0 && sbx.activatingRefs == 0 && sbx.idleSince.IsZero() {
			sbx.idleSince = now
		}
		sbx.updatedAt = now
	}
}

func (b *Broker) resolveAuthorizedActiveLease(authedTenantID, leaseID string) (*Lease, *managedSandbox, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, nil, ErrInvalidSandboxPath
	}
	now := time.Now().UTC()

	b.mu.Lock()
	hist, known := b.leaseHistory[leaseID]
	if !known {
		b.mu.Unlock()
		return nil, nil, ErrLeaseNotFound
	}
	if authedTenantID != "" && hist.tenantID != authedTenantID {
		b.mu.Unlock()
		return nil, nil, ErrLeaseTenantMismatch
	}
	lease, active := b.leases[leaseID]
	if !active {
		b.mu.Unlock()
		return nil, nil, ErrLeaseNotFound
	}
	if now.After(lease.ExpiresAt) {
		b.expireLeaseLocked(leaseID, lease, now)
		b.mu.Unlock()
		b.egressTokens.RevokeLeaseToken(leaseID)
		return nil, nil, ErrLeaseNotFound
	}
	sbx := b.sandboxes[lease.SandboxID]
	if sbx == nil || sbx.state != StateActive {
		b.mu.Unlock()
		return nil, nil, ErrLeaseNotFound
	}
	if sbx.taintedTenantID != lease.TenantID {
		b.mu.Unlock()
		return nil, nil, ErrTaintViolation
	}
	leaseCopy := *lease
	b.mu.Unlock()
	return &leaseCopy, sbx, nil
}

// GetState returns the current sandbox lifecycle snapshot for tenantID (and optional sessionID)
// without waking any paused/destroyed sandbox.
func (b *Broker) GetState(tenantID, sessionID string) SandboxStateSnapshot {
	tenantID = strings.TrimSpace(tenantID)
	sessionID = strings.TrimSpace(sessionID)

	b.mu.Lock()
	defer b.mu.Unlock()

	tenantHasActive := false
	for _, s := range b.sandboxes {
		if s.taintedTenantID == tenantID && s.state == StateActive {
			tenantHasActive = true
			break
		}
	}
	if b.activatingByTenant[tenantID] > 0 {
		tenantHasActive = true
	}

	var target *managedSandbox
	if sessionID != "" {
		target = b.bySession[sessionKey{tenantID: tenantID, sessionID: sessionID}]
	} else {
		// Choose highest-precedence sandbox for tenant: Active > Paused > Destroyed.
		bestRank := 0
		rankOf := func(st SandboxState) int {
			switch st {
			case StateActive:
				return 3
			case StatePaused:
				return 2
			case StateDestroyed:
				return 1
			default:
				return 0
			}
		}
		for _, s := range b.bySession {
			if s.taintedTenantID != tenantID {
				continue
			}
			r := rankOf(s.state)
			if r > bestRank || (r == bestRank && target != nil && s.updatedAt.After(target.updatedAt)) {
				bestRank = r
				target = s
			}
		}
	}

	if target == nil {
		return SandboxStateSnapshot{
			HasSandbox:                  false,
			SandboxID:                   "",
			State:                       string(StateNone),
			TaintedTenantID:             "",
			ActiveLeases:                0,
			CanUseHostWorkspaceFastPath: !tenantHasActive,
		}
	}
	return SandboxStateSnapshot{
		HasSandbox:                  true,
		SandboxID:                   target.id,
		State:                       string(target.state),
		TaintedTenantID:             target.taintedTenantID,
		ActiveLeases:                target.activeLeases,
		CanUseHostWorkspaceFastPath: !tenantHasActive,
	}
}

// Exec runs a structured command inside the active sandbox bound to req.LeaseID, preserving per-(tenantId, sessionId)
// virtualCwd/env/umask, enforcing setsid process-group cancellation and MaxOutputBytes truncation, and auto-promoting
// newly emitted regular files under /artifacts.
func (b *Broker) Exec(ctx context.Context, authedTenantID string, req ExecRequest) (ExecResponse, error) {
	lease, sbx, err := b.resolveAuthorizedActiveLease(authedTenantID, req.LeaseID)
	if err != nil {
		return ExecResponse{}, err
	}
	if strings.TrimSpace(req.TenantID) != "" && strings.TrimSpace(req.TenantID) != lease.TenantID {
		return ExecResponse{}, ErrLeaseTenantMismatch
	}
	cmdName := strings.TrimSpace(req.Cmd)
	if cmdName == "" {
		return ExecResponse{}, fmt.Errorf("%w: cmd is required", ErrInvalidSandboxPath)
	}

	var stdinBytes []byte
	if strings.TrimSpace(req.StdinBase64) != "" {
		decoded, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.StdinBase64))
		if dErr != nil {
			return ExecResponse{}, fmt.Errorf("%w: invalid stdinBase64: %v", ErrInvalidSandboxPath, dErr)
		}
		stdinBytes = decoded
	}

	timeout := 120 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = 1 << 20
	}

	cfg := b.Config()
	cwd, umask, mergedEnv := sbx.shell.Snapshot(req.VirtualCwd, req.Env)
	mergedEnv["DSH_EGRESS_TOKEN"] = lease.EgressToken
	mergedEnv["DSH_LEASE_ID"] = lease.LeaseID
	if cfg.EgressProxyBaseURL != "" {
		mergedEnv["DSH_EGRESS_PROXY_URL"] = cfg.EgressProxyBaseURL
	}

	execID, err := mintPrefixedID("exec_")
	if err != nil {
		return ExecResponse{}, err
	}

	b.mu.Lock()
	if sbx.state != StateActive {
		b.mu.Unlock()
		return ExecResponse{}, ErrLeaseNotFound
	}
	sbx.inFlightExecs++
	sbx.lastActiveAt = time.Now().UTC()
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		if sbx.inFlightExecs > 0 {
			sbx.inFlightExecs--
		}
		sbx.lastActiveAt = time.Now().UTC()
		b.mu.Unlock()
	}()

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, runErr := b.backend.Exec(execCtx, sbx.id, BackendExecSpec{
		ExecID:         execID,
		Cmd:            cmdName,
		Args:           req.Args,
		Cwd:            cwd,
		Env:            mergedEnv,
		Umask:          umask,
		Stdin:          stdinBytes,
		MaxOutputBytes: maxOut,
		CaptureShell:   true,
	})

	effectiveCwd := cwd
	if res.CapturedCwd != "" || res.CapturedUmask != "" || len(res.CapturedEnv) > 0 {
		effectiveCwd = sbx.shell.ApplyCaptured(res.CapturedCwd, res.CapturedUmask, res.CapturedEnv)
	}

	promoted := make([]artifactstore.PromoteResponse, 0)
	if b.artifacts != nil && execCtx.Err() == nil {
		if candidates, lErr := b.backend.ListArtifactCandidates(ctx, sbx.id); lErr == nil && len(candidates) > 0 {
			if src, closer, sErr := b.backend.ArtifactSource(ctx, sbx.id); sErr == nil {
				for _, candPath := range candidates {
					if pResp, pErr := b.artifacts.Promote(ctx, artifactstore.PromoteRequest{
						LeaseID:     lease.LeaseID,
						TenantID:    lease.TenantID,
						SessionID:   lease.SessionID,
						SandboxID:   sbx.id,
						SandboxPath: candPath,
					}, src); pErr == nil {
						promoted = append(promoted, pResp)
					}
				}
				_ = closer.Close()
			}
		}
	}

	// If timeout fired (execCtx.Err() == context.DeadlineExceeded) while parent HTTP request ctx is still live,
	// return structured non-zero exit response (with killed process group) rather than dropping the HTTP response!
	if runErr != nil && ctx.Err() != nil {
		return ExecResponse{}, runErr
	}

	return ExecResponse{
		PID:               res.PID,
		PGID:              res.PGID,
		ExitCode:          res.ExitCode,
		Stdout:            res.Stdout,
		Stderr:            res.Stderr,
		Truncated:         res.Truncated,
		EffectiveCwd:      effectiveCwd,
		PromotedArtifacts: promoted,
	}, nil
}

// Kill cascades SIGTERM -> grace -> SIGKILL across process group req.PGID inside the sandbox bound to req.LeaseID.
func (b *Broker) Kill(ctx context.Context, authedTenantID string, req KillRequest) (KillResponse, error) {
	lease, sbx, err := b.resolveAuthorizedActiveLease(authedTenantID, req.LeaseID)
	if err != nil {
		return KillResponse{}, err
	}
	if strings.TrimSpace(req.TenantID) != "" && strings.TrimSpace(req.TenantID) != lease.TenantID {
		return KillResponse{}, ErrLeaseTenantMismatch
	}
	if req.PGID <= 1 {
		return KillResponse{}, ErrInvalidSandboxPath
	}
	grace := 200 * time.Millisecond
	if req.GraceMs > 0 {
		grace = time.Duration(req.GraceMs) * time.Millisecond
	}
	if grace > 10*time.Second {
		grace = 10 * time.Second
	}
	if err := b.backend.KillProcessGroup(ctx, sbx.id, req.PGID, grace); err != nil {
		return KillResponse{}, err
	}
	return KillResponse{Killed: true}, nil
}

// FS executes a remote filesystem operation inside the active sandbox bound to leaseID, enforcing tenant DiskQuotaBytes on writes.
func (b *Broker) FS(ctx context.Context, authedTenantID, leaseID string, req BackendFSRequest) (BackendFSResult, error) {
	lease, sbx, err := b.resolveAuthorizedActiveLease(authedTenantID, leaseID)
	if err != nil {
		return BackendFSResult{}, err
	}

	if req.Op == FSOpWrite && b.artifacts != nil {
		var existingBytes int64
		if cur, sErr := b.backend.FS(ctx, sbx.id, BackendFSRequest{Op: FSOpStat, Path: req.Path}); sErr == nil && cur.Entry != nil && cur.Entry.Type == "file" {
			existingBytes = cur.Entry.Size
		}
		_, _, remQuota, enforce, qErr := b.artifacts.QuotaSnapshot(ctx, lease.TenantID)
		if qErr == nil && enforce {
			if int64(len(req.Content)) > remQuota+existingBytes {
				return BackendFSResult{}, ErrDiskQuotaExceeded
			}
		}
	}

	b.mu.Lock()
	sbx.lastActiveAt = time.Now().UTC()
	b.mu.Unlock()

	return b.backend.FS(ctx, sbx.id, req)
}

// PromoteArtifact explicitly validates and promotes req.SandboxPath from the active sandbox bound to req.LeaseID.
func (b *Broker) PromoteArtifact(ctx context.Context, authedTenantID string, req artifactstore.PromoteRequest) (artifactstore.PromoteResponse, error) {
	if b.artifacts == nil {
		return artifactstore.PromoteResponse{}, errors.New("sandboxbroker: ArtifactStore is not configured")
	}
	lease, sbx, err := b.resolveAuthorizedActiveLease(authedTenantID, req.LeaseID)
	if err != nil {
		return artifactstore.PromoteResponse{}, err
	}
	if strings.TrimSpace(req.TenantID) != "" && strings.TrimSpace(req.TenantID) != lease.TenantID {
		return artifactstore.PromoteResponse{}, ErrLeaseTenantMismatch
	}
	req.TenantID = lease.TenantID
	if strings.TrimSpace(req.SessionID) == "" {
		req.SessionID = lease.SessionID
	}
	req.SandboxID = sbx.id

	src, closer, err := b.backend.ArtifactSource(ctx, sbx.id)
	if err != nil {
		return artifactstore.PromoteResponse{}, err
	}
	defer closer.Close()

	return b.artifacts.Promote(ctx, req, src)
}

// OpenPTY attaches a new interactive PTY handle inside the active sandbox bound to leaseID.
func (b *Broker) OpenPTY(ctx context.Context, authedTenantID, leaseID string, spec PTYOpenSpec) (PTYHandle, error) {
	shellBin, err := validateAllowedPTYShell(spec.Shell)
	if err != nil {
		return nil, err
	}
	spec.Shell = shellBin
	termType, err := validatePTYTerm(spec.Term)
	if err != nil {
		return nil, err
	}
	spec.Term = termType

	lease, sbx, err := b.resolveAuthorizedActiveLease(authedTenantID, leaseID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Cwd) == "" {
		spec.Cwd = sbx.shell.CurrentCwd()
	}
	if spec.Env == nil {
		spec.Env = make(map[string]string)
	}
	spec.Env["DSH_EGRESS_TOKEN"] = lease.EgressToken
	spec.Env["DSH_LEASE_ID"] = lease.LeaseID
	if cfg := b.Config(); cfg.EgressProxyBaseURL != "" {
		spec.Env["DSH_EGRESS_PROXY_URL"] = cfg.EgressProxyBaseURL
	}
	if strings.TrimSpace(spec.PTYID) == "" {
		spec.PTYID, _ = mintPrefixedID("pty_")
	}
	return b.backend.OpenPTY(ctx, sbx.id, spec)
}

// InspectPTYActivity aggregates foreground/background terminal busy state across all active sandboxes owned by tenantID.
func (b *Broker) InspectPTYActivity(ctx context.Context, tenantID string) (PTYActivitySnapshot, error) {
	b.mu.Lock()
	var activeIDs []string
	for _, sbx := range b.sandboxes {
		if sbx.taintedTenantID == tenantID && sbx.state == StateActive {
			activeIDs = append(activeIDs, sbx.id)
		}
	}
	b.mu.Unlock()

	snap := PTYActivitySnapshot{
		Terminals: make([]TerminalActivityItem, 0),
	}
	for _, id := range activeIDs {
		act, err := b.backend.InspectActivity(ctx, id)
		if err != nil {
			continue
		}
		snap.RunningTerminals += act.PTY.RunningTerminals
		snap.BusyTerminals += act.PTY.BusyTerminals
		snap.Terminals = append(snap.Terminals, act.PTY.Terminals...)
	}
	return snap, nil
}

// DiscoverPorts lists active listening app ports (`1024..65535` excluding reserved ports) for tenantID.
func (b *Broker) DiscoverPorts(ctx context.Context, tenantID string) ([]DiscoveredPort, error) {
	b.cfgMu.RLock()
	extraBlocked := b.extraBlockedPorts
	b.cfgMu.RUnlock()

	b.mu.Lock()
	var activeIDs []string
	for _, sbx := range b.sandboxes {
		if sbx.taintedTenantID == tenantID && sbx.state == StateActive {
			activeIDs = append(activeIDs, sbx.id)
		}
	}
	b.mu.Unlock()

	seen := make(map[int]struct{})
	out := make([]DiscoveredPort, 0)
	for _, id := range activeIDs {
		ports, err := b.backend.DiscoverPorts(ctx, id)
		if err != nil {
			continue
		}
		for _, p := range ports {
			if !ValidateSandboxPreviewPort(p.Port, extraBlocked) {
				continue
			}
			if _, dup := seen[p.Port]; dup {
				continue
			}
			seen[p.Port] = struct{}{}
			out = append(out, p)
		}
	}
	return out, nil
}

// DialTenantPort dials an active app preview port belonging to tenantID.
func (b *Broker) DialTenantPort(ctx context.Context, tenantID string, port int) (net.Conn, string, error) {
	b.cfgMu.RLock()
	extraBlocked := b.extraBlockedPorts
	b.cfgMu.RUnlock()

	if !ValidateSandboxPreviewPort(port, extraBlocked) {
		return nil, "", ErrDisallowedPreviewPort
	}

	b.mu.Lock()
	var activeIDs []string
	for _, sbx := range b.sandboxes {
		if sbx.taintedTenantID == tenantID && sbx.state == StateActive {
			activeIDs = append(activeIDs, sbx.id)
		}
	}
	b.mu.Unlock()

	if len(activeIDs) == 0 {
		return nil, "", ErrSandboxNotActive
	}
	var lastErr error
	for _, id := range activeIDs {
		conn, host, err := b.backend.DialPort(ctx, id, port)
		if err == nil {
			return conn, host, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}

// AdminSnapshot returns an observability summary of warm_pool, active, paused, and destroyed sandboxes.
func (b *Broker) AdminSnapshot(ctx context.Context) AdminSandboxesSnapshot {
	b.mu.Lock()
	inMem := make([]*managedSandbox, 0, len(b.sandboxes)+len(b.bySession))
	seen := make(map[string]struct{})
	for _, s := range b.sandboxes {
		seen[s.id] = struct{}{}
		cp := *s
		inMem = append(inMem, &cp)
	}
	for _, s := range b.bySession {
		if _, dup := seen[s.id]; !dup {
			seen[s.id] = struct{}{}
			cp := *s
			inMem = append(inMem, &cp)
		}
	}
	b.mu.Unlock()

	out := AdminSandboxesSnapshot{
		Sandboxes: make([]AdminSandboxView, 0, len(inMem)),
	}
	backendName := b.backend.Name()

	for _, s := range inMem {
		view := AdminSandboxView{
			SandboxID:         s.id,
			Backend:           backendName,
			RuntimeID:         s.backendRuntimeID,
			State:             string(s.state),
			TaintedTenantID:   s.taintedTenantID,
			SessionID:         s.sessionID,
			ActiveLeases:      s.activeLeases,
			BusyJobs:          s.inFlightExecs,
			ImageDigest:       s.imageDigest,
			SkillManifestHash: s.skillManifestHash,
			CreatedAt:         s.createdAt,
			UpdatedAt:         s.updatedAt,
		}
		if !s.pausedAt.IsZero() {
			t := s.pausedAt
			view.PausedAt = &t
		}
		if !s.destroyedAt.IsZero() {
			t := s.destroyedAt
			view.DestroyedAt = &t
		}
		if s.state == StateActive {
			if act, err := b.backend.InspectActivity(ctx, s.id); err == nil {
				if act.RunningExecs > view.BusyJobs {
					view.BusyJobs = act.RunningExecs
				}
				view.RunningTerminals = act.PTY.RunningTerminals
				view.BusyTerminals = act.PTY.BusyTerminals
			}
		}
		switch s.state {
		case StateWarmPool:
			out.WarmPoolCount++
		case StateActive:
			out.ActiveCount++
		case StatePaused:
			out.PausedCount++
		case StateDestroyed:
			out.DestroyedCount++
		}
		out.Sandboxes = append(out.Sandboxes, view)
	}

	// Include historical destroyed rows from SQLite not currently retained in b.bySession.
	if b.store != nil {
		if dbRows, err := b.store.ListSandboxes(ctx, store.SandboxStateDestroyed); err == nil {
			for _, rec := range dbRows {
				if _, already := seen[rec.SandboxID]; already {
					continue
				}
				seen[rec.SandboxID] = struct{}{}
				out.DestroyedCount++
				out.Sandboxes = append(out.Sandboxes, AdminSandboxView{
					SandboxID:         rec.SandboxID,
					Backend:           rec.Backend,
					RuntimeID:         rec.RuntimeID,
					State:             string(rec.State),
					TaintedTenantID:   rec.TaintedTenantID,
					SessionID:         rec.SessionID,
					ImageDigest:       rec.ImageDigest,
					SkillManifestHash: rec.SkillManifestHash,
					CreatedAt:         rec.CreatedAt,
					UpdatedAt:         rec.UpdatedAt,
					PausedAt:          rec.PausedAt,
					DestroyedAt:       rec.DestroyedAt,
				})
			}
		}
	}
	return out
}

// --- ActiveSandboxResolver & ActiveSandboxFS implementation for WorkspaceCoordinator ---

func (b *Broker) ResolveActiveWorkspaceBackend(tenantID string) (string, ActiveSandboxFS, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, sbx := range b.sandboxes {
		if sbx.taintedTenantID == tenantID && sbx.state == StateActive {
			return sbx.id, b, true
		}
	}
	return "", nil, false
}

func (b *Broker) NotifyHostWorkspaceMutated(tenantID string) {
	b.mu.Lock()
	for _, sbx := range b.bySession {
		if sbx.taintedTenantID == tenantID && sbx.state == StatePaused {
			sbx.hostWorkspaceDirty = true
		}
	}
	b.mu.Unlock()
}

func toWorkspaceVirtualPath(relPath string) string {
	if relPath == "" || relPath == "." {
		return "/workspace"
	}
	return "/workspace/" + strings.TrimPrefix(relPath, "/")
}

func (b *Broker) FSStat(ctx context.Context, sandboxID, relPath string) (runtime.WorkspaceEntry, error) {
	res, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{Op: FSOpStat, Path: toWorkspaceVirtualPath(relPath)})
	if err != nil {
		return runtime.WorkspaceEntry{}, err
	}
	if res.Entry == nil {
		return runtime.WorkspaceEntry{}, ErrFSNotFound
	}
	return metadataToWorkspaceEntry(*res.Entry), nil
}

func (b *Broker) FSListDir(ctx context.Context, sandboxID, relDir string) ([]runtime.WorkspaceEntry, error) {
	res, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{Op: FSOpList, Path: toWorkspaceVirtualPath(relDir)})
	if err != nil {
		return nil, err
	}
	out := make([]runtime.WorkspaceEntry, 0, len(res.Entries))
	for _, e := range res.Entries {
		out = append(out, metadataToWorkspaceEntry(e))
	}
	return out, nil
}

func (b *Broker) FSMkdir(ctx context.Context, sandboxID, relDir string) error {
	_, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{Op: FSOpMkdir, Path: toWorkspaceVirtualPath(relDir), Recursive: true})
	return err
}

func (b *Broker) FSReadFile(ctx context.Context, sandboxID, relPath string) (io.ReadCloser, runtime.WorkspaceEntry, error) {
	res, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{Op: FSOpRead, Path: toWorkspaceVirtualPath(relPath)})
	if err != nil {
		return nil, runtime.WorkspaceEntry{}, err
	}
	if res.Entry == nil {
		return nil, runtime.WorkspaceEntry{}, ErrFSNotFound
	}
	return io.NopCloser(bytes.NewReader(res.Content)), metadataToWorkspaceEntry(*res.Entry), nil
}

func (b *Broker) FSWriteFile(ctx context.Context, sandboxID, relPath string, src io.Reader, maxBytes int64) (int64, error) {
	var data []byte
	var err error
	if maxBytes > 0 {
		data, err = io.ReadAll(io.LimitReader(src, maxBytes+1))
		if err != nil {
			return 0, err
		}
		if int64(len(data)) > maxBytes {
			return 0, ErrFSTooLarge
		}
	} else {
		data, err = io.ReadAll(src)
		if err != nil {
			return 0, err
		}
	}
	_, err = b.backend.FS(ctx, sandboxID, BackendFSRequest{
		Op:            FSOpWrite,
		Path:          toWorkspaceVirtualPath(relPath),
		Content:       data,
		CreateParents: true,
	})
	if err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

func (b *Broker) FSRename(ctx context.Context, sandboxID, fromRel, toRel string) error {
	_, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{
		Op:        FSOpMove,
		Path:      toWorkspaceVirtualPath(fromRel),
		DestPath:  toWorkspaceVirtualPath(toRel),
		Overwrite: false,
	})
	return err
}

func (b *Broker) FSRemoveAll(ctx context.Context, sandboxID, relPath string) error {
	_, err := b.backend.FS(ctx, sandboxID, BackendFSRequest{
		Op:        FSOpRemove,
		Path:      toWorkspaceVirtualPath(relPath),
		Recursive: true,
	})
	return err
}
