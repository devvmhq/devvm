package hostgit

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// A config's settings come as git parses them, a key with no value apart,
// and git's refusal of a config that doesn't parse is an error; a key's
// last value comes from them by git's key, its section and name in any
// case, its subsection as it is.
func TestConfigEntries(t *testing.T) {
	got, err := ConfigEntries(t.Context(), []byte("[Core]\n\tBare\n[remote \"O\"]\n\turl = a\n\turl = b\n[remote \"\"]\n\turl = c\n[remote \"n\"]\n\turl\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Key: "core.bare"},
		{Key: "remote.O.url", Value: "a", Valued: true},
		{Key: "remote.O.url", Value: "b", Valued: true},
		{Key: "remote..url", Value: "c", Valued: true},
		{Key: "remote.n.url"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("entries %+v", got)
	}
	if v, ok := Last(got, "Remote.O.URL"); !ok || v != "b" {
		t.Errorf("Last remote.O.url %q %v", v, ok)
	}
	if _, ok := Last(got, "remote.o.url"); ok {
		t.Error("a subsection in another case")
	}
	if v, ok := Last(got, "CORE.bare"); !ok || v != "" {
		t.Errorf("Last core.bare %q %v", v, ok)
	}
	if _, ok := Last(got, "nodot"); ok {
		t.Error("a key with no section")
	}
	if _, err := ConfigEntries(t.Context(), []byte("[x\n")); err == nil {
		t.Error("a config that doesn't parse")
	}
	for v, want := range map[string]bool{"true": true, "yes": true, "1": true, "false": false, "": false, "maybe": false} {
		if True(v) != want {
			t.Errorf("True(%q)", v)
		}
	}
	if s := Settings([]byte("a.b 1\na.c\n")); !maps.Equal(s, map[string]string{"a.b": "1", "a.c": "true"}) {
		t.Errorf("Settings %v", s)
	}
}

// An include's path is git's: ~ and ~/ your home, relative to the file
// it's in, as it is when absolute; none for nothing, ~NAME/, %(prefix)/,
// or ~/ with no home.
func TestIncludePath(t *testing.T) {
	for _, c := range []struct {
		v, home, want string
		ok            bool
	}{
		{"x", "/h", "/etc/x", true},
		{"../x", "/h", "/etc/../x", true},
		{"/a/x", "/h", "/a/x", true},
		{"~", "/h", "/h", true},
		{"~/x", "/h", "/h/x", true},
		{"~/x", "", "", false},
		{"~bob/x", "/h", "", false},
		{"%(prefix)/x", "/h", "", false},
		{"", "/h", "", false},
	} {
		if got, ok := includePath(c.v, "/etc/gitconfig", c.home); got != c.want || ok != c.ok {
			t.Errorf("includePath(%q, home %q) = %q %v", c.v, c.home, got, ok)
		}
	}
}

// A gitdir: or worktree: pattern is git's: ~/ the home, resolved, or as it
// is with no home; ./ the file's folder, resolved, its first bytes matched
// as they are; **/ before a relative one; ** after a trailing /. None for
// ~NAME/, %(prefix)/, a home or file that can't be resolved.
func TestPathPattern(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "cfg")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pat, home, want string
		prefix          int
		ok              bool
	}{
		{"~/w/", dir, dir + "/w/**", 0, true},
		{"~", dir, dir, 0, true},
		{"~/w", "", "**/~/w", 0, true},
		{"~/w", filepath.Join(dir, "gone"), "", 0, false},
		{"~bob/w", dir, "", 0, false},
		{"%(prefix)/w", dir, "", 0, false},
		{"./w", dir, dir + "/w", len(dir) + 1, true},
		{"w/", dir, "**/w/**", 0, true},
		{"/w", dir, "/w", 0, true},
	} {
		x := &includes{home: c.home}
		got, prefix, ok := x.pathPattern(c.pat, file)
		if got != c.want || prefix != c.prefix || ok != c.ok {
			t.Errorf("pathPattern(%q, home %q) = %q %d %v", c.pat, c.home, got, prefix, ok)
		}
	}
	if _, _, ok := (&includes{home: dir}).pathPattern("./w", filepath.Join(dir, "gone")); ok {
		t.Error("./ of a file that isn't there")
	}
	for _, c := range []struct {
		p, path string
		prefix  int
		icase   bool
		want    bool
	}{
		{"/a[b]/x", "/a[b]/x", 5, false, true},
		{"/A[b]/x", "/a[b]/x", 5, false, false},
		{"/A[b]/x", "/a[b]/x", 5, true, true},
		{"/a[b]/x", "/a", 5, false, false},
		{"/a/*", "/a/b", 0, false, true},
	} {
		var spent int
		if got, decided := pathMatch(c.p, c.prefix, c.path, c.icase, &spent); got != c.want || !decided {
			t.Errorf("pathMatch(%q, %d, %q, %v) = %v", c.p, c.prefix, c.path, c.icase, got)
		}
	}
}

