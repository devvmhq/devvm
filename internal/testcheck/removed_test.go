package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// goTest is a test file of package pkg with an empty function for each
// name.
func goTest(pkg string, names ...string) string {
	text := "package " + pkg + "\n\nimport \"testing\"\n"
	for _, n := range names {
		text += "\nfunc " + n + "(t *testing.T) {}\n"
	}
	return text
}

// removedFiles are a base's tests of every kind.
func removedFiles() map[string]string {
	return map[string]string{
		"a/a_test.go":              goTest("a", "TestA", "TestB"),
		"a/fuzz_test.go":           "package a\n\nimport \"testing\"\n\nfunc FuzzA(f *testing.F) {}\n\nfunc Example() {}\n",
		"a/a_windows_test.go":      goTest("a", "TestOther"),
		"testdata/script/ls.txtar": "",
		"tests/e2e/e_test.go":      "//go:build e2e\n\npackage e2e\n\ntype S struct{}\n\nfunc (*S) Check(title string, fn any) {}\n\nfunc f(s *S) { s.Check(`the \"x\", y`, nil) }\n",
	}
}

// TestRemoved checks that each kind of test that's gone fails, naming it,
// and passes once a commit of the range names it.
func TestRemoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		removed []string
		id      string
	}{
		{name: "a test", files: map[string]string{"a/a_test.go": goTest("a", "TestB")}, id: "a.TestA"},
		{name: "a test renamed", files: map[string]string{"a/a_test.go": goTest("a", "TestAA", "TestB")}, id: "a.TestA"},
		{name: "a fuzz target", files: map[string]string{"a/fuzz_test.go": "package a\n\nfunc Example() {}\n"}, id: "a.FuzzA"},
		{name: "an example", files: map[string]string{"a/fuzz_test.go": "package a\n\nimport \"testing\"\n\nfunc FuzzA(f *testing.F) {}\n"}, id: "a.Example"},
		{name: "another OS's test", removed: []string{"a/a_windows_test.go"}, id: "a.TestOther"},
		{name: "a script", removed: []string{"testdata/script/ls.txtar"}, id: "script:ls"},
		{name: "an end-to-end check", removed: []string{"tests/e2e/e_test.go"}, id: `e2e:"the \"x\", y"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, removedFiles())
			f.commit("remove it", tc.files, tc.removed...)
			var out strings.Builder
			err := removed(t.Context(), f.env(), base, &out)
			if err == nil {
				t.Fatal("no error")
			}
			assertHolds(t, "the error", err.Error(), "\nRemoved-tests: "+tc.id+" WHY")
			if n := strings.Count(err.Error(), "is gone since"); n != 1 {
				t.Errorf("%d are gone, want 1: %v", n, err)
			}
			f.commit("why\n\n* remove it\n\n  Removed-tests: "+tc.id+" it's gone\n", nil)
			if err := removed(t.Context(), f.env(), base, &out); err != nil {
				t.Errorf("once it's named: %v", err)
			}
		})
	}
}

// TestRemovedTargets checks that a test that some system no longer builds
// fails, as it would run nowhere there without a word, and that go's own
// ways to leave a file out count.
func TestRemovedTargets(t *testing.T) {
	was := goTest("b", "TestB")
	for _, tc := range []struct {
		name  string
		files map[string]string
		gone  string // b/b_test.go when it's deleted
		want  string // what the error says of b.TestB
	}{
		{name: "another OS's file", files: map[string]string{"b/b_windows_test.go": was}, gone: "b/b_test.go", want: "no longer builds for darwin/amd64, darwin/arm64, linux/amd64, linux/arm64"},
		{name: "one OS's file", files: map[string]string{"b/b_darwin_test.go": was}, gone: "b/b_test.go", want: "no longer builds for linux/amd64, linux/arm64"},
		{name: "a constraint nothing sets", files: map[string]string{"b/b_test.go": "//go:build never\n\n" + was}, want: "no longer builds for darwin/amd64"},
		{name: "the end-to-end tests' tag", files: map[string]string{"b/b_test.go": "//go:build e2e\n\n" + was}, want: "no longer builds for darwin/amd64"},
		{name: "a build without the race detector", files: map[string]string{"b/b_test.go": "//go:build !race\n\n" + was}, want: "no longer builds for darwin/amd64"},
		{name: "a build without cgo", files: map[string]string{"b/b_test.go": "//go:build !cgo\n\n" + was}, want: "no longer builds for darwin/amd64"},
		{name: "a name go ignores", files: map[string]string{"b/_b_test.go": was}, gone: "b/b_test.go", want: "is gone"},
		{name: "a folder go ignores", files: map[string]string{"_b/b_test.go": was}, gone: "b/b_test.go", want: "is gone"},
		{name: "cgo's file and the other", files: map[string]string{"b/b_test.go": "//go:build cgo\n\n" + was, "b/c_test.go": "//go:build !cgo\n\n" + was}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, map[string]string{"b/b_test.go": was})
			var deleted []string
			if tc.gone != "" {
				deleted = append(deleted, tc.gone)
			}
			f.commit("move it", tc.files, deleted...)
			err := removed(t.Context(), f.env(), base, &strings.Builder{})
			if (err == nil) != (tc.want == "") {
				t.Fatalf("%v, want %q", err, tc.want)
			}
			if err != nil {
				assertHolds(t, "the error", err.Error(), "b.TestB "+tc.want, "\nRemoved-tests: b.TestB WHY")
			}
		})
	}
}

// TestRemovedMoved checks that a test moved to another file of its package
// isn't gone.
func TestRemovedMoved(t *testing.T) {
	f, base := newModule(t, removedFiles())
	f.commit("move it", map[string]string{"a/a_test.go": goTest("a", "TestB"), "a/more_test.go": goTest("a", "TestA")})
	if err := removed(t.Context(), f.env(), base, &strings.Builder{}); err != nil {
		t.Error(err)
	}
}

// TestRemovedLines checks how a line is read: a line without a reason, or
// whose ID isn't one, fails the check, and an ID with /* names every
// subtest below it but not the test.
func TestRemovedLines(t *testing.T) {
	for _, line := range []string{"a.TestA", "a.TestA  ", "TestA why", "script: why", `e2e:"open why`, "e2e:title why", `e2e:"title"`} {
		if named, err := parseRemovals("here", "Removed-tests: "+line+"\n"); err == nil {
			t.Errorf("%q: %v, want an error", line, named)
		} else {
			assertHolds(t, line, err.Error(), "here: ")
		}
	}
	named, err := parseRemovals("here", "see Removed-tests: x\nRemoved-tests: a.TestA/* moved\nRemoved-tests: e2e:`raw one` why\n")
	if err != nil || len(named) != 2 {
		t.Fatalf("%v, %v", named, err)
	}
	if n := named[0]; !n.covers("a.TestA/x") || !n.covers("a.TestA/x/y") || n.covers("a.TestA") || n.covers("a.TestAB/x") {
		t.Errorf("%v covers the wrong tests", n)
	}
	if !named[1].covers(`e2e:"raw one"`) {
		t.Errorf("%v doesn't cover its title", named[1])
	}
}

