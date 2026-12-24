package pinned

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// upstream is a repository on disk that stands for a pinned one's server:
// two commits on main, the first of them the pinned one.
type upstream struct {
	dir, pinned, newest string
}

func newUpstream(t *testing.T) upstream {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := stubtest.Git(t.Context(), append([]string{"-C", dir}, args...)...)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("omb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "f")
	run("commit", "-q", "-m", "one")
	u := upstream{dir: dir, pinned: run("rev-parse", "HEAD")}
	run("commit", "-q", "--allow-empty", "-m", "two")
	u.newest = run("rev-parse", "HEAD")
	return u
}

// fetchFrom is a Cache's Fetch that reaches u's repository on disk in
// place of the address the cache gives, which it adds to asked: Public, but
// for the file protocol it then allows.
func (u upstream) fetchFrom(asked *[]string) func(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
	return func(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
		args = slices.Clone(args)
		i := slices.Index(args, "--") + 1
		*asked = append(*asked, args[i])
		args[i] = u.dir
		cmd, p := hostgit.Public(ctx, args...)
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=file")
		return cmd, p
	}
}

const ombURL = "https://github.com/ohmybash/oh-my-bash"

// A build that pins a repository's commit gets a bundle that devvm made of
// it: from the repository's server, or your mirror of its host, of the
// pinned commit alone, read-only, which a clone gives at that commit, and
// nothing else is left in the cache.
func TestBundle(t *testing.T) {
	u := newUpstream(t)
	for _, tc := range []struct {
		name string
		net  fetch.Net
		want string
	}{
		{"its server", fetch.Net{}, ombURL},
		{"a mirror", mirrored(t, "github.com", "https://mirror.example/gh"), "https://mirror.example/gh/ohmybash/oh-my-bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			var asked []string
			c.Fetch = u.fetchFrom(&asked)
			r := Repo{URL: ombURL, Commit: u.pinned}
			if err := c.Bundle(t.Context(), tc.net, r); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(asked, []string{tc.want}) {
				t.Errorf("fetched from %q, want %q", asked, tc.want)
			}
			path := paths.PinnedDownload(c.Dirs, r.Name())
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm()&0o222 != 0 {
				t.Fatalf("the bundle: %v, %v\nthe run log: %s", fi, err, c.log.String())
			}
			if err := check(t.Context(), path, r.Name()); err != nil {
				t.Error(err)
			}
			clone := filepath.Join(t.TempDir(), "c")
			if out, err := stubtest.Git(t.Context(), "clone", "-q", "-b", "pinned", path, clone).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if out, _ := stubtest.Git(t.Context(), "-C", clone, "rev-list", "--all").Output(); strings.TrimSpace(string(out)) != u.pinned {
				t.Errorf("the clone has %q, want the pinned commit alone", out)
			}
			wantFiles(t, "the cache", names(c.files()), map[string]string{r.Name(): ""})
		})
	}
}

// names are files' names alone.
func names(files map[string]string) map[string]string {
	out := map[string]string{}
	for n := range files {
		out[n] = ""
	}
	return out
}

