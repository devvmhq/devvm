package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
)

// vmSSH is a GIT_SSH_COMMAND that serves the repo at dir, as a --clone
// VM's does, by running its git-upload-pack there whatever host and path
// git asks for.
func vmSSH(t *testing.T, dir string) string {
	t.Helper()
	bin := t.TempDir()
	ssh := filepath.Join(bin, "ssh")
	script := "#!/bin/sh\nexec env -u GIT_DIR HOME=/dev/null GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 git upload-pack '" + dir + "'\n"
	if err := exectest.WriteFile(ssh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return ssh
}

// openRepo opens dir's repo, a .git folder's.
func openRepo(t *testing.T, dir string) *Repo {
	t.Helper()
	g, err := filepath.EvalSymlinks(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenRepo(t.Context(), g, g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// fetchMirror fetches the VM repo vm's branches into the mirror of dir's
// repo as devvm/*, then applies them.
func fetchMirror(t *testing.T, dir, vm string) error {
	t.Helper()
	r := openRepo(t, dir)
	m, err := NewMirror(t.Context(), r, t.TempDir())
	if err != nil {
		return err
	}
	defer func() { _ = m.Close() }()
	cmd, _ := m.Transfer(t.Context(), "fetch", "--no-tags", "--refmap=", "vm:"+vm, "+refs/heads/*:refs/remotes/devvm/*")
	cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+vmSSH(t, vm))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}
	return m.Apply(t.Context())
}

// freeObjectDir is the name of a loose objects' folder that none of the
// repos' objects is in, whatever their hashes are, so one planted there
// is in the way of nothing the fetch writes from them.
func freeObjectDir(t *testing.T, repos ...string) string {
	t.Helper()
	used := map[string]bool{}
	for _, d := range repos {
		for _, id := range strings.Fields(git(t, d, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")) {
			used[id[:2]] = true
		}
	}
	for i := range 256 {
		if name := fmt.Sprintf("%02x", i); !used[name] {
			return name
		}
	}
	t.Fatal("every loose objects' folder has an object")
	return ""
}

// A fetch through the mirror brings the VM's commits into the repo as
// remote-tracking branches, as git fetch into the repo would, its
// objects loose and each a real one, and leaves the repo's own refs
// alone.
func TestMirrorFetch(t *testing.T) {
	dir := repo(t)
	vm := t.TempDir()
	git(t, vm, "clone", "-q", dir, ".")
	git(t, vm, "commit", "-q", "--allow-empty", "-m", "in the VM")
	git(t, vm, "checkout", "-q", "-b", "topic")
	if err := os.WriteFile(filepath.Join(vm, "f"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, vm, "add", "f")
	git(t, vm, "commit", "-q", "-m", "topic")
	main := git(t, dir, "rev-parse", "main")
	if err := fetchMirror(t, dir, vm); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"main", "topic"} {
		if got, want := git(t, dir, "rev-parse", "refs/remotes/devvm/"+b), git(t, vm, "rev-parse", b); got != want {
			t.Errorf("devvm/%s %s, want %s", b, got, want)
		}
	}
	if got := git(t, dir, "rev-parse", "main"); got != main {
		t.Errorf("main moved: %s", got)
	}
	if out := git(t, dir, "fsck", "--no-dangling"); out != "" {
		t.Errorf("fsck: %s", out)
	}
	if got := git(t, dir, "show", "devvm/topic:f"); got != "x" {
		t.Errorf("devvm/topic:f %q", got)
	}
}

// A repo whose .git holds a link out of it, a FIFO and a hostile config
// is fetched into without git opening any of them: nothing outside the
// test's own folders changes, no program the config names runs, and
// nothing waits on the FIFO.
func TestMirrorHostileRepo(t *testing.T) {
	dir := repo(t)
	vm := t.TempDir()
	git(t, vm, "clone", "-q", dir, ".")
	git(t, vm, "commit", "-q", "--allow-empty", "-m", "in the VM")
	free := freeObjectDir(t, dir, vm) // read while the test's git can still read the repo
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prog, ran := marker(t)
	g := filepath.Join(dir, ".git")
	git(t, dir, "config", "core.fsmonitor", prog)
	git(t, dir, "config", "core.sshCommand", prog)
	git(t, dir, "config", "filter.x.process", prog)
	cfg := filepath.Join(g, "config")
	plain, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	// Plain git, the test's own, would wait on the FIFO this includes: the
	// config goes back to plain before the test's git reads the repo.
	hostile := string(plain) + "[include]\n\tpath = " + filepath.Join(g, "fifo") + "\n"
	if err := os.WriteFile(cfg, []byte(hostile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(g, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(g, "objects", free), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(g, "objects", "pack", "pack-0000000000000000000000000000000000000000.pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(g, "refs", "remotes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(g, "refs", "remotes", "devvm")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- fetchMirror(t, dir, vm) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("fetched through refs/remotes/devvm, a link out of the repo")
		}
	case <-time.After(time.Minute):
		t.Fatal("the fetch waited")
	}
	if ranOnce(ran) {
		t.Error("ran a program the repo's config names")
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "kept\n" { //nolint:gosec // the test's own
		t.Errorf("the file outside: %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("the folder outside has %d entries", len(entries))
	}
	if err := os.Remove(filepath.Join(g, "refs", "remotes", "devvm")); err != nil {
		t.Fatal(err)
	}
	if err := fetchMirror(t, dir, vm); err != nil {
		t.Fatal(err)
	}
	if ranOnce(ran) {
		t.Error("ran a program the repo's config names")
	}
	if b, err := os.ReadFile(cfg); err != nil || string(b) != hostile { //nolint:gosec // the test's own
		t.Errorf("the repo's config changed: %q, %v", b, err)
	}
	if err := os.WriteFile(cfg, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, dir, "rev-parse", "refs/remotes/devvm/main"), git(t, vm, "rev-parse", "main"); got != want {
		t.Errorf("devvm/main %s, want %s", got, want)
	}
}
