package main

import (
	"context"
	"io"
	"os"
	"runtime"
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
	// OnMain is DEVVM_TEST_ON_MAIN: 1 when HEAD is on main, 0 when it
	// isn't, "" when the run wasn't told (onMain).
	OnMain string
	// Messages is DEVVM_TEST_MESSAGES: a file of what messages printed, ""
	// for none.
	Messages string
	// StressTmp is DEVVM_STRESS_TMPDIR: the folder that the stress run's
	// temporary files go in, "" for the main run's.
	StressTmp string
	// Summary is GITHUB_STEP_SUMMARY: the file of the job's summary, "" for
	// none.
	Summary string
	// GOOS and GOARCH are what the tests are built for.
	GOOS, GOARCH string
	// GitHub is the run's GitHub Actions variables.
	GitHub github
	// Git runs git in Dir and returns its output, its last newline
	// trimmed (gitIn).
	Git func(ctx context.Context, args ...string) (string, error)
	// GoList runs go list in Dir for an OS (goListIn).
	GoList func(ctx context.Context, goos string, args ...string) (string, error)
	// GH runs gh, for GitHub's API (ghIn).
	GH func(ctx context.Context, args ...string) ([]byte, error)
	// GoTest runs go test in a module's root (goTestIn).
	GoTest func(ctx context.Context, dir string, environ []string, out io.Writer, args ...string) error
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
		Dir:       root,
		TestBase:  os.Getenv("DEVVM_TEST_BASE"),
		OnMain:    os.Getenv("DEVVM_TEST_ON_MAIN"),
		Messages:  os.Getenv("DEVVM_TEST_MESSAGES"),
		StressTmp: os.Getenv("DEVVM_STRESS_TMPDIR"),
		Summary:   os.Getenv("GITHUB_STEP_SUMMARY"),
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		GitHub: github{
			Actions:    os.Getenv("GITHUB_ACTIONS") == "true",
			Event:      os.Getenv("GITHUB_EVENT_NAME"),
			BaseRef:    os.Getenv("GITHUB_BASE_REF"),
			Repository: os.Getenv("GITHUB_REPOSITORY"),
		},
		Git:    gitIn(root),
		GoList: goListIn(root),
		GH:     ghIn(root),
		GoTest: goTestIn,
	}, nil
}
