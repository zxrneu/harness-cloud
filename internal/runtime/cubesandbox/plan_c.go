package cubesandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

const (
	FreezeModePlanA = "plan-a"
	FreezeModePlanC = "plan-c"
)

func (d *Driver) isPlanC() bool {
	return strings.EqualFold(strings.TrimSpace(d.cfg.FreezeMode), FreezeModePlanC)
}

func (d *Driver) stalePauseMaxAge() time.Duration {
	if d.cfg.StalePauseMaxAge > 0 {
		return d.cfg.StalePauseMaxAge
	}
	return 2 * time.Hour
}

// lockTenant serializes lifecycle mutations (Start, Stop, DeleteVolume, DemoteStaleFrozenSnapshots)
// for a single tenant while allowing unrelated tenants to proceed concurrently.
func (d *Driver) lockTenant(tenantID string) func() {
	key := strings.TrimSpace(tenantID)
	d.mu.Lock()
	if d.tenantLocks == nil {
		d.tenantLocks = make(map[string]*sync.Mutex)
	}
	tmu, ok := d.tenantLocks[key]
	if !ok {
		tmu = &sync.Mutex{}
		d.tenantLocks[key] = tmu
	}
	d.mu.Unlock()

	tmu.Lock()
	return tmu.Unlock
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func hashFileContents(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", nil
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return "", err
	}
	return hashBytes(raw), nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// computeBootFingerprint hashes every environment variable and runtime secret/template parameter
// that affects a launched guest DSH process so Plan C+ hot resume falls back to a clean Plan A
// relaunch whenever any boot-time configuration changes.
func computeBootFingerprint(spec runtime.StartSpec, domain, upstreamHost string, hasLLMPatch bool) string {
	envs := buildGuestEnvs(spec, domain, upstreamHost, hasLLMPatch)
	keys := make([]string, 0, len(envs))
	for k := range envs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	writeField := func(label, val string) {
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(val))
		_, _ = h.Write([]byte{0})
	}
	writeField("gateway_secret", spec.GatewaySecret)
	writeField("cube_template_id", strings.TrimSpace(spec.CubeTemplateID))
	for _, k := range keys {
		writeField("env:"+k, envs[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func buildPlanCLivenessCheckCmd(expectedStartTime string) string {
	startCheck := ""
	if isAllDigits(expectedStartTime) {
		startCheck = fmt.Sprintf(`
  st=$(printf '%%s\n' "$after" | awk '{print $20}')
  [ "$st" = "%s" ] || exit 1`, expectedStartTime)
	}
	return fmt.Sprintf(`set -u
if [ -f %s ] && [ ! -L %s ]; then
  pid=$(cat %s 2>/dev/null || true)
  case "$pid" in ''|*[!0-9]*) exit 1 ;; esac
  [ "$pid" -gt 1 ] || exit 1
  kill -0 "$pid" 2>/dev/null || exit 1
  stat_line=$(cat "/proc/$pid/stat" 2>/dev/null || true)
  [ -n "$stat_line" ] || exit 1
  after=${stat_line##*) }
  proc_state=${after%%%% *}
  [ "$proc_state" != "Z" ] || exit 1
  proc_uid=$(awk '$1=="Uid:" {print $2; exit}' "/proc/$pid/status" 2>/dev/null || true)
  [ "$proc_uid" = "1000" ] || exit 1
  cmd_line=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || true)
  case "$cmd_line" in *dsh*|*node*) ;; *) exit 1 ;; esac%s
  echo ALIVE
fi`, guestPIDPath, guestPIDPath, guestPIDPath, startCheck)
}

// tryHotResumePlanC attempts a sub-second Plan C+ Resume of a hot-frozen DSH process when the LLM patch hash,
// boot environment fingerprint, and guest DSH process identity are unchanged inside the resumed MicroVM.
// Returns (handle, true, nil) on fast hit, or (nil, false, nil) to fall back cleanly to Plan A cold DSH restart.
func (d *Driver) tryHotResumePlanC(ctx context.Context, st *TenantState, spec runtime.StartSpec) (*runtime.InstanceHandle, bool, error) {
	if !d.isPlanC() || !st.FrozenDSH {
		return nil, false, nil
	}
	desiredPatchHash, hashErr := hashFileContents(spec.LLMPatchFile)
	if hashErr != nil {
		// Fail closed on read error rather than comparing empty hashes.
		return nil, false, nil
	}
	if desiredPatchHash != st.CachedLLMPatchHash {
		return nil, false, nil
	}

	domain := d.effectiveDomain(st.Domain)
	upstreamHost := fmt.Sprintf("%d-%s.%s", guestPort, st.SandboxID, domain)
	hasLLMPatch := strings.TrimSpace(spec.LLMPatchFile) != ""
	desiredBootFP := computeBootFingerprint(spec, domain, upstreamHost, hasLLMPatch)
	if st.CachedBootFingerprint == "" || desiredBootFP != st.CachedBootFingerprint {
		return nil, false, nil
	}

	// Verify the frozen DSH process is still alive, non-zombie, owned by uid 1000, and matches the recorded
	// start time / command line before bypassing boot (guards against PID reuse).
	checkCmd := buildPlanCLivenessCheckCmd(st.GuestPIDStartTime)
	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", checkCmd},
		User: "root",
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "ALIVE") {
		return nil, false, nil
	}

	st.FrozenDSH = false
	st.PausedAt = time.Time{}
	_ = d.state.Save(*st)

	d.startKeepalive(spec.TenantID, st.SandboxID)
	return d.buildGuestHandle(st.SandboxID, upstreamHost), true, nil
}

// DemoteStaleFrozenSnapshots scans paused Plan C+ tenant states older than StalePauseMaxAge and converts them
// to thin Plan A snapshots (resuming briefly, gracefully stopping dsh to free Node.js heap pages, and re-pausing).
func (d *Driver) DemoteStaleFrozenSnapshots(ctx context.Context, now time.Time) (demoted int, err error) {
	if !d.isPlanC() {
		return 0, nil
	}
	entries, rErr := os.ReadDir(d.state.dir)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return 0, nil
		}
		return 0, rErr
	}
	maxAge := d.stalePauseMaxAge()
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		tenantID := strings.TrimSuffix(de.Name(), ".json")
		if d.demoteOneStaleTenant(ctx, tenantID, now, maxAge) {
			demoted++
		}
	}
	return demoted, nil
}

func (d *Driver) demoteOneStaleTenant(ctx context.Context, tenantID string, now time.Time, maxAge time.Duration) bool {
	unlock := d.lockTenant(tenantID)
	defer unlock()

	st, ok, gErr := d.state.Get(tenantID)
	if gErr != nil || !ok || !st.FrozenDSH || st.PausedAt.IsZero() {
		return false
	}
	if now.Sub(st.PausedAt) < maxAge {
		return false
	}
	if _, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds()); rErr != nil {
		return false
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	wErr := d.envd.WaitReady(waitCtx, st.SandboxID, st.Domain, st.EnvdAccessToken)
	waitCancel()

	var stopErr error
	if wErr == nil {
		stopErr = d.stopGuestDSH(ctx, st, 3*time.Second)
	}
	if pErr := d.api.PauseSandbox(ctx, st.SandboxID); pErr != nil {
		return false
	}
	// Only clear FrozenDSH when guest envd became ready AND stopGuestDSH succeeded; otherwise keep
	// FrozenDSH=true so a subsequent sweep can retry demotion instead of silently mislabeling the snapshot.
	if wErr != nil || stopErr != nil {
		return false
	}
	st.FrozenDSH = false
	_ = d.state.Save(st)
	return true
}
