package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// KeepChecked makes to, which mustn't exist, the file src is, src open and
// checked by its caller: from, the name src was opened at, renamed to to,
// never replacing what's there (RENAME_NOREPLACE, or a hard link and an
// unlink on a file system that has no such rename). What's at to must
// then be src's own file, else it's removed (ErrNotKept). Nothing confines
// a build on Linux, so no process it left can do more than the user's
// own already could. to keeps src's mode, as a rename does.
func KeepChecked(src *os.File, from, to string) error {
	fi, err := keepable(src)
	if err != nil {
		return err
	}
	err = unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		err = linkAway(from, to)
	}
	if err != nil {
		return err
	}
	return moved(to, fi)
}
