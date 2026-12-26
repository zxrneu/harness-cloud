package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRuntimeStoreApplyPersistReloadAndValidation(t *testing.T) {
	dir := t.TempDir()
	base := Default()
	base.DataDir = dir
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate: %v", err)
	}

	rs, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	if rs.Snapshot().FileExists {
		t.Fatal("expected FileExists=false before any write")
	}
	if rs.Current().IdleTimeout != base.IdleTimeout {
		t.Fatalf("expected baseline IdleTimeout %v, got %v", base.IdleTimeout, rs.Current().IdleTimeout)
	}

	var notifiedOld, notifiedNew Config
	notifyCount := 0
	rs.Subscribe(func(oldCfg, newCfg Config) {
		notifyCount++
		notifiedOld = oldCfg
		notifiedNew = newCfg
	})

	idleStr := "45m"
	cpu := 4000
	mem := int64(4 * 1024 * 1024 * 1024)
	selfReg := false
	sessTTL := "12h"
	remTTL := "336h"
	proxy := "http://proxy.internal:3128"
	img := "ghcr.io/example/dsh-guest:v2"

	effective, err := rs.Apply(DynamicOverrides{
		IdleTimeout:           &idleStr,
		DefaultCPUMilli:       &cpu,
		DefaultMemoryBytes:    &mem,
		AllowSelfRegistration: &selfReg,
		SessionTTL:            &sessTTL,
		RememberSessionTTL:    &remTTL,
		OutboundHTTPProxy:     &proxy,
		ContainerImage:        &img,
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if effective.IdleTimeout != 45*time.Minute || effective.DefaultCPUMilli != 4000 || effective.AllowSelfRegistration || effective.SessionTTL != 12*time.Hour || effective.RememberSessionTTL != 336*time.Hour {
		t.Fatalf("unexpected effective config: %+v", effective)
	}
	if notifyCount != 1 || notifiedOld.IdleTimeout != base.IdleTimeout || notifiedNew.IdleTimeout != 45*time.Minute {
		t.Fatalf("subscriber mismatch: count=%d old=%v new=%v", notifyCount, notifiedOld.IdleTimeout, notifiedNew.IdleTimeout)
	}

	// Verify file exists with strict 0600 permissions on Unix.
	filePath := filepath.Join(dir, RuntimeConfigFilename)
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat runtime-config.json: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}

	// Re-open from disk simulating daemon restart.
	rs2, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("NewRuntimeStore after restart: %v", err)
	}
	snap2 := rs2.Snapshot()
	if !snap2.FileExists || snap2.Effective.IdleTimeout != 45*time.Minute || snap2.Effective.ContainerImage != img {
		t.Fatalf("reloaded snapshot mismatch: %+v", snap2)
	}
	if !snap2.Overrides.OverriddenMap()["idleTimeout"] || snap2.Overrides.OverriddenMap()["bootTimeout"] {
		t.Fatalf("unexpected overridden map: %+v", snap2.Overrides.OverriddenMap())
	}

	// Host manual edit + ReloadFromDisk applies new values (and tolerates legacy allowDevLogin key).
	if err := os.WriteFile(filePath, []byte(`{"idleTimeout":"15m","bootTimeout":"90s","allowDevLogin":false}`+"\n"), 0o600); err != nil {
		t.Fatalf("manual write: %v", err)
	}
	reloaded, err := rs.ReloadFromDisk()
	if err != nil {
		t.Fatalf("ReloadFromDisk: %v", err)
	}
	if reloaded.IdleTimeout != 15*time.Minute || reloaded.BootTimeout != 90*time.Second || reloaded.DefaultCPUMilli != base.DefaultCPUMilli {
		t.Fatalf("unexpected reloaded config: %+v", reloaded)
	}

	// Malformed host edit must fail ReloadFromDisk WITHOUT corrupting live in-memory config.
	if err := os.WriteFile(filePath, []byte(`{"unknownKey": 123}`), 0o600); err == nil {
		if _, reloadErr := rs.ReloadFromDisk(); reloadErr == nil {
			t.Fatal("expected error for unknown JSON field in runtime-config.json")
		}
		if rs.Current().IdleTimeout != 15*time.Minute {
			t.Fatalf("live config was mutated despite failed reload: %v", rs.Current().IdleTimeout)
		}
	}

	// Validation rejects invalid values.
	badDur := "0s"
	if _, err := rs.Apply(DynamicOverrides{IdleTimeout: &badDur}); err == nil {
		t.Fatal("expected validation error for idleTimeout=0s")
	}
	badSess := "1m"
	if _, err := rs.Apply(DynamicOverrides{SessionTTL: &badSess}); err == nil {
		t.Fatal("expected validation error for sessionTtl=1m")
	}
	highSess := "48h"
	lowRem := "24h"
	if _, err := rs.Apply(DynamicOverrides{SessionTTL: &highSess, RememberSessionTTL: &lowRem}); err == nil {
		t.Fatal("expected validation error for rememberSessionTtl < sessionTtl")
	}
	badURL := "ftp://example.com"
	if _, err := rs.Apply(DynamicOverrides{OIDCJWKSURL: &badURL}); err == nil || !strings.Contains(err.Error(), "oidcJwksUrl") {
		t.Fatalf("expected validation error for bad oidcJwksUrl, got %v", err)
	}
	badMem := int64(1024)
	if _, err := rs.Apply(DynamicOverrides{DefaultMemoryBytes: &badMem}); err == nil {
		t.Fatal("expected validation error for tiny memory")
	}
	for _, badPct := range []int{-1, 5, 95} {
		p := badPct
		if _, err := rs.Apply(DynamicOverrides{NodeMaxOldSpacePercent: &p}); err == nil {
			t.Fatalf("expected validation error for nodeMaxOldSpacePercent=%d", badPct)
		}
	}
	for _, goodPct := range []int{0, 50, 65} {
		p := goodPct
		got, err := rs.Apply(DynamicOverrides{NodeMaxOldSpacePercent: &p})
		if err != nil || got.NodeMaxOldSpacePercent != goodPct {
			t.Fatalf("expected nodeMaxOldSpacePercent=%d to succeed, got %v err=%v", goodPct, got.NodeMaxOldSpacePercent, err)
		}
	}
	badImgFlag := "--privileged"
	if _, err := rs.Apply(DynamicOverrides{ContainerImage: &badImgFlag}); err == nil {
		t.Fatal("expected validation error for leading '-' containerImage flag injection")
	}
	badHostFlag := "-evil-host"
	if _, err := rs.Apply(DynamicOverrides{LLMProxyContainerHost: &badHostFlag}); err == nil {
		t.Fatal("expected validation error for leading '-' llmProxyContainerHost")
	}

	// Removing the file and reloading resets everything back to startup baseline.
	if err := os.Remove(filePath); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	resetCfg, err := rs.ReloadFromDisk()
	if err != nil {
		t.Fatalf("ReloadFromDisk after delete: %v", err)
	}
	if resetCfg.IdleTimeout != base.IdleTimeout || rs.Snapshot().FileExists {
		t.Fatalf("expected fallback to base after file delete, got %+v", resetCfg)
	}
}

