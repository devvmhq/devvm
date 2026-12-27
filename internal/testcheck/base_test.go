package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// since is testdata/test-checks-since's change, as a commit's files.
func since(text string) map[string]string { return map[string]string{checksSince: text} }

// history is a fixture's commits: root, then start, then the commit that
// adds testdata/test-checks-since (so start is the checks' start), then
// mainTip on main, origin/main at added; feat is a branch from mainTip with
// featA and then featB, which is HEAD, and side a branch from mainTip
// that HEAD doesn't have.
type history struct {
	f                                               *fixture
	root, start, added, mainTip, featA, featB, side string
}

func newHistory(t *testing.T) history {
	t.Helper()
	f := newFixture(t)
	h := history{f: f}
	h.root = f.commit("root", map[string]string{"a": "1"})
	h.start = f.commit("start", map[string]string{"a": "2"})
	h.added = f.commit("the checks' start", since("one\n"))
	f.git("update-ref", "refs/remotes/origin/main", h.added)
	h.mainTip = f.commit("main", map[string]string{"a": "3"})
	f.git("checkout", "-q", "-b", "side")
	h.side = f.commit("side", map[string]string{"s": "1"})
	f.git("checkout", "-q", "-b", "feat", h.mainTip)
	h.featA = f.commit("feat a", map[string]string{"b": "1"})
	h.featB = f.commit("feat b", map[string]string{"b": "2"})
	return h
}

// runsJSON is GitHub's list of CI's runs, newest first, each a head (a
// field's name, as named reads it) and its repository.
func (h history) runsJSON(runs ...[2]string) []byte {
	var parts []string
	for _, r := range runs {
		parts = append(parts, `{"head_sha":"`+h.named(r[0])+`","head_repository":{"full_name":"`+r[1]+`"},"status":"completed"}`)
	}
	return []byte(`{"total_count":` + strconv.Itoa(len(runs)) + `,"workflow_runs":[` + strings.Join(parts, ",") + `]}`)
}

// TestBase checks each way the base is computed, and that the later of it
// and the start is the base.
func TestBase(t *testing.T) {
	h := newHistory(t)
	const repo = "devvmhq/devvm"
	push := github{Actions: true, Event: "push", Repository: repo}
	gh := func(out []byte, err error) func(context.Context, ...string) ([]byte, error) {
		return func(_ context.Context, args ...string) ([]byte, error) {
			want := []string{
				"api", "repos/" + repo + "/actions/workflows/ci.yml/runs", "-X", "GET",
				"-f", "branch=main", "-f", "event=push", "-f", "status=success", "-f", "per_page=20",
			}
			if !slices.Equal(args, want) {
				t.Errorf("gh %v, want gh %v", args, want)
			}
			return out, err
		}
	}
	unknown := strings.Repeat("ab", 20)
	for _, tc := range []struct {
		name     string
		testBase string
		github   github
		gh       func(context.Context, ...string) ([]byte, error)
		checkout string // the branch HEAD is on, feat when ""
		noOrigin bool
		want     string // the commit, by its field's name, or the error's text
		wantErr  bool
	}{
		{name: "DEVVM_TEST_BASE", testBase: "featA", want: "featA"},
		{name: "DEVVM_TEST_BASE behind the start", testBase: "root", want: "start"},
		{name: "DEVVM_TEST_BASE names no commit", testBase: "nope", want: "DEVVM_TEST_BASE=nope names no commit", wantErr: true},
		{name: "DEVVM_TEST_BASE not an ancestor", testBase: "side", want: "isn't an ancestor of HEAD", wantErr: true},
		{name: "DEVVM_TEST_BASE over GitHub's", testBase: "featA", github: push, want: "featA"},
		{name: "a pull request", github: github{Actions: true, Event: "pull_request", BaseRef: "main"}, want: "added"},
		{name: "a pull request without its base", github: github{Actions: true, Event: "pull_request"}, want: "GITHUB_BASE_REF", wantErr: true},
		{name: "a push", github: push, gh: gh(h.runsJSON([2]string{"featB", "someone/fork"}, [2]string{"featA", repo}), nil), want: "featA"},
		{name: "a push after a force-push", github: push, gh: gh(h.runsJSON([2]string{"side", repo}), nil), want: "mainTip"},
		{name: "a push after an unknown commit", github: push, gh: gh(h.runsJSON([2]string{unknown, repo}), nil), want: "start"},
		{name: "a push with no run passed", github: push, gh: gh(h.runsJSON(), nil), want: "start"},
		{name: "a push whose only runs are a fork's", github: push, gh: gh(h.runsJSON([2]string{"featA", "someone/fork"}), nil), want: "start"},
		{name: "a push whose run names no commit", github: push, gh: gh(h.runsJSON([2]string{"main", repo}), nil), want: `names "main"`, wantErr: true},
		{name: "a push whose API fails", github: push, gh: gh(nil, errors.New("gh: HTTP 403")), want: "HTTP 403", wantErr: true},
		{name: "a push with GitHub's answer unread", github: push, gh: gh([]byte("<html>"), nil), want: "reading CI's runs", wantErr: true},
		{name: "a push with no repository", github: github{Actions: true, Event: "push"}, want: "GITHUB_REPOSITORY", wantErr: true},
		{name: "a branch, with a local main", want: "mainTip"},
		{name: "main itself, with origin/main", checkout: "main", want: "added"},
		{name: "main itself, without origin/main", checkout: "main", noOrigin: true, want: "no origin/main", wantErr: true},
		{name: "another event on GitHub, as elsewhere", github: github{Actions: true, Event: "workflow_dispatch"}, want: "mainTip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := h.f
			f.git("checkout", "-q", cmp(tc.checkout, "feat"))
			f.git("update-ref", "refs/remotes/origin/main", h.added)
			if tc.noOrigin {
				f.git("update-ref", "-d", "refs/remotes/origin/main")
			}
			e := f.env()
			e.TestBase = h.named(tc.testBase)
			e.GitHub = tc.github
			if tc.gh != nil {
				e.GH = tc.gh
			}
			got, err := base(t.Context(), e, "")
			switch {
			case tc.wantErr && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("%q, %v; want an error with %q", got, err, tc.want)
			case !tc.wantErr && err != nil:
				t.Errorf("%v, want %s", err, tc.want)
			case !tc.wantErr && got != h.named(tc.want):
				t.Errorf("%s, want %s (%s)", h.name(got), tc.want, h.named(tc.want))
			}
		})
	}
}

