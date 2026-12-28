//go:build !darwin

package platform

import (
	"errors"
	"os"
)

// Unlock does nothing here: only macOS has flags that a file's owner sets
// to keep it from changing.
func Unlock(*os.File) error { return nil }

// Lock does nothing here either: no flag keeps a file's owner from
// changing it.
func Lock(*os.File) error { return nil }

// CreateLocked makes path a new file holding data, with no lock, as
// nothing locks one here: a path that's there, a link included, fails it
// (os.ErrExist). staging is macOS's; with times, the file gets its
// modification time.
func CreateLocked(path, _ string, data []byte, times os.FileInfo) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:forbidigo,gosec // a new file made where nothing was, never through a link there (O_EXCL)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil || times == nil {
		return err
	}
	return os.Chtimes(path, times.ModTime(), times.ModTime())
}

// IsLocked is false here: nothing locks a file.
func IsLocked(string) bool { return false }
