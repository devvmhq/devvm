package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// The flags that keep their owner from changing or deleting a file or a
// folder (sys/stat.h): Finder's Locked is userImmutable.
const (
	userImmutable   = 0x2
	userAppend      = 0x4
	systemImmutable = 0x20000
	systemAppend    = 0x40000
)

// locked reports whether the open file or folder f has a flag that keeps
// it from changing, which a clone of it would have too.
func locked(f *os.File) bool {
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	return err == nil && st.Flags&(userImmutable|userAppend|systemImmutable|systemAppend) != 0
}

// Unlock takes off the open file or folder f the flags its owner set to
// keep it from changing (chflags uchg, uappnd, and Finder's Locked), so it
// can be deleted. The system's own flags are root's to take off.
func Unlock(f *os.File) error {
	if !locked(f) {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	return unix.Fchflags(int(f.Fd()), int(st.Flags&^(userImmutable|userAppend)))
}

// CreateLocked makes path a new file holding data, locked (Lock) from the
// moment it's there, so no process has it open to write: data is written
// and locked in a new file in staging, a folder on path's volume that
// nothing but devvm opens, which is then cloned to path (clonefile, whose
// clone keeps the flag and the times) and goes. With times, the file gets
// its modification time. A path that's there, a link included, fails it
// (os.ErrExist).
func CreateLocked(path, staging string, data []byte, times os.FileInfo) (err error) {
	f, err := os.CreateTemp(staging, "pin.")
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, Unlock(f), f.Close(), os.Remove(f.Name()))
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if times != nil {
		// By its path in staging, devvm's alone: to the nanosecond, as
		// Futimes keeps only microseconds.
		ts := unix.NsecToTimespec(times.ModTime().UnixNano())
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, f.Name(), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
	}
	if err := Lock(f); err != nil {
		return err
	}
	return unix.Clonefile(f.Name(), path, unix.CLONE_NOFOLLOW)
}

// IsLocked reports whether path itself, never what a link there leads to,
// has the user-immutable flag (Lock).
func IsLocked(path string) bool {
	var st unix.Stat_t
	return unix.Lstat(path, &st) == nil && st.Flags&userImmutable != 0
}

// Lock sets the user-immutable flag (chflags uchg) on the open file f, so
// nobody changes, renames or deletes it until its owner takes the flag off
// (Unlock): through the file it opened, never by a path a link could
// lead elsewhere.
func Lock(f *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	return unix.Fchflags(int(f.Fd()), int(st.Flags|userImmutable))
}