// cmp is s, or or when s is "".
func cmp(s, or string) string {
	if s == "" {
		return or
	}
	return s
}

// named is the commit a history's field names, or name itself.
func (h history) named(name string) string {
	for _, c := range [][2]string{{"root", h.root}, {"start", h.start}, {"added", h.added}, {"mainTip", h.mainTip}, {"featA", h.featA}, {"featB", h.featB}, {"side", h.side}} {
		if c[0] == name {
			return c[1]
		}
	}
	return name
}

// name is the field that holds commit, or commit itself.
func (h history) name(commit string) string {
	for _, c := range [][2]string{{"root", h.root}, {"start", h.start}, {"added", h.added}, {"mainTip", h.mainTip}, {"featA", h.featA}, {"featB", h.featB}, {"side", h.side}} {
		if c[1] == commit {
			return c[0]
		}
	}
	return commit
}

// TestNoMain checks that the base fails, saying to set DEVVM_TEST_BASE,
// when there's nothing to compare with.
func TestNoMain(t *testing.T) {
	f := newFixture(t)
	f.git("checkout", "-q", "-b", "trunk")
	f.commit("start", nil)
	f.commit("added", since("one\n"))
	_, err := base(t.Context(), f.env(), "")
	if err == nil || !strings.Contains(err.Error(), "set DEVVM_TEST_BASE") {
		t.Errorf("%v, want an error saying to set DEVVM_TEST_BASE", err)
	}
}

// TestStartFails checks each way the start can't be found, each failing
// with what it names.
func TestStartFails(t *testing.T) {
	t.Run("the file missing", func(t *testing.T) {
		f := newFixture(t)
		f.commit("start", map[string]string{"a": "1"})
		assertErr(t, f.env(), checksSince+" isn't in HEAD")
	})
	t.Run("the file deleted", func(t *testing.T) {
		f := newFixture(t)
		f.commit("start", map[string]string{"a": "1"})
		f.commit("added", since("one\n"))
		f.commit("deleted", nil, checksSince)
		assertErr(t, f.env(), checksSince+" isn't in HEAD")
	})
	t.Run("a shallow repository", func(t *testing.T) {
		f := newFixture(t)
		f.commit("start", map[string]string{"a": "1"})
		f.commit("added", since("one\n"))
		f.commit("later", map[string]string{"a": "2"})
		clone := &fixture{t, t.TempDir()}
		clone.git("clone", "-q", "--depth=1", "file://"+f.dir, ".")
		assertErr(t, clone.env(), "the repository is shallow")
	})
	t.Run("the start not an ancestor", func(t *testing.T) {
		h := newHistory(t)
		e := h.f.env()
		git := e.Git
		e.Git = func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "log" {
				return h.side, nil
			}
			return git(ctx, args...)
		}
		assertErr(t, e, h.side+", the last commit that changed "+checksSince+", isn't an ancestor of HEAD")
	})
	t.Run("the change a root commit", func(t *testing.T) {
		f := newFixture(t)
		root := f.commit("added", since("one\n"))
		f.commit("later", map[string]string{"a": "2"})
		assertErr(t, f.env(), root+", the last commit that changed "+checksSince+", has no parent")
	})
}

