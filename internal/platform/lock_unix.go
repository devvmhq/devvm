//go:build unix

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// lockTick is how often LockFile tries again for a lock another process
// holds.
const lockTick = 50 * time.Millisecond

// LockFile holds an exclusive lock on path (made if missing, mode 600)
// until unlock is called or the process ends, waiting for another process
// that holds it until ctx ends, while waiting (Waiting) says so. Its
// descriptor isn't inherited (close on exec), so a process started
// meanwhile doesn't keep it, nor does one still starting as it's let go
// (release). The holder may remove the file before it lets go: one that
// got the lock on the removed file tries again on path.
func LockFile(ctx context.Context, path string, waiting Waiting) (unlock func(), err error) {
	return lockFile(ctx, path, syscall.LOCK_EX, waiting)
}

// LockFileShared holds a shared lock on path, as LockFile does: any
// number of processes hold it at once, and it waits only while one holds
// it exclusively (LockFile, TryLockFile).
func LockFileShared(ctx context.Context, path string, waiting Waiting) (unlock func(), err error) {
	return lockFile(ctx, path, syscall.LOCK_SH, waiting)
}

// LockFileWith is LockFile for what cmds do, started once it returns: each
// has the lock too, by a descriptor of its own, which what it starts in
// turn has as well. So the lock is held until all of them have ended, even
// when this process was killed before. unlock lets go for this process
// alone.
func LockFileWith(ctx context.Context, path string, waiting Waiting, cmds ...*exec.Cmd) (unlock func(), err error) {
	f, err := lockedFile(ctx, path, syscall.LOCK_EX, waiting)
	if err != nil {
		return nil, err
	}
	for _, c := range cmds {
		c.ExtraFiles = append(c.ExtraFiles, f)
	}
	// Not release: its unlock would let go for them too.
	return func() { _ = f.Close() }, nil
}

// LockFileInherited is LockFile, and returns the lock's file too, for the
// ExtraFiles of commands run until unlock is called. While one runs, it and
// what it starts have the lock, even when this process is killed. unlock
// lets go for all of them, so what a command left running doesn't keep it.
func LockFileInherited(ctx context.Context, path string, waiting Waiting) (f *os.File, unlock func(), err error) {
	f, err = lockedFile(ctx, path, syscall.LOCK_EX, waiting)
	if err != nil {
		return nil, nil, err
	}
	return f, func() { release(f) }, nil
}

// TryLockFile is LockFile without waiting: ok is false while another
// holds the lock, shared or exclusive.
func TryLockFile(path string) (unlock func(), ok bool, err error) {
	for {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:forbidigo,gosec // a lock file of devvm's
		if err != nil {
			return nil, false, err
		}
		got, err := flock(f, syscall.LOCK_EX)
		switch {
		case err != nil:
			_ = f.Close()
			return nil, false, err
		case !got:
			_ = f.Close()
			return nil, false, nil
		case !current(f, path):
			release(f)
			continue
		}
		return func() { release(f) }, true, nil
	}
}

// LockHeld reports whether another process holds path's lock
// exclusively; false when there's no such file.
func LockHeld(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:forbidigo,gosec // a lock file of devvm's
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer release(f)
	got, err := flock(f, syscall.LOCK_SH)
	return !got, err
}

// lockFile is lockedFile, returning what lets go of the lock (release).
func lockFile(ctx context.Context, path string, how int, waiting Waiting) (unlock func(), err error) {
	f, err := lockedFile(ctx, path, how, waiting)
	if err != nil {
		return nil, err
	}
	return func() { release(f) }, nil
}

// lockedFile takes the lock how says (LOCK_EX or LOCK_SH) on path, trying
// again lockTick apart until ctx ends; waiting, if any, is called once it
// finds the lock held, and what it returned once the wait ends. The file
// it returns, open, holds the lock.
func lockedFile(ctx context.Context, path string, how int, waiting Waiting) (*os.File, error) {
	checkWaiting(waiting)
	var end func()
	defer func() {
		if end != nil {
			end()
		}
	}()
	for {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:forbidigo,gosec // a lock file of devvm's
		if err != nil {
			return nil, err
		}
		if err := waitLock(ctx, f, how, &waiting, &end); err != nil {
			_ = f.Close()
			return nil, err
		}
		if current(f, path) {
			return f, nil
		}
		release(f)
	}
}

// LockDir holds an exclusive lock on the folder dir itself, as LockFile
// holds one on a file, until unlock is called or the process ends,
// waiting for another process that holds it until ctx ends, while waiting
// (Waiting) says so. It never makes the folder: one that isn't there is
// os.ErrNotExist. Its descriptor isn't inherited (close on exec).
func LockDir(ctx context.Context, dir string, waiting Waiting) (unlock func(), err error) {
	checkWaiting(waiting)
	var end func()
	defer func() {
		if end != nil {
			end()
		}
	}()
	f, err := os.Open(dir) //nolint:forbidigo,gosec // a folder, locked, never read
	if err != nil {
		return nil, err
	}
	if err := waitLock(ctx, f, syscall.LOCK_EX, &waiting, &end); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { release(f) }, nil
}

// TryLockDir is LockDir without waiting: ok is false while another holds
// the lock.
func TryLockDir(dir string) (unlock func(), ok bool, err error) {
	f, err := os.Open(dir) //nolint:forbidigo,gosec // a folder, locked, never read
	if err != nil {
		return nil, false, err
	}
	if got, err := flock(f, syscall.LOCK_EX); err != nil || !got {
		_ = f.Close()
		return nil, false, err
	}
	return func() { release(f) }, true, nil
}

// release lets go of the lock on f, if it holds one, and closes f. Closing
// it alone isn't enough: a process devvm is starting has a copy of every
// descriptor until it runs its own program, and the lock stays held while
// any copy is open, so the next to try it would wait, or be refused, for a
// lock nobody holds. An unlock that fails leaves it to the close. A second
// call does nothing, as f is closed, but two at once could unlock another
// file, opened with f's number in between.
func release(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// waitLock takes the lock how says on f, trying again lockTick apart
// until ctx ends. The first time it finds the lock held, it calls
// *waiting, if any, sets it nil and keeps what it returned in *end, for
// its caller to call once its wait is over. With a ctx that has ended, it
// tries once, and shows no wait.
func waitLock(ctx context.Context, f *os.File, how int, waiting *Waiting, end *func()) error {
	for {
		got, err := flock(f, how)
		if err != nil || got {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if *waiting != nil {
			*end = (*waiting)()
			*waiting = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockTick):
		}
	}
}

// flock tries the lock how says on f once, without waiting: got is false
// while another holds it.
func flock(f *os.File, how int) (got bool, err error) {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		}
		return false, err
	}
}

// current reports whether f is still the file at path: the last holder
// may have removed it, or put another there.
func current(f *os.File, path string) bool {
	a, err := f.Stat()
	if err != nil {
		return false
	}
	b, err := os.Stat(path) //nolint:gosec // devvm's own lock file, which f has open
	return err == nil && os.SameFile(a, b)
}