// TestRemovedBadLine checks that a line that doesn't parse, which a commit
// on main keeps for good, fails nothing itself, and is named when a removal
// has no other line.
func TestRemovedBadLine(t *testing.T) {
	f, base := newModule(t, removedFiles())
	f.commit("one\n\nRemoved-tests: none\n", nil)
	if err := removed(t.Context(), f.env(), base, &strings.Builder{}); err != nil {
		t.Errorf("with nothing removed: %v", err)
	}
	f.commit("two\n\nRemoved-tests: a.TestA\n", map[string]string{"a/a_test.go": goTest("a", "TestB")})
	if err := removed(t.Context(), f.env(), base, &strings.Builder{}); err == nil {
		t.Error("a removal whose line has no reason: no error")
	} else {
		assertHolds(t, "the error", err.Error(), "a.TestA is gone", `"Removed-tests: a.TestA": a line is`)
	}
}

// TestRemovedPending checks that a removal that isn't committed passes by a
// line of the pending file, and fails once it's committed without one,
// whatever else isn't committed, and that the file is deleted once
// everything is.
func TestRemovedPending(t *testing.T) {
	f, base := newModule(t, removedFiles())
	f.write(map[string]string{"a/a_test.go": goTest("a", "TestB")})
	check := func() (string, error) {
		var out strings.Builder
		err := removed(t.Context(), f.env(), base, &out)
		return out.String(), err
	}
	if _, err := check(); err == nil {
		t.Error("an uncommitted removal: no error")
	}
	pending := pendingName(t.Context(), f.env())
	if err := os.WriteFile(pending, []byte("Removed-tests: a.TestA why\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := check()
	if err != nil {
		t.Errorf("a pending line: %v", err)
	}
	assertHolds(t, "a pending line", out, "a.TestA is gone", "commit's message")
	f.commit("no line", nil)
	f.write(map[string]string{"stray": ""})
	if _, err := check(); err == nil {
		t.Error("committed without its line, beside a file that isn't: no error")
	}
	if err := os.Remove(filepath.Join(f.dir, "stray")); err != nil {
		t.Fatal(err)
	}
	out, err = check()
	if err == nil {
		t.Error("committed without its line: no error")
	}
	assertHolds(t, "the file deleted", out, "Removed-tests: a.TestA why")
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Errorf("the pending file is still there: %v", err)
	}
}

// pullsAPI is GitHub's API with one pull request, 7, which brought every
// commit: its body and its commits' messages.
func pullsAPI(t *testing.T, body string, commits ...string) func(context.Context, ...string) ([]byte, error) {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case strings.HasPrefix(args[1], "repos/o/r/commits/") && strings.HasSuffix(args[1], "/pulls"):
			return json.Marshal([]pull{{7, body}})
		case strings.HasPrefix(args[1], "repos/o/r/pulls/7/commits"):
			page := make([]pullCommit, len(commits))
			for i, c := range commits {
				page[i].SHA, page[i].Commit.Message = strconv.Itoa(i), c
			}
			return json.Marshal([][]pullCommit{page})
		}
		t.Errorf("gh %v", args)
		return nil, nil
	}
}

