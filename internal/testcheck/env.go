package main

import (
	"context"
	"os"
)

// env is everything a command reads from outside: the repository, its
// environment's variables and the commands it runs. main fills it once
// (hostEnv), so a test sets its fields on a fixture repository, and no
// DEVVM_TEST_BASE or GITHUB_* of the host running the tests reaches it.
type env struct {
	// Dir is the repository's root.
	Dir string
	// TestBase is DEVVM_TEST_BASE: the base a run was given, "" for none.
	TestBase string
	// GitHub is the run's GitHub Actions variables.
	GitHub github
	// Git runs git in Dir and returns its output, its last newline
	// trimmed (gitIn).
	Git func(ctx context.Context, args ...string) (string, error)
	// GoList runs go list in Dir for an OS (goListIn).
	GoList func(ctx context.Context, goos string, args ...string) (string, error)
	// GH runs gh, for GitHub's API (ghIn).
	GH func(ctx context.Context, args ...string) ([]byte, error)
}

// github is what a run on GitHub Actions knows of itself.
type github struct {
	// Actions is whether this is a run on GitHub Actions (GITHUB_ACTIONS).
	Actions bool
	// Event is the event that started the run (GITHUB_EVENT_NAME), such as
	// push or pull_request.
	Event string
	// BaseRef is a pull request's base branch (GITHUB_BASE_REF).
	BaseRef string
	// Repository is the repository the run is in, as owner/name
	// (GITHUB_REPOSITORY).
	Repository string
}

// hostEnv is the env of this run: the repository the current folder is in,
// and this process's variables.
func hostEnv(ctx context.Context) (env, error) {
	wd, err := os.Getwd()
	if err != nil {
		return env{}, err
	}
	root, err := gitIn(wd)(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return env{}, err
	}
	return env{
		Dir:      root,
		TestBase: os.Getenv("DEVVM_TEST_BASE"),
		GitHub: github{
			Actions:    os.Getenv("GITHUB_ACTIONS") == "true",
			Event:      os.Getenv("GITHUB_EVENT_NAME"),
			BaseRef:    os.Getenv("GITHUB_BASE_REF"),
			Repository: os.Getenv("GITHUB_REPOSITORY"),
		},
		Git:    gitIn(root),
		GoList: goListIn(root),
		GH:     ghIn(root),
	}, nil
}
