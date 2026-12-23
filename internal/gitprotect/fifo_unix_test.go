//go:build unix

package gitprotect

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
)

// A FIFO swapped in at a strict VM's .git/config is never read for what
// strict set: it returns at once, and leaves it.
func TestUnstrictFIFO(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	f.git(f.dir, "init", "-q")
	if err := f.newVM(false); err != nil {
		t.Fatal(err)
	}
	f.strictAsBefore(".")
	cfg := f.path(".git/config")
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	c := converter{f.p}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if c.setsAll(ctx, c.strictRepos(f.section().Made, nil)[0], cfg) || ctx.Err() != nil {
		t.Errorf("a FIFO was taken for a config, or read: %v", ctx.Err())
	}
}

// A launch's check and an unlock of a .git the VM made hostile, a
// submodule's included: its index and a submodule's a FIFO, and its
// config including one and naming a program. Each ends at once, as devvm
// reads the index and the
// config itself and git opens no file of the repo; no program the config
// names runs; and nothing outside the test's own folders is locked or
// changed.
func TestCheckUnlockHostile(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	f.git(f.dir, "init", "-q")
	f.git(f.dir, "commit", "-q", "--allow-empty", "-m", "one")
	sub := filepath.Join(f.root, "sub")
	mkdirs(t, sub)
	f.git(sub, "init", "-q")
	f.git(sub, "commit", "-q", "--allow-empty", "-m", "one")
	f.git(f.dir, "submodule", "add", "-q", sub, "s")
	f.git(f.dir, "commit", "-q", "-m", "sub")
	if err := f.newVM(false); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	prog := filepath.Join(bin, "prog")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	write(t, filepath.Join(outside, "config"), "[core]\n\tbare = false\n")
	cfg := f.path(".git/config")
	b, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfg, string(b)+"[core]\n\tfsmonitor = "+prog+"\n[include]\n\tpath = fifo\n")
	for _, p := range []string{".git/fifo", ".git/modules/s/fifo"} {
		if err := syscall.Mkfifo(f.path(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{".git/index", ".git/modules/s/index"} {
		if err := os.Remove(f.path(p)); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(f.path(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f.warns.Reset()
	if err := f.p.Check(ctx, f.vm, false); err != nil {
		t.Fatal(err)
	}
	f.p.Unlock(ctx, f.vm)
	if ctx.Err() != nil {
		t.Fatal("the check or the unlock waited")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("ran a program the config names")
	}
	for _, l := range f.flags {
		if !strings.Contains(l, f.dir+"/") {
			t.Errorf("changed outside the project: %s", l)
		}
	}
	if b, err := os.ReadFile(filepath.Join(outside, "config")); err != nil || string(b) != "[core]\n\tbare = false\n" { //nolint:gosec // the test's own
		t.Errorf("the file outside: %q, %v", b, err)
	}
}

// A split index's submodules are found as an index's are: those of its
// shared index count too.
func TestGitlinksSplitIndex(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	f.git(f.dir, "init", "-q")
	f.git(f.dir, "commit", "-q", "--allow-empty", "-m", "one")
	f.git(f.dir, "update-index", "--add", "--cacheinfo", "160000,"+f.git(f.dir, "rev-parse", "HEAD")+",s")
	g := f.path(".git")
	if got := gitlinks(t.Context(), g); !slices.Equal(got, []string{"s"}) {
		t.Fatalf("whole: %q", got)
	}
	f.git(f.dir, "update-index", "--split-index")
	if got := gitlinks(t.Context(), g); !slices.Contains(got, "s") {
		t.Errorf("split: %q", got)
	}
}

// The VM can make any file in .git a FIFO, which nothing writes to: the reads of a git dir's
// files return at once rather than wait on one.
func TestGitFilesFIFO(t *testing.T) {
	g := t.TempDir()
	for _, f := range []string{"commondir", "gitdir"} {
		if err := syscall.Mkfifo(filepath.Join(g, f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dotGit := filepath.Join(t.TempDir(), ".git")
	if err := syscall.Mkfifo(dotGit, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func(){
		"commonOf": func() { commonOf(g) },
		"gitdirOf": func() { gitdirOf(dotGit, filepath.Dir(dotGit)) },
		"gitFile":  func() { _, _ = gitFile(filepath.Join(g, "gitdir")) },
	} {
		done := make(chan struct{})
		go func() { defer close(done); read() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			// Lets the read go, so the test ends.
			for _, f := range []string{filepath.Join(g, "commondir"), filepath.Join(g, "gitdir"), dotGit} {
				if w, err := os.OpenFile(f, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // the test's own FIFOs
					_ = w.Close()
				}
			}
			t.Errorf("%s waits on a FIFO", name)
		}
	}
}
