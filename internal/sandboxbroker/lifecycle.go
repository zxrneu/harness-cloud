package sandboxbroker

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/store"
)

const maxReapConcurrency = 4

func (b *Broker) warmPoolLoop() {
	defer b.bgWG.Done()

	retryTicker := time.NewTicker(2 * time.Second)
	defer retryTicker.Stop()

	for {
		b.replenishWarmPoolOnce(b.shutdownCtx)
		select {
		case <-b.shutdownCtx.Done():
			return
		case <-b.replenishCh:
		case <-retryTicker.C:
		}
	}
}

func (b *Broker) replenishWarmPoolOnce(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		cfg := b.Config()
		if cfg.WarmPoolSize <= 0 {
			return
		}
		b.cfgMu.RLock()
		skillHash := b.skillManifestHash
		b.cfgMu.RUnlock()

		b.mu.Lock()
		if b.shuttingDown {
			b.mu.Unlock()
			return
		}
		if len(b.warmQueue)+b.creatingWarmCount >= cfg.WarmPoolSize {
			b.mu.Unlock()
			return
		}
		if cfg.MaxRunningSandboxes > 0 && b.runningCountLocked() >= cfg.MaxRunningSandboxes {
			b.mu.Unlock()
			return
		}
		b.creatingWarmCount++
		b.mu.Unlock()

		sbxID, err := mintPrefixedID("sbx_")
		if err != nil {
			b.mu.Lock()
			b.creatingWarmCount--
			b.mu.Unlock()
			return
		}

		createCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		info, createErr := b.backend.CreateWarm(createCtx, sbxID)
		cancel()

		if createErr != nil {
			b.mu.Lock()
			b.creatingWarmCount--
			b.mu.Unlock()
			return
		}

		now := time.Now().UTC()
		warmSbx := &managedSandbox{
			id:                sbxID,
			backendRuntimeID:  info.BackendRuntimeID,
			endpoint:          info.Endpoint,
			envdAccessToken:   info.EnvdAccessToken,
			state:             StateWarmPool,
			taintedTenantID:   "", // strictly untainted in WarmPool!
			imageDigest:       info.ImageDigest,
			skillManifestHash: skillHash,
			createdAt:         now,
			lastActiveAt:      now,
			updatedAt:         now,
			shell:             newShellContext(),
		}

		latestCfg := b.Config()
		b.mu.Lock()
		b.creatingWarmCount--
		if b.shuttingDown || latestCfg.WarmPoolSize <= 0 || len(b.warmQueue) >= latestCfg.WarmPoolSize || (latestCfg.MaxRunningSandboxes > 0 && b.runningCountLocked() >= latestCfg.MaxRunningSandboxes) {
			b.mu.Unlock()
			_ = b.backend.Destroy(context.Background(), sbxID)
			return
		}
		b.sandboxes[sbxID] = warmSbx
		b.warmQueue = append(b.warmQueue, warmSbx)
		b.startKeepaliveLocked(warmSbx)
		storeRec := b.snapshotStoreRecordLocked(warmSbx, latestCfg)
		b.mu.Unlock()

		b.persistSandboxSnapshot(ctx, storeRec)
	}
}

func computeReaperInterval(hotWindow, destroyTTL time.Duration) time.Duration {
	half := hotWindow / 2
	if dHalf := destroyTTL / 2; dHalf > 0 && (half <= 0 || dHalf < half) {
		half = dHalf
	}
	if half < 15*time.Millisecond {
		return 15 * time.Millisecond
	}
	if half > 5*time.Second {
		return 5 * time.Second
	}
	return half
}

func (b *Broker) reaperLoop() {
	defer b.bgWG.Done()

	cfg := b.Config()
	ticker := time.NewTicker(computeReaperInterval(cfg.HotWindow, cfg.DestroyTTL))
	defer ticker.Stop()

	for {
		select {
		case <-b.shutdownCtx.Done():
			return
		case <-b.reaperResetCh:
			nextCfg := b.Config()
			ticker.Reset(computeReaperInterval(nextCfg.HotWindow, nextCfg.DestroyTTL))
		case <-ticker.C:
			b.ReapOnce(b.shutdownCtx)
		}
	}
}

