package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// noFollow refuses a link in a file's place.
const noFollow = unix.O_NOFOLLOW

// cloneFile clones src to dst with clonefile, APFS's copy that shares
// src's blocks, a link at src not followed.
func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }

// cloneFileAt clones the open file src to name in the open folder dir with
// fclonefileat, which makes name and never replaces one. It doesn't clone a
// locked file, whose clone would be locked too.
func cloneFileAt(src, dir *os.File, name string) error {
	if locked(src) {
		return errors.New(src.Name() + " is locked")
	}
	return unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), name, 0)
}
