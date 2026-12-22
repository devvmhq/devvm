package lima

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// instanceDir is an instance's folder in devvm's Lima home.
type instanceDir string

// there reports whether the folder itself is there.
func (d instanceDir) there() bool { return d.has(".") }

// has reports whether the folder has a file or folder by that name. One
// that can't be looked at counts as there.
func (d instanceDir) has(name string) bool {
	_, err := os.Lstat(filepath.Join(string(d), name))
	return !errors.Is(err, fs.ErrNotExist)
}

// hasConfig reports whether the folder has the instance's config, without
// which limactl delete refuses it.
func (d instanceDir) hasConfig() bool { return d.has("lima.yaml") }

// hasDisk reports whether the folder has the instance's disk, which an
// older Lima named diffdisk.
func (d instanceDir) hasDisk() bool { return d.has("disk") || d.has("diffdisk") }

// partial reports whether the folder lacks the instance's config or its
// disk, as a limactl rename, clone or delete that was cut short can leave
// it.
func (d instanceDir) partial() bool { return !d.hasConfig() || !d.hasDisk() }

// joinTo finishes a limactl rename that was cut short, whichever way it
// went: what d has that to lacks moves to it, and d goes once to is whole.
// Two that each have a disk are no halves of one VM, so neither changes.
func (d instanceDir) joinTo(to instanceDir) error {
	if d.hasDisk() && to.hasDisk() {
		return fmt.Errorf("%s and %s each have a disk", d, to)
	}
	files, err := os.ReadDir(string(d))
	if err != nil {
		return err
	}
	for _, f := range files {
		if to.has(f.Name()) {
			continue
		}
		if err := os.Rename(filepath.Join(string(d), f.Name()), filepath.Join(string(to), f.Name())); err != nil {
			return err
		}
	}
	if to.partial() {
		return fmt.Errorf("%s and %s have no whole VM between them", d, to)
	}
	return os.RemoveAll(string(d))
}
