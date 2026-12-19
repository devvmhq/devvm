package vm

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// tempAge is how old an entry of devvm's own folder for temporary work is
// when gc deletes it: whatever makes one deletes it when it ends, within
// minutes, so one a day old was left by a devvm that was killed.
const tempAge = 24 * time.Hour

// StaleTemp is what devvm gc deletes of devvm's own folder for temporary
// work (paths.Dirs.DefaultTemp): each folder and file in it, sorted, and
// the disk they take; with Total, the disk everything in the folder takes.
type StaleTemp struct {
	Paths       []string
	Size, Total int64
}

// remove deletes s's paths, and returns how many it deleted and why each
// other stays: one that can't be deleted keeps gc from nothing else. It
// fails only once ctx ends.
func (s StaleTemp) remove(ctx context.Context) (n int, kept []msg.M, err error) {
	for _, p := range s.Paths {
		err := state.RemoveTemp(ctx, p)
		if done := ctx.Err(); done != nil {
			return n, kept, done
		}
		if err != nil {
			kept = append(kept, msg.TempKept(p, err.Error()).Because(err))
			continue
		}
		n++
	}
	return n, kept, nil
}

// FindStaleTemp finds what devvm gc deletes of d's own folder for
// temporary work at now: each folder and file in it that hasn't changed
// for tempAge. It never looks in TMPDIR, which is the user's, nor through
// a link at the folder's path, as everything in the folder it names would
// count as devvm's. It changes nothing.
func FindStaleTemp(d paths.Dirs, now time.Time) (StaleTemp, error) {
	dir := d.DefaultTemp()
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.IsDir() {
		return StaleTemp{}, nil
	} else if err != nil {
		return StaleTemp{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return StaleTemp{}, err
	}
	var s StaleTemp
	for _, e := range entries {
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // its devvm ended just now
		} else if err != nil {
			return StaleTemp{}, err
		}
		path := filepath.Join(dir, e.Name())
		size := platform.Du(path)
		s.Total += size
		if now.Sub(fi.ModTime()) < tempAge {
			continue
		}
		s.Paths = append(s.Paths, path)
		s.Size += size
	}
	return s, nil
}
