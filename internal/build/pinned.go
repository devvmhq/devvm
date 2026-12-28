package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/pinned"
	"github.com/devvmhq/devvm/internal/settings"
)

// pinsOf are the downloads that a recipe pins: every pin in what its steps
// run and are given, its origin's, a --from base's conversion, among them.
func pinsOf(r image.Recipe) pinned.Names {
	n := pinned.Names{}
	for _, steps := range [][]image.Step{r.Origin, r.Steps} {
		for _, s := range steps {
			n.Add(s.Data)
			for _, a := range s.Args {
				n.Add([]byte(a))
			}
		}
	}
	return n
}

// ownRepos are the git repositories that devvm's own scripts pin
// (pinned.RepoOf), whose bundles devvm makes on this machine; a layer of
// yours names none. A script that can't be read names none either, and
// its build clones what it needs.
func ownRepos(b *Env) []pinned.Repo {
	var repos []pinned.Repo
	_ = fs.WalkDir(b.Assets, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // a folder that can't be read names none
		}
		if data, err := fs.ReadFile(b.Assets, name); err == nil {
			if r, ok := pinned.RepoOf(data); ok {
				repos = append(repos, r)
			}
		}
		return nil
	})
	return repos
}

// buildImage has b's backend build spec, with its own variables
// (exportsOf) and the downloads its recipe pins from devvm's cache of them
// unless NoShares, and keeps there those that the build fetched. The git
// bundles among them that devvm's own scripts pin are made on this
// machine first (pinned.Cache.Bundle). It returns the pinned files the
// build used too.
func buildImage(ctx context.Context, b *Env, spec backend.ImageSpec) (made, error) {
	var err error
	if spec.Exports, err = exportsOf(b); err != nil {
		return made{}, err
	}
	if b.NoShares {
		out, err := b.Backend.BuildImage(ctx, spec)
		return made{Built: out}, err
	}
	c := pinned.NewCache(b.Dirs, b.Reporter, backend.Space{Free: b.FreeSpace}, b.Backend)
	pins := pinsOf(spec.Recipe)
	for _, r := range ownRepos(b) {
		if !b.GitRepos || !pins[r.Name()] {
			continue
		}
		if err := c.Bundle(ctx, b.Net, r); err != nil {
			return made{}, err
		}
	}
	d, err := c.Open(ctx, pins)
	if err != nil {
		return made{}, err
	}
	defer d.Close()
	spec.Downloads = d.Downloads()
	out, err := b.Backend.BuildImage(ctx, spec)
	return made{Built: out, downloads: d.Used()}, err
}

// exportsOf is the variables of a build on b (backend.Exports): its
// [mirrors] (b's Net) and config.toml's ubuntu-mirror, and Ubuntu's own
// hosts allowed. devvm-basebuild's, whose Net is the zero one and whose
// config is empty, has no mirror, as what's published comes from upstream.
// A table that can't be read fails the build, which would download through
// it.
func exportsOf(b *Env) (backend.Exports, error) {
	table, err := b.Net.Table()
	if err != nil {
		return backend.Exports{}, err
	}
	mirror, err := settings.UbuntuMirror(b.Dirs)
	if err != nil {
		return backend.Exports{}, err
	}
	return backend.Exports{Mirrors: table, UbuntuMirror: mirror, UbuntuHosts: true}, nil
}

// made is what an image's build made, for its record: what its backend
// reports, a slim base's files as kept, nil for any other image, and the
// pinned files the build used.
type made struct {
	backend.Built
	slim      *slimTake
	downloads []string
}

// StalePinned finds what devvm gc deletes of the cache of pinned downloads
// at now: the files that neither a recipe devvm builds from now pins, its
// own scripts, your layers' and the shared tools' lock, nor an image or a
// tool image on this machine but those in gone was built with. It finds
// nothing while a layer of yours can't be read.
func (b Images) StalePinned(gone pinned.Gone, now time.Time) (pinned.Stale, error) {
	n := pinned.Names{}
	err := fs.WalkDir(b.Assets, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(b.Assets, name)
		n.Add(data)
		return err
	})
	if err != nil {
		return pinned.Stale{}, err
	}
	lock, err := os.ReadFile(b.Dirs.ToolLock()) //nolint:forbidigo // the tools lock, in devvm's data folder
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return pinned.Stale{}, err
	}
	n.Add(lock)
	layers, err := userLayers(b.Env)
	for _, l := range layers {
		data, lerr := b.LayerData(l)
		if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
			err = errors.Join(err, lerr)
		}
		n.Add(data)
	}
	if err != nil {
		// What they pin isn't known, and it's no reason to fail a gc.
		_, _ = fmt.Fprintf(b.LogWriter(), "devvm: gc keeps all of the cache of build downloads: %v\n", err)
		return pinned.Stale{}, nil
	}
	return pinned.FindStale(b.Dirs, n, gone, now)
}