// git version's output gives its major and minor version, Apple's too;
// anything else gives none, which knows no worktree:.
func TestParseVersion(t *testing.T) {
	for out, want := range map[string][2]int{
		"git version 2.56.1\n":                 {2, 56},
		"git version 2.54.0 (Apple Git-157)\n": {2, 54},
		"git version 3.0\n":                    {3, 0},
		"git version 2.57.0.rc1\n":             {2, 57},
		"git version 2.5x\n":                   {2, 5},
		"git version 2\n":                      {},
		"git version x.1\n":                    {},
		"something else":                       {},
		"git version 2.y\n":                    {},
	} {
		if got := parseVersion(out); got != want {
			t.Errorf("parseVersion(%q) = %v, want %v", out, got, want)
		}
	}
}

// Each condition is decided from the paths devvm knows alone: gitdir:
// against the git dir's, met when one matches, undecided when none does
// but the git dir has one devvm doesn't know; worktree: against the
// working tree, only by a git that knows it; onbranch: and hasconfig: never
// met, undecided in a repo; with no repo, none on a repo is met; a
// pattern devvm can't make, as ~NAME/, is undecided; a condition git
// doesn't know isn't met.
func TestIncludesDecide(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "cfg")
	known := &Where{GitDirs: []string{"/r/.git", "/r/real"}, Worktree: "/r"}
	unknown := &Where{GitDirs: []string{"/r/.git"}, GitDirUnknown: true, WorktreeUnknown: true}
	x := func(w *Where, minor int) *includes {
		return &includes{ctx: t.Context(), w: w, home: dir, files: map[string]included{}, versioned: true, version: [2]int{2, minor}}
	}
	for _, c := range []struct {
		w    *Where
		cond string
		want verdict
	}{
		{known, "gitdir:/r/", condMet},
		{known, "gitdir:/r/real", condMet},
		{known, "gitdir:/t/", condUnmet},
		{known, "gitdir:~bob/", condUndecided},
		{known, "gitdir:%(prefix)/x", condUndecided},
		{known, "gitdir/i:/R/", condMet},
		{known, "gitdir:/R/", condUnmet},
		{known, "worktree:/r", condMet},
		{known, "worktree/i:/R", condMet},
		{known, "worktree:/s", condUnmet},
		{known, "onbranch:main", condUndecided},
		{known, "hasconfig:remote.*.url:https://e.example/**", condUndecided},
		{known, "nosuch:x", condUnmet},
		{known, "GitDir:/r/", condUnmet},
		{unknown, "gitdir:/r/", condMet},
		{unknown, "gitdir:/t/", condUndecided},
		{unknown, "worktree:/r", condUndecided},
		{nil, "gitdir:/r/", condUnmet},
		{nil, "worktree:/r", condUnmet},
		{nil, "onbranch:main", condUnmet},
		{nil, "hasconfig:remote.*.url:x", condUnmet},
	} {
		if got := x(c.w, 56).decide(c.cond, file); got != c.want {
			t.Errorf("%s in %+v: %v, want %v", c.cond, c.w, got, c.want)
		}
	}
	if got := x(known, 55).decide("worktree:/r", file); got != condUnmet {
		t.Errorf("worktree: on git 2.55: %v", got)
	}
	// This git's own version, read once.
	mine := &includes{ctx: t.Context(), w: known, files: map[string]included{}}
	_ = mine.knowsWorktree()
	if !mine.versioned || mine.version == [2]int{} {
		t.Errorf("git version read as %v", mine.version)
	}

	for p, data := range map[string]string{"loop": "[include]\n\tpath = loop\n[user]\n\tn = x\n", "bad": "[x\n", "empty": ""} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	visit := func(Entry) { count++ }
	fresh := func() *includes {
		return &includes{ctx: t.Context(), w: known, home: dir, files: map[string]included{}, peeked: map[string][]string{}, want: map[string]bool{"user.n": true}}
	}
	// A loop goes deeper than git's depth, where git stops.
	loop := fresh()
	loop.walk(file, []Entry{{Key: "include.path", Value: "loop", Valued: true}}, 0, visit)
	if !loop.stopped || count != 0 {
		t.Errorf("a loop: stopped %v, %d settings", loop.stopped, count)
	}
	// Nothing there is skipped, a FIFO too, which git would wait on; a
	// folder stops the walk, as git stops at one.
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for p, stops := range map[string]bool{"gone": false, "fifo": false, ".": true} {
		y := fresh()
		if _, ok := y.load(filepath.Join(dir, p)); ok || y.stopped != stops {
			t.Errorf("load(%s): stopped %v", p, y.stopped)
		}
	}
	bad := fresh()
	if _, ok := bad.load(filepath.Join(dir, "bad")); ok || !bad.stopped {
		t.Error("load(bad) didn't stop")
	}
	if e, ok := fresh().load(filepath.Join(dir, "empty")); !ok || len(e.entries) != 0 {
		t.Errorf("load(empty) = %v %v", e, ok)
	}
	full := fresh()
	for i := range includeFiles {
		full.files[strconv.Itoa(i)] = included{entries: []Entry{}}
	}
	if _, ok := full.load(filepath.Join(dir, "empty")); ok || !full.stopped {
		t.Error("a file past includeFiles")
	}
	// What's kept of an included file: the keys looked up and includes.
	if err := os.WriteFile(filepath.Join(dir, "many"), []byte("[user]\n\tn = 1\n\tother = 2\n[include]\n\tpath = x\n[remote \"o\"]\n\turl = u\n[core]\n\tbare\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, ok := fresh().load(filepath.Join(dir, "many")); !ok || len(e.entries) != 2 {
		t.Errorf("kept %v", e)
	}
	y := fresh()
	count = 0
	y.walk(file, []Entry{
		{Key: "includeif.nosuch:x.path", Value: "empty", Valued: true},
		{Key: "includeif.path", Value: "x", Valued: true},
		{Key: "includeif.nosuch:x.path"},
	}, 0, visit)
	if count != 1 || y.stopped { // includeif.path is a setting, not an include
		t.Errorf("gave %d settings, stopped %v", count, y.stopped)
	}
	for _, e := range []Entry{{Key: "include.path"}, {Key: "include.path", Value: "~bob/x", Valued: true}} {
		z := fresh()
		if z.walk(file, []Entry{e}, 0, visit); !z.stopped {
			t.Errorf("%+v didn't stop", e)
		}
	}
}

