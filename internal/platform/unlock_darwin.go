package platform

import (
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
