package pinned

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// Age is how long devvm gc leaves a cached file that nothing needs after a
// build last fetched or used it, and what a build made beside the files: a
// build records the files it used only once it's done, and one that was
// killed leaves its share.
const Age = 24 * time.Hour

// Stale is what devvm gc deletes of the cache.
type Stale struct {
	// Paths are the cached files that nothing needs, and the shares and
	// half-written files that killed builds left.
	Paths []string
	// Size is the files'. A share counts as nothing: its files are links to
	// the cache's, but for the copies made where a link failed.
	Size int64
	dirs paths.Dirs
	at   time.Time
}

// Gone are the images, by key, and the tool images, by file, that the same
// gc deletes first, so what only they were built with goes too.
type Gone struct {
	Images, Tools map[string]bool
}

// FindStale finds what devvm gc deletes of d's cache at now: each file that
// needed, the files that current recipes pin, doesn't name, nor the record
// of an image or a tool image on this machine but those in gone; and what a
// killed build left; each once it hasn't changed for Age. It leaves alone
// any name that the cache doesn't make, and changes nothing.
func FindStale(d paths.Dirs, needed Names, gone Gone, now time.Time) (Stale, error) {
	s := Stale{dirs: d, at: now}
	entries, err := os.ReadDir(paths.PinnedDownloads(d))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return s, err
	}
	used, err := recorded(d, gone)
	if err != nil {
		return s, err
	}
	for _, e := range entries {
		name := e.Name()
		path := paths.PinnedDownload(d, name)
		fi, err := os.Lstat(path)
		if err != nil || !old(fi, now) {
			continue
		}
		switch {
		case isFile(name, fi) && !needed[name] && !used[name]:
			s.Paths = append(s.Paths, path)
			s.Size += fi.Size()
		case strings.HasPrefix(name, sharePrefix) && !inUse(path):
			s.Paths = append(s.Paths, path)
		}
	}
	return s, nil
}

// isFile reports whether the cache's entry name is a file of its own, one
// that a build was still writing included.
func isFile(name string, fi fs.FileInfo) bool {
	return fi.Mode().IsRegular() && (fileName.MatchString(name) || strings.HasPrefix(name, takenPrefix))
}

// inUse reports whether a build still running has the share at path, whose
// lock it holds, though it began over Age ago.
func inUse(path string) bool {
	unlock, ok, err := platform.TryLockDir(path)
	if ok {
		unlock()
	}
	return err == nil && !ok
}

// old reports whether a file or folder of the cache hasn't changed for Age
// at now. One dated as far ahead of now is old too: the clock was wrong
// when it was written, and gc would keep it until that date came.
func old(fi fs.FileInfo, now time.Time) bool { return now.Sub(fi.ModTime()).Abs() >= Age }

// Any reports whether there's anything to delete.
func (s Stale) Any() bool { return len(s.Paths) > 0 }

// Delete deletes what s found, once the images in its Gone are deleted, and
// returns how many it deleted, up to a failure too. What a build has
// fetched or used since stays, as does a file that a record names now: an
// image's that its backend wouldn't delete, or a build's since.
func (s Stale) Delete() (int, error) {
	if !s.Any() {
		return 0, nil
	}
	used, err := recorded(s.dirs, Gone{})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, path := range s.Paths {
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !old(fi, s.at) || used[filepath.Base(path)] {
			continue
		} else if err != nil {
			return n, err
		}
		if err := os.RemoveAll(path); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// recorded are the files that the records of d's images and tool images,
// but those in gone, name (state.Image's and state.ToolImage's Downloads).
// A record that can't be read names none: its image's next build fetches
// what it needs.
func recorded(d paths.Dirs, gone Gone) (Names, error) {
	n := Names{}
	imgs, err := state.Images(d)
	if err != nil {
		return nil, err
	}
	for key, img := range imgs {
		if gone.Images[key] {
			continue
		}
		for _, name := range img.Downloads {
			n[name] = true
		}
	}
	files, err := os.ReadDir(d.Tools())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range files {
		file, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || gone.Tools[file] {
			continue
		}
		rec, err := state.ReadToolImage(d, file)
		if err != nil {
			continue
		}
		for _, name := range rec.Downloads {
			n[name] = true
		}
	}
	return n, nil
}

// Usage is how many files d's cache holds and the bytes they take.
func Usage(d paths.Dirs) (files int, size int64, err error) {
	entries, err := os.ReadDir(paths.PinnedDownloads(d))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	} else if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && isFile(e.Name(), fi) {
			files, size = files+1, size+fi.Size()
		}
	}
	return files, size, nil
}