// git's booleans in a config: a key with no value is true, and a value git
// refuses isn't one.
func TestBoolOf(t *testing.T) {
	cfg, err := ConfigEntries(t.Context(), []byte("[a]\n\tnone\n\tyes = yes\n\tno = off\n\tbad = maybe\n"))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][3]bool{
		"a.none": {true, true, true}, "a.yes": {true, true, true}, "a.no": {false, true, true},
		"a.bad": {false, true, false}, "a.gone": {false, false, true},
	} {
		b, set, ok := BoolOf(cfg, key)
		if [3]bool{b, set, ok} != want {
			t.Errorf("BoolOf %s = %v %v %v", key, b, set, ok)
		}
	}
}

// A walk that a VM's file could make long or big stops, and gives none of
// your settings, as git does past its depth: one included file that
// includes itself many times, whose includes fan out past
// includeFollows; included files past includeBytes in all; and a lookup
// whose context ends. Ten includes deep is as deep as git goes; eleven
// stops it.
func TestIncludesStop(t *testing.T) {
	_, write, lookup, chain := stopHome(t)
	base := "[user]\n\tname = me\n"
	write("fan", strings.Repeat("[include]\n\tpath = fan\n", 20))
	write(".gitconfig", base+"[include]\n\tpath = fan\n")
	if got := lookup(); len(got) != 0 {
		t.Errorf("a fan-out: %v", got)
	}
	write(".gitconfig", base+strings.Repeat("[include]\n\tpath = gone\n", includeFollows+1))
	if got := lookup(); len(got) != 0 {
		t.Errorf("past includeFollows: %v", got)
	}
	chain(9) // c0 to c9: ten files deep
	if got := lookup(); !maps.Equal(got, map[string]string{"user.name": "me", "user.email": "deep@x"}) {
		t.Errorf("ten deep: %v", got)
	}
	chain(10)
	if got := lookup(); len(got) != 0 {
		t.Errorf("eleven deep: %v", got)
	}
	// An include past the depth of a file that isn't there is skipped, as
	// git skips it, the second look at it remembered.
	chain(9)
	write("c9", "[include]\n\tpath = gone\n[include]\n\tpath = gone\n[user]\n\temail = deep@x\n")
	if got := lookup(); !maps.Equal(got, map[string]string{"user.name": "me", "user.email": "deep@x"}) {
		t.Errorf("past the depth, none there: %v", got)
	}
	big := "[user]\n\tpad = " + strings.Repeat("x", includeMax-100) + "\n"
	var inc strings.Builder
	for i := range includeBytes/includeMax + 1 {
		write("big"+strconv.Itoa(i), big)
		inc.WriteString("[include]\n\tpath = big" + strconv.Itoa(i) + "\n")
	}
	write(".gitconfig", base+inc.String())
	if got := lookup(); len(got) != 0 {
		t.Errorf("past includeBytes: %v", got)
	}
	// One file included again and again counts each time.
	write(".gitconfig", base+strings.Repeat("[include]\n\tpath = big0\n", includeBytes/includeMax+1))
	if got := lookup(); len(got) != 0 {
		t.Errorf("one file past includeBytes: %v", got)
	}
	write(".gitconfig", base+"[include]\n\tpath = c0\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := UserConfigsIn(ctx, nil, nil, "user.name"); len(got.Values) != 0 {
		t.Errorf("an ended context: %v", got.Values)
	}
}

