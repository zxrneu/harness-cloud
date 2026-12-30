package sandboxbroker

import (
	"context"
	"os/exec"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

func newMockExecCmd(ctx context.Context, name string, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

func DefaultSaveOpts() runtime.SaveFileOptions {
	return runtime.SaveFileOptions{
		Conflict: runtime.ConflictOverwrite,
	}
}