// ReapOnce executes one deterministic lifecycle sweep:
//  1. Expires overdue Tool Leases and synchronously revokes their dsh_st_* egress tokens.
//  2. Auto-Pauses Active sandboxes whose HotWindow has elapsed while activeLeases == 0 and busyExecs/busyPTYs == 0
//     (synchronously revoking all sandbox dsh_st_* tokens).
//  3. Demotes Paused sandboxes whose DestroyTTL has elapsed into Destroyed (preserving /workspace while flagging
//     pendingColdRebuild so the next AcquireLease reports coldRebuilt: true + stateDriftNotice).
func (b *Broker) ReapOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	cfg := b.Config()
	now := time.Now().UTC()

	var expiredLeaseIDs []string
	var updatedStoreRecs []store.SandboxRecord
	var pauseCandidates []*managedSandbox
	var destroyCandidates []*managedSandbox

	b.mu.Lock()
	if b.shuttingDown {
		b.mu.Unlock()
		return
	}
	for leaseID, lease := range b.leases {
		if now.After(lease.ExpiresAt) {
			expiredLeaseIDs = append(expiredLeaseIDs, leaseID)
			b.expireLeaseLocked(leaseID, lease, now)
			if sbx := b.sandboxes[lease.SandboxID]; sbx != nil {
				updatedStoreRecs = append(updatedStoreRecs, b.snapshotStoreRecordLocked(sbx, cfg))
			}
		}
	}

	for _, sbx := range b.sandboxes {
		if sbx.transition != transNone {
			continue
		}
		switch sbx.state {
		case StateActive:
			if sbx.activeLeases == 0 && sbx.activatingRefs == 0 && sbx.inFlightExecs == 0 {
				if sbx.idleSince.IsZero() {
					sbx.idleSince = sbx.lastActiveAt
				}
				if now.Sub(sbx.idleSince) >= cfg.HotWindow {
					pauseCandidates = append(pauseCandidates, sbx)
				}
			}
		case StatePaused:
			if !sbx.pausedAt.IsZero() && now.Sub(sbx.pausedAt) >= cfg.DestroyTTL {
				destroyCandidates = append(destroyCandidates, sbx)
			}
		}
	}
	b.mu.Unlock()

	for _, lid := range expiredLeaseIDs {
		b.egressTokens.RevokeLeaseToken(lid)
	}
	for _, rec := range updatedStoreRecs {
		b.persistSandboxSnapshot(ctx, rec)
	}

	sem := make(chan struct{}, maxReapConcurrency)
	var wg sync.WaitGroup

	for _, cand := range pauseCandidates {
		wg.Add(1)
		go func(sbx *managedSandbox) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			b.tryPauseIdleSandbox(ctx, sbx, cfg)
		}(cand)
	}

	for _, cand := range destroyCandidates {
		wg.Add(1)
		go func(sbx *managedSandbox) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			b.tryDestroyPausedSandbox(ctx, sbx, cfg)
		}(cand)
	}

	wg.Wait()
}

