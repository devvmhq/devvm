package main

import (
	"context"
	"errors"
	"fmt"
)

// The checks that run tests again, which don't run everywhere (due).
const (
	subtestsCheck = "subtests"
	stressCheck   = "stress"
)

// linux is the OS whose gates run every check.
const linux = "linux"

// due is why check doesn't run here, or "" when it does. Contributing's
// tests page, under Where the range checks run, has the table.
func due(ctx context.Context, e env, check string) (string, error) {
	if e.GitHub.Actions {
		switch {
		case check == stressCheck:
			return "a branch's gate on Linux runs it, as CI's range grows while CI is red", nil
		case e.GitHub.Event != "pull_request":
			return "a push's commits passed it on their branch's gate or their pull request", nil
		}
		return "", nil
	}
	if e.GOOS != linux {
		if check == stressCheck {
			return "only a Linux gate runs it", nil
		}
		return "", nil
	}
	on, err := onMain(ctx, e)
	if err != nil {
		return "", err
	}
	if on {
		return "HEAD is on main, whose commits passed it on their branch's gate", nil
	}
	return "", nil
}

// onMain reports whether HEAD is main's tip or one of its ancestors: as
// DEVVM_TEST_ON_MAIN says, which a remote host's run is given, or by the
// local main. A checkout there with changes that aren't committed is a new
// branch's.
func onMain(ctx context.Context, e env) (bool, error) {
	switch e.OnMain {
	case "0", "1":
		return e.OnMain == "1", nil
	case "":
	default:
		return false, fmt.Errorf("DEVVM_TEST_ON_MAIN=%s is neither 1 nor 0", e.OnMain)
	}
	local, err := commitOf(ctx, e, "refs/heads/main")
	if err != nil {
		return false, err
	}
	if local == "" {
		return false, errors.New("there's no local main to tell whether HEAD is on it: set DEVVM_TEST_ON_MAIN to 1 when it is, or 0")
	}
	changed, err := dirty(ctx, e)
	if err != nil || changed {
		return false, err
	}
	return isAncestor(ctx, e, "HEAD", local)
}
