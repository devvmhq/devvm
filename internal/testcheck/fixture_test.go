package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// newModule is a fixture that's a Go module with an empty quarantine, on a
// branch from main, and the commit it's at.
func newModule(t *testing.T, files map[string]string) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.write(map[string]string{"go.mod": "module example.com/m\n\ngo 1.24\n", quarantineFile: "# none\n"})
	base := f.commit("base", files)
	f.git("checkout", "-q", "-b", "feat")
	return f, base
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

// write writes files.
func (f *fixture) write(files map[string]string) {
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
}

// commit writes files, deletes removed, and commits all of it, returning
// the commit.
func (f *fixture) commit(msg string, files map[string]string, removed ...string) string {
	f.t.Helper()
	f.write(files)
	for _, p := range removed {
		if err := os.Remove(filepath.Join(f.dir, p)); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", msg)
	return f.git("rev-parse", "HEAD")
}

// env is an env of the fixture's, on Linux, with no variables set and gh
// failing the test if it runs.
func (f *fixture) env() env {
	return env{
		Dir: f.dir, Git: gitIn(f.dir), GoList: goListIn(f.dir), GoTest: goTestIn, GOOS: linux, GOARCH: "amd64",
		GH: func(context.Context, ...string) ([]byte, error) {
			f.t.Fatal("gh ran")
			return nil, nil
		},
	}
}

// mainRun runs go test -json on the fixture's packages, as scripts/test.sh
// does, and returns the file that holds it.
func (f *fixture) mainRun() string {
	f.t.Helper()
	name, err := f.runJSON("./...")
	if err != nil {
		text, _ := os.ReadFile(name) //nolint:gosec // the test's own file
		f.t.Fatalf("the fixture's own tests: %v\n%s", err, text)
	}
	return name
}

// runJSON runs go test -json with args in the fixture and returns the file
// that holds its events, and how it ended.
func (f *fixture) runJSON(args ...string) (string, error) {
	f.t.Helper()
	name := filepath.Join(f.t.TempDir(), "run.json")
	out, err := os.Create(name) //nolint:gosec // the test's own file
	if err != nil {
		f.t.Fatal(err)
	}
	runErr := goTestIn(f.t.Context(), f.dir, nil, out, append([]string{"-json", "-count=1"}, args...)...)
	if err := out.Close(); err != nil {
		f.t.Fatal(err)
	}
	return name, runErr
}

// assertHolds checks that text has each of want, or that err has when it
// isn't nil.
func assertHolds(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s: %q, want %q in it", what, text, w)
		}
	}
}
