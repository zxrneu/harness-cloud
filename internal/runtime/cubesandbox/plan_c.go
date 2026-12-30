package cubesandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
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

func hashFileContents(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// tryHotResumePlanC attempts a sub-second Plan C+ Resume of a hot-frozen DSH process when the LLM patch hash
// is unchanged and the guest DSH PID is still alive inside the resumed MicroVM. Returns (handle, true, nil) on
// fast hit, or (nil, false, nil) to fall back cleanly to Plan A cold DSH restart.
func (d *Driver) tryHotResumePlanC(ctx context.Context, st *TenantState, spec runtime.StartSpec) (*runtime.InstanceHandle, bool, error) {
	if !d.isPlanC() || !st.FrozenDSH {
		return nil, false, nil
	}
	desiredPatchHash := hashFileContents(spec.LLMPatchFile)
	if desiredPatchHash != st.CachedLLMPatchHash {
		return nil, false, nil
	}
	// Verify the frozen DSH process is still alive inside the resumed MicroVM before bypassing boot.
	checkCmd := fmt.Sprintf("if [ -f %s ]; then pid=$(cat %s); kill -0 \"$pid\" 2>/dev/null && echo ALIVE; fi", guestPIDPath, guestPIDPath)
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

	domain := d.effectiveDomain(st.Domain)
	upstreamHost := fmt.Sprintf("%d-%s.%s", guestPort, st.SandboxID, domain)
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
		st, ok, gErr := d.state.Get(tenantID)
		if gErr != nil || !ok || !st.FrozenDSH || st.PausedAt.IsZero() {
			continue
		}
		if now.Sub(st.PausedAt) < maxAge {
			continue
		}
		if _, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds()); rErr != nil {
			continue
		}
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		wErr := d.envd.WaitReady(waitCtx, st.SandboxID, st.Domain, st.EnvdAccessToken)
		waitCancel()
		if wErr == nil {
			_ = d.stopGuestDSH(ctx, st, 3*time.Second)
		}
		if pErr := d.api.PauseSandbox(ctx, st.SandboxID); pErr != nil {
			continue
		}
		st.FrozenDSH = false
		_ = d.state.Save(st)
		demoted++
	}
	return demoted, nil
}