func (b *Broker) tryPauseIdleSandbox(ctx context.Context, sbx *managedSandbox, cfg BrokerConfig) {
	// Probe live exec & PTY foreground busy activity outside Broker.mu.
	act, err := b.backend.InspectActivity(ctx, sbx.id)
	if err == nil && (act.RunningExecs > 0 || act.PTY.BusyTerminals > 0) {
		return
	}

	now := time.Now().UTC()
	b.mu.Lock()
	if b.shuttingDown || sbx.state != StateActive || sbx.transition != transNone ||
		sbx.activeLeases > 0 || sbx.activatingRefs > 0 || sbx.inFlightExecs > 0 ||
		sbx.idleSince.IsZero() || now.Sub(sbx.idleSince) < cfg.HotWindow {
		b.mu.Unlock()
		return
	}
	sbx.transition = transPausing
	sbx.transitionCh = make(chan struct{})
	if sbx.keepaliveCancel != nil {
		sbx.keepaliveCancel()
		sbx.keepaliveCancel = nil
	}
	tenantID := sbx.taintedTenantID
	b.mu.Unlock()

	// Synchronously revoke all sandbox dsh_st_* egress tokens as Pause begins!
	b.egressTokens.RevokeSandboxTokens(sbx.id)

	// Acquire WorkspaceCoordinator write lock outside Broker.mu around backend.Pause (e.g. VM workspace tar pull).
	pauseCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	unlockWS := b.workspace.LockTransition(tenantID)
	pauseErr := b.backend.Pause(pauseCtx, sbx.id)
	unlockWS()
	cancel()

	doneNow := time.Now().UTC()
	b.mu.Lock()
	nextRec := b.snapshotStoreRecordLocked(sbx, cfg)
	nextRec.UpdatedAt = doneNow
	if pauseErr == nil {
		nextRec.State = store.SandboxStatePaused
		nextRec.PausedAt = &doneNow
	} else if errors.Is(pauseErr, ErrBackendSandboxMissing) {
		nextRec.State = store.SandboxStateDestroyed
		nextRec.DestroyedAt = &doneNow
		nextRec.ColdRebuilt = true
		nextRec.RecreatedNoticePending = true
	}
	b.mu.Unlock()

	// Persist SQLite transition BEFORE publishing new in-memory state so observers of GetState/transitionCh
	// always see causally consistent SQLite records!
	b.persistSandboxSnapshot(ctx, nextRec)

	b.mu.Lock()
	if pauseErr == nil {
		sbx.state = StatePaused
		sbx.pausedAt = doneNow
		sbx.updatedAt = doneNow
	} else if errors.Is(pauseErr, ErrBackendSandboxMissing) {
		sbx.state = StateDestroyed
		sbx.destroyedAt = doneNow
		sbx.updatedAt = doneNow
		sbx.pendingColdRebuild = true
		delete(b.sandboxes, sbx.id)
	} else {
		// Keep Active and restart keepalive so next reaper tick retries safely.
		b.startKeepaliveLocked(sbx)
	}
	ch := sbx.transitionCh
	sbx.transition = transNone
	sbx.transitionCh = nil
	b.mu.Unlock()

	close(ch)
	b.nudgeReplenish()
}

func (b *Broker) tryDestroyPausedSandbox(ctx context.Context, sbx *managedSandbox, cfg BrokerConfig) {
	now := time.Now().UTC()
	b.mu.Lock()
	if b.shuttingDown || sbx.state != StatePaused || sbx.transition != transNone ||
		sbx.pausedAt.IsZero() || now.Sub(sbx.pausedAt) < cfg.DestroyTTL {
		b.mu.Unlock()
		return
	}
	sbx.transition = transDestroying
	sbx.transitionCh = make(chan struct{})
	if sbx.keepaliveCancel != nil {
		sbx.keepaliveCancel()
		sbx.keepaliveCancel = nil
	}
	b.mu.Unlock()

	b.egressTokens.RevokeSandboxTokens(sbx.id)

	destroyCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	_ = b.backend.Destroy(destroyCtx, sbx.id)
	cancel()

	doneNow := time.Now().UTC()
	b.mu.Lock()
	storeRec := b.snapshotStoreRecordLocked(sbx, cfg)
	storeRec.State = store.SandboxStateDestroyed
	storeRec.DestroyedAt = &doneNow
	storeRec.UpdatedAt = doneNow
	storeRec.ColdRebuilt = true
	storeRec.RecreatedNoticePending = true
	b.mu.Unlock()

	// Persist SQLite destroyed state BEFORE publishing StateDestroyed in memory!
	b.persistSandboxSnapshot(ctx, storeRec)

	b.mu.Lock()
	sbx.state = StateDestroyed
	sbx.destroyedAt = doneNow
	sbx.updatedAt = doneNow
	sbx.pendingColdRebuild = true
	sbx.shell.Reset()
	delete(b.sandboxes, sbx.id)
	// Retain sbx in b.bySession so the next AcquireLease sees pendingColdRebuild == true and emits stateDriftNotice!
	ch := sbx.transitionCh
	sbx.transition = transNone
	sbx.transitionCh = nil
	b.mu.Unlock()

	close(ch)
}

func (b *Broker) startKeepaliveLocked(sbx *managedSandbox) {
	if sbx.keepaliveCancel != nil {
		sbx.keepaliveCancel()
		sbx.keepaliveCancel = nil
	}
	cfg := b.Config()
	if cfg.HardTTL <= 0 {
		return
	}
	interval := cfg.HardTTL / 3
	if interval < 25*time.Millisecond {
		interval = 25 * time.Millisecond
	}
	kaCtx, kaCancel := context.WithCancel(b.shutdownCtx)
	sbx.keepaliveCancel = kaCancel
	hardTTL := cfg.HardTTL
	sbxID := sbx.id

	b.bgWG.Add(1)
	go func() {
		defer b.bgWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-ticker.C:
				rCtx, rCancel := context.WithTimeout(kaCtx, 10*time.Second)
				_ = b.backend.RenewTTL(rCtx, sbxID, hardTTL)
				rCancel()
			}
		}
	}()
}

