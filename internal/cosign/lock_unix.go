//go:build unix

package cosign

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock takes the state folder's lock for one run, or fails at once when
// another run holds it, such as the timer's while a maintainer runs it by
// hand. The returned func lets it go; so does the process ending.
func Lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the state folder's own lock file
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another devvm-cosign run holds %s: %w", f.Name(), err)
	}
	return func() { _ = f.Close() }, nil
}
