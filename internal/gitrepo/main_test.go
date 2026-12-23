package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/leaktest"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// TestMain fails the tests if a goroutine of theirs outlives them.
func TestMain(m *testing.M) { leaktest.Main(m) }

// git runs plain git in dir, failing the test if it fails, and returns
// its output, trimmed.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := stubtest.Git(t.Context(), append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo is a new repo with a commit, git given a config, a HOME and an
// identity of its own.
func repo(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "HOME": t.TempDir(),
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
	} {
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	return dir
}

// marker is a program that touches a file and passes its input through,
// and that file, which it hasn't touched yet.
func marker(t *testing.T) (prog, ran string) {
	t.Helper()
	d := t.TempDir()
	ran, prog = filepath.Join(d, "ran"), filepath.Join(d, "prog")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return prog, ran
}

// ranOnce reports whether the marker's file is there, and removes it.
func ranOnce(ran string) bool { return os.Remove(ran) == nil }
