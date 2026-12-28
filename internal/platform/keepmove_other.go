//go:build !darwin

package platform

import (
	"errors"
	"io/fs"
	"os"
)

// linkAway moves from to to with a hard link and an unlink, which never
// replaces what's at to.
func linkAway(from, to string) error {
	if err := os.Link(from, to); err != nil {
		return err
	}
	return os.Remove(from)
}

// moved checks that what's at to, which a rename or a link just put there,
// is the file was is, and removes it when it isn't (ErrNotKept).
func moved(to string, was fs.FileInfo) error {
	fi, err := os.Lstat(to)
	if err == nil && os.SameFile(fi, was) {
		return nil
	}
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(ErrNotKept, err)
	}
	return ErrNotKept
}
