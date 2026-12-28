package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// gitIn runs git in dir, the repository's own checkout, which it only
// reads, and tests' fixture repositories, which they make with it. Every
// call has its own HOME and no global or system config, and none of the
// caller's GIT_* variables, so no config of the machine's changes what it
// reads: internal/hostgit, devvm's git, is for repositories a VM can write,
// and testcheck imports nothing of devvm's.
func gitIn(dir string) func(ctx context.Context, args ...string) (string, error) {
	return func(ctx context.Context, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // testcheck's own arguments, on the repository it was run in
		cmd.Dir = dir
		cmd.Env = append(without(os.Environ(), "GIT_", "HOME=", "XDG_CONFIG_HOME="),
			"HOME="+os.DevNull, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSuffix(string(out), "\n"), nil
	}
}

// without is environ without the variables that start with any of
// prefixes.
func without(environ []string, prefixes ...string) []string {
	var kept []string
	for _, kv := range environ {
		drop := false
		for _, p := range prefixes {
			drop = drop || strings.HasPrefix(kv, p)
		}
		if !drop {
			kept = append(kept, kv)
		}
	}
	return kept
}

// exitedWith reports whether err is a command's that exited with code.
func exitedWith(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}

// isAncestor reports whether commit a is an ancestor of b, or b itself.
func isAncestor(ctx context.Context, e env, a, b string) (bool, error) {
	_, err := e.Git(ctx, "merge-base", "--is-ancestor", a, b)
	switch {
	case err == nil:
		return true, nil
	case exitedWith(err, 1):
		return false, nil
	}
	return false, err
}

// commitOf is the commit rev names, or "" when it names none.
func commitOf(ctx context.Context, e env, rev string) (string, error) {
	sha, err := e.Git(ctx, "rev-parse", "--verify", "-q", "--end-of-options", rev+"^{commit}")
	if exitedWith(err, 1) {
		return "", nil
	}
	return sha, err
}
