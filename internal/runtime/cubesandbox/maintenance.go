package cubesandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

// ComputeDiskUsage reports live /home/harness + /workspace disk consumption when running, or the cached pre-pause value when paused.
func (d *Driver) ComputeDiskUsage(ctx context.Context, tenantID string) (runtime.DiskUsage, error) {
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return runtime.DiskUsage{}, err
	}
	if !ok || st.SandboxID == "" {
		return runtime.DiskUsage{Exists: false}, nil
	}

	info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
	if errors.Is(getErr, ErrNotFound) {
		return runtime.DiskUsage{Exists: false}, nil
	}
	if getErr == nil && strings.EqualFold(info.State, "running") {
		backfillStateFromInfo(&st, info)
		usage, mErr := d.measureLiveDiskUsage(ctx, st)
		if mErr != nil {
			return runtime.DiskUsage{}, mErr
		}
		d.saveDiskUsageCache(&st, usage)
		return usage, nil
	}

	if st.LastDiskUsage != nil {
		return runtime.DiskUsage{
			UsedBytes: st.LastDiskUsage.UsedBytes,
			FileCount: st.LastDiskUsage.FileCount,
			Exists:    st.LastDiskUsage.Exists,
		}, nil
	}
	// Sandbox exists (paused) but no cached measurement yet.
	return runtime.DiskUsage{Exists: true}, nil
}

// ExportDshHome temporarily resumes the quiesced sandbox (without launching dsh), archives /home/harness/.dsh
// excluding cache/ and node_modules/, streams it via envd GET /files, and pauses the sandbox again.
func (d *Driver) ExportDshHome(ctx context.Context, tenantID string, dst io.Writer) error {
	st, cleanup, err := d.withMaintenanceSandbox(ctx, tenantID, false)
	if err != nil {
		return err
	}
	defer cleanup()

	if st.SandboxID == "" {
		// Tenant has never booted; emit an empty valid tar.gz archive.
		return runtime.WriteEmptyTarGz(dst)
	}

	const tmpArchive = "/tmp/dsh-home-export.tar.gz"
	// Export only regular files and directories (skipping symlinks, sockets, FIFOs, cache/, and node_modules/)
	// so the archive matches portal's local exporter and round-trips cleanly through ImportDshHome.
	exportScript := fmt.Sprintf(`set -eu
mkdir -p /home/harness/.dsh
rm -f %s
cd /home/harness/.dsh
LIST=$(mktemp /tmp/dsh-export-list-XXXXXX)
trap 'rm -f "$LIST"' EXIT
find . \
  \( -path './cache' -o -path './cache/*' -o -name 'node_modules' \) -prune \
  -o \( -type f -o -type d \) ! -path '.' -print > "$LIST"
if [ -s "$LIST" ]; then
  tar -czf %s --no-recursion -T "$LIST"
else
  tar -czf %s -T /dev/null
fi
`, tmpArchive, tmpArchive, tmpArchive)

	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", exportScript},
		User: guestUser,
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: export .dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = d.envd.RunCommand(cleanCtx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "rm -f " + tmpArchive},
			User: guestUser,
		})
	}()

	return d.envd.ReadFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, tmpArchive, dst)
}

// ImportDshHome validates the incoming Desktop-compatible .dsh tar.gz archive on the control plane,
// uploads it to the quiesced sandbox via envd, atomically swaps /home/harness/.dsh, and re-pauses the sandbox.
func (d *Driver) ImportDshHome(ctx context.Context, tenantID string, src io.Reader, maxUncompressedBytes int64) error {
	verifiedArchive, err := runtime.ValidateAndBufferTarGz(src, maxUncompressedBytes)
	if err != nil {
		return err
	}

	st, cleanup, err := d.withMaintenanceSandbox(ctx, tenantID, true)
	if err != nil {
		return err
	}
	defer cleanup()

	const tmpArchive = "/tmp/dsh-home-import.tar.gz"
	if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, tmpArchive, verifiedArchive); err != nil {
		return fmt.Errorf("cubesandbox: upload import archive: %w", err)
	}

	importScript := fmt.Sprintf(`set -eu
umask 077
STAGE=$(mktemp -d /home/harness/.dsh-import-XXXXXX)
cleanup() { rm -rf "$STAGE" %s; }
trap cleanup EXIT
tar --no-same-owner --no-same-permissions -xzf %s -C "$STAGE"
chmod 0700 "$STAGE"
BACKUP="/home/harness/.dsh.bak.$$"
HAD_BACKUP=0
if [ -d /home/harness/.dsh ]; then
  mv /home/harness/.dsh "$BACKUP"
  HAD_BACKUP=1
fi
if ! mv "$STAGE" /home/harness/.dsh; then
  if [ "$HAD_BACKUP" = "1" ]; then
    mv "$BACKUP" /home/harness/.dsh || true
  fi
  exit 1
fi
rm -rf "$BACKUP"
`, tmpArchive, tmpArchive)

	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", importScript},
		User: guestUser,
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: apply imported .dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}

	if usage, uErr := d.measureLiveDiskUsage(ctx, st); uErr == nil {
		d.saveDiskUsageCache(&st, usage)
	}
	return nil
}