// TestRemovedSquashed checks a push whose squash's message kept no line: a
// line in the pull request's description or in one of its commits names the
// removal, and when GitHub couldn't list every commit, the failure says so,
// and a later commit's line names it.
func TestRemovedSquashed(t *testing.T) {
	const line = "Removed-tests: a.TestA why"
	many := make([]string, maxCommitsListed)
	for _, tc := range []struct {
		name    string
		body    string
		commits []string
		want    string // what the error holds, "" for none
	}{
		{name: "in its description", body: "text\n\n" + line},
		{name: "in a commit", commits: []string{"one", "two\n\n" + line}},
		{name: "nowhere", body: "text", commits: []string{"one"}, want: "a.TestA is gone"},
		{name: "past the limit", commits: many, want: limitNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, base := newModule(t, removedFiles())
			f.commit("squashed (#7)", map[string]string{"a/a_test.go": goTest("a", "TestB")})
			e := f.env()
			e.GitHub = github{Actions: true, Event: pushEvent, Repository: "o/r"}
			e.GH = pullsAPI(t, tc.body, tc.commits...)
			var got strings.Builder
			if err := messages(t.Context(), e, base, &got); err != nil {
				t.Fatal(err)
			}
			e.Messages = events(t, got.String())
			err := removed(t.Context(), e, base, &strings.Builder{})
			if (err == nil) != (tc.want == "") {
				t.Fatalf("%v, want %q", err, tc.want)
			}
			if err != nil {
				assertHolds(t, "the error", err.Error(), tc.want)
				f.commit("name it\n\n"+line, nil)
				if err := removed(t.Context(), e, base, &strings.Builder{}); err != nil {
					t.Errorf("once a later commit names it: %v", err)
				}
			}
		})
	}
}

// TestMessages checks that only a push on GitHub asks its API.
func TestMessages(t *testing.T) {
	f, base := newModule(t, nil)
	f.commit("one", nil)
	for _, g := range []github{{}, {Actions: true, Event: "pull_request", Repository: "o/r"}} {
		e := f.env() // whose gh fails the test
		e.GitHub = g
		var out strings.Builder
		if err := messages(t.Context(), e, base, &out); err != nil || out.String() != "" {
			t.Errorf("%+v: %q, %v", g, out.String(), err)
		}
	}
	e := f.env()
	e.GitHub = github{Actions: true, Event: pushEvent}
	if err := messages(t.Context(), e, base, &strings.Builder{}); err == nil {
		t.Error("a push with no repository: no error")
	}
	e.GitHub.Repository = "o/r"
	e.GH = func(context.Context, ...string) ([]byte, error) { return []byte("<html>"), nil }
	if err := messages(t.Context(), e, base, &strings.Builder{}); err == nil {
		t.Error("an answer that isn't JSON: no error")
	}
}
