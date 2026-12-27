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

// skipCommand is a script's line that skips it, with its conditions.
var skipCommand = regexp.MustCompile(`^\s*((?:\[[^]]*\]\s*)*)skip(\s|$)`)

// badSkips are the lines of a script, as "NAME:LINE: why", that skip it for
// something skiptest has no condition for, or always. Only the script's own
// lines count, up to its archive's first file.
func badSkips(name, text string) []string {
	var bad []string
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "-- ") && strings.HasSuffix(line, " --") {
			break
		}
		m := skipCommand.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if _, err := skiptest.FromScript(strings.TrimSpace(m[1])); err != nil {
			bad = append(bad, name+":"+strconv.Itoa(i+1)+": "+err.Error())
		}
	}
	return bad
}

// Every script skips for conditions that the skip report knows, on any
// host, whether or not it skips here.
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
