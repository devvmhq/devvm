// Command testcheck holds the logic of the repository's test checks, which
// scripts/ and CI run as go run ./internal/testcheck CMD:
//
//	base           the commit a branch's checks compare with, printed as one SHA
//	changed BASE   the jobs the range BASE..HEAD needs, one a line, from
//	               testdata/test-inputs.txt
//
// Contributing's tests page, under Which jobs a change runs, says what each
// does. It imports the standard library alone and nothing of devvm's, and it
// runs git, go list and gh as commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	// The run's own context, ended by Ctrl+C or TERM, which ends the
	// commands it runs.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := Main(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// errUsage is a command line testcheck doesn't take.
var errUsage = errors.New("usage: testcheck base | testcheck changed BASE")

// Main runs one command, printing its answer to stdout and what went wrong,
// or a note on the answer, to stderr. It returns the exit code: 0 when the
// command answered, 2 for a command line it doesn't take, 1 for anything
// else.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, errUsage) // stderr's write has no one to report to
		return 2
	}
	e, err := hostEnv(ctx)
	if err == nil {
		err = run(ctx, e, args, stdout, stderr)
	}
	switch {
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintln(stderr, err) // stderr's write has no one to report to
		return 2
	case err != nil:
		_, _ = fmt.Fprintln(stderr, "testcheck:", err) // stderr's write has no one to report to
		return 1
	}
	return 0
}

// run runs the command args name in e.
func run(ctx context.Context, e env, args []string, stdout, notes io.Writer) error {
	switch {
	case args[0] == "base" && len(args) == 1:
		sha, err := base(ctx, e)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, sha)
		return err
	case args[0] == "changed" && len(args) == 2:
		jobs, err := changed(ctx, e, args[1], notes)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if _, err := fmt.Fprintln(stdout, j); err != nil {
				return err
			}
		}
		return nil
	}
	return errUsage
}
