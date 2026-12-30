package config

import (
	"os"
	"path/filepath"
	"reflect"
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

func TestDynamicOverridesAll27FieldsContract(t *testing.T) {
	type invalidCase struct {
		raw      string
		wantErr  string
		contains bool
		driver   string
	}
	type fieldContract struct {
		key          string
		validJSON    string
		altValidJSON string
		badTypeJSONs []string
		wantTypeErr  string
		invalidCases []invalidCase
		verifyMerged func(t *testing.T, merged Config)
	}

	strBadTypes := []string{`123`, `true`, `{}`, `[]`, ``, `"ok" extra`, `NULL`}
	intBadTypes := []string{`"123"`, `1.5`, `1.0`, `1e3`, `true`, `{}`, `123 extra`, ``}
	boolBadTypes := []string{`"true"`, `1`, `{}`, `true extra`, ``}

	durInvalids := func(key, minLabel string) []invalidCase {
		return []invalidCase{
			{raw: `"   "`, wantErr: key + " must be a valid Go duration (e.g. 20m, 15s)"},
			{raw: `"notaduration"`, wantErr: key + ` invalid duration "notaduration":`, contains: true},
			{raw: `"500ms"`, wantErr: key + " must be at least " + minLabel},
		}
	}

	specs := []fieldContract{
		{
			key: "idleTimeout", validJSON: `" 120s "`, altValidJSON: `"25m"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "idleTimeout must be a duration string",
			invalidCases: durInvalids("idleTimeout", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.IdleTimeout != 2*time.Minute {
					t.Fatalf("IdleTimeout = %v, want 2m", m.IdleTimeout)
				}
			},
		},
		{
			key: "idleCheckInterval", validJSON: `" 45s "`, altValidJSON: `"90s"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "idleCheckInterval must be a duration string",
			invalidCases: durInvalids("idleCheckInterval", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.IdleCheckInterval != 45*time.Second {
					t.Fatalf("IdleCheckInterval = %v, want 45s", m.IdleCheckInterval)
				}
			},
		},
		{
			key: "scheduleWakeLead", validJSON: `"3m"`, altValidJSON: `"5m"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "scheduleWakeLead must be a duration string",
			invalidCases: durInvalids("scheduleWakeLead", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.ScheduleWakeLead != 3*time.Minute {
					t.Fatalf("ScheduleWakeLead = %v, want 3m", m.ScheduleWakeLead)
				}
			},
		},
		{
			key: "scheduleMinAwake", validJSON: `"6m"`, altValidJSON: `"10m"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "scheduleMinAwake must be a duration string",
			invalidCases: durInvalids("scheduleMinAwake", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.ScheduleMinAwake != 6*time.Minute {
					t.Fatalf("ScheduleMinAwake = %v, want 6m", m.ScheduleMinAwake)
				}
			},
		},
		{
			key: "bootTimeout", validJSON: `"90s"`, altValidJSON: `"2m"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "bootTimeout must be a duration string",
			invalidCases: durInvalids("bootTimeout", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.BootTimeout != 90*time.Second {
					t.Fatalf("BootTimeout = %v, want 90s", m.BootTimeout)
				}
			},
		},
		{
			key: "wakeHoldTimeout", validJSON: `"75s"`, altValidJSON: `"2m"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "wakeHoldTimeout must be a duration string",
			invalidCases: durInvalids("wakeHoldTimeout", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.WakeHoldTimeout != 75*time.Second {
					t.Fatalf("WakeHoldTimeout = %v, want 75s", m.WakeHoldTimeout)
				}
			},
		},
		{
			key: "stopGracePeriod", validJSON: `"12s"`, altValidJSON: `"20s"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "stopGracePeriod must be a duration string",
			invalidCases: durInvalids("stopGracePeriod", "1s"),
			verifyMerged: func(t *testing.T, m Config) {
				if m.StopGracePeriod != 12*time.Second {
					t.Fatalf("StopGracePeriod = %v, want 12s", m.StopGracePeriod)
				}
			},
		},
		{
			key: "defaultCpuMilli", validJSON: `3500`, altValidJSON: `4000`,
			badTypeJSONs: intBadTypes, wantTypeErr: "defaultCpuMilli must be an integer",
			invalidCases: []invalidCase{
				{raw: `99`, wantErr: "defaultCpuMilli must be between 100 and 256000 (0.1–256 vCPU)"},
				{raw: `256001`, wantErr: "defaultCpuMilli must be between 100 and 256000 (0.1–256 vCPU)"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.DefaultCPUMilli != 3500 {
					t.Fatalf("DefaultCPUMilli = %d, want 3500", m.DefaultCPUMilli)
				}
			},
		},
		{
			key: "defaultMemoryBytes", validJSON: `536870912`, altValidJSON: `1073741824`,
			badTypeJSONs: intBadTypes, wantTypeErr: "defaultMemoryBytes must be an integer",
			invalidCases: []invalidCase{
				{raw: `67108863`, wantErr: "defaultMemoryBytes must be at least 64 MiB"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.DefaultMemoryBytes != 536870912 {
					t.Fatalf("DefaultMemoryBytes = %d, want 536870912", m.DefaultMemoryBytes)
				}
			},
		},
		{
			key: "nodeMaxOldSpacePercent", validJSON: `60`, altValidJSON: `75`,
			badTypeJSONs: intBadTypes, wantTypeErr: "nodeMaxOldSpacePercent must be an integer",
			invalidCases: []invalidCase{
				{raw: `-1`, wantErr: "nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90"},
				{raw: `9`, wantErr: "nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90"},
				{raw: `91`, wantErr: "nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.NodeMaxOldSpacePercent != 60 {
					t.Fatalf("NodeMaxOldSpacePercent = %d, want 60", m.NodeMaxOldSpacePercent)
				}
			},
		},
		{
			key: "defaultDiskQuotaBytes", validJSON: `2147483648`, altValidJSON: `4294967296`,
			badTypeJSONs: intBadTypes, wantTypeErr: "defaultDiskQuotaBytes must be an integer",
			invalidCases: []invalidCase{
				{raw: `-1`, wantErr: "defaultDiskQuotaBytes must be >= 0"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.DefaultDiskQuotaBytes != 2147483648 {
					t.Fatalf("DefaultDiskQuotaBytes = %d, want 2147483648", m.DefaultDiskQuotaBytes)
				}
			},
		},
		{
			key: "defaultLlmTokenQuota", validJSON: `500000`, altValidJSON: `1000000`,
			badTypeJSONs: intBadTypes, wantTypeErr: "defaultLlmTokenQuota must be an integer",
			invalidCases: []invalidCase{
				{raw: `-5`, wantErr: "defaultLlmTokenQuota must be >= 0"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.DefaultLLMTokenQuota != 500000 {
					t.Fatalf("DefaultLLMTokenQuota = %d, want 500000", m.DefaultLLMTokenQuota)
				}
			},
		},
		{
			key: "maxRunningInstances", validJSON: `42`, altValidJSON: `100`,
			badTypeJSONs: intBadTypes, wantTypeErr: "maxRunningInstances must be an integer",
			invalidCases: []invalidCase{
				{raw: `-1`, wantErr: "maxRunningInstances must be between 0 (unlimited) and 10000"},
				{raw: `10001`, wantErr: "maxRunningInstances must be between 0 (unlimited) and 10000"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.MaxRunningInstances != 42 {
					t.Fatalf("MaxRunningInstances = %d, want 42", m.MaxRunningInstances)
				}
			},
		},
		{
			key: "maxImportArchiveBytes", validJSON: `10485760`, altValidJSON: `20971520`,
			badTypeJSONs: intBadTypes, wantTypeErr: "maxImportArchiveBytes must be an integer",
			invalidCases: []invalidCase{
				{raw: `1048575`, wantErr: "maxImportArchiveBytes must be at least 1 MiB"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.MaxImportArchiveBytes != 10485760 {
					t.Fatalf("MaxImportArchiveBytes = %d, want 10485760", m.MaxImportArchiveBytes)
				}
			},
		},
		{
			key: "outboundHttpProxy", validJSON: `" socks5h://proxy.internal:1080/ "`, altValidJSON: `"http://proxy2.internal:3128"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "outboundHttpProxy must be a string",
			invalidCases: []invalidCase{
				{raw: `"ftp://proxy.internal:21"`, wantErr: "outboundHttpProxy must be empty or a valid http/https/socks5 URL"},
				{raw: `"http://"`, wantErr: "outboundHttpProxy must be empty or a valid http/https/socks5 URL"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.OutboundHTTPProxy != "socks5h://proxy.internal:1080/" {
					t.Fatalf("OutboundHTTPProxy = %q, want socks5h://proxy.internal:1080/", m.OutboundHTTPProxy)
				}
			},
		},
		{
			key: "containerImage", validJSON: `" ghcr.io/example/guest:v3 "`, altValidJSON: `"ghcr.io/example/guest:v4"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "containerImage must be a string",
			invalidCases: []invalidCase{
				{raw: `"   "`, wantErr: "containerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
				{raw: `"--privileged"`, wantErr: "containerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
				{raw: `"img with space"`, wantErr: "containerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.ContainerImage != "ghcr.io/example/guest:v3" {
					t.Fatalf("ContainerImage = %q, want ghcr.io/example/guest:v3", m.ContainerImage)
				}
			},
		},
		{
			key: "cubeSandboxTemplateId", validJSON: `" tmpl-v2 "`, altValidJSON: `"tmpl-v3"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "cubeSandboxTemplateId must be a string",
			invalidCases: []invalidCase{
				{raw: `"-bad"`, wantErr: "cubeSandboxTemplateId must not start with '-' or contain whitespace"},
				{raw: `"bad template"`, wantErr: "cubeSandboxTemplateId must not start with '-' or contain whitespace"},
				{raw: `""`, wantErr: "cubeSandboxTemplateId must be non-empty when using cubesandbox driver", driver: "cubesandbox"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.CubeSandboxTemplateID != "tmpl-v2" {
					t.Fatalf("CubeSandboxTemplateID = %q, want tmpl-v2", m.CubeSandboxTemplateID)
				}
			},
		},
		{
			key: "llmProxyContainerHost", validJSON: `" proxy.host.internal "`, altValidJSON: `"llm.internal"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "llmProxyContainerHost must be a string",
			invalidCases: []invalidCase{
				{raw: `""`, wantErr: "llmProxyContainerHost must be a valid hostname without leading '-', scheme, or port"},
				{raw: `"-bad"`, wantErr: "llmProxyContainerHost must be a valid hostname without leading '-', scheme, or port"},
				{raw: `"http://host"`, wantErr: "llmProxyContainerHost must be a valid hostname without leading '-', scheme, or port"},
				{raw: `"host:8080"`, wantErr: "llmProxyContainerHost must be a valid hostname without leading '-', scheme, or port"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.LLMProxyContainerHost != "proxy.host.internal" {
					t.Fatalf("LLMProxyContainerHost = %q, want proxy.host.internal", m.LLMProxyContainerHost)
				}
			},
		},
		{
			key: "allowSelfRegistration", validJSON: `false`, altValidJSON: `true`,
			badTypeJSONs: boolBadTypes, wantTypeErr: "allowSelfRegistration must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if m.AllowSelfRegistration {
					t.Fatal("AllowSelfRegistration = true, want false")
				}
			},
		},
		{
			key: "workspaceShellEnabled", validJSON: `false`, altValidJSON: `true`,
			badTypeJSONs: boolBadTypes, wantTypeErr: "workspaceShellEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if m.WorkspaceShellEnabled {
					t.Fatal("WorkspaceShellEnabled = true, want false")
				}
			},
		},
		{
			key: "piRoamSharingEnabled", validJSON: `false`, altValidJSON: `true`,
			badTypeJSONs: boolBadTypes, wantTypeErr: "piRoamSharingEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if m.PiRoamSharingEnabled {
					t.Fatal("PiRoamSharingEnabled = true, want false")
				}
			},
		},
		{
			key: "allowUserLogs", validJSON: `false`, altValidJSON: `true`,
			badTypeJSONs: boolBadTypes, wantTypeErr: "allowUserLogs must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if m.AllowUserLogs {
					t.Fatal("AllowUserLogs = true, want false")
				}
			},
		},
		{
			key: "sessionTtl", validJSON: `"6h"`, altValidJSON: `"8h"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "sessionTtl must be a duration string",
			invalidCases: append(durInvalids("sessionTtl", "5m"), invalidCase{raw: `"4m"`, wantErr: "sessionTtl must be at least 5m"}),
			verifyMerged: func(t *testing.T, m Config) {
				if m.SessionTTL != 6*time.Hour {
					t.Fatalf("SessionTTL = %v, want 6h", m.SessionTTL)
				}
			},
		},
		{
			key: "rememberSessionTtl", validJSON: `"72h"`, altValidJSON: `"96h"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "rememberSessionTtl must be a duration string",
			invalidCases: append(durInvalids("rememberSessionTtl", "5m"), invalidCase{raw: `"4m"`, wantErr: "rememberSessionTtl must be at least 5m"}),
			verifyMerged: func(t *testing.T, m Config) {
				if m.RememberSessionTTL != 72*time.Hour {
					t.Fatalf("RememberSessionTTL = %v, want 72h", m.RememberSessionTTL)
				}
			},
		},
		{
			key: "oidcIssuer", validJSON: `" https://issuer.example.com "`, altValidJSON: `"https://issuer2.example.com"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "oidcIssuer must be a string",
			invalidCases: []invalidCase{
				{raw: `"https://bad issuer.example.com"`, wantErr: "oidcIssuer must not contain whitespace"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.OIDCIssuer != "https://issuer.example.com" {
					t.Fatalf("OIDCIssuer = %q, want https://issuer.example.com", m.OIDCIssuer)
				}
			},
		},
		{
			key: "oidcJwksUrl", validJSON: `" https://issuer.example.com/jwks.json "`, altValidJSON: `"https://issuer2.example.com/jwks.json"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "oidcJwksUrl must be a string",
			invalidCases: []invalidCase{
				{raw: `"ftp://issuer.example.com/jwks"`, wantErr: "oidcJwksUrl must be empty or a valid http:// or https:// URL"},
				{raw: `"https://"`, wantErr: "oidcJwksUrl must be empty or a valid http:// or https:// URL"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.OIDCJWKSURL != "https://issuer.example.com/jwks.json" {
					t.Fatalf("OIDCJWKSURL = %q, want https://issuer.example.com/jwks.json", m.OIDCJWKSURL)
				}
			},
		},
		{
			key: "upstreamLlmBaseUrl", validJSON: `" https://api.example.com/// "`, altValidJSON: `"https://api2.example.com"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "upstreamLlmBaseUrl must be a string",
			invalidCases: []invalidCase{
				{raw: `""`, wantErr: "upstreamLlmBaseUrl must be a valid http:// or https:// URL"},
				{raw: `"ftp://api.example.com"`, wantErr: "upstreamLlmBaseUrl must be a valid http:// or https:// URL"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.UpstreamLLMBaseURL != "https://api.example.com" {
					t.Fatalf("UpstreamLLMBaseURL = %q, want https://api.example.com", m.UpstreamLLMBaseURL)
				}
			},
		},
		{
			key: "piEnabled", validJSON: `true`, altValidJSON: `false`,
			badTypeJSONs: boolBadTypes, wantTypeErr: "piEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if !m.PiEnabled {
					t.Fatal("PiEnabled = false, want true")
				}
			},
		},
		{
			key: "piContainerImage", validJSON: `" localhost/dsh-cloud-pi:v2 "`, altValidJSON: `"localhost/dsh-cloud-pi:v3"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "piContainerImage must be a string",
			invalidCases: []invalidCase{
				{raw: `""`, wantErr: "piContainerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
				{raw: `"-bad"`, wantErr: "piContainerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
				{raw: `"bad image"`, wantErr: "piContainerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.PiContainerImage != "localhost/dsh-cloud-pi:v2" {
					t.Fatalf("PiContainerImage = %q, want localhost/dsh-cloud-pi:v2", m.PiContainerImage)
				}
			},
		},
		{
			key: "defaultWorkspace", validJSON: `" pi-web "`, altValidJSON: `"pi-roam"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "defaultWorkspace must be a string",
			invalidCases: []invalidCase{
				{raw: `""`, wantErr: "defaultWorkspace must be one of dsh, pi-web, pi-roam, or superagent"},
				{raw: `"invalid"`, wantErr: "defaultWorkspace must be one of dsh, pi-web, pi-roam, or superagent"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.DefaultWorkspace != "pi-web" {
					t.Fatalf("DefaultWorkspace = %q, want pi-web", m.DefaultWorkspace)
				}
			},
		},
		{
			key: "masterDeepSeekApiKey", validJSON: `"  sk-test-key-123  "`, altValidJSON: `"sk-alt-key-456"`,
			badTypeJSONs: strBadTypes, wantTypeErr: "masterDeepSeekApiKey must be a string",
			verifyMerged: func(t *testing.T, m Config) {
				if m.MasterDeepSeekAPIKey != "sk-test-key-123" {
					t.Fatalf("MasterDeepSeekAPIKey = %q, want sk-test-key-123", m.MasterDeepSeekAPIKey)
				}
			},
		},
		{
			key:          "llmProxyAllowAllPaths",
			validJSON:    `true`,
			altValidJSON: `false`,
			badTypeJSONs: []string{`"true"`, `1`},
			wantTypeErr:  "llmProxyAllowAllPaths must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if !m.LLMProxyAllowAllPaths {
					t.Fatalf("LLMProxyAllowAllPaths = false, want true")
				}
			},
		},
		{
			key:          "oidcAudience",
			validJSON:    `"  harness-cloud-web  "`,
			altValidJSON: `"other-aud"`,
			badTypeJSONs: []string{`123`, `true`},
			wantTypeErr:  "oidcAudience must be a string",
			invalidCases: []invalidCase{
				{raw: `"bad audience"`, wantErr: "oidcAudience must not contain whitespace"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.OIDCAudience != "harness-cloud-web" {
					t.Fatalf("OIDCAudience = %q, want harness-cloud-web", m.OIDCAudience)
				}
			},
		},
		{
			key:          "previewBaseDomain",
			validJSON:    `"preview.example.com"`,
			altValidJSON: `""`,
			badTypeJSONs: []string{`123`, `true`},
			wantTypeErr:  "previewBaseDomain must be a string",
			invalidCases: []invalidCase{
				{raw: `"https://preview.example.com"`, wantErr: "previewBaseDomain: must be a bare DNS domain without scheme, port, path, or wildcard"},
				{raw: `"*.preview.example.com"`, wantErr: "previewBaseDomain: must be a bare DNS domain without scheme, port, path, or wildcard"},
				{raw: `"127.0.0.1"`, wantErr: "previewBaseDomain: IP addresses cannot be used as a wildcard preview domain"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.PreviewBaseDomain != "preview.example.com" {
					t.Fatalf("PreviewBaseDomain = %q, want preview.example.com", m.PreviewBaseDomain)
				}
			},
		},
		{
			key:          "previewPathFallbackEnabled",
			validJSON:    `false`,
			altValidJSON: `true`,
			badTypeJSONs: []string{`"true"`, `1`},
			wantTypeErr:  "previewPathFallbackEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if m.PreviewPathFallbackEnabled {
					t.Fatalf("PreviewPathFallbackEnabled = true, want false")
				}
			},
		},
		{
			key:          "previewSharingEnabled",
			validJSON:    `true`,
			altValidJSON: `false`,
			badTypeJSONs: []string{`"true"`, `1`},
			wantTypeErr:  "previewSharingEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if !m.PreviewSharingEnabled {
					t.Fatalf("PreviewSharingEnabled = false, want true")
				}
			},
		},
		{
			key:          "maxWorkspaceUploadBytes",
			validJSON:    `134217728`,
			altValidJSON: `536870912`,
			badTypeJSONs: []string{`"256"`, `true`},
			wantTypeErr:  "maxWorkspaceUploadBytes must be an integer",
			invalidCases: []invalidCase{
				{raw: `1024`, wantErr: "maxWorkspaceUploadBytes must be between 1 MiB and 2 GiB"},
				{raw: `4294967296`, wantErr: "maxWorkspaceUploadBytes must be between 1 MiB and 2 GiB"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.MaxWorkspaceUploadBytes != 134217728 {
					t.Fatalf("MaxWorkspaceUploadBytes = %d, want 134217728", m.MaxWorkspaceUploadBytes)
				}
			},
		},
		{
			key:          "superAgentEnabled",
			validJSON:    `true`,
			altValidJSON: `false`,
			badTypeJSONs: []string{`"true"`, `1`},
			wantTypeErr:  "superAgentEnabled must be a boolean",
			verifyMerged: func(t *testing.T, m Config) {
				if !m.SuperAgentEnabled {
					t.Fatalf("SuperAgentEnabled = false, want true")
				}
			},
		},
		{
			key:          "superAgentContainerImage",
			validJSON:    `"localhost/harness-cloud-superagent:v2"`,
			altValidJSON: `"localhost/harness-cloud-superagent:v3"`,
			badTypeJSONs: []string{`123`, `true`},
			wantTypeErr:  "superAgentContainerImage must be a string",
			invalidCases: []invalidCase{
				{raw: `""`, wantErr: "superAgentContainerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
				{raw: `"-bad"`, wantErr: "superAgentContainerImage must be a non-empty OCI image reference without leading '-' or whitespace"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.SuperAgentContainerImage != "localhost/harness-cloud-superagent:v2" {
					t.Fatalf("SuperAgentContainerImage = %q", m.SuperAgentContainerImage)
				}
			},
		},
		{
			key:          "superAgentCpuMilli",
			validJSON:    `4000`,
			altValidJSON: `0`,
			badTypeJSONs: []string{`"4000"`, `true`},
			wantTypeErr:  "superAgentCpuMilli must be an integer",
			invalidCases: []invalidCase{
				{raw: `50`, wantErr: "superAgentCpuMilli must be 0 (inherit) or between 100 and 256000 (0.1–256 vCPU)"},
				{raw: `500000`, wantErr: "superAgentCpuMilli must be 0 (inherit) or between 100 and 256000 (0.1–256 vCPU)"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.SuperAgentCPUMilli != 4000 {
					t.Fatalf("SuperAgentCPUMilli = %d, want 4000", m.SuperAgentCPUMilli)
				}
			},
		},
		{
			key:          "superAgentMemoryBytes",
			validJSON:    `4294967296`,
			altValidJSON: `0`,
			badTypeJSONs: []string{`"4GiB"`, `true`},
			wantTypeErr:  "superAgentMemoryBytes must be an integer",
			invalidCases: []invalidCase{
				{raw: `1024`, wantErr: "superAgentMemoryBytes must be 0 (inherit) or at least 64 MiB"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.SuperAgentMemoryBytes != 4294967296 {
					t.Fatalf("SuperAgentMemoryBytes = %d, want 4294967296", m.SuperAgentMemoryBytes)
				}
			},
		},
		{
			key:          "superAgentMaxKeepAlive",
			validJSON:    `10`,
			altValidJSON: `0`,
			badTypeJSONs: []string{`"10"`, `true`},
			wantTypeErr:  "superAgentMaxKeepAlive must be an integer",
			invalidCases: []invalidCase{
				{raw: `-1`, wantErr: "superAgentMaxKeepAlive must be between 0 (unlimited) and 10000"},
				{raw: `20000`, wantErr: "superAgentMaxKeepAlive must be between 0 (unlimited) and 10000"},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.SuperAgentMaxKeepAlive != 10 {
					t.Fatalf("SuperAgentMaxKeepAlive = %d, want 10", m.SuperAgentMaxKeepAlive)
				}
			},
		},
		{
			key:          "superAgentWebhookMinAwake",
			validJSON:    `"8m"`,
			altValidJSON: `"2m"`,
			badTypeJSONs: []string{`300`, `true`},
			wantTypeErr:  "superAgentWebhookMinAwake must be a duration string",
			invalidCases: []invalidCase{
				{raw: `"5s"`, wantErr: "superAgentWebhookMinAwake must be at least 10s"},
				{raw: `"notaduration"`, wantErr: `superAgentWebhookMinAwake invalid duration "notaduration": time: invalid duration "notaduration"`},
			},
			verifyMerged: func(t *testing.T, m Config) {
				if m.SuperAgentWebhookMinAwake != 8*time.Minute {
					t.Fatalf("SuperAgentWebhookMinAwake = %v, want 8m", m.SuperAgentWebhookMinAwake)
				}
			},
		},
	}

	// 1. Field-count & metadata sync guard.
	if got := reflect.TypeOf(DynamicOverrides{}).NumField(); got != 43 {
		t.Fatalf("DynamicOverrides field count = %d, want 43", got)
	}
	if len(specs) != 43 {
		t.Fatalf("contract spec count = %d, want 43", len(specs))
	}
	emptyMap := (DynamicOverrides{}).OverriddenMap()
	if len(emptyMap) != 43 {
		t.Fatalf("OverriddenMap() length = %d, want 43", len(emptyMap))
	}
	seenKeys := make(map[string]bool, len(specs))
	for _, sp := range specs {
		if seenKeys[sp.key] {
			t.Fatalf("duplicate key in specs: %q", sp.key)
		}
		seenKeys[sp.key] = true
		if overridden, ok := emptyMap[sp.key]; !ok || overridden {
			t.Fatalf("empty OverriddenMap()[%q] = (%v, %v), want (false, true)", sp.key, overridden, ok)
		}
	}

	base := Default()
	base.DataDir = t.TempDir()
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate: %v", err)
	}

	// 2. Per-field contract loop across all 27 fields.
	for _, sp := range specs {
		t.Run(sp.key, func(t *testing.T) {
			var o DynamicOverrides
			if err := o.SetFieldJSON(sp.key, []byte(sp.validJSON)); err != nil {
				t.Fatalf("SetFieldJSON(%q, %s): %v", sp.key, sp.validJSON, err)
			}
			if !o.OverriddenMap()[sp.key] || o.Count() != 1 {
				t.Fatalf("after SetFieldJSON(%q): overridden=%v count=%d", sp.key, o.OverriddenMap()[sp.key], o.Count())
			}

			// Type-error rejection and atomicity (existing field must not be clobbered).
			for _, bad := range sp.badTypeJSONs {
				err := o.SetFieldJSON(sp.key, []byte(bad))
				if err == nil || err.Error() != sp.wantTypeErr {
					t.Fatalf("SetFieldJSON(%q, %q) err = %v, want %q", sp.key, bad, err, sp.wantTypeErr)
				}
			}
			_, mergedAfterErr, err := MergeAndValidate(base, o)
			if err != nil {
				t.Fatalf("MergeAndValidate after bad types: %v", err)
			}
			sp.verifyMerged(t, mergedAfterErr)

			// Clone deep-copy isolation.
			cloned := o.Clone()
			if err := cloned.SetFieldJSON(sp.key, []byte(sp.altValidJSON)); err != nil {
				t.Fatalf("clone SetFieldJSON alt: %v", err)
			}
			_, mergedOrig, err := MergeAndValidate(base, o)
			if err != nil {
				t.Fatalf("MergeAndValidate orig after clone mutate: %v", err)
			}
			sp.verifyMerged(t, mergedOrig)
			if !cloned.ClearField(sp.key) || cloned.Count() != 0 {
				t.Fatalf("clone ClearField(%q) failed", sp.key)
			}
			if !o.OverriddenMap()[sp.key] || o.Count() != 1 {
				t.Fatalf("orig mutated after clone ClearField(%q)", sp.key)
			}

			// JSON null with whitespace clears the field.
			if err := o.SetFieldJSON(sp.key, []byte("  null \n")); err != nil {
				t.Fatalf("SetFieldJSON(%q, null): %v", sp.key, err)
			}
			if o.OverriddenMap()[sp.key] || o.Count() != 0 {
				t.Fatalf("after null SetFieldJSON(%q): overridden=%v count=%d", sp.key, o.OverriddenMap()[sp.key], o.Count())
			}

			// ClearField resets back to nil.
			if err := o.SetFieldJSON(sp.key, []byte(sp.validJSON)); err != nil {
				t.Fatalf("re-set %q: %v", sp.key, err)
			}
			if !o.ClearField(sp.key) || o.OverriddenMap()[sp.key] || o.Count() != 0 {
				t.Fatalf("ClearField(%q) did not clear field", sp.key)
			}

			// MergeAndValidate invalid bounds & rules.
			for _, inv := range sp.invalidCases {
				var badO DynamicOverrides
				if err := badO.SetFieldJSON(sp.key, []byte(inv.raw)); err != nil {
					t.Fatalf("SetFieldJSON(%q, %s) unexpected decode error: %v", sp.key, inv.raw, err)
				}
				b := base
				if inv.driver != "" {
					b.Driver = inv.driver
				}
				_, _, err := MergeAndValidate(b, badO)
				if err == nil {
					t.Fatalf("MergeAndValidate(%q=%s) succeeded, want error %q", sp.key, inv.raw, inv.wantErr)
				}
				if inv.contains {
					if !strings.Contains(err.Error(), inv.wantErr) {
						t.Fatalf("MergeAndValidate(%q=%s) err = %q, want substring %q", sp.key, inv.raw, err.Error(), inv.wantErr)
					}
				} else if err.Error() != inv.wantErr {
					t.Fatalf("MergeAndValidate(%q=%s) err = %q, want exact %q", sp.key, inv.raw, err.Error(), inv.wantErr)
				}
			}
		})
	}

	// 3. Cross-field & boundary checks.
	t.Run("cross_field_and_boundaries", func(t *testing.T) {
		var o DynamicOverrides
		// Override only rememberSessionTtl below base.SessionTTL (24h).
		if err := o.SetFieldJSON("rememberSessionTtl", []byte(`"1h"`)); err != nil {
			t.Fatalf("set rememberSessionTtl: %v", err)
		}
		if _, _, err := MergeAndValidate(base, o); err == nil || err.Error() != "rememberSessionTtl must be >= sessionTtl" {
			t.Fatalf("want exact cross-field error, got %v", err)
		}
		// Override both: sessionTtl=48h, rememberSessionTtl=24h.
		if err := o.SetFieldJSON("sessionTtl", []byte(`"48h"`)); err != nil {
			t.Fatalf("set sessionTtl: %v", err)
		}
		if err := o.SetFieldJSON("rememberSessionTtl", []byte(`"24h"`)); err != nil {
			t.Fatalf("set rememberSessionTtl: %v", err)
		}
		if _, _, err := MergeAndValidate(base, o); err == nil || err.Error() != "rememberSessionTtl must be >= sessionTtl" {
			t.Fatalf("want exact cross-field error when both overridden, got %v", err)
		}

		// nodeMaxOldSpacePercent boundary values 0, 10, 90 succeed.
		for _, raw := range []string{`0`, `10`, `90`} {
			var po DynamicOverrides
			if err := po.SetFieldJSON("nodeMaxOldSpacePercent", []byte(raw)); err != nil {
				t.Fatalf("set pct %s: %v", raw, err)
			}
			if _, _, err := MergeAndValidate(base, po); err != nil {
				t.Fatalf("pct %s should succeed: %v", raw, err)
			}
		}

		// Explicit empty string overrides remain overridden=true for nullable string fields.
		for _, k := range []string{"outboundHttpProxy", "cubeSandboxTemplateId", "oidcIssuer", "oidcJwksUrl", "masterDeepSeekApiKey"} {
			var eo DynamicOverrides
			if err := eo.SetFieldJSON(k, []byte(`""`)); err != nil {
				t.Fatalf("set empty %q: %v", k, err)
			}
			if !eo.OverriddenMap()[k] {
				t.Fatalf("expected OverriddenMap()[%q] == true for empty string override", k)
			}
			if _, _, err := MergeAndValidate(base, eo); err != nil {
				t.Fatalf("empty override for %q on podman driver should succeed: %v", k, err)
			}
		}
	})

	// 4. All-27-fields simultaneous persistence, round-trip & full Clone isolation.
	t.Run("all_27_persistence_and_clone", func(t *testing.T) {
		var all DynamicOverrides
		for _, sp := range specs {
			if err := all.SetFieldJSON(sp.key, []byte(sp.validJSON)); err != nil {
				t.Fatalf("set %q: %v", sp.key, err)
			}
		}
		if all.Count() != 43 {
			t.Fatalf("Count() = %d, want 43", all.Count())
		}
		for k, v := range all.OverriddenMap() {
			if !v {
				t.Fatalf("OverriddenMap()[%q] = false, want true", k)
			}
		}

		clonedAll := all.Clone()
		for _, sp := range specs {
			if err := clonedAll.SetFieldJSON(sp.key, []byte(sp.altValidJSON)); err != nil {
				t.Fatalf("mutate clone %q: %v", sp.key, err)
			}
		}

		rs, err := NewRuntimeStore(base)
		if err != nil {
			t.Fatalf("NewRuntimeStore: %v", err)
		}
		if _, err := rs.Apply(all); err != nil {
			t.Fatalf("Apply(all): %v", err)
		}

		info, err := os.Stat(filepath.Join(base.DataDir, RuntimeConfigFilename))
		if err != nil {
			t.Fatalf("stat runtime-config.json: %v", err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("file perms = %o, want 0600", info.Mode().Perm())
		}

		reopened, err := NewRuntimeStore(base)
		if err != nil {
			t.Fatalf("reopen NewRuntimeStore: %v", err)
		}
		snap := reopened.Snapshot()
		if snap.Overrides.Count() != 43 {
			t.Fatalf("reopened Count() = %d, want 43", snap.Overrides.Count())
		}
		for _, sp := range specs {
			sp.verifyMerged(t, snap.Effective)
		}
	})

	// 5. Unknown field, nil receiver, legacy allowDevLogin & trailing-token rejection.
	t.Run("unknown_nil_legacy_and_trailing_tokens", func(t *testing.T) {
		var o DynamicOverrides
		for _, raw := range []string{`"x"`, `null`} {
			err := o.SetFieldJSON("unknownField", []byte(raw))
			if err == nil || err.Error() != `unknown dynamic config field "unknownField"` {
				t.Fatalf("SetFieldJSON(unknownField, %s) err = %v", raw, err)
			}
		}
		if o.ClearField("unknownField") {
			t.Fatal("ClearField(unknownField) = true, want false")
		}

		var nilOverrides *DynamicOverrides
		if nilOverrides.ClearField("idleTimeout") {
			t.Fatal("nil ClearField = true, want false")
		}
		if err := nilOverrides.SetFieldJSON("idleTimeout", []byte(`"10m"`)); err == nil {
			t.Fatal("nil SetFieldJSON succeeded, want error")
		}

		rs, err := NewRuntimeStore(base)
		if err != nil {
			t.Fatalf("NewRuntimeStore: %v", err)
		}
		filePath := rs.FilePath()

		if err := os.WriteFile(filePath, []byte(`{"idleTimeout":"15m","allowDevLogin":true}`), 0o600); err != nil {
			t.Fatalf("write legacy json: %v", err)
		}
		cfg, err := rs.ReloadFromDisk()
		if err != nil || cfg.IdleTimeout != 15*time.Minute {
			t.Fatalf("legacy allowDevLogin reload failed: cfg=%v err=%v", cfg.IdleTimeout, err)
		}

		if err := os.WriteFile(filePath, []byte(`{"idleTimeout":"15m","allowDevLogin":true} {"extra":1}`), 0o600); err != nil {
			t.Fatalf("write trailing json: %v", err)
		}
		if _, err := rs.ReloadFromDisk(); err == nil {
			t.Fatal("expected ReloadFromDisk to reject trailing JSON tokens")
		}

		if err := os.WriteFile(filePath, []byte(`{"notARealKey":1}`), 0o600); err != nil {
			t.Fatalf("write unknown key json: %v", err)
		}
		if _, err := rs.ReloadFromDisk(); err == nil {
			t.Fatal("expected ReloadFromDisk to reject unknown JSON keys")
		}

		// B1-16: top-level null and case-mismatched keys must be rejected consistently with SetFieldJSON.
		if err := os.WriteFile(filePath, []byte(`null`), 0o600); err != nil {
			t.Fatalf("write null json: %v", err)
		}
		if _, err := rs.ReloadFromDisk(); err == nil {
			t.Fatal("expected ReloadFromDisk to reject top-level null")
		}

		if err := os.WriteFile(filePath, []byte(`{"IDLETIMEOUT":"42m"}`), 0o600); err != nil {
			t.Fatalf("write case-mismatched json: %v", err)
		}
		if _, err := rs.ReloadFromDisk(); err == nil {
			t.Fatal("expected ReloadFromDisk to reject case-mismatched key IDLETIMEOUT")
		}

		// B1-15: URL validators must reject empty-hostname URLs like http://:8080 and https://:443/jwks.
		for field, badURL := range map[string]string{
			"outboundHttpProxy":  `"http://:8080"`,
			"oidcJwksUrl":        `"https://:443/jwks"`,
			"upstreamLlmBaseUrl": `"http://:18091/v1"`,
		} {
			var ov DynamicOverrides
			if err := ov.SetFieldJSON(field, []byte(badURL)); err != nil {
				t.Fatalf("SetFieldJSON(%s): %v", field, err)
			}
			if _, _, err := MergeAndValidate(base, ov); err == nil {
				t.Fatalf("expected MergeAndValidate to reject empty-hostname URL %s for %s", badURL, field)
			}
		}
	})
}