// stopHome is a home of your own for the includes' stop tests: the
// folder, what writes a file in it, a lookup of your name and email in a
// repo that fails the test past a minute, and what writes a chain of n
// includes below .gitconfig, the last setting an email.
func stopHome(t *testing.T) (home string, write func(name, data string), lookup func() map[string]string, chain func(n int)) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	write = func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lookup = func() map[string]string {
		t.Helper()
		return lookupIn(t, &Where{GitDirs: []string{"/r/.git"}}).Values
	}
	chain = func(n int) {
		for i := range n {
			write("c"+strconv.Itoa(i), "[include]\n\tpath = c"+strconv.Itoa(i+1)+"\n")
		}
		write("c"+strconv.Itoa(n), "[user]\n\temail = deep@x\n")
		write(".gitconfig", "[user]\n\tname = me\n[include]\n\tpath = c0\n")
	}
	return home, write, lookup, chain
}

// lookupIn is UserConfigsIn of your name and email at w, failing the test
// past a minute.
func lookupIn(t *testing.T, w *Where) Lookup {
	t.Helper()
	done := make(chan Lookup, 1)
	go func() { done <- UserConfigsIn(t.Context(), nil, w, "user.name", "user.email") }()
	select {
	case got := <-done:
		return got
	case <-time.After(time.Minute):
		t.Fatal("it took a minute")
		return Lookup{}
	}
}

