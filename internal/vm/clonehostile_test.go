package vm

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// hostile makes the repo at dir's .git one a VM that can write it could
// leave: its config names programs (core.fsmonitor, a filter, a hook
// event's) and includes a FIFO, a FIFO stands where a loose object's
// folder would, and refs/remotes is a link out of the repo. It returns
// the folder that link leads to, what reports a program ran, and what
// puts the config back as it was, so the test's own git can read it.
func hostile(t *testing.T, dir string) (outside, ran string, plain func()) {
	t.Helper()
	g := filepath.Join(dir, ".git")
	bin := t.TempDir()
	ran = filepath.Join(bin, "ran")
	prog := filepath.Join(bin, "prog")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "config", "core.fsmonitor", prog)
	gitIn(t, dir, "config", "filter.x.process", prog)
	gitIn(t, dir, "config", "hook.x.command", prog)
	gitIn(t, dir, "config", "hook.x.event", "reference-transaction")
	cfg := filepath.Join(g, "config")
	was, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(g, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(was, include...), 0o600); err != nil {
		t.Fatal(err)
	}
	// A loose object's folder that no object has, whatever the commits'
	// hashes are.
	var fifo string
	for i := range 256 {
		fifo = filepath.Join(g, "objects", fmt.Sprintf("%02x", i))
		err := syscall.Mkfifo(fifo, 0o600)
		if err == nil {
			break
		} else if !errors.Is(err, fs.ErrExist) || i == 255 {
			t.Fatal(err)
		}
	}
	outside = t.TempDir()
	if err := os.MkdirAll(filepath.Join(g, "refs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(g, "refs", "remotes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(g, "refs", "remotes")); err != nil {
		t.Fatal(err)
	}
	return outside, ran, func() {
		now, err := os.ReadFile(cfg) //nolint:gosec // the test's own
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, bytes.ReplaceAll(now, []byte(include), nil), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(fifo); err != nil {
			t.Fatal(err)
		}
	}
}

// include is the line hostile adds to a config, which includes its FIFO.
const include = "[include]\n\tpath = fifo\n"

// within runs f, failing the test if it doesn't end within a minute, as a
// git that waits on a FIFO wouldn't.
func within(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatal("it waited")
		return nil
	}
}

// devvm clone fetch into a repo whose .git a VM changed: git never
// opens a file of the repo, so no program its config names runs and
// nothing waits on a FIFO; a repo whose refs hold a link is refused and
// named, and devvm, which writes the fetched refs itself, never writes
// through it (hostgit's tests swap one in after the check), so nothing
// outside the repo changes; once the link is gone, the same repo fetches
// as ever.
func TestFetchHostileRepo(t *testing.T) {
	t.Parallel()
	e, _, vmfs := cloneEnv(t)
	existingVM(t, e, Options{Network: "open", Clone: true})
	clone := vmfs + e.Dir
	gitIn(t, clone, "checkout", "-q", "-b", "agent/x")
	gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "from-vm")
	want := gitIn(t, clone, "rev-parse", "HEAD")
	outside, ran, plain := hostile(t, e.Dir)
	said := printed(t, e, false)
	if err := within(t, func() error { _, err := (Clone{e}).Fetch(t.Context()); return err }); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !slices.Contains(*said, msg.CloneRepoChanged(".").Names()) {
		t.Errorf("said %q", *said)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside the repo: %v", entries)
	}
	if err := os.Remove(filepath.Join(e.Dir, ".git", "refs", "remotes")); err != nil {
		t.Fatal(err)
	}
	if err := within(t, func() error { _, err := (Clone{e}).Fetch(t.Context()); return err }); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("ran a program the repo's config names")
	}
	plain()
	if got := gitIn(t, e.Dir, "rev-parse", "refs/remotes/devvm/agent/x"); got != want {
		t.Errorf("devvm/agent/x %s, want %s", got, want)
	}
	if out := gitIn(t, e.Dir, "-c", "core.fsmonitor=false", "fsck", "--no-dangling", "--no-progress"); out != "" {
		t.Errorf("fsck: %s", out)
	}
}

