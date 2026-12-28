package platform

import (
	"errors"
	"io/fs"
	"os"
)

// ErrNotKept is KeepChecked's error where the file it moved isn't the one
// its caller checked: from was swapped for another file after it was
// opened.
var ErrNotKept = errors.New("not the file that was checked")

// keepable is src's own state, as KeepChecked takes it: a regular file.
func keepable(src *os.File) (fs.FileInfo, error) {
	fi, err := src.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New(src.Name() + " isn't a regular file")
	}
	return fi, nil
}