// Where git stops with an error, the walk stops and gives none of your
// settings: at what git can't expand, at anything eleven deep, and at a
// file it can't read or too big.
func TestIncludesStopLikeGit(t *testing.T) {
	home, write, lookup, chain := stopHome(t)
	base := "[user]\n\tname = me\n"
	// What git can't expand, or reads deeper than it goes: no path, an
	// empty one, ~NAME/, %(prefix)/, and anything there eleven deep.
	for _, inc := range []string{"[include]\n\tpath\n", "[include]\n\tpath =\n", "[include]\n\tpath = ~nosuchuser/x\n", "[include]\n\tpath = %(prefix)/x\n"} {
		write(".gitconfig", base+inc)
		if got := lookup(); len(got) != 0 {
			t.Errorf("%q: %v", inc, got)
		}
	}
	chain(10)
	if err := os.Remove(filepath.Join(home, "c10")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "c10"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := lookup(); len(got) != 0 {
		t.Errorf("a folder eleven deep: %v", got)
	}
	if err := os.Remove(filepath.Join(home, "c10")); err != nil {
		t.Fatal(err)
	}
	if got := lookup(); !maps.Equal(got, map[string]string{"user.name": "me"}) {
		t.Errorf("nothing eleven deep: %v", got)
	}
	// An included file devvm can't read for another reason than being
	// missing or not a regular file, as one past includeMax, stops it, as
	// git stops at one it can't read.
	write("long", "[user]\n\tpad = "+strings.Repeat("x", includeMax)+"\n")
	write(".gitconfig", base+"[include]\n\tpath = long\n")
	if got := lookup(); len(got) != 0 {
		t.Errorf("past includeMax: %v", got)
	}
}

// An include devvm doesn't follow, as it doesn't decide its condition, is
// named when its file would have set a key looked up after the last
// setting that did: by the keys its file sets, or any file it includes
// does, whatever that include's condition; all of them for a file devvm
// can't tell, as one that doesn't parse, an include git can't expand, or
// past includeFiles; none for a file that isn't there or a FIFO, and
// nothing it finds stops the walk.
func TestIncludesUndecided(t *testing.T) {
	_, write, _, _ := stopHome(t)
	repo := &Where{GitDirs: []string{"/r/.git"}}
	for _, c := range []struct {
		name, config string
		files        map[string]string
		undecided    []string
		keys         []string
	}{
		{
			"an email", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[user]\n\temail = w@x\n"},
			[]string{"onbranch:w"},
			[]string{"user.email"},
		},
		{
			"set again after it", "[includeIf \"onbranch:w\"]\n\tpath = e\n[user]\n\temail = after@x\n",
			map[string]string{"e": "[user]\n\temail = w@x\n"},
			nil, nil,
		},
		{
			"set before it", "[user]\n\temail = before@x\n[includeIf \"hasconfig:remote.*.url:https://w.example/**\"]\n\tpath = e\n",
			map[string]string{"e": "[user]\n\temail = w@x\n"},
			[]string{"hasconfig:remote.*.url:https://w.example/**"},
			[]string{"user.email"},
		},
		{
			"another key", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[user]\n\tsigningKey = k\n"},
			nil, nil,
		},
		{
			"through an include", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[includeIf \"gitdir:/nowhere/\"]\n\tpath = f\n", "f": "[user]\n\tname = w\n"},
			[]string{"onbranch:w"},
			[]string{"user.name"},
		},
		{
			"a loop", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[include]\n\tpath = e\n[user]\n\tname = w\n"},
			[]string{"onbranch:w"},
			[]string{"user.name"},
		},
		{
			"a file that doesn't parse", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[x\n"},
			[]string{"onbranch:w"},
			[]string{"user.name", "user.email"},
		},
		{
			"an include git can't expand", "[includeIf \"onbranch:w\"]\n\tpath = e\n",
			map[string]string{"e": "[include]\n\tpath = ~nosuchuser/x\n"},
			[]string{"onbranch:w"},
			[]string{"user.name", "user.email"},
		},
		{
			"no path", "[includeIf \"onbranch:w\"]\n\tpath\n", nil,
			[]string{"onbranch:w"},
			[]string{"user.name", "user.email"},
		},
		{"not there", "[includeIf \"onbranch:w\"]\n\tpath = gone\n", nil, nil, nil},
		{
			"a gitdir: no path matches", "[includeIf \"gitdir:/elsewhere/\"]\n\tpath = e\n",
			map[string]string{"e": "[user]\n\temail = w@x\n"},
			nil, nil,
		},
		{
			"two, each once", "[includeIf \"onbranch:w\"]\n\tpath = e\n[includeIf \"onbranch:w\"]\n\tpath = n\n[includeIf \"onbranch:v\"]\n\tpath = n\n",
			map[string]string{"e": "[user]\n\temail = w@x\n", "n": "[user]\n\tname = w\n"},
			[]string{"onbranch:w", "onbranch:v"},
			[]string{"user.name", "user.email"},
		},
	} {
		for name, data := range c.files {
			write(name, data)
		}
		write(".gitconfig", "[user]\n\tname = me\n"+c.config)
		got := lookupIn(t, repo)
		if !slices.Equal(got.Undecided, c.undecided) || !slices.Equal(got.Keys, c.keys) || got.Values["user.name"] == "" {
			t.Errorf("%s: %v, undecided %q, keys %q", c.name, got.Values, got.Undecided, got.Keys)
		}
	}
	// A git dir devvm doesn't know makes a gitdir: none of the known paths
	// match undecided.
	write("e", "[user]\n\temail = w@x\n")
	write(".gitconfig", "[user]\n\tname = me\n[includeIf \"gitdir:/elsewhere/\"]\n\tpath = e\n")
	got := lookupIn(t, &Where{GitDirs: []string{"/r/.git"}, GitDirUnknown: true})
	if !slices.Equal(got.Undecided, []string{"gitdir:/elsewhere/"}) || !slices.Equal(got.Keys, []string{"user.email"}) {
		t.Errorf("a git dir devvm doesn't know: undecided %q, keys %q", got.Undecided, got.Keys)
	}
	// With no repo, git meets none of them either.
	write(".gitconfig", "[user]\n\tname = me\n[includeIf \"onbranch:w\"]\n\tpath = e\n")
	if got := lookupIn(t, nil); got.Undecided != nil {
		t.Errorf("with no repo: undecided %q", got.Undecided)
	}
	// Past includeFiles files looked into, devvm can't tell.
	var many strings.Builder
	for i := range includeFiles + 1 {
		write("p"+strconv.Itoa(i), "")
		many.WriteString("[includeIf \"onbranch:w\"]\n\tpath = p" + strconv.Itoa(i) + "\n")
	}
	write(".gitconfig", "[user]\n\tname = me\n"+many.String())
	if got := lookupIn(t, repo); !slices.Equal(got.Keys, []string{"user.name", "user.email"}) || got.Values["user.name"] != "me" {
		t.Errorf("past includeFiles: %v, keys %q", got.Values, got.Keys)
	}
}

// A config file of yours that leads into the project folder, which the VM
// writes, isn't read, and the lookup names it (Lookup.Unread); a link the
// VM made there that leads out is never looked up (Fenced.Trace).
func TestIncludesFenced(t *testing.T) {
	home, write, _, _ := stopHome(t)
	project := filepath.Join(home, "w", "p")
	out := filepath.Join(home, "out")
	for _, d := range []string{project, out} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("out/secret", "[user]\n\temail = out@x\n")
	if err := os.Symlink(filepath.Join(out, "secret"), filepath.Join(project, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", filepath.Join(project, "near")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(project, "near"), filepath.Join(home, "mine")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(project, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What the VM wrote in the file would hold a lookup that walked it: an
	// include of a path out of the folder, which a lookup could wait on for
	// good, and a pattern git's walk takes hours over.
	write("w/p/inside", "[user]\n\temail = inside@x\n[include]\n\tpath = "+filepath.Join(out, "secret")+"\n"+
		"[includeIf \"gitdir:"+strings.Repeat("**/a/", 34)+"b\"]\n\tpath = inside\n")
	fence := safefile.OpenFenced(project)
	defer func() { _ = fence.Close() }()
	var traced []string
	fence.Trace = func(_, p string) { traced = append(traced, p) }
	where := &Where{GitDirs: []string{"/" + strings.Repeat("a/", 2000) + "c"}}
	check := func(name string, got Lookup, file string) {
		t.Helper()
		if got.Values["user.email"] != "" || got.Values["user.name"] != "me" || !slices.Equal(got.Unread, []string{file}) {
			t.Errorf("%s: %v, unread %q", name, got.Values, got.Unread)
		}
		for _, p := range traced {
			if strings.HasPrefix(p, out) {
				t.Errorf("%s: looked up %s", name, p)
			}
		}
		traced = nil
	}
	// A file of yours that leads into the folder, by its path, a link the
	// VM made there, or a link of yours to it, isn't read, and nothing in
	// it is followed or matched, whatever it holds: a FIFO, or a link the
	// VM made that leads out of the folder, which isn't looked up either.
	for _, inc := range []string{
		filepath.Join(project, "inside"),
		filepath.Join(project, "near"),
		filepath.Join(home, "mine"),
		filepath.Join(project, "link"),
		filepath.Join(project, "fifo"),
	} {
		write(".gitconfig", "[user]\n\tname = me\n[include]\n\tpath = "+inc+"\n")
		check(inc, lookupFenced(t, fence, where), inc)
	}
	// An include devvm doesn't follow whose file is in the folder isn't
	// looked into either, so it may set any key wanted.
	write(".gitconfig", "[user]\n\tname = me\n[includeIf \"onbranch:w\"]\n\tpath = "+filepath.Join(project, "inside")+"\n")
	if got := lookupFenced(t, fence, where); !slices.Equal(got.Undecided, []string{"onbranch:w"}) ||
		!slices.Equal(got.Keys, []string{"user.name", "user.email"}) {
		t.Errorf("undecided, in the folder: undecided %q, keys %q", got.Undecided, got.Keys)
	}
	// Nor is a config file of your own there, as GIT_CONFIG_GLOBAL names
	// it, the system's, or one of yours that links into it.
	write("me", "[user]\n\tname = me\n")
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(home, "me"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	for _, global := range []string{filepath.Join(project, "inside"), filepath.Join(home, "mine")} {
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		check("GIT_CONFIG_GLOBAL "+global, lookupFenced(t, fence, where), global)
	}
	// A path into the folder by a name of its own, another case of its
	// name on a volume that ignores case, as a Mac's does, is the folder.
	other := filepath.Join(home, "w", "P", "inside")
	if fi, err := os.Stat(other); err == nil && fi.Mode().IsRegular() {
		t.Setenv("GIT_CONFIG_GLOBAL", other)
		check("another case", lookupFenced(t, fence, where), other)
	}
}

// Many includes devvm doesn't follow, each with a condition of its own,
// cost the lookup one look each, where an earlier devvm's compared each
// with all those before it, which took 12 s for 80,000 of them; the
// lookup names the first undecidedShown and counts the rest.
func TestIncludesUndecidedMany(t *testing.T) {
	_, write, _, _ := stopHome(t)
	const n = 200_000
	var b strings.Builder
	b.WriteString("[user]\n\tname = me\n\temail = me@x\n")
	for i := range n {
		b.WriteString("[includeIf \"onbranch:b" + strconv.Itoa(i) + "\"]\n\tpath = f\n")
	}
	write(".gitconfig", b.String())
	write("f", "[user]\n\temail = work@x\n")
	done := make(chan Lookup, 1)
	go func() {
		done <- UserConfigsIn(t.Context(), nil, &Where{GitDirs: []string{"/r/.git"}}, "user.name", "user.email")
	}()
	select {
	case got := <-done:
		if len(got.Undecided) != undecidedShown || got.Undecided[0] != "onbranch:b0" || got.More != n-undecidedShown ||
			!slices.Equal(got.Keys, []string{"user.email"}) || got.Values["user.email"] != "me@x" {
			t.Errorf("%d named, %d more, keys %q, %v", len(got.Undecided), got.More, got.Keys, got.Values)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("it took 30s")
	}
}

// The includes a walk didn't follow are each looked at once, however many
// there are, as many again repeated: a million of them, which a check of
// each against those before it would take hours over, take a moment.
func TestIncludesMatterMany(t *testing.T) {
	x := &includes{}
	const n = 500_000
	for i := range 2 * n {
		x.undecided = append(x.undecided, undecided{cond: "onbranch:b" + strconv.Itoa(i%n), keys: []string{"user.email"}, seq: i + 1})
	}
	done := make(chan Lookup, 1)
	go func() {
		var out Lookup
		x.matter(&out, []string{"user.name", "user.email"}, map[string]int{})
		done <- out
	}()
	select {
	case got := <-done:
		if len(got.Undecided) != undecidedShown || got.More != n-undecidedShown || !slices.Equal(got.Keys, []string{"user.email"}) {
			t.Errorf("%d named, %d more, keys %q", len(got.Undecided), got.More, got.Keys)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it took 10s")
	}
}

// lookupFenced is UserConfigsIn of your name and email at w, fenced by
// fence, failing the test past a minute.
func lookupFenced(t *testing.T, fence *safefile.Fenced, w *Where) Lookup {
	t.Helper()
	done := make(chan Lookup, 1)
	go func() { done <- UserConfigsIn(t.Context(), fence, w, "user.name", "user.email") }()
	select {
	case got := <-done:
		return got
	case <-time.After(time.Minute):
		t.Fatal("it took a minute")
		return Lookup{}
	}
}

// A lookup whose files name many costly paths in the project folder, each
// within its own bound, stops once the fence's lookups pass their budget,
// and gives none of your settings, as where git stops with an error; the
// same costly path named again and again by ./ conditions is resolved
// once, and the lookup goes on.
func TestIncludesBudget(t *testing.T) {
	home, write, _, _ := stopHome(t)
	project := filepath.Join(home, "w", "p")
	if err := os.MkdirAll(filepath.Join(project, strings.Repeat("a/", 150)), 0o700); err != nil {
		t.Fatal(err)
	}
	// Up two and down two again, each time opening the folder 148 deep
	// again from the project folder's descriptor.
	costly := project + "/" + strings.Repeat("a/", 150) + strings.Repeat("../../a/a/", 180)
	var many strings.Builder
	for i := range 100 {
		many.WriteString("[include]\n\tpath = " + costly + "none" + strconv.Itoa(i) + "\n")
	}
	lookup := func() Lookup {
		t.Helper()
		fence := safefile.OpenFenced(project)
		defer func() { _ = fence.Close() }()
		done := make(chan Lookup, 1)
		go func() { done <- UserConfigsIn(t.Context(), fence, &Where{GitDirs: []string{"/r/.git"}}, "user.name") }()
		select {
		case got := <-done:
			return got
		case <-time.After(time.Minute):
			t.Fatal("it took a minute")
			return Lookup{}
		}
	}
	write(".gitconfig", "[user]\n\tname = me\n"+many.String())
	if got := lookup(); len(got.Values) != 0 {
		t.Errorf("past the budget: %v", got.Values)
	}
	mine := filepath.Join(home, "q")
	if err := os.MkdirAll(filepath.Join(mine, strings.Repeat("a/", 150)), 0o700); err != nil {
		t.Fatal(err)
	}
	write("q/c", strings.Repeat("[includeIf \"gitdir:./a\"]\n\tpath = x\n", 2000))
	write(".gitconfig", "[user]\n\tname = me\n[include]\n\tpath = "+mine+"/"+strings.Repeat("a/", 150)+strings.Repeat("../", 150)+"c\n")
	if got := lookup(); got.Values["user.name"] != "me" {
		t.Errorf("./ conditions on one costly path: %v", got.Values)
	}
}

// A folder's name as GitdirQuoted writes it in a config file's
// includeIf "gitdir:" matches that folder's .git alone, for this
// machine's git and for devvm, whatever glob characters, backslashes and
// quotes the name holds: not a sibling that the name, unescaped, would
// match as a glob.
func TestGitdirQuoted(t *testing.T) {
	home, write, _, _ := stopHome(t)
	for _, name := range []string{`[wip] a*b?\c`, `q"uote`, "plain"} {
		dir := filepath.Join(home, "w", name)
		sibling := filepath.Join(home, "w", "w axbyc") // [wip] a*b?\c, as a glob
		for _, d := range []string{dir, sibling} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			git(t, d, "init", "-q")
		}
		write("inc", "[user]\n\temail = a@x\n")
		write(".gitconfig", "[includeIf \"gitdir:"+GitdirQuoted(dir)+"/\"]\n\tpath = inc\n")
		for d, want := range map[string]string{dir: "a@x", sibling: ""} {
			cmd := stubtest.Git(t.Context(), "-C", d, "config", "--get", "user.email")
			cmd.Env = append(cmd.Env, "HOME="+home, "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"))
			out, _ := cmd.Output()
			if got := strings.TrimSpace(string(out)); got != want {
				t.Errorf("%q in %s: git gives %q, want %q", name, d, got, want)
			}
			got := lookupIn(t, &Where{GitDirs: []string{filepath.Join(d, ".git")}})
			if got.Values["user.email"] != want {
				t.Errorf("%q in %s: devvm gives %v, want %q", name, d, got.Values, want)
			}
		}
	}
}

// Your files and their own settings come as git finds them; one devvm
// can't read or parse is left out, an expression that doesn't compile
// matches nothing, and with HOME relative, devvm finds no global file.
func TestUserConfigUnread(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, _ := userConfig(t.Context(), nil); len(f) != 0 {
		t.Errorf("a config that doesn't parse: %v", f)
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[a]\n\tb = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(home, ".gitconfig"), 0o200); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if f, _ := userConfig(t.Context(), nil); len(f) != 0 {
			t.Errorf("an unreadable config: %v", f)
		}
	}
	if s := UserSettings(t.Context(), "("); len(s) != 0 {
		t.Errorf("a bad expression: %v", s)
	}
	t.Setenv("HOME", "relative")
	if userHome() != "" || len(userFiles(t.Context(), nil)) != 0 {
		t.Errorf("a relative HOME: %q, %v", userHome(), userFiles(t.Context(), nil))
	}
}

// With no GIT_CONFIG_SYSTEM, the system's file is the one git was built
// with, as git var names it: an absolute path, or none.
func TestSystemFile(t *testing.T) {
	unsetenv(t, "GIT_CONFIG_SYSTEM")
	unsetenv(t, "GIT_CONFIG_NOSYSTEM")
	if f := systemFile(t.Context()); f != "" && !filepath.IsAbs(f) {
		t.Errorf("system file %q", f)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", "/s")
	if f := systemFile(t.Context()); f != "/s" {
		t.Errorf("GIT_CONFIG_SYSTEM's: %q", f)
	}
	t.Setenv("PATH", t.TempDir()) // no git
	unsetenv(t, "GIT_CONFIG_SYSTEM")
	if f := systemFile(t.Context()); f != "" {
		t.Errorf("with no git: %q", f)
	}
	if v := gitVersion(t.Context()); v != [2]int{} {
		t.Errorf("version with no git: %v", v)
	}
}
