package pinned

import (
	"archive/tar"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// The most a build may give back: one file, all that its stream holds, how
// many entries it has, and its list of what it used. And how many of the
// files left out the run log names.
const (
	maxFile    = 2 << 30
	maxAll     = 16 << 30
	maxEntries = 4096
	maxUsed    = 1 << 20
	maxNamed   = 20
)

// takeLimits are maxFile, maxAll and maxEntries, which tests lower.
type takeLimits struct {
	file, all int64
	entries   int
}

func limits() takeLimits { return takeLimits{maxFile, maxAll, maxEntries} }

// take reads what a build gives back (backend.Downloads' Take): used, the
// names of the files it used, then out/, those it fetched. Root in the
// build VM can have written any of it, so a file is kept only when the
// recipe pins it, used names it, its bytes are what its name says and the
// host has room for it. Each of the others is left out, and named in the
// run log. A stream past the limits, or that isn't a tar, is an error, and
// what was kept of it by then is as good as any other.
func (b *Build) take(r io.Reader) error { return b.takeWithin(r, limits()) }

func (b *Build) takeWithin(r io.Reader, most takeLimits) error {
	left := &leftOut{c: b.c}
	defer left.done()
	tr := tar.NewReader(r)
	var total int64
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if n >= most.entries {
			return fmt.Errorf("the build gave back more than %d entries", most.entries)
		}
		// Counted whether it's kept or not, as reading past it takes as long.
		if h.Size > most.all-total {
			return fmt.Errorf("the build gave back more than %d MiB", most.all>>20)
		}
		total += h.Size
		name := path.Clean(h.Name)
		file, inOut := strings.CutPrefix(name, "out/")
		switch {
		case name == "out" && h.Typeflag == tar.TypeDir:
		case name == "used" && h.Typeflag == tar.TypeReg:
			if err := b.readUsed(tr); err != nil {
				return err
			}
		case !inOut || h.Typeflag != tar.TypeReg:
			left.out(h.Name, "it isn't a file of the build's downloads")
		case strings.HasSuffix(file, bundleExt):
			// A pack is checked only by parsing it, and one that root in
			// the build VM made can be built to take this machine's
			// memory as git parses it, so devvm makes its own
			// (Cache.Bundle).
			left.out(file, "devvm makes the git bundles it keeps on this machine")
		case !b.pins[file]:
			left.out(file, "the build's recipe doesn't pin it")
		case !b.used[file]:
			left.out(file, "the build didn't say that it used it")
		case h.Size > most.file:
			left.out(file, "it's over "+strconv.FormatInt(most.file>>20, 10)+" MiB")
		default:
			why, err := b.keep(tr, file, h.Size)
			if err != nil {
				return err
			}
			if why != nil {
				left.out(file, why.Error())
			}
		}
	}
}

// readUsed adds to the build's download set each file that its list names
// and its recipe pins.
func (b *Build) readUsed(r io.Reader) error {
	data, err := fetch.ReadCapped(r, maxUsed)
	if err != nil {
		return fmt.Errorf("the build's list of what it used: %w", err)
	}
	for line := range strings.Lines(string(data)) {
		if name := strings.TrimSuffix(line, "\n"); b.pins[name] {
			b.used[name] = true
		}
	}
	return nil
}

// keep puts the file named name, the size bytes of r, in the cache, once
// it's whole and checked, in place of one that's there: written beside it
// first, so no other build ever sees a part of it, and never through a
// name the VM gave but name, one of the recipe's pins. why is why it's
// left out, and err an error of r's, which ends the take.
func (b *Build) keep(r io.Reader, name string, size int64) (why, err error) {
	root := paths.PinnedDownloads(b.c.Dirs)
	if err := state.PrivateDir(root); err != nil {
		return err, nil
	}
	if b.c.Spare != nil {
		spare, err := b.c.Spare(root)
		if err != nil {
			return err, nil
		}
		if spare < math.MaxInt64 && size > int64(spare) {
			return errors.New("the disk hasn't room for it: " + backend.GiB(uint64(size)) + " GiB"), nil //nolint:gosec // G115: a tar's size is never negative
		}
	}
	f, err := os.CreateTemp(root, takenPrefix)
	if err != nil {
		return err, nil
	}
	defer func() { _ = os.Remove(f.Name()) }()
	in := &readErr{r: r}
	why = b.write(f, in, name)
	if cerr := f.Close(); why == nil {
		why = cerr
	}
	if in.err != nil {
		return nil, in.err
	}
	if why == nil {
		why = os.Rename(f.Name(), paths.PinnedDownload(b.c.Dirs, name))
	}
	return why, nil
}

// write copies r to f, read-only from then on, and returns an error unless
// it's what name says.
func (b *Build) write(f *os.File, r io.Reader, name string) error {
	h := hashOf(name)
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != name {
		return errors.New("its bytes have another checksum")
	}
	return f.Chmod(0o444)
}

// readErr reads r and keeps the error that ended it, so a stream that
// broke is told from a disk that's full.
type readErr struct {
	r   io.Reader
	err error
}

func (r *readErr) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// leftOut names the files a take leaves out in the run log, the first
// maxNamed of them, then says how many more there are: the VM can give as
// many as it likes.
type leftOut struct {
	c Cache
	n int
}

func (l *leftOut) out(name, why string) {
	if l.n++; l.n <= maxNamed {
		l.c.logf("%s isn't kept in devvm's cache of downloads: %s", strconv.QuoteToASCII(name), why)
	}
}

func (l *leftOut) done() {
	if l.n > maxNamed {
		l.c.logf("%d more files aren't kept in devvm's cache of downloads", l.n-maxNamed)
	}
}