// Reconcile synchronizes SQLite Schema v6 sandbox records against live runtime sandboxes on control-plane startup:
//   - Orphans unknown to SQLite, untainted warm-pool leftovers, or active sandboxes from a prior crashed boot
//     are safely destroyed or paused/reclaimed WITHOUT EVER deleting <DataDir>/tenants/<tenantId>/workspaces!
//   - Paused tainted sandboxes still present on the backend (e.g. CubeSandbox/Docker) are re-adopted in StatePaused;
//     missing sandboxes are marked StateDestroyed with RecreatedNoticePending=true so the next turn cold-rebuilds cleanly.
func (b *Broker) Reconcile(ctx context.Context) error {
	cfg := b.Config()
	b.cfgMu.RLock()
	skillHash := b.skillManifestHash
	b.cfgMu.RUnlock()

	liveList, err := b.backend.ListManaged(ctx)
	if err != nil {
		return err
	}
	liveByID := make(map[string]ManagedBackendSandbox, len(liveList))
	for _, item := range liveList {
		if cfg.NodeID != "" && item.NodeID != "" && item.NodeID != cfg.NodeID {
			continue
		}
		liveByID[item.SandboxID] = item
	}

	var dbRecords []store.SandboxRecord
	if b.store != nil {
		dbRecords, err = b.store.ListSandboxes(ctx, "")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	dbByID := make(map[string]store.SandboxRecord, len(dbRecords))
	for _, rec := range dbRecords {
		dbByID[rec.SandboxID] = rec
	}

	now := time.Now().UTC()

	// 1. Destroy any live runtime orphan missing from SQLite or left over from WarmPool (zero /workspace touch!).
	for sbxID, live := range liveByID {
		rec, inDB := dbByID[sbxID]
		if !inDB || rec.TaintedTenantID == "" || rec.State == store.SandboxStateWarmPool || rec.State == store.SandboxStateDestroyed {
			if cubeBackend, ok := b.backend.(*CubeSandboxBackend); ok && live.BackendRuntimeID != "" {
				cubeBackend.AdoptReconciledSandbox(sbxID, live.BackendRuntimeID, rec.Endpoint, rec.EnvdAccessToken, "", "", true)
			}
			_ = b.backend.Destroy(ctx, sbxID)
			if inDB && b.store != nil {
				rec.State = store.SandboxStateDestroyed
				rec.ActiveLeases = 0
				rec.DestroyedAt = &now
				rec.UpdatedAt = now
				_, _ = b.store.UpsertSandbox(ctx, rec)
			}
			delete(liveByID, sbxID)
		}
	}

	// 2. Reconcile persisted tainted rows from SQLite.
	for _, rec := range dbRecords {
		if cfg.NodeID != "" && rec.NodeID != "" && rec.NodeID != cfg.NodeID {
			continue
		}
		if rec.State == store.SandboxStateDestroyed {
			if rec.TaintedTenantID != "" && rec.RecreatedNoticePending {
				sess := rec.SessionID
				if sess == "" {
					sess = "default"
				}
				b.mu.Lock()
				k := sessionKey{tenantID: rec.TaintedTenantID, sessionID: sess}
				if _, exists := b.bySession[k]; !exists {
					b.bySession[k] = &managedSandbox{
						id:                 rec.SandboxID,
						backendRuntimeID:   rec.RuntimeID,
						state:              StateDestroyed,
						taintedTenantID:    rec.TaintedTenantID,
						sessionID:          sess,
						imageDigest:        rec.ImageDigest,
						skillManifestHash:  rec.SkillManifestHash,
						createdAt:          rec.CreatedAt,
						updatedAt:          rec.UpdatedAt,
						pendingColdRebuild: true,
						shell:              newShellContext(),
					}
				}
				b.mu.Unlock()
			}
			continue
		}
		if rec.TaintedTenantID == "" {
			if b.store != nil {
				rec.State = store.SandboxStateDestroyed
				rec.ActiveLeases = 0
				rec.DestroyedAt = &now
				rec.UpdatedAt = now
				_, _ = b.store.UpsertSandbox(ctx, rec)
			}
			continue
		}

		wsDir := filepath.Join(cfg.DataDir, "tenants", rec.TaintedTenantID, "workspaces")
		live, isLive := liveByID[rec.SandboxID]
		sess := rec.SessionID
		if sess == "" {
			sess = "default"
		}

		if !isLive {
			// Sandbox vanished while control plane was down -> mark Destroyed + pendingColdRebuild (never touch /workspace!).
			rec.State = store.SandboxStateDestroyed
			rec.ActiveLeases = 0
			rec.ColdRebuilt = true
			rec.RecreatedNoticePending = true
			rec.DestroyedAt = &now
			rec.UpdatedAt = now
			if b.store != nil {
				_, _ = b.store.UpsertSandbox(ctx, rec)
			}
			b.mu.Lock()
			b.bySession[sessionKey{tenantID: rec.TaintedTenantID, sessionID: sess}] = &managedSandbox{
				id:                 rec.SandboxID,
				backendRuntimeID:   rec.RuntimeID,
				state:              StateDestroyed,
				taintedTenantID:    rec.TaintedTenantID,
				sessionID:          sess,
				imageDigest:        rec.ImageDigest,
				skillManifestHash:  skillHash,
				workspaceDir:       wsDir,
				createdAt:          rec.CreatedAt,
				destroyedAt:        now,
				updatedAt:          now,
				pendingColdRebuild: true,
				shell:              newShellContext(),
			}
			b.mu.Unlock()
			continue
		}

		// Live tainted sandbox survived restart (e.g. Docker/Podman or CubeSandbox):
		// ensure it is Paused with 0 active leases until a fresh lease is acquired.
		if cubeBackend, ok := b.backend.(*CubeSandboxBackend); ok {
			cubeBackend.AdoptReconciledSandbox(
				rec.SandboxID,
				live.BackendRuntimeID,
				rec.Endpoint,
				rec.EnvdAccessToken,
				rec.TaintedTenantID,
				wsDir,
				live.State == StatePaused,
			)
		}
		if live.State == StateActive {
			_ = b.backend.Pause(ctx, rec.SandboxID)
		}
		pausedSbx := &managedSandbox{
			id:                rec.SandboxID,
			backendRuntimeID:  live.BackendRuntimeID,
			endpoint:          rec.Endpoint,
			envdAccessToken:   rec.EnvdAccessToken,
			state:             StatePaused,
			taintedTenantID:   rec.TaintedTenantID,
			sessionID:         sess,
			imageDigest:       rec.ImageDigest,
			skillManifestHash: skillHash,
			workspaceDir:      wsDir,
			createdAt:         rec.CreatedAt,
			lastActiveAt:      rec.LastActiveAt,
			pausedAt:          now,
			updatedAt:         now,
			shell:             newShellContext(),
		}
		b.mu.Lock()
		b.sandboxes[rec.SandboxID] = pausedSbx
		b.bySession[sessionKey{tenantID: rec.TaintedTenantID, sessionID: sess}] = pausedSbx
		storeRec := b.snapshotStoreRecordLocked(pausedSbx, cfg)
		b.mu.Unlock()

		b.persistSandboxSnapshot(ctx, storeRec)
	}

	b.nudgeReplenish()
	return nil
}

// Shutdown stops background loops, revokes all active dsh_st_* egress tokens, destroys untainted WarmPool
// standbys, and pauses/destroys active sandboxes cleanly.
func (b *Broker) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	if b.shuttingDown {
		b.mu.Unlock()
		return nil
	}
	b.shuttingDown = true
	toStop := make([]*managedSandbox, 0, len(b.sandboxes))
	for _, sbx := range b.sandboxes {
		if sbx.keepaliveCancel != nil {
			sbx.keepaliveCancel()
			sbx.keepaliveCancel = nil
		}
		toStop = append(toStop, sbx)
	}
	b.warmQueue = nil
	b.mu.Unlock()

	b.shutdownCancel()
	b.bgWG.Wait()

	for _, sbx := range toStop {
		b.egressTokens.RevokeSandboxTokens(sbx.id)
		_ = b.backend.Destroy(ctx, sbx.id)
	}
	return nil
}
