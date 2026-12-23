//go:build !unix

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

func noLock() error { return errors.New("locking a file isn't supported on this system") }

// LockFile is unsupported here.
func LockFile(context.Context, string, Waiting) (func(), error) { return nil, noLock() }

// LockFileShared is unsupported here.
func LockFileShared(context.Context, string, Waiting) (func(), error) { return nil, noLock() }

// LockFileWith is unsupported here.
func LockFileWith(context.Context, string, Waiting, ...*exec.Cmd) (func(), error) {
	return nil, noLock()
}

// LockFileInherited is unsupported here.
func LockFileInherited(context.Context, string, Waiting) (*os.File, func(), error) {
	return nil, nil, noLock()
}

// LockDir is unsupported here.
func LockDir(context.Context, string, Waiting) (func(), error) { return nil, noLock() }

// TryLockDir is unsupported here.
func TryLockDir(string) (func(), bool, error) { return nil, false, noLock() }

// LockHeld is unsupported here.
func LockHeld(string) (bool, error) { return false, noLock() }

// TryLockFile is unsupported here.
func TryLockFile(string) (func(), bool, error) { return nil, false, noLock() }
