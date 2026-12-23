//go:build unix

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// Fsync hands f's data to its disk with fsync(2), not macOS's F_FULLFSYNC
// that os.File.Sync makes there, which waits for the drive itself and
// makes writing thousands of small files slow.
func Fsync(f *os.File) error { return unix.Fsync(int(f.Fd())) }