// assertErr checks that e's base fails with an error holding want.
func assertErr(t *testing.T, e env, want string) {
	t.Helper()
	got, err := base(t.Context(), e, "")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%q, %v; want an error with %q", got, err, want)
	}
}

// TestStartMoves checks that the start follows the file's last change
// across a rebase, a squash and a fast-forward of a branch: always the
// parent of the commit that changed it last.
func TestStartMoves(t *testing.T) {
	f := newFixture(t)
	f.commit("root", map[string]string{"a": "1"})
	before := f.commit("before", map[string]string{"a": "2"})
	f.git("checkout", "-q", "-b", "feat")
	f.commit("added", since("one\n"))
	f.commit("feat", map[string]string{"b": "1"})
	assertStart(t, f, "the branch", before)

	f.git("checkout", "-q", "main")
	moved := f.commit("main moved", map[string]string{"c": "1"})
	f.git("checkout", "-q", "feat")
	f.git("branch", "-q", "unrebased")
	f.git("rebase", "-q", "main")
	assertStart(t, f, "after a rebase", moved)

	f.git("checkout", "-q", "-b", "squashed", "main")
	f.git("merge", "-q", "--squash", "unrebased")
	f.commit("squashed", nil)
	assertStart(t, f, "after a squash", moved)
	if b, err := base(t.Context(), f.env(), ""); err != nil || b != moved {
		t.Errorf("the squash's base: %s, %v; want %s", b, err, moved)
	}

	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "--ff-only", "feat")
	assertStart(t, f, "after a fast-forward", moved)
}

// assertStart checks that the fixture's start is want.
func assertStart(t *testing.T, f *fixture, when, want string) {
	t.Helper()
	if got, err := startOf(t.Context(), f.env(), checksSince); err != nil || got != want {
		t.Errorf("%s: the start %s, %v; want %s", when, got, err, want)
	}
}

// TestSince checks the start that a second file sets (--since): its last
// change's parent when that's the later of the two, HEAD while its change
// isn't committed, and a failure when it's gone or when the two starts are
// on two sides of a merge.
func TestSince(t *testing.T) {
	const second = "testdata/range-checks-since"
	f := newFixture(t)
	f.commit("root", map[string]string{"a": "1"})
	first := f.commit("the first start", since("one\n"))
	f.git("checkout", "-q", "-b", "feat")
	before := f.commit("feat", map[string]string{"b": "1"})
	check := func(when, want string) {
		t.Helper()
		if got, err := base(t.Context(), f.env(), second); err != nil || got != want {
			t.Errorf("%s: %s, %v; want %s", when, got, err, want)
		}
	}
	if got, err := base(t.Context(), f.env(), second); err == nil || !strings.Contains(err.Error(), second+" isn't in HEAD") {
		t.Errorf("without the file: %s, %v", got, err)
	}
	f.write(map[string]string{second: "one\n"})
	check("the file new", before)
	added := f.commit("the second start", nil)
	check("the file committed", before)
	f.write(map[string]string{second: "two\n"})
	check("the file changed", added)
	f.git("checkout", "-q", "--", second)
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "--ff-only", "feat")
	f.git("checkout", "-q", "-b", "later")
	f.commit("later", map[string]string{"c": "1"})
	check("a range wholly after it", added)

	f.git("checkout", "-q", "-b", "side", first)
	f.commit("a change to the first file on a side", map[string]string{checksSince: "two\n", "d": "1"})
	f.commit("and again", map[string]string{checksSince: "three\n"})
	f.git("merge", "-q", "--no-edit", "later")
	if got, err := base(t.Context(), f.env(), second); err == nil || !strings.Contains(err.Error(), "two sides of a merge") {
		t.Errorf("two sides of a merge: %s, %v", got, err)
	}
	if err := os.Remove(filepath.Join(f.dir, second)); err != nil {
		t.Fatal(err)
	}
	if got, err := base(t.Context(), f.env(), second); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("the file deleted: %s, %v", got, err)
	}
}
