package hostgit

import (
	"strings"
	"testing"
	"time"
)

// wildmatch matches as gitignore(5) documents git's globs, with
// WM_PATHNAME: * and ? stay within a folder, ** as a whole part crosses
// them, "**/" matches no folder too, brackets take ranges, classes and
// "not", a backslash quotes, and a bracket that doesn't close, or a class
// git doesn't know, matches nothing; with icase, letters in either case,
// a bracket's range too, but not a bracket's own letter.
func TestWildmatch(t *testing.T) {
	for _, c := range []struct {
		pattern, text string
		icase, want   bool
	}{
		{"foo", "foo", false, true},
		{"foo", "Foo", false, false},
		{"foo", "Foo", true, true},
		{"f?o", "f/o", false, false},
		{"f?o", "fxo", false, true},
		{"*", "a/b", false, false},
		{"*", "ab", false, true},
		{"a/*", "a/b", false, true},
		{"a/*", "a/b/c", false, false},
		{"a/*/c", "a/b/c", false, true},
		{"**", "a/b/c", false, true},
		{"**/c", "c", false, true},
		{"**/c", "a/b/c", false, true},
		{"a/**/c", "a/c", false, true},
		{"a/**/c", "a/x/y/c", false, true},
		{"a/**", "a/x/y", false, true},
		{"a/**", "a", false, false},
		{"a**b", "a/b", false, false},
		{"a**b", "axxb", false, true},
		{"[a-c]x", "bx", false, true},
		{"[a-c]x", "dx", false, false},
		{"[!a-c]x", "dx", false, true},
		{"[^a-c]x", "bx", false, false},
		{"[]]", "]", false, true},
		{"[a-]", "-", false, true},
		{"[[:digit:]]", "7", false, true},
		{"[[:digit:]]", "x", false, false},
		{"[[:nosuch:]]", "x", false, false},
		{"[[:upper:]]", "a", true, true},
		{"[A-C]", "b", true, true},
		{"[B]", "b", true, false},
		{"[/]", "/", false, false},
		{"[!a]", "/", false, false},
		{"[abc", "a", false, false},
		{"\\*", "*", false, true},
		{"\\*", "x", false, false},
		{"a\\", "a\\", false, false},
		{"[\\]]", "]", false, true},
		{"[[:]", "[", false, true},
		{"[a]", "", false, false},
		{"[\\a]", "a", false, true},
		{"[\\", "a", false, false},
		{"[a-\\c]", "b", false, true},
		{"[a-\\", "b", false, false},
		{"[[:alpha", "a", false, false},
		{"[[:alnum:]]", "7", false, true},
		{"[[:alpha:]]", "Q", false, true},
		{"[[:blank:]]", "\t", false, true},
		{"[[:cntrl:]]", "\x01", false, true},
		{"[[:graph:]]", "~", false, true},
		{"[[:graph:]]", " ", false, false},
		{"[[:lower:]]", "q", false, true},
		{"[[:lower:]]", "Q", true, true},
		{"[[:print:]]", " ", false, true},
		{"[[:punct:]]", "!", false, true},
		{"[[:punct:]]", "a", false, false},
		{"[[:space:]]", "\n", false, true},
		{"[[:space:]]", "\v", false, false},
		{"\\P", "p", true, false},
		{"\\p", "P", true, true},
		{"*/b", "a/b", false, true},
		{"*/b", "ab", false, false},
		{"a*/b", "axx/b", false, true},
		{"**a", "xa", false, true},
		{"x/**/y", "x/y", false, true},
		{"x/**\\/y", "x/a/y", false, true},
		{"*A", "xa", true, true},
		{"*[x]", "abc", false, false},
		{"a*?b", "ax/xb", false, false},
		{"**/a*?b", "q/ax/xb", false, false},
		{"[[:upper:]]", "Q", false, true},
		{"[[:xdigit:]]", "F", false, true},
		{"[[:xdigit:]]", "g", false, false},
		{"[a-c]", "B", true, true},
		{"[0-9]", "5", true, true},
		{"*a*a*a*b", "aaaaaaaaaaaa", false, false},
	} {
		var spent int
		if got, decided := wildmatch(c.pattern, c.text, c.icase, &spent); got != c.want || !decided {
			t.Errorf("wildmatch(%q, %q, icase %v) = %v, want %v", c.pattern, c.text, c.icase, got, c.want)
		}
	}
}

// A pattern of many stars against a path a VM chose, such as a git dir's,
// ends at once: wildmatch tries each place in the pattern against each in
// the text once, where git's walk, which an earlier devvm's followed, tries
// the parts of "**/a/" again for every way the a's before them could
// match, which held a launch for hours. One that's still long, past the
// lookup's steps, ends undecided, and so is every match after it.
func TestWildmatchBounded(t *testing.T) {
	long := "/" + strings.Repeat("x/", 4<<20) + "end"
	for _, c := range []struct {
		pattern, text string
		decided       bool
	}{
		{strings.Repeat("**/a/", 34) + "b", strings.Repeat("a/", 2000) + "c", true},
		{strings.Repeat("**/a/", 8) + "b", strings.Repeat("a/", 40) + "c", true},
		{strings.Repeat("**/a*", 30) + "b", strings.Repeat("a/", 2000), true},
		{"*a*a*a*a*a*a*a*a*b", strings.Repeat("a", 1<<20), false},
		{"**/github.com/org/**", long, false},
		{"/**/[0-9]*/**/z", long, false},
	} {
		type result struct{ match, decided bool }
		done := make(chan result, 1)
		go func() {
			var spent int
			m, d := wildmatch(c.pattern, c.text, false, &spent)
			done <- result{m, d}
		}()
		select {
		case got := <-done:
			if got.match || got.decided != c.decided {
				t.Errorf("%q: matched %v, decided %v", c.pattern, got.match, got.decided)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%q took 10s", c.pattern)
		}
	}
	spent := wildSteps
	if m, d := wildmatch("a", "a", false, &spent); m || d {
		t.Errorf("past the lookup's steps: matched %v, decided %v", m, d)
	}
}

// A match whose lookup runs out of steps at any point, in a bracket, a
// star's walk or a look for the next slash, is undecided and no match,
// never an answer: each pattern is matched with every count of steps left
// short of what it takes.
func TestWildmatchCutShort(t *testing.T) {
	for _, c := range []struct{ pattern, text string }{
		{"a/[a-c]x/b", "a/bx/b"},
		{"a/*/c", "a/bbb/c"},
		{"a/*", "a/bbb"},
		{"a*", "a/b"},
		{"*x", "aaax"},
		{"*x", "aaay"},
		{"**/c", "a/b/c"},
		{"a/**/c", "a/x/y/c"},
		{"a*b*c", "aXbYc"},
		{"ab", "abc"},
	} {
		var all int
		want, decided := wildmatch(c.pattern, c.text, false, &all)
		if !decided {
			t.Fatalf("%q against %q: undecided with every step", c.pattern, c.text)
		}
		for left := range all {
			spent := wildSteps - left
			if got, d := wildmatch(c.pattern, c.text, false, &spent); d || got {
				t.Errorf("%q against %q with %d of its %d steps left: matched %v, decided %v; with all, %v", c.pattern, c.text, left, all, got, d, want)
			}
		}
	}
}
