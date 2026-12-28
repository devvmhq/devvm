package platform

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// KeepChecked makes to, which mustn't exist, the file src is, src open and
// checked by its caller, so that what's at to is what was checked: on
// macOS a clone of src's descriptor, or a copy from it where the volume
// makes no clones (CloneFileIn), which nothing that holds the old file
// can change. A process a build left in its sandbox can outlive the build
// VM and still write the folder from is in, so the file there is never
// what's kept. to keeps src's mode, as a rename does, and to's folder is
// one its caller made, which no sandbox opens. from is the name src was
// opened at, which only other systems' KeepChecked moves.
func KeepChecked(src *os.File, _, to string) error {
	fi, err := keepable(src)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(to)) //nolint:forbidigo // a folder its caller just made, which no sandbox opens
	if err != nil {
		return err
	}
	// A copy reads src from where it is: from its start.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return errors.Join(err, root.Close())
	}
	err = CloneFileIn(root, filepath.Base(to), src, fi.Mode().Perm())
	return errors.Join(err, root.Close())
}
