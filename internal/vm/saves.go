package vm

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/vmname"
)

// saves is the files a remake keeps on this machine of its VM's old disk
// (paths.Saved) until the new one has them.
type saves struct{ *Env }

// write writes file, one of them, with fn: to a file of its own beside it,
// only the user's, which is on the disk before it gets file's name. So a
// save that fails or is killed leaves none by that name, and drop deletes
// what a killed one wrote.
func (e saves) write(file string, fn func(io.Writer) error) (err error) {
	out, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+"-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	done := e.AddCleanup(func(context.Context) { _ = os.Remove(tmp) })
	defer func() {
		_ = os.Remove(tmp)
		done()
	}()
	err = fn(out)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// drop deletes what a remake of vm saved, and what one that was killed had
// written of it: a file of write's, or .home-*, as devvm 0.2.1 and older
// name the home folder's.
func (e saves) drop(vm vmname.VM) error {
	f := e.Dirs.VM(vm)
	files, err := os.ReadDir(f.Dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	drop := []string{f.Saved().Home(), f.Saved().Carried()}
	for _, d := range files {
		if strings.HasPrefix(d.Name(), ".home") || strings.HasPrefix(d.Name(), ".carried") {
			drop = append(drop, filepath.Join(f.Dir, d.Name()))
		}
	}
	for _, file := range drop {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