func (d *Driver) withMaintenanceSandbox(ctx context.Context, tenantID string, createIfMissing bool) (TenantState, func(), error) {
	noop := func() {}
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return TenantState{}, noop, err
	}
	if !ok || st.SandboxID == "" {
		if !createIfMissing {
			return TenantState{}, noop, nil
		}
		tplID := d.fallbackTemplateID()
		if tplID == "" {
			return TenantState{}, noop, errors.New("cubesandbox: template ID is required to initialize tenant volume")
		}
		st, err = d.ensureSandboxRunning(ctx, tenantID, tplID, d.defaultNetworkConfig())
		if err != nil {
			return TenantState{}, noop, err
		}
	} else {
		info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
		if errors.Is(getErr, ErrNotFound) {
			if !createIfMissing {
				return TenantState{}, noop, nil
			}
			tplID := d.fallbackTemplateID()
			if tplID == "" {
				tplID = strings.TrimSpace(st.TemplateID)
			}
			if tplID == "" {
				return TenantState{}, noop, errors.New("cubesandbox: template ID is required to initialize tenant volume")
			}
			st, err = d.ensureSandboxRunning(ctx, tenantID, tplID, d.defaultNetworkConfig())
			if err != nil {
				return TenantState{}, noop, err
			}
		} else if getErr != nil {
			return TenantState{}, noop, getErr
		} else {
			prevDomain, prevToken := st.Domain, st.EnvdAccessToken
			syncStateFromInfo(&st, info)
			synced := st.Domain != prevDomain || st.EnvdAccessToken != prevToken
			if strings.EqualFold(info.State, "paused") {
				resumed, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds())
				if rErr != nil {
					return TenantState{}, noop, fmt.Errorf("cubesandbox: resume for maintenance: %w", rErr)
				}
				syncStateFromInfo(&st, resumed)
				_ = d.state.Save(st)
			} else if synced {
				_ = d.state.Save(st)
			}
		}
	}

	if err := d.envd.WaitReady(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken); err != nil {
		pauseCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = d.api.PauseSandbox(pauseCtx, st.SandboxID)
		cancel()
		return TenantState{}, noop, err
	}

	cleanup := func() {
		pauseCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = d.api.PauseSandbox(pauseCtx, st.SandboxID)
	}
	return st, cleanup, nil
}

func (d *Driver) measureLiveDiskUsage(ctx context.Context, st TenantState) (runtime.DiskUsage, error) {
	script := `EXISTS=0
BYTES=0
FILES=0
for DIR in /home/harness /workspace; do
  if [ -d "$DIR" ]; then
    EXISTS=1
    B=$(du -sb "$DIR" 2>/dev/null | awk '{print $1}')
    F=$(find "$DIR" -type f 2>/dev/null | wc -l)
    BYTES=$((BYTES + ${B:-0}))
    FILES=$((FILES + ${F:-0}))
  fi
done
echo "${EXISTS} ${BYTES} ${FILES}"
`
	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", script},
		User: guestUser,
	})
	if err != nil {
		return runtime.DiskUsage{}, fmt.Errorf("cubesandbox: measure disk usage: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) < 3 {
		return runtime.DiskUsage{Exists: true}, nil
	}
	exists := fields[0] == "1"
	used, _ := strconv.ParseInt(fields[1], 10, 64)
	files, _ := strconv.Atoi(fields[2])
	return runtime.DiskUsage{
		UsedBytes: used,
		FileCount: files,
		Exists:    exists,
	}, nil
}

func (d *Driver) saveDiskUsageCache(st *TenantState, usage runtime.DiskUsage) {
	st.LastDiskUsage = &DiskUsageCache{
		UsedBytes:  usage.UsedBytes,
		FileCount:  usage.FileCount,
		Exists:     usage.Exists,
		RecordedAt: time.Now().UTC(),
	}
	_ = d.state.Save(*st)
}
