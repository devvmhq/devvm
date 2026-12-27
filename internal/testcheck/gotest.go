package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// assetsDir is the package whose tests run without the race detector, as
// scripts/test.sh runs them.
const assetsDir = "assets"

// goTestIn runs go test in dir, a module's root, printing to out as it
// goes. environ is added to this process's, without what's the main run's
// own: the carry's file of names, which CI checks, and the CLI tests'
// coverage. The carry's stop units don't run, as they replay fixed stops
// that the main run has just run. When ctx ends, go gets a moment to end
// the tests.
func goTestIn(ctx context.Context, dir string, environ []string, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, goTool, append([]string{"test"}, args...)...) //nolint:gosec // testcheck's own arguments, on the module it was run in
	cmd.Dir = dir
	cmd.Env = append(without(os.Environ(), "DEVVM_CARRY_SHARD_NAMES=", "CLI_GOCOVERDIR=", "GOWORK="), "GOWORK=off", "DEVVM_CARRY_SHARD=none")
	cmd.Env = append(cmd.Env, environ...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) } //nolint:forbidigo // go test, this process's own child, which ends its tests on it
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}

// packageFlags are the flags of dir's tests in the main run: the race
// detector, but for assets, and tests/e2e's build tag.
func packageFlags(dir string) []string {
	switch dir {
	case assetsDir:
		return nil
	case e2eDir:
		return []string{"-race", "-tags", "e2e"}
	}
	return []string{"-race"}
}

// exactly is a -run pattern for the top-level tests named names alone.
func exactly(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}
