package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// goTool is the Go toolchain's command.
const goTool = "go"

// goListIn runs go list in dir, the module's root, for the OS goos, and
// returns its output.
func goListIn(dir string) func(ctx context.Context, goos string, args ...string) (string, error) {
	return func(ctx context.Context, goos string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, goTool, append([]string{"list"}, args...)...) //nolint:gosec // testcheck's own arguments, on the module it was run in
		cmd.Dir = dir
		cmd.Env = append(without(os.Environ(), "GOOS=", "GOWORK="), "GOOS="+goos, "GOWORK=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("GOOS=%s go list %s: %w: %s", goos, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return string(out), nil
	}
}