func TestRuntimeStoreConcurrentUpdatesStayConsistent(t *testing.T) {
	dir := t.TempDir()
	base := Default()
	base.DataDir = dir
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate: %v", err)
	}
	rs, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _, err := rs.Update(func(cur RuntimeSnapshot) (DynamicOverrides, error) {
				next := cur.Overrides.Clone()
				v := "30m"
				next.IdleTimeout = &v
				return next, nil
			})
			if err != nil {
				t.Errorf("concurrent idleTimeout update failed: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _, err := rs.Update(func(cur RuntimeSnapshot) (DynamicOverrides, error) {
				next := cur.Overrides.Clone()
				cpu := 3000 + i*100
				next.DefaultCPUMilli = &cpu
				return next, nil
			})
			if err != nil {
				t.Errorf("concurrent cpu update failed: %v", err)
			}
		}
	}()
	wg.Wait()

	// Verify both independent fields survived and disk matches memory identically.
	mem := rs.Current()
	if mem.IdleTimeout != 30*time.Minute || mem.DefaultCPUMilli != 3900 {
		t.Fatalf("expected both concurrent updates preserved, got idle=%v cpu=%d", mem.IdleTimeout, mem.DefaultCPUMilli)
	}
	reopened, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("NewRuntimeStore verify: %v", err)
	}
	if reopened.Current().IdleTimeout != mem.IdleTimeout || reopened.Current().DefaultCPUMilli != mem.DefaultCPUMilli {
		t.Fatalf("disk diverged from memory: disk=%+v mem=%+v", reopened.Current(), mem)
	}
}

func TestRuntimeStoreWorkspaceShellAndUserLogsToggles(t *testing.T) {
	dir := t.TempDir()
	base := Default()
	base.DataDir = dir
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate: %v", err)
	}
	if !base.WorkspaceShellEnabled || !base.AllowUserLogs {
		t.Fatalf("expected workspaceShellEnabled and allowUserLogs defaults to be true, got %+v", base)
	}
	rs, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}

	off := false
	eff, err := rs.Apply(DynamicOverrides{
		WorkspaceShellEnabled: &off,
		AllowUserLogs:         &off,
	})
	if err != nil {
		t.Fatalf("Apply overrides: %v", err)
	}
	if eff.WorkspaceShellEnabled || eff.AllowUserLogs {
		t.Fatalf("expected both toggles disabled after apply, got shell=%v logs=%v", eff.WorkspaceShellEnabled, eff.AllowUserLogs)
	}
	overridden := rs.Snapshot().Overrides.OverriddenMap()
	if !overridden["workspaceShellEnabled"] || !overridden["allowUserLogs"] {
		t.Fatalf("expected overridden map to mark new toggles, got %+v", overridden)
	}

	reopened, err := NewRuntimeStore(base)
	if err != nil {
		t.Fatalf("reopen NewRuntimeStore: %v", err)
	}
	if reopened.Current().WorkspaceShellEnabled || reopened.Current().AllowUserLogs {
		t.Fatal("expected disabled toggles to persist across reload")
	}

	next := reopened.Snapshot().Overrides.Clone()
	if !next.ClearField("workspaceShellEnabled") || !next.ClearField("allowUserLogs") {
		t.Fatal("expected ClearField to succeed for workspaceShellEnabled and allowUserLogs")
	}
	restored, err := reopened.Apply(next)
	if err != nil {
		t.Fatalf("Apply cleared overrides: %v", err)
	}
	if !restored.WorkspaceShellEnabled || !restored.AllowUserLogs {
		t.Fatal("expected toggles to revert to true after ClearField")
	}
}

