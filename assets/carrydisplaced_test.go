package assets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A line of S/displaced that a kill cut short is no record: neither trampled nor resolve takes its path, and
// the report doesn't have its note. One that a kill left whole but for its newline is whole, and the next
// line that displaced writes starts a line of its own. Before the packages' scripts run, S/displaced has a
// whole line for cache, which trampled would name as deleted; a line cut before its last field for extra,
// which trampled names anew, and one for other, which nothing displaces; and at its end, a whole line for
// same without its newline.
func TestCarryDisplacedCutLine(t *testing.T) {
	t.Parallel()
	newer, script := at(sl, "4"), libsl
	newer.Files = map[string]string{"usr/games/sl": "choo 4", "opt/sl/extra": "the package's", "opt/sl/same": "same"}
	script.Deletes = "opt/sl/cache"
	c := newCarrier(t, installedVM(forest{"opt/sl/extra": aFile("mine"), "opt/sl/same": aFile("same"), "opt/sl/cache": aFile("cache"), "opt/sl/other": aFile("other")}, sl, libsl))
	c.archive(t, newer, script)
	planted := "./opt/sl/cache\t/opt/sl/cache: planted whole, so yours is in /var/lib/devvm/carried/opt/sl/cache\t.\n" +
		"./opt/sl/extra\t/opt/sl/extra: cut short\n" +
		"./opt/sl/other\t/opt/sl/other: cut too, so yours is in /var/lib/devvm/carried/opt/sl/other\n" +
		"./opt/sl/same\t/opt/sl/same: planted last, so yours is in /var/lib/devvm/carried/opt/sl/same\t."
	must(t, os.WriteFile(filepath.Join(c.dir, "displaced.plant"), []byte(planted), 0o600))
	// Once the run has come to the packages' scripts, the first of dpkg's calls plants the lines.
	dpkg := c.behind(t, "dpkg")
	s := `$R/` + carryMove + `/carry`
	c.fake(t, "dpkg", `if [ -e "`+s+`/scripts" ] && [ ! -e "$T/planted" ]; then /bin/cat "$T/displaced.plant" >> "`+s+`/displaced"; : > "$T/planted"; fi
exec `+dpkg+` "$@"`)
	c.whole(t)
	if _, err := os.Stat(filepath.Join(c.dir, "planted")); err != nil {
		t.Fatal("the run planted nothing: no dpkg came after the scripts' mark")
	}
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"opt/sl/cache": {"aside", "", "f 644 0:0 cache", "planted whole"},
		"opt/sl/extra": {"aside", "f 644 0:0 the package's", "f 644 0:0 mine", "a package has one of its own there now"},
		"opt/sl/other": {kind: "place", place: "f 644 0:0 other"},
		"opt/sl/same":  {"aside", "f 644 0:0 same", "f 644 0:0 same", "planted last"},
	})
	for _, cut := range []string{"cut short", "cut too", "a package's script has deleted it"} {
		if r := c.report(t); strings.Contains(r, cut) {
			t.Errorf("the report has %q:\n%s", cut, r)
		}
	}
}