// The seed reads a repo's index and working tree with git in the repo's
// mirror, the folder its working tree, so git reads no config of the
// repo's: one that includes a FIFO holds nothing, and a filter the config
// names, which the working tree's .gitattributes asks for, never runs,
// however a VM swaps the config between devvm's look and git's; the
// changed file is still seen, as one a filter may change, in a split
// index too.
func TestSeedTreeInMirror(t *testing.T) {
	e, _, _ := cloneEnv(t)
	writeIn(t, e.Dir, ".gitattributes", "* filter=x\n")
	writeIn(t, e.Dir, "f", "one\n")
	gitIn(t, e.Dir, "add", ".")
	gitIn(t, e.Dir, "commit", "-q", "-m", "f")
	// A split index, whose shared index the mirror gets with its copy.
	gitIn(t, e.Dir, "update-index", "--split-index")
	writeIn(t, e.Dir, "f", "two\n")
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	prog := filepath.Join(bin, "prog")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, e.Dir, "config", "filter.x.clean", prog)
	g := filepath.Join(e.Dir, ".git")
	cfg := filepath.Join(g, "config")
	was, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(g, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(was, include...), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, h, err := seeder{clones{e}}.openSeed(t.Context(), e.Dir)
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	defer h.close()
	tree, err := newSeedTree(e.Dirs)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.close()
	if err := within(t, func() error { _, err := tree.load(ctx, h); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("ran the repo's filter")
	}
	// A filtered file goes as git stores it, named as one that may differ.
	if !slices.Contains(tree.filtered, "f") {
		t.Errorf("filtered %q, changed %+v", tree.filtered, tree.changed)
	}
}

// A repo that --clone refuses for its objects or refs, but whose config
// devvm reads, gives its own user.email: one with alternates, a reftable
// one, where this git makes one, and the main worktree's config.worktree
// over the repo's. A linked worktree's git dir is outside its folder, in
// the main repo's, so devvm reads neither its config.worktree nor the
// repo's config for it.
func TestIdentityRepos(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	gitIn(t, root, "init", "-q", "-b", "main", src)
	gitIn(t, src, "commit", "-q", "--allow-empty", "-m", "one")
	shared, main, linked := filepath.Join(root, "shared"), filepath.Join(root, "wt"), filepath.Join(root, "linked")
	gitIn(t, root, "clone", "-q", "--shared", src, shared)
	gitIn(t, root, "init", "-q", "-b", "main", main)
	gitIn(t, main, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, main, "config", "user.email", "repo@x")
	gitIn(t, main, "config", "extensions.worktreeConfig", "true")
	gitIn(t, main, "worktree", "add", "-q", "-b", "other", linked)
	repos := []struct{ name, dir, scope string }{
		{"shared", shared, "--local"}, {"main", main, "--worktree"}, {"linked", linked, "--worktree"},
	}
	if stubtest.Git(t.Context(), "init", "-q", "-b", "main", "--ref-format=reftable", filepath.Join(root, "reftable")).Run() == nil {
		repos = append(repos, struct{ name, dir, scope string }{"reftable", filepath.Join(root, "reftable"), "--local"})
	}
	for _, r := range repos {
		gitIn(t, r.dir, "config", r.scope, "user.email", r.name+"@x")
		want := r.name + "@x"
		if r.name == "linked" {
			want = "" // its git dir is outside the folder, which devvm doesn't follow
		}
		if got := gitIdentity(t.Context(), r.dir); got.Email != want {
			t.Errorf("%s: user.email %q, want %q", r.name, got.Email, want)
		}
	}
}

// devvm rm's check and fetch of a --clone VM about to go, into a hostile
// repo: nothing it names runs, nothing waits, and the VM's work is kept
// as saved branches, written by devvm.
func TestRmHostileRepo(t *testing.T) {
	t.Parallel()
	e, _, vmfs := cloneEnv(t)
	existingVM(t, e, Options{Network: "open", Clone: true})
	clone := vmfs + e.Dir
	gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "from-vm")
	want := gitIn(t, clone, "rev-parse", "HEAD")
	_, ran, plain := hostile(t, e.Dir)
	if err := os.Remove(filepath.Join(e.Dir, ".git", "refs", "remotes")); err != nil {
		t.Fatal(err)
	}
	said := printed(t, e, true)
	err := within(t, func() error { return (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true}) })
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !slices.Contains(*said, msg.RemovedRemote("devvm").Names()) {
		t.Errorf("said %q", *said)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("ran a program the repo's config names")
	}
	plain()
	if got := gitIn(t, e.Dir, "rev-parse", "refs/heads/saved/devvm/main"); got != want {
		t.Errorf("saved/devvm/main %s, want %s", got, want)
	}
	if out := gitIn(t, e.Dir, "remote"); out != "" {
		t.Errorf("remotes left: %q", out)
	}
}
