package assets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A step that fails where bash would ignore errexit if carry.sh read the
// function's status that runs it ends the run as failed, with no "devvm-carry
// done", and once it no longer fails, the next run goes on from the marks to
// the end: an install, which fit's judges run, and the end of one that a run
// that stopped in its installs had begun, which ready sweeps.
func TestCarryStepFails(t *testing.T) {
	t.Parallel()
	installing := `"$R/` + carryMove + `/carry/installing"`
	for name, tc := range map[string]struct {
		stopped bool   // a run that stopped in its installs came first
		cmd     string // the command that fails
		fails   string // a sh test of its arguments, for the one call that fails
	}{
		"an install's mark": {false, "mv", `[ "$3" = ` + installing + ` ]`},
		"a sweep's mark":    {true, "rm", `[ "$2" = ` + installing + ` ]`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, installedVM(nil, sl, libsl))
			if tc.stopped {
				waitOnce(t, c, 2)
				c.put(t, carryMove+"/carry/installing", "")
			}
			c.archive(t, sl, libsl)
			moved := c.behind(t, tc.cmd)
			c.fake(t, tc.cmd, `if `+tc.fails+`; then echo "`+tc.cmd+`: Input/output error" >&2; : > "$T/failed"; exit 1; fi
exec `+moved+` "$@"`)
			out, code := c.carry(t)
			if _, err := os.Stat(filepath.Join(c.dir, "failed")); err != nil {
				t.Fatalf("the run never came to the step that fails, exit %d:\n%s", code, out)
			}
			if code != 1 || strings.Contains(out, "devvm-carry done") {
				t.Fatalf("a step failed, and the run ended with exit %d:\n%s", code, out)
			}
			c.fake(t, tc.cmd, `exec `+moved+` "$@"`)
			c.whole(t)
			c.versionsOf(t, map[string]string{"sl": "3", "libsl": "1"})
		})
	}
}
