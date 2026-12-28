package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// scriptCommand is a script's line that runs a command: its conditions, and
// the command's name.
var scriptCommand = regexp.MustCompile(`^\s*((?:\[[^]]*\]\s*)*)([^\s#]+)`)

// badSkips are the lines of a script, as "NAME:LINE: why", that skip it for
// something skiptest has no condition for, or always, or that stop it before
// its first command, which is a skip that no report shows. Only the script's
// own lines count, up to its archive's first file.
func badSkips(name, text string) []string {
	var bad []string
	add := func(i int, why string) { bad = append(bad, name+":"+strconv.Itoa(i+1)+": "+why) }
	ran := false
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "-- ") && strings.HasSuffix(line, " --") {
			break
		}
		m := scriptCommand.FindStringSubmatch(line)
		switch {
		case m == nil:
		case m[2] == "skip":
			if _, err := skiptest.FromScript(strings.TrimSpace(m[1])); err != nil {
				add(i, err.Error())
			}
		case m[2] != "stop":
			ran = true
		case !ran:
			add(i, "it stops before the script's first command, so nothing is checked: skip instead")
		}
	}
	return bad
}

// Every script skips for conditions that the skip report knows, on any
// host, whether or not it skips here, and none stops before its first
// command.
func TestScriptSkips(t *testing.T) {
	names, err := filepath.Glob("../../testdata/script/*.txtar")
	if err != nil || len(names) == 0 {
		t.Fatalf("no scripts: %v", err)
	}
	for _, name := range names {
		text, err := os.ReadFile(name) //nolint:gosec // the repo's own scripts
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range badSkips(filepath.Base(name), string(text)) {
			t.Error(b)
		}
	}
}

// A skip with no condition, or one for something that isn't a reason to
// skip, is found, and one in a file of the script's archive isn't its own.
func TestBadSkips(t *testing.T) {
	const script = "# skip nothing\n[!exec:git] skip\n[!darwin] [!linux] skip 'why'\nskip\n[net] skip 'x'\nexec skip\n-- a --\nskip\n"
	got := badSkips("s", script)
	if len(got) != 2 || !strings.HasPrefix(got[0], "s:4: ") || !strings.HasPrefix(got[1], "s:5: [net]") {
		t.Errorf("%q, want lines 4 and 5", got)
	}
}

// A stop before a script's first command is found, whatever its condition,
// and one after it isn't.
func TestBadStops(t *testing.T) {
	for script, line := range map[string]string{
		"stop\n":                              "s:1: ",
		"# why\n\n[linux] stop 'x'\nexec a\n": "s:3: ",
		"[!exec:git] skip\nstop 'x'\n":        "s:2: ",
		"exec a\n[linux] stop 'x'\nexec b\n":  "",
		"! exec a\nstop\n":                    "",
		"-- a --\nstop\n":                     "",
	} {
		got := badSkips("s", script)
		if line == "" && len(got) > 0 || line != "" && (len(got) != 1 || !strings.HasPrefix(got[0], line+"it stops before")) {
			t.Errorf("%q: %q, want %q", script, got, line)
		}
	}
}
