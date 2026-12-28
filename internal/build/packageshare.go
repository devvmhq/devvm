package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/pinned"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// A pinned recording, a slim base's or a kernel bundle's at a snapshot,
// takes each package from devvm's package cache first: apt, which the
// pin's lists alone tell which version to install, takes a version from
// the source it lists first, and the cache's share sorts first
// (assets/layers/apt.sh begin). So a build with a new key needs neither
// Ubuntu's archive nor the snapshot service for what an earlier recording
// kept, which the archive drops once it replaces a version.

// packageShare is the share of the package cache in d that a recording at
// the pin whose files are files gets: each cached package whose SHA-256 is
// an entry's in the pin's lists, linked under it and hashed again, and a
// Packages of those entries as the lists have them, with only Filename:
// naming the linked file. A package the lists don't name is left out, as
// is one whose bytes aren't its name's SHA-256, which r's run log names;
// apt checks each against its entry again. nil when the cache holds none
// of the lists' packages. r has the run's cleanups too, and the caller
// closes the share once the build has ended.
func packageShare(ctx context.Context, d paths.Dirs, r msg.Reporter, files []snapshotFile) (*pinned.Share, error) {
	cached, err := cachedPackages(d.Packages())
	if err != nil || len(cached) == 0 {
		return nil, err
	}
	sh := &sharing{d: d, r: r, cached: cached, seen: map[string]bool{}}
	for _, f := range files {
		if !strings.HasSuffix(f.path, "/Packages") {
			continue
		}
		if err := sh.list(ctx, f.sum); err != nil {
			return nil, closed(sh.share, err)
		}
	}
	if sh.share == nil {
		return nil, nil
	}
	if sh.index.Len() == 0 {
		// A build mounts no empty share.
		sh.share.Close()
		return nil, nil
	}
	if err := writeIndex(filepath.Join(sh.share.Dir, "Packages"), sh.index.Bytes()); err != nil {
		return nil, closed(sh.share, err)
	}
	return sh.share, nil
}

// sharing is a share of the package cache as packageShare makes it.
type sharing struct {
	d      paths.Dirs
	r      msg.Reporter
	cached map[string]bool // the cache's packages, by SHA-256
	seen   map[string]bool // what the lists named, by SHA-256
	share  *pinned.Share   // nil until a package is linked
	index  bytes.Buffer    // the share's Packages
}

// list links each cached package that the stored list whose SHA-256 is
// sum names.
func (sh *sharing) list(ctx context.Context, sum string) error {
	list, err := readStored(sh.d.SnapshotFile(sum), sum)
	if err != nil {
		return err
	}
	return ubuntu.Entries(bytes.NewReader(list), maxArchiveLine, maxArchiveEntry, func(text string, fields map[string]string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pkg := fields["SHA256"]
		if !sh.cached[pkg] || sh.seen[pkg] {
			return nil
		}
		sh.seen[pkg] = true
		return sh.link(ctx, text, pkg)
	})
}

// link puts the cached package of SHA-256 sum, whose entry is text, in the
// share, which it makes first when there's none; one it can't link or
// check is named in the run log and left out.
func (sh *sharing) link(ctx context.Context, text, sum string) error {
	if sh.share == nil {
		share, err := pinned.OpenShare(sh.r, sh.d.Packages())
		if err != nil {
			return err
		}
		// Beside the cache's files, a link costs no room, and a copy, on a
		// file system without links, would cost the cache's own again.
		share.LinksOnly = true
		sh.share = share
	}
	if err := sh.share.Link(ctx, sh.d.PackageFile(sum), sum+".deb", sum); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, _ = fmt.Fprintf(sh.r.LogWriter(), "devvm: %s in devvm's package cache isn't used: %v\n", sh.d.PackageFile(sum), err)
		return nil
	}
	sh.index.WriteString(localEntry(text, sum))
	return nil
}

// cachedPackages is the SHA-256 of each package file in the cache at dir.
func cachedPackages(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, e := range entries {
		if sum, ok := strings.CutSuffix(e.Name(), ".deb"); ok && debName.MatchString(e.Name()) && e.Type().IsRegular() {
			out[sum] = true
		}
	}
	return out, nil
}

// writeIndex writes the share's Packages, which apt reads as its own user.
func writeIndex(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:forbidigo,gosec // G302: a new file, O_EXCL, in the build's share, read in its VM by apt's own user
	if err != nil {
		return err
	}
	// Its mode set whole, as the umask takes bits off OpenFile's.
	err = f.Chmod(0o644)
	if err == nil {
		_, err = io.Copy(f, bytes.NewReader(data))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// closed closes share, when there is one, and returns err.
func closed(share *pinned.Share, err error) error {
	if share != nil {
		share.Close()
	}
	return err
}
