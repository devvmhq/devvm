package platform

import (
	"context"
	"os/exec"
)

type cleanupKey struct{}

// AsCleanup returns ctx for a cleanup: the UI gives each one such a
// context, so the commands it runs keep going through a Ctrl+C
// (KeepInCleanup).
func AsCleanup(ctx context.Context) context.Context {
	return context.WithValue(ctx, cleanupKey{}, true)
}

// KeepInCleanup has cmd, a command not started yet, run in a process group
// of its own when ctx is a cleanup's (AsCleanup): a Ctrl+C in the terminal
// reaches every process in devvm's, and devvm ignores it then, while the
// command would end part-way. Whatever makes a command that a cleanup can
// run calls it.
func KeepInCleanup(ctx context.Context, cmd *exec.Cmd) {
	if in, _ := ctx.Value(cleanupKey{}).(bool); in {
		ownGroup(cmd)
	}
}
