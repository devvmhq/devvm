package platform

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
)

// macOS's own commands that a cleanup runs, such as the chflags that
// unlocks a project's .git as its VM is undone, or the security that reads
// a secret as another VM's links are updated, run out of devvm's process
// group in a cleanup, and in it otherwise.
func TestCommandsInCleanup(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	stub := "#!/bin/sh\nps -o pgid= -p $$ >> '" + seen + "'\n"
	for _, name := range []string{"chflags", "security", "tmutil"} {
		if err := exectest.WriteFile(filepath.Join(dir, name), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, tc := range []struct {
		name string
		runs int
		run  func(context.Context) error
	}{
		{"Chflags", 1, func(ctx context.Context) error { return Chflags(ctx, "nouchg", dir) }},
		{"KeychainGet", 1, func(ctx context.Context) error { _, err := KeychainGet(ctx, "s", "a"); return err }},
		{"KeychainSet", 1, func(ctx context.Context) error { return KeychainSet(ctx, "s", "a", "l", "v") }},
		{"KeychainDelete", 1, func(ctx context.Context) error { return KeychainDelete(ctx, "s", "a") }},
		{"ExcludeFromBackup", 2, func(ctx context.Context) error { return ExcludeFromBackup(ctx, dir) }},
	} {
		for _, cleanup := range []bool{false, true} {
			ctx := t.Context()
			if cleanup {
				ctx = AsCleanup(ctx)
			}
			_ = os.Remove(seen)
			if err := tc.run(ctx); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			b, err := os.ReadFile(seen) //nolint:gosec // the test's own file
			groups := strings.Fields(string(b))
			if err != nil || len(groups) != tc.runs {
				t.Fatalf("%s ran in the groups %q, %v, want %d runs", tc.name, groups, err, tc.runs)
			}
			for _, g := range groups {
				if own := g != strconv.Itoa(syscall.Getpgrp()); own != cleanup {
					t.Errorf("%s in a cleanup %v: ran in group %s, and the test is in %d", tc.name, cleanup, g, syscall.Getpgrp())
				}
			}
		}
	}
}