// mirrored is a Net with host's mirror at address.
func mirrored(t *testing.T, host, address string) fetch.Net {
	t.Helper()
	n, err := fetch.NewNet(map[string]string{host: address}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A bundle the cache has, once it passes its check, is what the next build
// gets without the network: no git runs, as on a machine offline. One that
// doesn't pass is made again.
func TestBundleCached(t *testing.T) {
	u := newUpstream(t)
	c := newCache(t)
	r := Repo{URL: ombURL, Commit: u.pinned}
	c.has(r.Name(), bundleOf(u.pinned))
	c.Fetch = func(context.Context, ...string) (*exec.Cmd, *hostgit.Progress) {
		t.Fatal("it fetched")
		return nil, nil
	}
	if err := c.Bundle(t.Context(), fetch.Net{}, r); err != nil {
		t.Fatal(err)
	}
	bd := c.open(r.Name())
	wantFiles(t, "the share", filesOf(t, bd.Downloads().Dir), map[string]string{r.Name(): bundleOf(u.pinned)})
	bd.Close()

	var asked []string
	c.Fetch = u.fetchFrom(&asked)
	if err := os.Chmod(paths.PinnedDownload(c.Dirs, r.Name()), 0o600); err != nil {
		t.Fatal(err)
	}
	c.has(r.Name(), bundleOf(other))
	if err := c.Bundle(t.Context(), fetch.Net{}, r); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || check(t.Context(), paths.PinnedDownload(c.Dirs, r.Name()), r.Name()) != nil {
		t.Errorf("a damaged bundle: fetched %q, %v", asked, check(t.Context(), paths.PinnedDownload(c.Dirs, r.Name()), r.Name()))
	}
}

// Where no bundle can be had, the build goes on, and clones the
// repository itself: the run log says why, and the cache keeps nothing,
// not even git's folder. That's a server without the commit, one that
// can't be reached, a machine without git, a [mirrors] that can't be read,
// and a disk without room.
func TestBundleNone(t *testing.T) {
	u := newUpstream(t)
	var asked []string
	for _, tc := range []struct {
		name  string
		r     Repo
		net   fetch.Net
		setup func(c *cache)
	}{
		{"a commit it lacks", Repo{URL: ombURL, Commit: other}, fetch.Net{}, func(c *cache) { c.Fetch = u.fetchFrom(&asked) }},
		{"no network", Repo{URL: ombURL, Commit: u.pinned}, fetch.Net{}, func(c *cache) {
			c.Fetch = func(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
				return hostgit.Public(ctx, append(slices.Clone(args[:len(args)-2]), "https://127.0.0.1:9/x", args[len(args)-1])...)
			}
		}},
		{"no git", Repo{URL: ombURL, Commit: u.pinned}, fetch.Net{}, func(c *cache) { c.t.Setenv("PATH", c.t.TempDir()) }},
		{"[mirrors] unread", Repo{URL: ombURL, Commit: u.pinned}, fetch.BrokenNet(errors.New("bad")), func(c *cache) { c.Fetch = u.fetchFrom(&asked) }},
		{"no room", Repo{URL: ombURL, Commit: u.pinned}, fetch.Net{}, func(c *cache) {
			c.Fetch = u.fetchFrom(&asked)
			c.Spare = func(string) (uint64, error) { return 10, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			tc.setup(c)
			if err := c.Bundle(t.Context(), tc.net, tc.r); err != nil {
				t.Fatal(err)
			}
			wantFiles(t, "the cache", c.files(), map[string]string{})
			if !strings.Contains(c.log.String(), "so the build clones it") {
				t.Errorf("the run log: %s", c.log.String())
			}
		})
	}
}

// A bundle that can't be made on this machine, at any step, leaves the
// build to clone it, the run log saying why, and nothing in the cache: a
// cache folder that's a file, a git that can't make the repo or the
// bundle, and a disk whose room can't be read.
func TestBundleFails(t *testing.T) {
	u := newUpstream(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gitFailing := func(c *cache, sub string) {
		bin := c.t.TempDir()
		script := "#!/bin/sh\ncase \" $* \" in *\" " + sub + " \"*) exit 1 ;; esac\nexec '" + git + "' \"$@\"\n"
		if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
			c.t.Fatal(err)
		}
		c.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	for _, tc := range []struct {
		name  string
		setup func(c *cache)
	}{
		{"the cache's folder a file", func(c *cache) {
			if err := os.MkdirAll(filepath.Dir(paths.PinnedDownloads(c.Dirs)), 0o700); err != nil {
				c.t.Fatal(err)
			}
			if err := os.WriteFile(paths.PinnedDownloads(c.Dirs), nil, 0o600); err != nil {
				c.t.Fatal(err)
			}
		}},
		{"no repo", func(c *cache) { gitFailing(c, "init") }},
		{"no bundle", func(c *cache) { gitFailing(c, "bundle") }},
		{"the disk's room unread", func(c *cache) {
			c.Spare = func(string) (uint64, error) { return 0, errors.New("no statfs") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			var asked []string
			c.Fetch = u.fetchFrom(&asked)
			tc.setup(c)
			if err := c.Bundle(t.Context(), fetch.Net{}, Repo{URL: ombURL, Commit: u.pinned}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(c.log.String(), "so the build clones it") {
				t.Errorf("the run log: %s", c.log.String())
			}
			if fi, err := os.Stat(paths.PinnedDownloads(c.Dirs)); err == nil && fi.IsDir() {
				wantFiles(t, "the cache", c.files(), map[string]string{})
			}
		})
	}
}

// An interrupt while git fetches ends the build, with ctx's error, and
// leaves nothing.
func TestBundleCanceled(t *testing.T) {
	u := newUpstream(t)
	c := newCache(t)
	ctx, cancel := context.WithCancel(t.Context())
	var asked []string
	fetchUp := u.fetchFrom(&asked)
	c.Fetch = func(_ context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
		cancel()
		return fetchUp(ctx, args...)
	}
	if err := c.Bundle(ctx, fetch.Net{}, Repo{URL: ombURL, Commit: u.pinned}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	wantFiles(t, "the cache", c.files(), map[string]string{})
}

// gc keeps a bundle that devvm's scripts pin, however old, and deletes one
// that nothing pins any more.
func TestBundleKeptByGC(t *testing.T) {
	u := newUpstream(t)
	c := newCache(t)
	var asked []string
	c.Fetch = u.fetchFrom(&asked)
	r := Repo{URL: ombURL, Commit: u.pinned}
	if err := c.Bundle(t.Context(), fetch.Net{}, r); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-2 * Age)
	if err := os.Chtimes(paths.PinnedDownload(c.Dirs, r.Name()), at, at); err != nil {
		t.Fatal(err)
	}
	needed := Names{}
	needed.Add([]byte("omb_repo=" + ombURL + "\nomb_commit=" + u.pinned + "\n"))
	if s, err := FindStale(c.Dirs, needed, Gone{}, time.Now()); err != nil || s.Any() {
		t.Errorf("pinned: %q, %v", s.Paths, err)
	}
	if s, err := FindStale(c.Dirs, Names{}, Gone{}, time.Now()); err != nil || len(s.Paths) != 1 {
		t.Errorf("not pinned: %q, %v", s.Paths, err)
	}
}

// gc deletes the repo that a bundle is made in, once it's old, as a killed
// devvm leaves it, and leaves a new one, which a bundle may be made in now.
func TestStaleTakenRepo(t *testing.T) {
	c := newCache(t)
	root := paths.PinnedDownloads(c.Dirs)
	for _, d := range []string{".taken-old/objects", ".taken-new/objects"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	at := now.Add(-Age)
	if err := os.Chtimes(filepath.Join(root, ".taken-old"), at, at); err != nil {
		t.Fatal(err)
	}
	s, err := FindStale(c.Dirs, Names{}, Gone{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Paths, []string{filepath.Join(root, ".taken-old")}) {
		t.Fatalf("found %q", s.Paths)
	}
	if n, err := s.Delete(); err != nil || n != 1 {
		t.Errorf("deleted %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".taken-new")); err != nil {
		t.Errorf("the new one: %v", err)
	}
}

// A script pins a repository with a NAME_repo line, an https address, and
// a NAME_commit line beside it.
func TestRepoOf(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   Repo
		ok     bool
	}{
		{"x\nomb_repo=" + ombURL + "\nomb_commit=" + commit + "\n", Repo{URL: ombURL, Commit: commit}, true},
		{"omb_commit=" + commit + "\nomb_repo=" + ombURL, Repo{URL: ombURL, Commit: commit}, true},
		{"omb_repo=" + ombURL + "\nother_commit=" + commit + "\n", Repo{}, false},
		{"omb_repo=http://github.com/x\nomb_commit=" + commit + "\n", Repo{}, false},
		{"omb_repo=" + ombURL + "\nomb_commit=" + commit[:39] + "\n", Repo{}, false},
		{"  omb_repo=" + ombURL + "\nomb_commit=" + commit + "\n", Repo{}, false},
		{"omb_commit=" + commit + "\n", Repo{}, false},
	} {
		if got, ok := RepoOf([]byte(tc.script)); got != tc.want || ok != tc.ok {
			t.Errorf("%q: %+v, %v", tc.script, got, ok)
		}
	}
}
