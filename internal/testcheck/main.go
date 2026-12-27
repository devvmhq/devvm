// Command testcheck holds the logic of the repository's test checks, which
// scripts/ and CI run as go run ./internal/testcheck CMD:
//
//	base [--since FILE]    the commit a branch's checks compare with, printed
//	                       as one SHA, never behind the commit before the last
//	                       one that changed FILE
//	changed BASE           the jobs the range BASE..HEAD needs, one a line,
//	                       from testdata/test-inputs.txt
//	skips JSON…            each skip of a whole run is in testdata/skips.txt,
//	                       and each test that builds here ran
//	removed BASE           each test, script and end-to-end check that's gone
//	                       since BASE is on a Removed-tests line
//	messages BASE          a push's pull requests' messages, for removed
//	subtests BASE JSON…    each subtest that's gone since BASE is too
//	stress BASE JSON…      the tests that the changes since BASE touch, again
//	due subtests|stress    whether that check runs here: nothing when it
//	                       does, else why not
//	seeds JSON…            each package's shuffle seed
//	quarantine plan        what the main run skips, and runs apart
//	quarantine report JSON…  how the quarantined tests did
//	quarantine empty       no test is quarantined, for a release
//
// Each JSON is a file of go test -json's. Contributing's tests page says what
// each check does. It imports the standard library, internal/skiptest and its
// own subpackage, and it runs git, go and gh as commands.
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
var errUsage = errors.New("usage: testcheck base [--since FILE] | changed BASE | skips JSON… | removed BASE | messages BASE | " +
	"subtests BASE JSON… | stress BASE JSON… | due subtests|stress | seeds JSON… | quarantine plan|report JSON…|empty")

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
	cmd, rest := args[0], args[1:]
	switch {
	case cmd == "base" && (len(rest) == 0 || len(rest) == 2 && rest[0] == "--since"):
		since := ""
		if len(rest) == 2 {
			since = rest[1]
		}
		return printLine(stdout)(base(ctx, e, since))
	case cmd == "changed" && len(rest) == 1:
		jobs, err := changed(ctx, e, rest[0], notes)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if _, err := fmt.Fprintln(stdout, j); err != nil {
				return err
			}
		}
		return nil
	case cmd == "removed" && len(rest) == 1:
		return removed(ctx, e, rest[0], stdout)
	case cmd == "messages" && len(rest) == 1:
		return messages(ctx, e, rest[0], stdout)
	case cmd == "due" && len(rest) == 1 && (rest[0] == subtestsCheck || rest[0] == stressCheck):
		return printLine(stdout)(due(ctx, e, rest[0]))
	case cmd == "quarantine" && len(rest) > 0:
		return runQuarantine(ctx, e, rest, stdout)
	}
	return runOnFiles(ctx, e, cmd, rest, stdout)
}

// runOnFiles runs the commands that read a run's go test -json files.
func runOnFiles(ctx context.Context, e env, cmd string, args []string, stdout io.Writer) error {
	switch {
	case cmd == "skips" && len(args) > 0:
		return skips(ctx, e, args, stdout)
	case cmd == "seeds" && len(args) > 0:
		return seeds(e, args, stdout)
	case cmd == subtestsCheck && len(args) > 1:
		return subtests(ctx, e, args[0], args[1:], stdout)
	case cmd == stressCheck && len(args) > 1:
		return stress(ctx, e, args[0], args[1:], stdout)
	}
	return errUsage
}

// runQuarantine runs one of quarantine's commands.
func runQuarantine(ctx context.Context, e env, args []string, stdout io.Writer) error {
	switch {
	case args[0] == "plan" && len(args) == 1:
		return quarantinePlan(ctx, e, stdout)
	case args[0] == "report" && len(args) > 1:
		return quarantineReport(e, args[1:], stdout)
	case args[0] == "empty" && len(args) == 1:
		return quarantineEmpty(e)
	}
	return errUsage
}

// printLine prints an answer on a line, unless it's empty, or returns its
// error.
func printLine(out io.Writer) func(answer string, err error) error {
	return func(answer string, err error) error {
		if err != nil || answer == "" {
			return err
		}
		_, err = fmt.Fprintln(out, answer)
		return err
	}
}
