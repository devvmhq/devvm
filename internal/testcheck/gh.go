package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ghIn runs gh in dir, for GitHub's API (gh api), which every hosted runner
// has, with the job's token in GH_TOKEN: testcheck makes no HTTP client of
// its own, as devvm's are internal/fetch's.
func ghIn(dir string) func(ctx context.Context, args ...string) ([]byte, error) {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "gh", args...) //nolint:gosec // testcheck's own arguments: an API path and its fields
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("gh %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}
