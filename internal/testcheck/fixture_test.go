package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// fixture is a repository a test makes, whose git is testcheck's own
// (gitIn): its own HOME and no global or system config.
type fixture struct {
	t   *testing.T
	dir string
}

// newFixture is a repository on main with no commit.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t, t.TempDir()}
	f.git("init", "-q", "-b", "main")
	return f
}

// git runs git in the fixture, as a committer of the test's own, failing
// the test when it fails.
func (f *fixture) git(args ...string) string {
	f.t.Helper()
	out, err := gitIn(f.dir)(f.t.Context(), append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// commit writes files, deletes removed, and commits all of it, returning
// the commit.
func (f *fixture) commit(msg string, files map[string]string, removed ...string) string {
	f.t.Helper()
	for p, text := range files {
		full := filepath.Join(f.dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, p := range removed {
		if err := os.Remove(filepath.Join(f.dir, p)); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", msg)
	return f.git("rev-parse", "HEAD")
}

// env is an env of the fixture's, with no variables set and gh failing
// the test if it runs.
func (f *fixture) env() env {
	return env{
		Dir: f.dir, Git: gitIn(f.dir), GoList: goListIn(f.dir),
		GH: func(context.Context, ...string) ([]byte, error) {
			f.t.Fatal("gh ran")
			return nil, nil
		},
	}
}
