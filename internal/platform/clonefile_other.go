//go:build !darwin && !linux

package platform

import (
	"errors"
	"os"
)

// noFollow is none on this system.
const noFollow = 0

// cloneFile can't clone on this system: CloneFile copies.
func cloneFile(string, string) error { return errNoClones }

// cloneFileAt can't either: CloneFileIn copies.
func cloneFileAt(_, _ *os.File, _ string) error { return errNoClones }

var errNoClones = errors.New("no clones on this system")
