package assets

import (
	"archive/tar"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// What only the user made comes back at its path with all that it had, an
// owner by name.
func TestCarryBringsTheUsersFiles(t *testing.T) {
	t.Parallel()
	c := carried(t, movedVM(forest{
		"opt/app":            anOpaque().own("777:777").mode(0o770 | fs.ModeSetgid),
		"opt/app/key":        aFile("secret").own("777:1000").mode(0o640).attr("user.note", "hello"),
		"opt/app/number":     aFile("n").own("4321:4322"),
		"opt/app/suid":       aFile("s").own("777:0").mode(0o755 | fs.ModeSetuid),
		"opt/app/pipe":       {kind: 'p', perm: 0o600},
		"opt/app/sock":       {kind: 's'},
		"opt/app/null":       {kind: 'c', body: "1:3", perm: 0o666},
		"opt/app/-dash":      aFile("dash"),
		"opt/app/100%25 %0A": aFile("percent"),
		"opt/app/back\\012":  aFile("backslash"),
		"opt/app/up":         aLink("../../../../../../etc/shadow"),
		"opt/app/nowhere":    aLink("/nowhere"),
		"srv/other name":     aName("opt/app/key"),
		"srv/empty":          anOpaque().mode(0o711),
		"usr/local/bin/mine": aFile("tool").mode(0o755),
		"usr/local/bin/late": aLink("/opt/app/nothing-yet"),
		"root/.config/x":     aFile("x").mode(0o600),
		"etc/mine.d/a":       aFile("a"),
		"var/lib/svc/data":   aFile("data").own("777:777"),
		"var/spool/cron/me":  aFile("* * * * * true").own("1000:0").mode(0o600),
	}))
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"opt/app":            {kind: "place", place: "d 2770 888:888"},
		"opt/app/key":        {kind: "place", place: "f 640 888:1000 secret user.note=hello"},
		"opt/app/number":     {kind: "place", place: "f 644 4321:4322 n"},
		"opt/app/suid":       {kind: "place", place: "f 4755 888:0 s"},
		"opt/app/pipe":       {kind: "place", place: "p 600 0:0"},
		"opt/app/sock":       {kind: "again"},
		"opt/app/null":       {kind: "place", place: "c 666 0:0"},
		"opt/app/-dash":      {kind: "place", place: "f 644 0:0 dash"},
		"opt/app/100%25 %0A": {kind: "place", place: "f 644 0:0 percent"},
		"opt/app/back\\012":  {kind: "place", place: "f 644 0:0 backslash"},
		"opt/app/up":         {kind: "place", place: "l 0:0 ../../../../../../etc/shadow"},
		"opt/app/nowhere":    {kind: "place", place: "l 0:0 /nowhere"},
		"srv/other name":     {kind: "place", place: "f 640 888:1000 secret user.note=hello"},
		"srv/empty":          {kind: "place", place: "d 711 0:0"},
		"usr/local/bin/mine": {kind: "place", place: "f 755 0:0 tool"},
		"usr/local/bin/late": {kind: "place", place: "l 0:0 /opt/app/nothing-yet"},
		"root/.config/x":     {kind: "place", place: "f 600 0:0 x"},
		"etc/mine.d/a":       {kind: "place", place: "f 644 0:0 a"},
		"var/lib/svc/data":   {kind: "place", place: "f 644 888:888 data"},
		"var/spool/cron/me":  {kind: "place", place: "f 600 1000:0 * * * * * true"},
	})
	a, err := os.Stat(filepath.Join(c.root, "opt/app/key"))
	must(t, err)
	b, err := os.Stat(filepath.Join(c.root, "srv/other name"))
	must(t, err)
	if !os.SameFile(a, b) {
		t.Error("a file's two names in two folders are two files")
	}
}

// Names that hold any byte, and very long paths.
func TestCarryHostileNames(t *testing.T) {
	onLinux(t)
	odd := forest{
		"opt/new\nline/f\n": aFile("1"), "opt/tab\tb": aFile("2").attr("user.a", "b"), "opt/bytes\xff\xfe": aFile("3"),
		"usr/local/bin/ours\xff": aFile("4"), "opt/ trailing ": aFile("5"), "opt/\\n": aFile("6"), "opt/'\"$(x)`y`*": aFile("7"),
		"etc/\xff\n": aFile("8"), "opt/x\nplace ./opt/y": aFile("10"),
		"opt/deep" + strings.Repeat("/"+strings.Repeat("d", 200), 14) + "/f": aFile("9"),
	}
	if carryReal() {
		// The fakes' marks are JSON, which has no such name.
		odd["opt/bytes\xff\xfe"] = aFile("3").attr("user.a", "c")
	}
	vm := movedVM(odd.with(forest{"opt/taken\n\xff": aFile("mine")}))
	vm.stack = vm.stack.with(forest{"opt/taken\n\xff": aFile("the stack's")})
	c := carried(t, vm)
	c.everyKind(t)
	for p, n := range odd {
		if got := c.at(t, p); !strings.HasPrefix(got, "f 644 0:0 "+n.body) || len(n.attrs) > 0 && !strings.Contains(got, "user.a="+n.attrs["user.a"]) {
			t.Errorf("%q is %q", p, got)
		}
	}
	if got := c.at(t, carryAside+"/opt/taken\n\xff"); got != "f 644 0:0 mine" {
		t.Errorf("the one that the stack has a file for is %q aside", got)
	}
}

// Where the new stack or the new system has something of its own, the
// user's is aside and named, whatever the two are, and nothing in the new
// system changes.
func TestCarryPutsAsideWhatHasNoPlace(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"usr/local/bin/eza":  aFile("mine").mode(0o755).own("777:777"),
		"usr/local/bin/same": aFile("same"),
		"usr/local/bin/perm": aFile("perm").mode(0o700),
		"opt/filefolder":     aFile("a file"),
		"opt/folderfile/in":  aFile("inside"),
		"opt/linkfile":       aLink("x"),
		"etc/newer.conf":     aFile("mine"),
		"etc/made.conf":      aFile("mine"),
		"root/dir":           aDir().mode(0o700),
		"root/dir/secret":    aFile("secret"),
	})
	vm.stack = vm.stack.with(forest{
		"usr/local/bin/eza": aFile("theirs").mode(0o755), "usr/local/bin/same": aFile("same"), "usr/local/bin/perm": aFile("perm"),
		"opt/filefolder/x": aFile("x"), "opt/folderfile": aFile("theirs"), "opt/linkfile": aFile("theirs"), "etc/newer.conf": aFile("theirs"),
		"root/dir/secret": aFile("theirs"),
	})
	vm.made["etc/made.conf"] = aFile("made")
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"usr/local/bin/eza":  {"aside", "f 755 0:0 theirs", "f 755 888:888 mine", "the new stack has one of its own there"},
		"usr/local/bin/same": {"place", "f 644 0:0 same", "", ""},
		"usr/local/bin/perm": {"aside", "f 644 0:0 perm", "f 700 0:0 perm", "/var/lib/devvm/carried/usr/local/bin/perm"},
		"opt/filefolder":     {"aside", "d 755 0:0", "f 644 0:0 a file", "the new stack has"},
		"opt/folderfile":     {"aside", "f 644 0:0 theirs", "d 755 0:0", "the new stack has something else there"},
		"opt/folderfile/in":  {"aside", "", "f 644 0:0 inside", ""},
		"opt/linkfile":       {"aside", "f 644 0:0 theirs", "l 0:0 x", "the new stack has"},
		"etc/newer.conf":     {"aside", "f 644 0:0 theirs", "f 644 0:0 mine", "the new stack has"},
		"etc/made.conf":      {"aside", "f 644 0:0 made", "f 644 0:0 mine", "the new system has made one of its own there"},
		"root/dir/secret":    {"aside", "f 644 0:0 theirs", "f 644 0:0 secret", "the new stack has"},
	})
	// A folder that carried makes for what's in it shows nobody else what the
	// old one didn't.
	if got := c.at(t, carryAside+"/root"); got != "d 700 0:0" {
		t.Errorf("carried's root is %q", got)
	}
}

// Another carry's files are in carried already, and stay.
func TestCarryKeepsWhatIsCarriedAlready(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"opt/a/tool": aFile("second"), "opt/b": aFile("second"), "opt/file/x": aFile("x"), "opt/file/y": aFile("y"),
		"opt/whole": aDir().mode(0o700).own("777:777"), "opt/whole/f": aFile("secret"), "opt/open/f": aFile("secret"),
	})
	vm.stack = vm.stack.with(forest{
		"opt/a/tool": aFile("theirs"), "opt/b": aFile("theirs"), "opt/file/x": aFile("theirs"), "opt/file/y": aFile("theirs"), "opt/whole": aFile("theirs"), "opt/open/f": aFile("theirs"),
	})
	c := newCarrier(t, vm)
	c.plant(t, carryAside, forest{
		"opt": aDir().mode(0o700), "opt/a": aDir().mode(0o700), "opt/a/tool": aFile("first"), "opt/a/tool.1": aFile("one"), "opt/b/was": aFile("a folder"),
		"opt/file": aFile("first"), "opt/whole": aDir().mode(0o755), "opt/whole/f": aFile("first"), "opt/open": aDir().mode(0o755).own("1000:1000"),
	})
	c.whole(t)
	for p, want := range map[string]string{
		"opt/a/tool": "f 644 0:0 first", "opt/a/tool.1": "f 644 0:0 one", "opt/a/tool.2": "f 644 0:0 second",
		"opt/b/was": "f 644 0:0 a folder", "opt/b.1": "f 644 0:0 second",
		// What goes below a file of an earlier carry's stays together, and a
		// folder that others may read gets nothing more.
		"opt/file": "f 644 0:0 first", "opt/file.1": "d 700 0:0", "opt/file.1/x": "f 644 0:0 x", "opt/file.1/y": "f 644 0:0 y",
		"opt/whole": "d 755 0:0", "opt/whole/f": "f 644 0:0 first", "opt/whole.1": "d 700 888:888", "opt/whole.1/f": "f 644 0:0 secret",
		"opt/open/f": "", "opt/open.1": "d 700 0:0", "opt/open.1/f": "f 644 0:0 secret",
	} {
		if got := c.at(t, carryAside+"/"+p); got != want {
			t.Errorf("%s is %q, want %q", p, got, want)
		}
	}
	if r := c.report(t); !strings.Contains(r, "/opt/a/tool: it's /var/lib/devvm/carried/opt/a/tool.2, as an earlier one was in its place\n") {
		t.Errorf("the report doesn't say where it is:\n%s", r)
	}
}

// Edits below /etc go over the new stack's, whose own version is beside
// one that changed too.
func TestCarryEdits(t *testing.T) {
	t.Parallel()
	c := carried(t, movedVM(forest{
		"etc/git.conf":              aFile("git 1\nmine\n").own("0:777").mode(0o640),
		"etc/git.conf.dpkg-dist":    aFile("the user's own"),
		"etc/plain":                 aFile("mine"),
		"etc/moded":                 aFile("moded").mode(0o600).own("777:0"),
		"etc/link":                  aLink("elsewhere"),
		"etc/ssh/sshd_config":       aFile("Port 23\n"),
		"etc/tool.conf":             aFile("tool\n"),
		"etc/cron.weekly":           anOpaque(),
		"etc/cron.weekly/mine":      aFile("mine"),
		"etc/skel":                  aDir().mode(0o750),
		"etc/ld.so.cache":           aFile("cache"),
		"etc/passwd-":               aFile("backup"),
		"etc/ssl/certs/abc.pem":     aLink("/usr/share/ca-certificates/abc.crt"),
		"etc/ssl/certs/0123abcd.0":  aLink("abc.pem"),
		"etc/ssl/certs/own.pem":     aFile("own"),
		"etc/ssl/certs/linked.pem":  aLink("/opt/own.pem"),
		"etc/sudoers.d/devvm-proxy": aFile("x"),
		"etc/sudoers.d/mine":        aFile("mine").mode(0o440),
	}))
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/git.conf":              {kind: "place", place: "f 640 0:888 git 1\nmine\n"},
		"etc/git.conf.dpkg-dist":    {kind: "place", place: "f 644 0:0 the user's own"},
		"etc/plain":                 {kind: "place", place: "f 644 0:0 mine"},
		"etc/moded":                 {kind: "place", place: "f 600 888:0 moded"},
		"etc/link":                  {kind: "place", place: "l 0:0 elsewhere"},
		"etc/ssh/sshd_config":       {kind: "place", place: "f 644 0:0 Port 23\n"},
		"etc/tool.conf":             {kind: "dpkg", place: "f 644 0:0 tool\n"},
		"etc/cron.weekly":           {kind: "place", place: "d 755 0:0", said: "replaced whole"},
		"etc/cron.weekly/mine":      {kind: "place", place: "f 644 0:0 mine"},
		"etc/skel":                  {kind: "place", place: "d 750 0:0"},
		"etc/ld.so.cache":           {kind: "again"},
		"etc/passwd-":               {kind: "again"},
		"etc/ssl/certs/abc.pem":     {kind: "again"},
		"etc/ssl/certs/0123abcd.0":  {kind: "again"},
		"etc/ssl/certs/own.pem":     {kind: "place", place: "f 644 0:0 own"},
		"etc/ssl/certs/linked.pem":  {kind: "place", place: "l 0:0 /opt/own.pem"},
		"etc/sudoers.d/devvm-proxy": {kind: "again"},
		"etc/sudoers.d/mine":        {kind: "place", place: "f 440 0:0 mine"},
	})
	for p, want := range map[string]string{
		"etc/git.conf.dpkg-dist.1": "f 644 0:0 git 2\n", "etc/ssh/sshd_config.ucf-dist": "f 644 0:0 Port 22 # 2\n",
		"etc/plain.dpkg-dist": "", "etc/cron.weekly/stock": "f 644 0:0 stock", // named, not deleted again
	} {
		if got := c.at(t, p); got != want {
			t.Errorf("%s is %q, want %q", p, got, want)
		}
	}
}

// What dpkg and ucf wrote below /etc as the user upgraded isn't an edit.
func TestCarryUpgradesAreNotEdits(t *testing.T) {
	t.Parallel()
	c := carried(t, movedVM(forest{
		"etc/git.conf": aFile("git 1.5\n"), "etc/ssh/sshd_config": aFile("Port 22 # 1.5\n"),
		"var/lib/dpkg/status":     aFile(strings.ReplaceAll(carryStack("2")["var/lib/dpkg/status"].body, md5Of("git 2\n"), md5Of("git 1.5\n"))),
		"var/lib/ucf/hashfile":    aFile(md5Of("Port 22 # 1.5\n") + "  /etc/ssh/sshd_config\n"),
		"etc/tool.conf.dpkg-old":  aFile("tool\n"),
		"etc/tool.conf.dpkg-dist": aFile("another"),
	}))
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/git.conf":            {kind: "dpkg", place: "f 644 0:0 git 2\n"},
		"etc/ssh/sshd_config":     {kind: "dpkg", place: "f 644 0:0 Port 22 # 2\n"},
		"etc/tool.conf.dpkg-old":  {kind: "again"},
		"etc/tool.conf.dpkg-dist": {kind: "place", place: "f 644 0:0 another"},
	})
}

// The files that the machine writes in too keep the user's lines, and get
// the new system's own, not the old one's.
func TestCarryMixedFiles(t *testing.T) {
	t.Parallel()
	lima := func(s string) string { return "#LIMA-START\n" + s + "\n#LIMA-END\n" }
	vm := movedVM(forest{
		"etc/hosts":                aFile("127.0.0.1 localhost\n10.0.0.1 db\n127.0.1.1 vm\n192.168.5.2\thost.lima.internal\n# devvm links begin\n127.77.0.1 old\n# devvm links end\n"),
		"etc/environment":          aFile("PATH=/usr/bin\n" + lima("HTTP_PROXY=old") + "MINE=1\n"),
		"etc/fstab":                aFile("# devvm\n# devvm-init begin\nold\n# devvm-init end\n"),
		"root/.docker/config.json": aFile(`{"proxies":{"default":{"httpProxy":"old"}},"auths":{"x":{"auth":"y"}}}`).mode(0o600),
	})
	vm.made = vm.made.with(forest{
		"etc/hosts":                aFile("127.0.0.1 localhost\n127.0.1.1 vm\n192.168.5.2\thost.lima.internal\n# devvm links begin\n127.77.0.1 new\n# devvm links end\n"),
		"etc/environment":          aFile("PATH=/usr/bin\n" + lima("HTTP_PROXY=new")),
		"etc/fstab":                aFile("# devvm\n# devvm-init begin\nnew\n# devvm-init end\n"),
		"root/.docker/config.json": aFile(`{"proxies":{"default":{"httpProxy":"new"}}}`).mode(0o600),
	})
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq")
	}
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/hosts":       {kind: "place", place: "f 644 0:0 127.0.0.1 localhost\n10.0.0.1 db\n127.0.1.1 vm\n192.168.5.2\thost.lima.internal\n# devvm links begin\n127.77.0.1 new\n# devvm links end\n"},
		"etc/environment": {kind: "place", place: "f 644 0:0 PATH=/usr/bin\nMINE=1\n" + lima("HTTP_PROXY=new")},
		"etc/fstab":       {kind: "again", place: "f 644 0:0 # devvm\n# devvm-init begin\nnew\n# devvm-init end\n"},
	})
	got := strings.Join(strings.Fields(c.at(t, "root/.docker/config.json")), "")
	if got != `f6000:0{"auths":{"x":{"auth":"y"}},"proxies":{"default":{"httpProxy":"new"}}}` {
		t.Errorf("root's Docker settings are %s", got)
	}
}

// What a package had is dpkg's when dpkg can give it back, and otherwise
// aside with the package's records, until something installs it again.
func TestCarryPackages(t *testing.T) {
	t.Parallel()
	old := carryStack("1")
	vm := movedVM(forest{
		"var/lib/dpkg/status": aFile(strings.Replace(old["var/lib/dpkg/status"].body, "Version: 5", "Version: 6", 1) +
			"Package: sl\nStatus: install ok installed\nArchitecture: amd64\nVersion: 3\nConffiles:\n /etc/sl.conf " + md5Of("sl\n") + "\n\n"),
		"var/lib/dpkg/info/sl.list":                       aFile("/.\n/etc\n/etc/sl.conf\n/usr\n/usr/games\n/usr/games/sl\n/usr/games/sl-e\n/usr/share\n/usr/share/sl\n/usr/share/sl/x\n"),
		"var/lib/dpkg/info/sl.md5sums":                    aFile(md5Of("choo") + "  usr/games/sl\n" + md5Of("x") + "  usr/share/sl/x\n"),
		"var/lib/dpkg/info/tool:amd64.list":               old["var/lib/dpkg/info/tool:amd64.list"],
		"var/lib/dpkg/info/tool:amd64.md5sums":            aFile(md5Of("tool 6") + "  usr/bin/tool\n"),
		"var/lib/dpkg/statoverride":                       aFile("root adm 750 /usr/bin/git\n"),
		"usr/bin/tool":                                    aFile("tool 6").mode(0o755),
		"usr/bin/git":                                     aFile("git 1").mode(0o700),
		"usr/share/doc/git/readme":                        aFile("readme"),
		"etc/sl.conf":                                     aFile("mine\n"),
		"usr/games":                                       anOpaque(),
		"usr/games/sl":                                    aFile("choo").mode(0o755),
		"usr/games/sl-e":                                  aLink("sl"),
		"usr/share/sl":                                    anOpaque(),
		"usr/share/sl/x":                                  aFile("x edited"),
		"usr/share/sl/user":                               aFile("the user's"),
		"usr/lib/python3/__pycache__":                     anOpaque(),
		"usr/lib/python3/__pycache__/mod.cpython-314.pyc": aFile("compiled"),
		"usr/local/bin/ours":                              aFile("changed").mode(0o755),
		"var/cache/x":                                     aFile("x"),
	})
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"usr/bin/tool":                {kind: "aside", place: "f 755 0:0 tool", aside: "f 755 0:0 tool 6"},
		"usr/bin/git":                 {"aside", "f 755 0:0 git 2", "f 700 0:0 git 1", "it was root:root's with mode 700, and the new stack has it as root:root's with mode 755"},
		"usr/share/doc/git/readme":    {kind: "dpkg", place: "f 644 0:0 readme"},
		"etc/sl.conf":                 {kind: "place", place: "f 644 0:0 mine\n"},
		"usr/games/sl":                {kind: "aside", aside: "f 755 0:0 choo"},
		"usr/games/sl-e":              {kind: "aside", aside: "l 0:0 sl"},
		"usr/share/sl/x":              {"aside", "", "f 644 0:0 x edited", "it isn't as its package sl had it"},
		"usr/share/sl/user":           {kind: "place", place: "f 644 0:0 the user's"},
		"usr/lib/python3/__pycache__": {kind: "again"},
		"usr/lib/python3/__pycache__/mod.cpython-314.pyc": {kind: "again"},
		"usr/local/bin/ours":                              {"aside", "f 755 0:0 devvm's", "f 755 0:0 changed", "you changed it, and the new stack has its own"},
		"var/cache/x":                                     {kind: "again"},
		"var/lib/dpkg/statoverride":                       {"aside", "", "f 644 0:0 root adm 750 /usr/bin/git\n", "rules of your own"},
		// dpkg has it as a removed package's, whose settings are still there.
		"var/lib/dpkg/info/sl.list": {kind: "aside", place: "f 644 0:0 /etc/sl.conf\n", aside: "f 644 0:0 " + vm.changed["var/lib/dpkg/info/sl.list"].body},
	})
	if got := c.read(t, carryAside+"/var/lib/dpkg/status"); !regexp.MustCompile(`^Package: tool\n(.+\n)+Version: 6\n(.+\n)+\nPackage: sl\n(.+\n)+\n$`).MatchString(got) {
		t.Errorf("the lost packages' entries are\n%s", got)
	}
	r := c.report(t)
	for _, want := range []string{"package sl 3: it isn't installed: no source has it. ", "package tool: you had 6, and it's 5 now: no source has it. "} {
		if strings.Count(r, want) != 1 {
			t.Errorf("the report doesn't say %q once:\n%s", want, r)
		}
	}
}

// What the VM deleted of the old stack's is never deleted again, and is
// named when the new stack has it.
func TestCarryDeletions(t *testing.T) {
	t.Parallel()
	c := carried(t, movedVM(forest{
		"etc/plain": aGap(), "usr/bin/git": aGap(), "usr/share/doc/git": aGap(), "usr/share/only-old": aGap(), "etc/ssl/certs/abc.pem": aGap(),
	}))
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/plain":             {"dpkg", "f 644 0:0 plain", "", "you deleted it, and the new stack has it again"},
		"usr/bin/git":           {"dpkg", "f 755 0:0 git 2", "", "you deleted it"},
		"usr/share/doc/git":     {"dpkg", "d 755 0:0", "", "you deleted it"},
		"usr/share/only-old":    {kind: "dpkg"},
		"etc/ssl/certs/abc.pem": {kind: "dpkg"},
	})
}

// A package that the user purged is purged again, with nothing to say of it.
func TestCarryRemovedPackage(t *testing.T) {
	t.Parallel()
	status, _, _ := strings.Cut(carryStack("1")["var/lib/dpkg/status"].body, "Package: tool")
	c := carried(t, movedVM(forest{
		"usr/bin/tool": aGap(), "etc/tool.conf": aGap(), "var/lib/dpkg/info/tool:amd64.list": aGap(), "var/lib/dpkg/info/tool:amd64.md5sums": aGap(),
		"var/lib/dpkg/status": aFile(status),
	}))
	c.expect(t, map[string]expect{"usr/bin/tool": {kind: "dpkg"}, "etc/tool.conf": {kind: "dpkg"}})
	if got := carryHas(t, c, "tool"); got != "" {
		t.Errorf("dpkg has tool as %q", got)
	}
	if r := c.report(t); r != carryRenumbered {
		t.Errorf("the report is\n%s", r)
	}
}

// Logs are beside the new system's own, and only what a boot or a program
// makes again is left out.
func TestCarryLogsAndState(t *testing.T) {
	t.Parallel()
	changed := forest{
		"var/log/app.log":                            aFile("app"),
		"var/log/dpkg.log":                           aFile("old"),
		"var/log/same.log":                           aFile("same"),
		"var/log/mine.log":                           aFile("").own("1000:1000").mode(0o600),
		"var/log/twice.log":                          aFile("old"),
		"var/log/journal/m/system.journal":           aFile("journal"),
		"var/tmp/keep":                               aFile("keep"),
		"var/tmp/systemd-private-1-x/tmp":            aFile("x"),
		"tmp/x":                                      aFile("tmp"),
		"var/lib/systemd/linger/me":                  aFile(""),
		"var/lib/systemd/coredump/core":              aFile("core"),
		"var/lib/systemd/random-seed":                aFile("seed"),
		"var/lib/systemd/credential.secret":          aFile("secret").mode(0o400),
		"var/lib/devvm-ca/ca.crt":                    aFile("ca"),
		"usr/local/bin/lima-guestagent":              aFile("agent"),
		"home/me/below-the-mount":                    aFile("x"),
		"nix/var/nix/profiles/default":               aLink("default-1-link"),
		"etc/systemd/system/lima-guestagent.service": aFile("unit"),
		"usr/lib/modules/7.0.0-1-generic":            aDir(),
		"usr/lib/modules/7.0.0-2-mine/x.ko":          aFile("module"),
	}
	vm := movedVM(changed)
	vm.made = vm.made.with(forest{
		"var/log/dpkg.log": aFile("new"), "var/log/same.log": aFile("same"), "var/log/twice.log": aFile("new"),
		"var/log/twice.log.previous": aFile("one"), "var/log/journal/m/system.journal": aFile("running"),
		"var/log/mine.log": aFile(""),
	})
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"var/log/app.log":                   {kind: "place", place: "f 644 0:0 app"},
		"var/log/dpkg.log":                  {kind: "place", place: "f 644 0:0 new"},
		"var/log/dpkg.log.previous":         {place: "f 644 0:0 old"},
		"var/log/same.log.previous":         {},
		"var/log/mine.log":                  {kind: "place", place: "f 644 0:0 "},
		"var/log/mine.log.previous":         {place: "f 600 1000:1000 "},
		"var/log/twice.log.previous":        {place: "f 644 0:0 one"},
		"var/log/twice.log.previous.1":      {place: "f 644 0:0 old"},
		"var/tmp/keep":                      {kind: "place", place: "f 644 0:0 keep"},
		"var/tmp/systemd-private-1-x/tmp":   {kind: "again"},
		"tmp/x":                             {kind: "again"},
		"var/lib/systemd/linger/me":         {kind: "place", place: "f 644 0:0 "},
		"var/lib/systemd/coredump/core":     {kind: "place", place: "f 644 0:0 core"},
		"var/lib/systemd/random-seed":       {kind: "again"},
		"var/lib/systemd/credential.secret": {kind: "place", place: "f 400 0:0 secret"},
		"var/lib/devvm-ca/ca.crt":           {kind: "again"},
		"usr/local/bin/lima-guestagent":     {kind: "again"},
		"home/me/below-the-mount":           {"aside", "", "f 644 0:0 x", "something is mounted over its folder"},
		"nix/var/nix/profiles/default":      {kind: "again"},
		"usr/lib/modules/7.0.0-1-generic":   {kind: "again"},
		"usr/lib/modules/7.0.0-2-mine/x.ko": {kind: "place", place: "f 644 0:0 module"},
	})

	// A /tmp that outlived boots is the user's.
	vm.changed = vm.changed.with(forest{"etc/systemd/system/tmp.mount": aLink("/dev/null")})
	c = carried(t, vm)
	c.expect(t, map[string]expect{"tmp/x": {kind: "place", place: "f 644 0:0 tmp"}})
}

// A clone of --clone's is whole again where it was, outside /home, and one
// below /home was never in the system layer.
func TestCarryClones(t *testing.T) {
	t.Parallel()
	git := func(at string) forest {
		return forest{
			at + "/.git/HEAD": aFile("ref: refs/heads/main\n").own("1000:1000"), at + "/.git/refs/stash": aFile("stash").own("1000:1000"),
			at + "/.git/objects/ab/cd": aFile("commit").own("1000:1000").mode(0o444), at + "/uncommitted": aFile("work").own("1000:1000"),
		}
	}
	changed := forest{}
	for _, at := range []string{"Users/me/proj", "var/lib/devvm/clone"} {
		maps.Copy(changed, git(at))
	}
	vm := movedVM(changed)
	vm.made = vm.made.with(git("home/me/proj"))
	c := carried(t, vm)
	c.everyKind(t)
	for _, at := range []string{"Users/me/proj", "var/lib/devvm/clone", "home/me/proj"} {
		for p, n := range git(at) {
			if got := c.at(t, p); !strings.HasPrefix(got, "f ") || !strings.HasSuffix(got, " 1000:1000 "+n.body) {
				t.Errorf("%s is %q", p, got)
			}
		}
	}
	if r := c.report(t); r != carryRenumbered {
		t.Errorf("the report has\n%s", r)
	}
}

// Another overlay's folders, and what a renamed folder of the old stack's
// has, come aside with their marks and whiteouts, by number.
func TestCarryOverlayData(t *testing.T) {
	t.Parallel()
	c := carried(t, movedVM(forest{
		"var/lib/containers/l1/diff":      aDir().attr("trusted.overlay.overlay.opaque", "y").own("777:777"),
		"var/lib/containers/l1/diff/file": aFile("f").own("777:777"),
		"usr/share/moved":                 aDir().attr("trusted.overlay.redirect", "/usr/share/was"),
		"usr/share/moved/mine":            aFile("mine").own("777:777"),
		"usr/share/moved/deleted":         aGap(),
	}))
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"var/lib/containers/l1/diff":      {"aside", "", "d 755 777:777 trusted.overlay.overlay.opaque=y", "another overlay's marks"},
		"var/lib/containers/l1/diff/file": {kind: "aside", aside: "f 644 777:777 f"},
		"usr/share/moved":                 {"aside", "", "d 755 0:0 trusted.overlay.redirect=/usr/share/was", "renamed"},
		"usr/share/moved/mine":            {kind: "aside", aside: "f 644 777:777 mine"},
	})
	if got := c.at(t, carryAside+"/usr/share/moved/deleted"); !strings.HasPrefix(got, "c ") {
		t.Errorf("the whiteout is %q", got)
	}
}

// On 0.2.1's root, a file from before the VM's first boot is the old
// layer's or the user's: nothing says which, so it's never left out.
func TestCarryOlderThanTheFirstBoot(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"opt/old": aFile("whose?"), "opt/both": aFile("same"), "usr/local/bin/layers": aFile("old layer").mode(0o755),
		"etc/plain": aFile("changed"), "etc/moded": aFile("moded").mode(0o600), "var/log/old.log": aFile("log"),
	})
	vm.first = later()
	vm.stack = vm.stack.with(forest{"opt/both": aFile("same"), "usr/local/bin/layers": aFile("new layer").mode(0o755)})
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"opt/old":              {"aside", "", "f 644 0:0 whose?", "before the VM first started"},
		"opt/both":             {kind: "place", place: "f 644 0:0 same"},
		"usr/local/bin/layers": {"aside", "f 755 0:0 new layer", "f 755 0:0 old layer", "before the VM first started"},
		"etc/plain":            {"aside", "f 644 0:0 plain", "f 644 0:0 changed", "before the VM first started"},
		"etc/moded":            {"aside", "f 644 0:0 moded", "f 600 0:0 moded", "before the VM first started"},
		"var/log/old.log":      {kind: "place", place: "f 644 0:0 log"},
	})
	vm.first = "1"
	c = carried(t, vm)
	c.expect(t, map[string]expect{"opt/old": {kind: "place", place: "f 644 0:0 whose?"}, "etc/plain": {kind: "place", place: "f 644 0:0 changed"}})
}

// The user's accounts, their passwords, shells and groups.
func TestCarryAccounts(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"etc/passwd": aFile("root:x:0:0:Boss:/root:/usr/bin/zsh\napp:x:777:777::/:/bin/false\nme:x:1000:1000:Me,,,:/home/me:/usr/bin/zsh\n" +
			"bob:x:1001:1001:Bob:/home/bob:/bin/sh\nsvc:x:888:888::/:/bin/false\n"),
		"etc/group":   aFile("root:x:0:\napp:x:777:me\nme:x:1000:\nsudo:x:27:me,bob\nbob:x:1001:\nsvc:x:888:bob,ghost\nshared:x:1002:me\n"),
		"etc/shadow":  aFile("root:$y$j9T$rootrootroot:1::::::\napp:!:1::::::\nme:$y$j9T$mememememe:1::::::\nbob:$y$j9T$bobbobbob:1::::::\nsvc:!:1::::::\n"),
		"etc/subuid":  aFile("me:200000:65536\nbob:300000:65536\n"),
		"usr/bin/zsh": aFile("zsh").mode(0o755),
		"srv/svc":     aFile("svc").own("888:888"),
	})
	vm.made["etc/subuid"] = aFile("me:100000:65536\n")
	vm.made["home/me/svc"] = aFile("svc's").own("888:888")
	c := carried(t, vm)
	c.everyKind(t)
	for p, want := range map[string]string{
		"etc/passwd": "root:x:0:0:Boss:/root:/usr/bin/zsh\napp:x:888:888::/:/bin/false\nstack:x:777:777::/:/bin/false\nme:x:1000:1000:Me,,,:/home/me:/usr/bin/zsh\n" +
			"bob:x:1001:1001:Bob:/home/bob:/bin/sh\nsvc:x:999:999::/:/bin/false\n",
		"etc/group":  "root:x:0:\napp:x:888:me\nstack:x:777:\nme:x:1000:\nsudo:x:27:me,bob\nbob:x:1001:\nsvc:x:999:bob\nshared:x:1002:me\n",
		"etc/shadow": "root:$y$j9T$rootrootroot:1::::::\napp:!:2::::::\nstack:!:2::::::\nme:$y$j9T$mememememe:1::::::\nbob:$y$j9T$bobbobbob:1::::::\nsvc:!:1::::::\n",
		"etc/subuid": "me:200000:65536\nbob:300000:65536\n",
	} {
		if got := c.read(t, p); got != want {
			t.Errorf("%s is\n%s\nwant\n%s", p, got, want)
		}
	}
	if got := c.at(t, "etc/shadow"); !strings.HasPrefix(got, "f 640 0:0 ") {
		t.Errorf("/etc/shadow is %.12q", got)
	}
	c.expect(t, map[string]expect{"srv/svc": {kind: "place", place: "f 644 999:999 svc"}})
	r := c.report(t)
	for _, want := range []string{
		"user svc was number 888 and is 999 now", "group svc was number 888 and is 999 now", "user app was number 777 and is 888 now",
		`: sudo find /home -xdev \( -uid 888 -execdir chown -h svc {} + \)` + "\n",
		`: sudo find /home -xdev \( -gid 888 -execdir chgrp -h svc {} + \)` + "\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("the report doesn't say %q:\n%s", want, r)
		}
	}

	delete(vm.changed, "usr/bin/zsh")
	c = carried(t, vm)
	if r := c.report(t); !strings.Contains(r, "user me had the shell /usr/bin/zsh, which the new system doesn't have, so it's /bin/bash now\n") {
		t.Errorf("the report doesn't name the shell:\n%s", r)
	}
}

// Accounts that share a number, have several ranges, or changed in ways
// that a new system would take back.
func TestCarryOddAccounts(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"etc/passwd": aFile("root:x:0:0:root:/root:/bin/bash\ntoor:x:0:0:Too:/root:/bin/bash\napp:x:777:777:The app:/:/bin/false\nme:x:1000:27::/home/me:/bin/bash\n" +
			"svc:x:888:888::/:/bin/false\nnext:x:999:999::/:/bin/false\n"),
		"etc/group":   aFile("root:x:0:\napp:x:777:\nme:x:1000:\nsudo:x:27:\nadm:x:4:\nsvc:x:888:\nnext:x:999:\n"),
		"etc/shadow":  aFile("root:*:1::::::\ntoor:!:1::::::\napp:!:1::::::\nme:!:1:0:90:7:::\nsvc:!:1::::::\nnext:!:1::::::\n"),
		"etc/gshadow": aFile("sudo:$y$j9T$sudosudosudo::\n"),
		"etc/subuid":  aFile("me:200000:65536\nme:400000:65536\n888:600000:65536\nghost:700000:65536\n"),
	})
	vm.made["etc/subuid"] = aFile("me:100000:65536\nstack:800000:65536\n")
	vm.made["etc/group"] = aFile(newGroup + "adm:x:4:me\n")
	for _, u := range []string{"777", "888"} {
		vm.made["home/me/"+u] = aFile("x").own(u + ":0")
	}
	c := carried(t, vm)
	for p, want := range map[string]string{
		"etc/passwd": "root:x:0:0:root:/root:/bin/bash\napp:x:888:888::/:/bin/false\nstack:x:777:777::/:/bin/false\nme:x:1000:27::/home/me:/bin/bash\n" +
			"toor:x:0:0:Too:/root:/bin/bash\nsvc:x:998:998::/:/bin/false\nnext:x:999:999::/:/bin/false\n",
		"etc/subuid":  "me:200000:65536\nme:400000:65536\n998:600000:65536\nstack:800000:65536\n",
		"etc/gshadow": "sudo:$y$j9T$sudosudosudo::\n",
		"etc/shadow":  "root:*:2::::::\napp:!:2::::::\nstack:!:2::::::\nme:!:2:0:90:7:::\ntoor:!:1::::::\nsvc:!:1::::::\nnext:!:1::::::\n",
	} {
		if got := c.read(t, p); got != want {
			t.Errorf("%s is\n%s\nwant\n%s", p, got, want)
		}
	}
	if got := c.at(t, "etc/gshadow"); !strings.HasPrefix(got, "f 640 ") {
		t.Errorf("/etc/gshadow is %.12q", got)
	}
	r := c.report(t)
	for _, want := range []string{
		"user me wasn't in the group adm, and is in it again\n",
		"user app had the name The app, and has the new stack's, \n",
		"/etc/subuid had numbers for ghost, who has no account\n",
		// One command, as a second one would take what the first gave.
		`sudo find /home -xdev \( -uid 777 -execdir chown -h app {} + -o -uid 888 -execdir chown -h svc {} + \)` + "\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("the report doesn't say %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "toor") {
		t.Errorf("the report names root's second name:\n%s", r)
	}
}

// Numbers that more than one name has, or none, and passwords of groups.
func TestCarrySharedNumbers(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"etc/passwd":  aFile("toor:x:0:0:Too:/root:/bin/bash\n" + oldUsers + "first:x:555:555::/:/bin/false\nknown:x:555:555::/:/bin/false\nsvc:x:888:888::/:/bin/false\n"),
		"etc/group":   aFile(strings.Replace(oldGroup, "root:", "wheel:", 1) + "first:x:555:\nknown:x:555:\nsvc:x:888:\n"),
		"etc/gshadow": aFile("sudo:$y$j9T$sudosudosudo::\n").mode(0o640),
		"opt/r":       aFile("root's"), "opt/f": aFile("first's").own("555:555"),
		// The new system has made this one again, as known's.
		"opt/k": aFile("known's").own("555:555"),
		// Nobody has these, and svc can't have its own number.
		"srv/999": aFile("x").own("999:999"), "srv/556": aFile("x").own("556:556"),
	})
	vm.made = vm.made.with(forest{
		"etc/passwd": aFile(newUsers + "known:x:556:556::/:/bin/false\n"), "etc/group": aFile(newGroup + "known:x:556:\n"),
		"etc/gshadow": aFile("sudo:!::me\n").mode(0o640), "home/me/998": aFile("x").own("998:998"),
		"opt/k": aFile("known's").own("556:556"),
	})
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"opt/r": {kind: "place", place: "f 644 0:0 root's"}, "opt/f": {kind: "place", place: "f 644 556:556 first's"}, "opt/k": {kind: "place", place: "f 644 556:556 known's"},
		"srv/999": {kind: "place", place: "f 644 999:999 x"}, "srv/556": {kind: "place", place: "f 644 556:556 x"},
	})
	for p, want := range map[string]string{
		"etc/passwd":  newUsers + "known:x:556:556::/:/bin/false\ntoor:x:0:0:Too:/root:/bin/bash\nfirst:x:556:556::/:/bin/false\nsvc:x:997:997::/:/bin/false\n",
		"etc/group":   newGroup + "known:x:556:\nwheel:x:0:\nfirst:x:556:\nsvc:x:997:\n",
		"etc/gshadow": "sudo:$y$j9T$sudosudosudo::me\n",
	} {
		if got := c.read(t, p); got != want {
			t.Errorf("%s is\n%s\nwant\n%s", p, got, want)
		}
	}
	r := c.report(t)
	for _, want := range []string{"files that had the user number 556, which was no account's, are known's now\n", "files that had the group number 556, which was no group's, are known's now\n"} {
		if !strings.Contains(r, want) {
			t.Errorf("the report doesn't say %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "toor") || strings.Contains(r, "wheel") {
		t.Errorf("the report names root's second name:\n%s", r)
	}
}

// A home that root can't read whole, as with a folder that a program of
// the user's has mounted there, doesn't stop the carry.
func TestCarryUnreadableHome(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{"opt/a": aFile("a")})
	vm.made["home/me/app"] = aFile("x").own("777:0")
	c := newCarrier(t, vm)
	find := c.behind(t, "find")
	c.fake(t, "find", find+` "$@"; rc=$?
case "$PWD $*" in "$R/home "* | *" $R/home "*) echo "find: './me/mnt': Permission denied" >&2; exit 1 ;; esac
exit $rc`)
	c.whole(t)
	c.expect(t, map[string]expect{"opt/a": {kind: "place", place: "f 644 0:0 a"}})
	r := c.report(t)
	for _, want := range []string{"something in /home can't be read", `\( -uid 777 -execdir chown -h app {} + \)`} {
		if strings.Count(r, want) != 1 {
			t.Errorf("the report doesn't say %q once:\n%s", want, r)
		}
	}
}

// Text that looks like a number is compared as text.
func TestCarryTextLikeNumbers(t *testing.T) {
	t.Parallel()
	mine, theirs := aLink("1.10"), aLink("1.1")
	vm := movedVM(forest{"usr/local/cur": mine, "etc/cur": mine, "opt/cur": mine})
	for _, stack := range []*forest{&vm.old, &vm.stack} {
		*stack = stack.with(forest{"usr/local/cur": theirs, "etc/cur": theirs})
	}
	vm.made["opt/cur"] = theirs
	c := carried(t, vm)
	c.expect(t, map[string]expect{
		"usr/local/cur": {"aside", "l 0:0 1.1", "l 0:0 1.10", "you changed it"},
		"etc/cur":       {"place", "l 0:0 1.10", "", ""},
		"opt/cur":       {"aside", "l 0:0 1.1", "l 0:0 1.10", "the new system has made one of its own there"},
	})
}

// What something else deletes while the carry still runs is named.
func TestCarryNamesWhatIsGone(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
	c.fake(t, "ldconfig", `/bin/rm "$R/opt/a"`)
	c.whole(t)
	c.expect(t, map[string]expect{"opt/a": {kind: "place", said: "something has deleted it since"}})
}

// What a file alone doesn't do: alternatives, flags, units, a new home's
// files, and the daemons that wait.
func TestCarrySettings(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"etc/alternatives/editor":          aLink("/usr/bin/vim.tiny"),
		"var/lib/dpkg/alternatives/editor": aFile("manual\n/usr/bin/editor\n\n/usr/bin/nano\n40\n/usr/bin/vim.tiny\n10\n/opt/ed\n5\n\n"),
		"var/lib/dpkg/alternatives/pick":   aFile("auto\n/usr/bin/pick\npick.1\n/usr/share/man/pick.1\n\n/opt/ed\n10\n/opt/ed.1\n/opt/gone\n5\n\n\n"),
		"etc/alternatives/pick":            aLink("/opt/ed"),
		"usr/bin/pick":                     aLink("/etc/alternatives/pick"),
		"usr/bin/by-hand":                  aLink("/etc/alternatives/pick"),
		"opt/ed":                           aFile("ed").mode(0o755),
		"etc/locked":                       aFile("locked").attr("trusted.overlay.protattr", "i"),
		"var/log/append":                   aFile("append").attr("trusted.overlay.protattr", "a"),
		"etc/systemd/system/mine.service":  aFile("unit"),
		"etc/systemd/system/multi-user.target.wants/mine.service": aLink("/etc/systemd/system/mine.service"),
		"etc/systemd/system/other.target.wants/not.service":       aLink("/etc/systemd/system/mine.service"),
		// Its package isn't here, which has a line of its own.
		"etc/systemd/system/multi-user.target.wants/gone.service": aLink("/usr/lib/systemd/system/gone.service"),
		"var/lib/shells.state": aFile("/bin/bash\n"),
	})
	vm.units = "multi-user.target\ndocker.service\ncontainerd.service\n"
	vm.made["home/me/.bashrc"] = aFile("the user's")
	// More than a pipe holds, for a home that has the file.
	vm.stack = vm.stack.with(forest{"etc/skel/.big": aFile(strings.Repeat("x", 1<<18))})
	vm.made["home/me/.big"] = aFile("the user's")
	vm.made["var/log/append"] = aFile("the new system's")
	// A link that was set by hand, which its group's file doesn't say.
	vm.changed["var/lib/dpkg/alternatives/byhand"] = aFile("auto\n/usr/bin/byhand\n\n/opt/ed\n5\n/usr/bin/nano\n40\n\n")
	vm.changed["etc/alternatives/byhand"] = aLink("/opt/ed")
	vm.made["var/lib/dpkg/alternatives/byhand"] = aFile("auto\n/usr/bin/byhand\n\n/opt/ed\n5\n/usr/bin/nano\n40\n\n")
	c := carried(t, vm)
	c.everyKind(t)
	calls := strings.Join(c.calls(t), "\n") + "\n"
	for _, want := range []string{
		"update-alternatives --install /usr/bin/editor editor /opt/ed 5\n",
		"update-alternatives --set editor /usr/bin/vim.tiny\n",
		"update-alternatives --install /usr/bin/pick pick /opt/ed 10 --slave /usr/share/man/pick.1 pick.1 /opt/ed.1\n",
		"chattr +i ./locked\nin " + c.root + "/etc\n",
		// The new system's own log has the name, so the flag goes on the user's.
		"chattr +a ./append.previous\nin " + c.root + "/var/log\n",
		"update-alternatives --set byhand /opt/ed\n",
		"systemctl start mine.service\n", "systemctl start docker.service\n", "systemctl start containerd.service\n",
		"ldconfig \n", "update-ca-certificates \n",
	} {
		if strings.Count(calls, want) != 1 {
			t.Errorf("it didn't run %q once:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "start not.service") || strings.Contains(calls, "start gone.service") || strings.Contains(calls, "start nix-daemon") {
		t.Errorf("it started what didn't run:\n%s", calls)
	}
	if r := c.report(t); !strings.Contains(r, "alternative pick: /opt/gone was a choice of it, and isn't now\n") || strings.Contains(r, ".big") {
		t.Errorf("the report is\n%s", r)
	}
	c.expect(t, map[string]expect{"usr/bin/by-hand": {kind: "place", place: "l 0:0 /etc/alternatives/pick"}, "usr/bin/pick": {kind: "again"}, "var/lib/shells.state": {kind: "again"}})
	if got := c.read(t, "home/me/.new2"); got != "new in 2" || c.read(t, "home/me/.bashrc") != "the user's" || c.read(t, "home/me/.big") != "the user's" {
		t.Errorf("the home's new file is %q and its .bashrc %q", got, c.read(t, "home/me/.bashrc"))
	}
}

// What a layer's pack leaves out, as the machine makes it, the machine
// makes again after a move too, but for what can be the user's.
func TestCarryLeavesWhatThePackLeaves(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(FS, "slim/build.sh")
	must(t, err)
	_, list, ok := strings.Cut(string(b), "\npack_skip=(\n")
	list, _, ok2 := strings.Cut(list, "\n)\n")
	if !ok || !ok2 {
		t.Fatal("build.sh has no pack_skip")
	}
	users := map[string]string{
		"etc/fstab": "place", "var/tmp/x": "place", "var/lib/devvm/x": "place", "var/lib/systemd/credential.secret": "place", "root/.bash_history": "place",
		// Below a mount, where the old system never showed it.
		"home/x": "aside", "var/lib/docker/x": "aside", "var/lib/containerd/x": "aside", "nix/x": "aside", "mnt/lima-cidata/x": "aside",
		"usr/lib/modules/x": "place",
	}
	changed, want := forest{}, map[string]string{}
	for p := range strings.FieldsSeq(list) {
		p = strings.ReplaceAll(strings.TrimPrefix(strings.Trim(p, "'"), "./"), "*", "x")
		switch p {
		case "nix", "home", "run", "dev", "proc", "sys", "tmp", "var/tmp", "var/lib/docker", "var/lib/containerd", "mnt/lima-cidata", "usr/lib/modules", "var/lib/apt/lists", "var/cache/apt":
			p += "/x"
		case "usr/local/share/ca-certificates/devvm-lima-x":
			p += ".crt"
		}
		changed[p] = aFile("x")
		if strings.HasPrefix(p, "etc/ssl/certs/") {
			changed[p] = aLink("/usr/local/share/ca-certificates/x.crt")
		}
		want[p] = "again"
		if k := users[p]; k != "" {
			want[p] = k
		}
	}
	if len(want) < 40 {
		t.Fatalf("pack_skip has only %d paths", len(want))
	}
	c := carried(t, movedVM(changed))
	c.everyKind(t)
	kinds := c.kinds(t)
	for p, k := range want {
		if kinds[p] != k {
			t.Errorf("%s is %q, want %q", p, kinds[p], k)
		}
	}
}

// What only root and Linux can set: a capability, an ACL whose account has
// another number now, and a hole.
func TestCarryRealAttributes(t *testing.T) {
	if !carryReal() {
		t.Skip("only as root, with " + carryRealEnv)
	}
	c := newCarrier(t, movedVM(forest{"opt/cap": aFile("c").mode(0o755), "opt/acl": aFile("a").mode(0o640), "opt/dir": aDir(), "opt/hole": aFile("x")}))
	previous := filepath.Join(c.root, carryPrevious)
	do := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput() //nolint:gosec // G204: the commands below
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		return string(out)
	}
	// cap_net_raw+ep, by its bytes, as Alpine has no setcap.
	do("setfattr", "-n", "security.capability", "-v", "0x0100000200200000000000000000000000000000", previous+"/opt/cap")
	do("setfacl", "-m", "u:777:rw,g:4321:r", previous+"/opt/acl")
	do("setfacl", "-d", "-m", "u:777:rwx", previous+"/opt/dir")
	must(t, os.Truncate(previous+"/opt/hole", 1<<30))
	c.whole(t)
	if got := do("getfattr", "-n", "security.capability", "-e", "hex", c.root+"/opt/cap"); !strings.Contains(got, "security.capability=0x0100000200200000") {
		t.Errorf("the capability is %q", got)
	}
	for p, want := range map[string]string{"/opt/acl": "user:888:rw-\ngroup::r--\ngroup:4321:r--\nmask::rw-", "/opt/dir": "default:user:888:rwx"} {
		if got := do("getfacl", "-n", "-c", "-p", c.root+p); !strings.Contains(got, want) {
			t.Errorf("%s's ACL is\n%s\nwant\n%s", p, got, want)
		}
	}
	if n := strings.Fields(do("du", "-k", c.root+"/opt/hole"))[0]; len(n) > 3 {
		t.Errorf("the file with a hole takes %s KiB", n)
	}
}

// What the new system makes after the plan stays, and the user's goes
// aside, named, with its own kind.
func TestCarryMeetsNewFiles(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{
		"opt/a": aFile("mine").own("777:777"), "opt/dir": aDir().mode(0o700), "opt/dir/in": aFile("mine"), "etc/plain": aFile("mine"), "etc/moded": aFile("moded").mode(0o600),
		"opt/priv": aDir().mode(0o700).own("777:777"), "opt/priv/secret": aFile("secret"), "opt/gone": aDir().mode(0o700),
		"etc/locked": aFile("locked").attr("trusted.overlay.protattr", "i"),
	}))
	tar := c.behind(t, "tar")
	c.fake(t, "tar", `if [ "$1" = -x ] && [ ! -e "$R/opt/priv" ]; then
  for f in opt/a opt/dir opt/gone etc/plain etc/moded etc/locked; do echo new > "$R/$f"; done; /bin/mkdir "$R/opt/priv"
fi
exec `+tar+` "$@"`)
	c.whole(t)
	c.everyKind(t)
	const why = "the new system has made something of its own there since"
	c.expect(t, map[string]expect{
		"opt/a":      {"aside", c.at(t, "opt/a"), "f 644 888:888 mine", why},
		"opt/dir":    {"aside", c.at(t, "opt/dir"), "d 700 0:0", why},
		"opt/dir/in": {"aside", "", "f 644 0:0 mine", ""},
		"etc/plain":  {"aside", "f 644 0:0 new\n", "f 644 0:0 mine", why},
		"etc/moded":  {"aside", "f 644 0:0 new\n", "f 600 0:0 moded", why},
		"etc/locked": {"aside", "f 644 0:0 new\n", "f 644 0:0 locked", "chattr +i was set on it, and isn't now"},
		// A folder that's there now has what the user gave it, and nobody else
		// can read what's in it.
		"opt/priv":        {"place", "d 700 888:888", "", "your owner, mode and attributes now"},
		"opt/priv/secret": {"place", "f 644 0:0 secret", "", ""},
		"opt/gone":        {"aside", c.at(t, "opt/gone"), "d 700 0:0", why},
	})
	if got := c.read(t, "opt/a"); got != "new\n" {
		t.Errorf("the new system's file is %q", got)
	}
	if calls := strings.Join(c.calls(t), "\n"); strings.Contains(calls, "chattr") {
		t.Errorf("the new system's file got the user's flag:\n%s", calls)
	}
}

// An account that swaps its folder for a link while root copies gets
// nothing written where the link leads.
func TestCarryFollowsNoLink(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"var/tmp/a": aDir().own("1000:1000"), "var/tmp/a/b": aDir().own("1000:1000"), "var/tmp/a/b/evil.sh": aFile("evil").own("1000:1000"),
		"srv/mine": aDir().own("1000:1000").mode(0o777), "opt/ok": aFile("ok"),
	})
	vm.stack = vm.stack.with(forest{"srv/mine": aDir(), "etc/profile.d": aDir()})
	c := newCarrier(t, vm)
	tar := c.behind(t, "tar")
	c.fake(t, "tar", `if [ "$1" = -x ] && [ ! -e "$R/var/tmp/a" ]; then
  /bin/mkdir "$R/var/tmp/a"; /bin/ln -s "$R/etc/profile.d" "$R/var/tmp/a/b"
  /bin/rmdir "$R/srv/mine"; /bin/ln -s "$R/etc/profile.d" "$R/srv/mine"
fi
exec `+tar+` "$@"`)
	c.whole(t)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"etc/profile.d":         {place: "d 755 0:0"},
		"etc/profile.d/evil.sh": {},
		"var/tmp/a/b/evil.sh":   {"aside", "", "f 644 1000:1000 evil", ""},
		"srv/mine":              {"aside", "l 0:0 " + c.root + "/etc/profile.d", "d 777 1000:1000", "something of its own"},
		"opt/ok":                {"place", "f 644 0:0 ok", "", ""},
	})
}

// What the user changed of a file or a folder besides its contents.
func TestCarryModes(t *testing.T) {
	t.Parallel()
	const settings = "ucf's own\n"
	vm := movedVM(forest{
		"var/log/app": aDir().mode(0o700).own("777:777"), "var/log/app/log": aFile("private"),
		"etc/environment": aFile("PATH=/bin\n").mode(0o600), "etc/fstab": aFile("# none\n").mode(0o600).own("0:777"),
		"etc/ucf.conf": aFile(settings).mode(0o600), "var/lib/ucf/hashfile": aFile(md5Of(settings) + "  /etc/ucf.conf\n"),
		"usr/lib/systemd/system/tmp.mount": aGap(), "tmp/work": aFile("work"),
		"var/lib/dpkg/arch": aFile("amd64\ni386\n"),
		"opt/ff":            aDir(), "opt/ff/diff": aDir().own("777:777").attr("trusted.overlay.overlay.opaque", "y"),
		"var/lib/systemd": aDir().attr("user.note", "mine"),
	})
	for _, stack := range []*forest{&vm.old, &vm.stack} {
		*stack = stack.with(forest{
			"etc/environment": aFile("PATH=/bin\n"), "etc/fstab": aFile("# none\n"), "etc/ucf.conf": aFile("the stack's\n"),
			"var/log/app": aDir(), "usr/lib/systemd/system/tmp.mount": aFile("unit"),
		})
	}
	vm.stack["opt/ff"] = aFile("theirs")
	// Only its mode is the user's, so what the new stack has in it stays.
	vm.stack["etc/environment"] = aFile("PATH=/bin:/new\nNEW=1\n")
	c := carried(t, vm)
	c.everyKind(t)
	c.expect(t, map[string]expect{
		"var/log/app":       {"place", "d 700 888:888", "", ""},
		"etc/environment":   {"place", "f 600 0:0 PATH=/bin:/new\nNEW=1\n", "", ""},
		"var/lib/systemd":   {"place", "d 755 0:0", "", "the folder was root:root's with mode 755 and the attributes user.note, and stays as the new stack has it, root:root's with mode 755 and no attributes"},
		"etc/fstab":         {"place", "f 600 0:888 # none\n", "", ""},
		"etc/ucf.conf":      {"place", "f 600 0:0 the stack's\n", "", ""},
		"tmp/work":          {"place", "f 644 0:0 work", "", ""},
		"var/lib/dpkg/arch": {kind: "again", place: "f 644 0:0 amd64\ni386\n"},
		"opt/ff/diff":       {"aside", "", "d 755 777:777 trusted.overlay.overlay.opaque=y", "another overlay's marks"},
	})
	for _, p := range []string{"kinds", "report"} {
		fi, err := os.Stat(filepath.Join(c.root, carryMove, p))
		must(t, err)
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("move/%s has the mode %o", p, fi.Mode().Perm())
		}
	}
}

// A run after a whole one says the same and changes nothing, even when the
// user has changed what it brought.
func TestCarryAgain(t *testing.T) {
	t.Parallel()
	c := newCarrier(t, movedVM(forest{"opt/a": aFile("a"), "etc/plain": aFile("mine")}))
	first := c.whole(t)
	must(t, os.WriteFile(filepath.Join(c.root, "opt/a"), []byte("changed since"), 0o600))
	out, code := c.carry(t)
	if _, lines, _ := strings.Cut(first, "devvm-carry place"); code != 0 || out != "devvm-carry place"+lines {
		t.Errorf("exit %d, and it says\n%s\nand first\n%s", code, out, first)
	}
	if got := c.read(t, "opt/a"); got != "changed since" {
		t.Errorf("the user's file is %q", got)
	}
}

// What's wrong is said before anything changes.
func TestCarryRefuses(t *testing.T) {
	type change func(*testing.T, *carrier)
	put := func(p, body string) change {
		return func(t *testing.T, c *carrier) { t.Helper(); c.put(t, p, body) }
	}
	remove := func(p string) change {
		return func(t *testing.T, c *carrier) { t.Helper(); must(t, c.remove(filepath.Join(c.root, p))) }
	}
	beside := func(p, body string) change {
		return func(t *testing.T, c *carrier) {
			t.Helper()
			must(t, os.WriteFile(filepath.Join(c.dir, p), []byte(body), 0o600))
		}
	}
	fake := func(name, body string) change {
		return func(t *testing.T, c *carrier) { t.Helper(); c.fake(t, name, body) }
	}
	for name, tc := range map[string]struct {
		change change
		says   string
		code   int
	}{
		"no previous":      {remove(carryPrevious), "no previous system", 1},
		"no lowers":        {remove(carryLowers), "/run/devvm/lowers", 1},
		"no carried":       {remove(carryAside), "carried aside", 1},
		"no stack":         {remove(carryMove + "/stack"), "old stack's stack", 1},
		"no owned":         {remove(carryMove + "/owned/" + carryBase), "files of " + carryBase, 1},
		"an empty stack":   {put(carryMove+"/stack", "\n"), "no record of the old stack", 1},
		"an odd time":      {put(carryMove+"/first-boot", "soon\n"), "first boot", 1},
		"no user":          {put("etc/passwd", "root:x:0:0::/root:/bin/sh\n"), "no user me", 1},
		"no room":          {beside("free", "100"), "MiB", 79},
		"no files left":    {beside("inodes", "5"), "more files", 79},
		"BusyBox's tar":    {fake("tar", "echo 'tar (busybox) 1.37.0'"), "isn't GNU tar", 1},
		"not root":         {fake("id", "echo 1000"), "as root", 1},
		"a daemon goes on": {fake("systemctl", `[ "$1" != is-active ] || [ "$3" = docker.service ]`), "docker.service doesn't stop", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
			tc.change(t, c)
			out, code := c.carry(t)
			if code != tc.code || !strings.Contains(out, tc.says) || strings.Contains(out, "devvm-carry done") {
				t.Errorf("exit %d, want %d and %q:\n%s", code, tc.code, tc.says, out)
			}
			if c.at(t, "opt/a") != "" {
				t.Error("it changed the VM")
			}
		})
	}
}

// behind moves a command off the PATH and returns where it is, so a fake in
// its place can run it.
func (c *carrier) behind(t *testing.T, name string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), name)
	must(t, os.Rename(filepath.Join(c.bin, name), to))
	return shellQuote(to)
}

// A word of tar's is a failure, even when it exits 0, and the next run
// starts its copies again.
func TestCarryTarFails(t *testing.T) {
	t.Parallel()
	// Another command that fails for want of room says so too.
	c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
	must(t, os.WriteFile(filepath.Join(c.dir, "free"), []byte("0"), 0o600))
	tar := c.behind(t, "tr")
	c.fake(t, "tr", "echo 'tr: write error: No space left on device' >&2; exit 1")
	if out, code := c.carry(t); code != 79 {
		t.Errorf("exit %d on a full disk:\n%s", code, out)
	}
	must(t, os.Remove(filepath.Join(c.dir, "free")))
	c.fake(t, "tr", "exec "+tar+` "$@"`)
	c.whole(t)

	for says, want := range map[string]int{"tar: x: Cannot setxattrat: Operation not permitted\n": 1, "tar: x: Cannot write: No space left on device\n": 79} {
		c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
		tar := c.behind(t, "tar")
		c.fake(t, "tar", tar+` "$@"; rc=$?; [ "$1" != -x ] || printf %s `+shellQuote(says)+` >&2; exit $rc`)
		out, code := c.carry(t)
		if code != want || strings.Contains(out, "devvm-carry done") || c.at(t, "opt/a") != "" {
			t.Errorf("exit %d, want %d:\n%s", code, want, out)
		}
		c.fake(t, "tar", "exec "+tar+` "$@"`)
		c.whole(t)
		c.expect(t, map[string]expect{"opt/a": {kind: "place", place: "f 644 0:0 a"}})
	}
}

// A script that arrives cut short changes nothing and doesn't say done.
func TestCarryCutShort(t *testing.T) {
	b, err := fs.ReadFile(FS, "guest/carry.sh")
	must(t, err)
	src := string(b)
	const last = "\nmain \"$@\"\n"
	if !strings.HasSuffix(src, last) {
		t.Fatal("main isn't the last line")
	}
	c := newCarrier(t, movedVM(forest{"opt/a": aFile("a")}))
	for at := 997; at < len(src)-len(last); at += 997 {
		cmd := exec.CommandContext(t.Context(), slimBash(t), "-s", "--", "user=me") //nolint:gosec // G204: the harness's own bash
		cmd.Env = append([]string{"DEVVM_SLIM_TEST=" + c.dir, "PATH=" + c.bin}, c.env...)
		cmd.Stdin = strings.NewReader(src[:at])
		out, _ := cmd.CombinedOutput()
		if strings.Contains(string(out), "devvm-carry ") || c.at(t, "opt/a") != "" || c.read(t, carryMove+"/kinds") != "" {
			t.Fatalf("cut at %d, it ran:\n%s", at, out)
		}
	}
}

// The folders that a stop's copy has.
const carryTops = "etc opt usr var home root"

// A run that stops before any command that changes something leaves what
// the next run ends as one that never stopped.
func TestCarryStopped(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{
		"etc/passwd": aFile(oldUsers + "bob:x:1001:1001::/home/bob:/bin/sh\n"), "etc/group": aFile(oldGroup + "bob:x:1001:\n"),
		"etc/shadow": aFile(oldShadow + "bob:$y$j9T$bobbobbob:1::::::\n").mode(0o640), "etc/gshadow": aFile("bob:!::\n").mode(0o640), "etc/subuid": aFile("bob:300000:65536\n"),
		"opt/app/a": aFile("a").own("1001:1001"), "opt/app/b": aFile("b"), "usr/local/bin/eza": aFile("mine"), "usr/local/bin/ours": aFile("changed"),
		"etc/git.conf": aFile("mine\n"), "etc/git.conf.dpkg-dist": aFile("the user's own"), "etc/environment": aFile("PATH=/usr/bin\n").mode(0o600),
		"etc/moded": aFile("moded").mode(0o600), "etc/hosts": aFile("127.0.0.1 localhost\n10.0.0.1 db\n"),
		"var/log/dpkg.log": aFile("old"), "etc/late": aLink("nowhere"),
	})
	vm.stack = vm.stack.with(forest{"usr/local/bin/eza": aFile("theirs")})
	vm.made = vm.made.with(forest{"var/log/dpkg.log": aFile("new")})
	c := carried(t, vm)
	if got := c.read(t, "etc/shadow"); !strings.Contains(got, "bob:$y$j9T$bobbobbob:") {
		t.Fatalf("/etc/shadow is\n%s", got)
	}
	want := c.shape(t)

	c = newCarrier(t, vm)
	stops, restore := c.stops(t, "")
	for _, s := range stops {
		restore(s)
		c.whole(t)
		if got := c.shape(t); got != want {
			t.Fatalf("stopped at %s, it ends with\n%s\nand without\n%s", filepath.Base(s), missing(got, want), missing(want, got))
		}
	}
}

// Something that the new system made while the run was stopped, or had
// made and took away again, leaves one copy of the user's, where its kind
// and the report say.
func TestCarryStoppedByNewFiles(t *testing.T) {
	t.Parallel()
	vm := movedVM(forest{"opt/a": aFile("mine"), "opt/dir": aDir().mode(0o700), "opt/dir/in": aFile("mine too")})
	c := newCarrier(t, vm)
	stops, restore := c.stops(t, `if [ "${0##*/}" = tar ] && [ ! -e "$T/planted" ]; then
  : > "$T/planted"; echo new > "$R/opt/a"; echo new > "$R/opt/dir"
fi`)
	for _, s := range stops {
		for _, gone := range []bool{false, true} {
			restore(s)
			if gone {
				for _, p := range []string{"opt/a", "opt/dir"} {
					if c.read(t, p) == "new\n" {
						must(t, os.Remove(filepath.Join(c.root, p)))
					}
				}
			}
			c.whole(t)
			c.everyKind(t)
			kinds, report := c.kinds(t), c.report(t)
			for p, file := range map[string]string{"opt/a": "opt/a", "opt/dir": "opt/dir/in"} {
				in, aside := strings.Contains(c.at(t, file), "mine"), strings.Contains(c.at(t, carryAside+"/"+file), "mine")
				if in == aside || kinds[p] != map[bool]string{true: "place", false: "aside"}[in] || strings.Contains(report, "/"+p+": ") != aside {
					t.Fatalf("stopped at %s (gone: %t), %s is in place: %t, aside: %t, and of the kind %s:\n%s", filepath.Base(s), gone, p, in, aside, kinds[p], report)
				}
				if again := c.at(t, carryAside+"/"+p+".1"); again != "" {
					t.Fatalf("stopped at %s, there's a second copy: %s", filepath.Base(s), again)
				}
			}
		}
	}
}

// stopsInThePlan, in the harness's folder, has stops also stop in the plan,
// before it's done.
const stopsInThePlan = "stops.in-the-plan"

// stopsInWrites, in the harness's folder, has stops also stop as a file of the
// VM's is written through a redirect.
const stopsInWrites = "stops.in-writes"

// stops runs a whole carry and returns a copy of the VM as it was before
// each command that changes something, once the plan is done, in the order
// that the run came to them, and what puts one back. Stops whose copies are
// the same are one (distinctStops). first is what each such command does
// before it runs. It returns only the stops of t's parts in carryShardEnv's
// shard (stopsLeast's here).
func (c *carrier) stops(t *testing.T, first string) (stops []string, restore func(stop string)) {
	t.Helper()
	all, restore, here := stopsLeast(t, c, first, 20)
	for _, s := range all {
		if here(s) {
			stops = append(stops, s)
		}
	}
	return stops, restore
}

// stopsEverywhereOnLinux skips t, a case that stops script (the carry, a
// slim VM's boot) before each command, then goes on from each stop, off
// Linux (onLinuxAlone), and on Linux unless it's in the shard that
// carryShardEnv names (carryShard).
func stopsEverywhereOnLinux(t *testing.T, script string) {
	t.Helper()
	onLinuxAlone(t, script)
	carryShard(t)
}

// onLinuxAlone skips t, a case that stops script before each command, then
// goes on from each stop, off Linux: script runs in Linux VMs alone, and the
// case runs it with the host's own tools, so a Linux host's gate proves it,
// while a Mac starts the processes of those many runs too slowly for them
// to end within the gate's time.
func onLinuxAlone(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip(script + " runs in Linux VMs alone, and a case that stops it before each command, then goes on from each stop, runs it with the host's own tools, so a Linux host's gate proves it; a Mac starts the processes of those many runs too slowly for them to end within the gate's time")
	}
}

// stopParts is how many parts the stops of a test that goes on from each of
// the carry's stops are in, each a case in a shard whole (carryShardEnv), as
// the matrix's runs' cases are (mxParts): a test that goes on from each of
// its many stops in turn takes longer than a CI job may, and each shard
// that has one of its parts collects its stops, which takes a few runs'
// time.
const stopParts = 6

// stopsInParts is stopsEverywhereOnLinux for a test whose stops go in turn
// in stopParts parts, each a case of its own, named for the test and the
// part, such as TestCarryStopped/part2, which no subtest is: it returns
// which of the parts are in carryShardEnv's shard, after it adds each
// part's line to carryShardNamesEnv's file, and it skips t when none is.
func stopsInParts(t *testing.T, script string) []bool {
	t.Helper()
	onLinuxAlone(t, script)
	names := partNames(stopParts)
	in := carryShardParts(t, names)
	for i, p := range names {
		carryShardLine(t, t.Name()+"/"+p, in[i])
	}
	return in
}

// partNames are the names of n parts: part1 to partn.
func partNames(n int) []string {
	out := make([]string, n)
	for p := range out {
		out[p] = fmt.Sprintf("part%d", p+1)
	}
	return out
}

// inPart says whether a test's stop numbered k is in one of its parts that
// in says are in this shard: they go in turn, the stop numbered k in part
// k%len(in).
func inPart(in []bool, k int) bool { return in[k%len(in)] }

// carryShardEnv splits the cases that stop a script before each command
// into shards, which CI runs in jobs of their own, as one runner can't run
// them all within a job's time: i/n runs those in shard i of n, none runs
// none of them, and unset runs them all, as the gate does. A case's shard is
// the FNV-1a hash of its full name, modulo n.
const carryShardEnv = "DEVVM_CARRY_SHARD"

// carryShardNamesEnv names a file that each such case adds a line to, ran
// or skip and its full name, which scripts/carry-shards.sh reads to check
// that the shards ran each case once.
const carryShardNamesEnv = "DEVVM_CARRY_SHARD_NAMES"

// carryShard skips t, a case that stops a script before each command,
// unless it's in carryShardEnv's shard, after it adds its line to
// carryShardNamesEnv's file.
func carryShard(t *testing.T) {
	t.Helper()
	in, err := inCarryShard(t.Name(), os.Getenv(carryShardEnv))
	if err != nil {
		t.Fatal(err)
	}
	carryShardLine(t, t.Name(), in)
	if !in {
		t.Skip("in another shard than " + carryShardEnv + "=" + os.Getenv(carryShardEnv))
	}
}

// carryShardParts says which of t's cases to come, named parts, each a
// subtest that calls carryShard or a share of t's stops (stopsInParts),
// are in carryShardEnv's shard, for a test whose cases need work of its own
// first, which it skips when none is, after it adds their skip lines to
// carryShardNamesEnv's file.
func carryShardParts(t *testing.T, parts []string) []bool {
	t.Helper()
	in, err := partsInCarryShard(t.Name(), parts, os.Getenv(carryShardEnv))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(in, true) {
		for _, p := range parts {
			carryShardLine(t, t.Name()+"/"+p, false)
		}
		t.Skip("its cases are in other shards than " + carryShardEnv + "=" + os.Getenv(carryShardEnv))
	}
	return in
}

// partsInCarryShard reports whether each of the test name's parts, the
// cases name/part, runs under spec, carryShardEnv's value (inCarryShard).
func partsInCarryShard(name string, parts []string, spec string) ([]bool, error) {
	in := make([]bool, len(parts))
	for i, p := range parts {
		var err error
		if in[i], err = inCarryShard(name+"/"+p, spec); err != nil {
			return nil, err
		}
	}
	return in, nil
}

// carryShardLine adds the line of the case name to carryShardNamesEnv's
// file, if it names one: ran when in is true, skip otherwise.
func carryShardLine(t *testing.T, name string, in bool) {
	t.Helper()
	f := os.Getenv(carryShardNamesEnv)
	if f == "" {
		return
	}
	line := map[bool]string{true: "ran ", false: "skip "}[in] + name + "\n"
	w, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the file that the shard's run names
	must(t, err)
	// One write of a short line to a file opened for appending, so the parallel cases' lines never mix.
	_, err = w.WriteString(line)
	must(t, errors.Join(err, w.Close()))
}

// carryShardsAny skips t, a test whose cases are carryShard's, when
// carryShardEnv is none, so it doesn't set up cases that would all be
// skipped, after it adds a skip line for it to carryShardNamesEnv's file.
func carryShardsAny(t *testing.T) {
	t.Helper()
	if os.Getenv(carryShardEnv) == "none" {
		carryShard(t)
	}
}

// inCarryShard reports whether the case of the full name name runs under
// spec, carryShardEnv's value.
func inCarryShard(name, spec string) (bool, error) {
	switch spec {
	case "":
		return true, nil
	case "none":
		return false, nil
	}
	a, b, _ := strings.Cut(spec, "/")
	i, errI := strconv.ParseUint(a, 10, 16)
	n, errN := strconv.ParseUint(b, 10, 16)
	if errI != nil || errN != nil || i < 1 || i > n {
		return false, fmt.Errorf("%s=%q: want i/n, shard i of n, from 1 to n, or none", carryShardEnv, spec)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name)) // a hash's Write never fails
	return h.Sum64()%n == i-1, nil
}

// Each case is in one shard of any number of them, in all of them with no
// shard named and in none with none, and a shard that isn't i/n is refused.
func TestCarryShards(t *testing.T) {
	t.Parallel()
	var names []string
	for i := range 500 {
		names = append(names, fmt.Sprintf("TestCarryMatrix/run%d-none/%d-file-%t", i%3, i, i%2 == 0), fmt.Sprintf("TestCarryStopped%d", i))
	}
	for n := 1; n <= 64; n++ {
		count := make([]int, n)
		for _, name := range names {
			in := 0
			for i := 1; i <= n; i++ {
				ok, err := inCarryShard(name, fmt.Sprintf("%d/%d", i, n))
				must(t, err)
				if ok {
					in++
					count[i-1]++
				}
			}
			if in != 1 {
				t.Fatalf("%s is in %d of %d shards", name, in, n)
			}
		}
		if slices.Contains(count, 0) {
			t.Errorf("of %d shards, one has none of %d cases: %v", n, len(names), count)
		}
	}
	for spec, want := range map[string]bool{"": true, "none": false} {
		if got, err := inCarryShard(names[0], spec); err != nil || got != want {
			t.Errorf("under %q: %t, %v, want %t", spec, got, err, want)
		}
	}
	for _, spec := range []string{"0/3", "4/3", "1/0", "3", "/3", "1/", "a/b", "1/2/3", "-1/2", " 1/2", "all"} {
		if _, err := inCarryShard(names[0], spec); err == nil {
			t.Errorf("%q isn't refused", spec)
		}
		if _, err := partsInCarryShard(names[0], partNames(stopParts), spec); err == nil {
			t.Errorf("%q isn't refused for parts", spec)
		}
	}
}

// Each stop of a test whose stops are in parts (stopsInParts) is in one
// shard of any number of them, as many as CI's and more, and so is each
// part, which has its share of the stops; with no shard named, every part,
// and so every stop, is in, and with none, none is.
func TestCarryShardsStopParts(t *testing.T) {
	t.Parallel()
	parts := partNames(stopParts)
	for p, got := range parts {
		if want := fmt.Sprintf("part%d", p+1); len(parts) != stopParts || got != want {
			t.Fatalf("the parts are %q", parts)
		}
	}
	const stops = 500
	for _, name := range []string{"TestCarryStopped", "TestCarryInstallsStopped/later", "TestCarryLinkKeptOverRuns/stopped"} {
		for n := 1; n <= 64; n++ {
			shards := make([]int, stops)
			partShards := make([]int, stopParts)
			for i := 1; i <= n; i++ {
				in, err := partsInCarryShard(name, parts, fmt.Sprintf("%d/%d", i, n))
				must(t, err)
				for p, ok := range in {
					if ok {
						partShards[p]++
					}
				}
				for k := range stops {
					if inPart(in, k) {
						shards[k]++
					}
				}
			}
			for p, got := range partShards {
				if got != 1 {
					t.Fatalf("of %d shards, %s/%s is in %d", n, name, parts[p], got)
				}
			}
			for k, got := range shards {
				if got != 1 {
					t.Fatalf("of %d shards, %s's stop %d is in %d", n, name, k, got)
				}
			}
		}
		for spec, want := range map[string]bool{"": true, "none": false} {
			in, err := partsInCarryShard(name, parts, spec)
			must(t, err)
			for k := range stops {
				if inPart(in, k) != want {
					t.Fatalf("under %q, %s's stop %d is in: %t", spec, name, k, !want)
				}
			}
		}
	}
}

// stopsLeast is stops, for a carry that stops least times at the least: one
// that goes on from a stop can have few commands left. It returns every
// stop, and here, which says whether a stop is in this shard (inPart). A
// stop's part is its place among every stop the run made, before those that
// are the same were made one (distinctStops), whose commands all stay in the
// snaps folder, never its place in the distinct list: copies that differ only
// in their times are one only when the times fall in the same second, so a
// slower shard can have a stop more, and a place in that list would move
// every stop after it into another part. more are the carry's arguments
// after user=.
func stopsLeast(t *testing.T, c *carrier, first string, least int, more ...string) (stops []string, restore func(stop string), here func(stop string) bool) {
	t.Helper()
	in := stopsInParts(t, "the carry")
	start := time.Now()
	stops, restore = stopsOf(t, c, first, least, more...)
	t.Logf("%d distinct stops, which took %s to collect", len(stops), time.Since(start))
	place := stopPlaces(t, filepath.Join(c.dir, "snaps"))
	return stops, restore, func(s string) bool {
		k, ok := place[filepath.Base(s)]
		if !ok {
			t.Fatalf("%s isn't one of the run's stops", s)
		}
		return inPart(in, k)
	}
}

// stopPlaces is the place of each stop that a run made in the folder snaps,
// by its number, in the order that the run came to them: each has its
// command's file there.
func stopPlaces(t *testing.T, snaps string) map[string]int {
	t.Helper()
	commands, err := filepath.Glob(filepath.Join(snaps, "*.command"))
	must(t, err)
	nums := make([]int, 0, len(commands))
	for _, f := range commands {
		n, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".command"))
		must(t, err)
		nums = append(nums, n)
	}
	slices.Sort(nums)
	place := make(map[string]int, len(nums))
	for i, n := range nums {
		place[strconv.Itoa(n)] = i
	}
	return place
}

// stopsOf is stopsLeast in every shard, for a test whose cases go on from
// the stops and are carryShard's themselves, such as the matrix's.
func stopsOf(t *testing.T, c *carrier, first string, least int, more ...string) (stops []string, restore func(stop string)) {
	t.Helper()
	snaps := filepath.Join(c.dir, "snaps")
	must(t, os.Mkdir(snaps, 0o700))
	tar, err := exec.LookPath("tar")
	must(t, err)
	behind := map[string]string{}
	// Each copy is one archive, as a carry that stops many times would fill a disk of small files.
	snap := "T=" + shellQuote(c.dir) + "; R=" + shellQuote(c.root) + `
i=$(/bin/ls "$T/snaps" | /usr/bin/wc -l | /usr/bin/tr -d ' ')
printf '%s\n' "${0##*/} $*" > "$T/snaps/$i.command"
` + shellQuote(tar) + ` -cf "$T/snaps/$i.tar" -C "$R" ` + carryTops + ` 2> /dev/null
[ ! -f "$T/marks" ] || /bin/cp "$T/marks" "$T/snaps/$i.marks"
`
	// dpkg can also be stopped between an unpack and what ends it.
	must(t, os.WriteFile(filepath.Join(c.dir, midwayFile), []byte(snap), 0o600))
	// What changes a VM's files, and sync, which the script calls after it writes one of its own marks.
	for _, n := range []string{"mv", "rm", "mkdir", "cp", "chown", "chmod", "setfattr", "ln", "touch", "sync", "tar", "apt-get", "apt-mark", "dpkg"} {
		behind[n] = c.behind(t, n)
		c.fake(t, n, `case "${0##*/} $*" in "tar -c"* | *--compare-versions* | *" -s install "* | *--print-uris* | *--print-architecture) ;; *) if [ -e "$R/`+carryMove+`/carry/planned" ] || [ -e "$T/`+stopsInThePlan+`" ]; then
  `+snap+`
  `+cmp.Or(first, ":")+`
fi ;; esac
exec `+behind[n]+` "$@"`)
	}
	// With stopsInWrites, also before cat, awk, tr or paste writes a file of the VM's through a redirect, which has
	// emptied it or is to add to it: on Linux, where /proc says where the standard output goes.
	if _, err := os.Stat(filepath.Join(c.dir, stopsInWrites)); err == nil {
		for _, n := range []string{"cat", "awk", "tr", "paste"} {
			behind[n] = c.behind(t, n)
			c.fake(t, n, `o=$(readlink /proc/$$/fd/1 2> /dev/null) || o=''
case $o in "$R/`+carryMove+`/carry/tmp/"* | "") ;; "$R"/*) if [ -e "$R/`+carryMove+`/carry/planned" ] || [ -e "$T/`+stopsInThePlan+`" ]; then
  `+snap+`
  `+cmp.Or(first, ":")+`
fi ;; esac
exec `+behind[n]+` "$@"`)
		}
	}
	if out, code := c.carry(t, more...); code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") { // packages may wait after it
		t.Fatalf("exit %d:\n%s", code, out)
	}
	stops, err = filepath.Glob(filepath.Join(snaps, "*.tar"))
	must(t, err)
	for i, s := range stops {
		stops[i] = strings.TrimSuffix(s, ".tar")
	}
	if len(stops) < least {
		t.Fatalf("it stopped only %d times", len(stops))
	}
	stops = distinctStops(t, stops)
	for n, real := range behind {
		must(t, os.Rename(strings.Trim(real, "'"), filepath.Join(c.bin, n)))
	}
	must(t, os.Remove(filepath.Join(c.dir, midwayFile)))
	return stops, func(s string) {
		unpackStop(t, c, s)
		if b, err := os.ReadFile(s + ".marks"); err == nil { //nolint:gosec // G304: the harness's own file
			must(t, os.WriteFile(filepath.Join(c.dir, "marks"), b, 0o600))
		}
		redate(t, c)
	}
}

// distinctStops is stops in the order that the run came to them, without
// those whose copy is the same as an earlier one's, which it deletes. Two
// copies are the same when every entry of their archives is, with all that
// tar keeps of it (its times, owner, mode and attributes too), and so are
// their marks: unpacked, they're the same VM, so a run that goes on from
// either does the same, and a case checks the same. The one entry that
// doesn't count is what move/carry/tmp holds, the carry's lists, which every
// run deletes before it reads any (carry and plan in carry.sh).
func distinctStops(t *testing.T, stops []string) []string {
	t.Helper()
	slices.SortFunc(stops, func(a, b string) int {
		x, _ := strconv.Atoi(filepath.Base(a))
		y, _ := strconv.Atoi(filepath.Base(b))
		return x - y
	})
	seen, out := map[string]bool{}, stops[:0]
	for _, s := range stops {
		if d := copyOf(t, s); !seen[d] {
			seen[d] = true
			out = append(out, s)
			continue
		}
		must(t, os.Remove(s+".tar"))
	}
	return out
}

// copyOf is a digest of a stop's copy: each entry of its archive, but for
// the carry's lists, as tar has it, and the marks.
func copyOf(t *testing.T, snap string) string {
	t.Helper()
	f, err := os.Open(snap + ".tar") //nolint:gosec // G304: the harness's own file
	must(t, err)
	defer func() { must(t, f.Close()) }()
	h := sha256.New()
	lists := carryMove + "/carry/tmp"
	for r := tar.NewReader(f); ; {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(t, err)
		if name := strings.TrimSuffix(strings.TrimPrefix(e.Name, "./"), "/"); name == lists || strings.HasPrefix(name, lists+"/") {
			continue
		}
		fmt.Fprintf(h, "%#v\x00", *e)
		_, err = io.Copy(h, r) //nolint:gosec // G110: an archive that the harness's own tar made of its own VM
		must(t, err)
	}
	b, err := os.ReadFile(snap + ".marks") //nolint:gosec // G304: the harness's own file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	fmt.Fprintf(h, "\x00marks %t %q", err == nil, b)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// unpackStop puts the folders of a stop's copy in place of c's root's own.
func unpackStop(t *testing.T, c *carrier, s string) {
	t.Helper()
	for _, d := range strings.Fields(carryTops) {
		must(t, os.RemoveAll(filepath.Join(c.root, d)))
	}
	tar, err := exec.LookPath("tar")
	must(t, err)
	if out, err := exec.CommandContext(t.Context(), tar, "-xpf", s+".tar", "-C", c.root).CombinedOutput(); err != nil { //nolint:gosec // G204: the harness's own paths
		t.Fatalf("tar: %v\n%s", err, out)
	}
}

// redate has dpkg's lists dated after the links that they have, as dpkg
// writes them, since a stop's copy gives every file a new change time,
// which nothing can set back. They're dated by the file system's own clock,
// which is coarser than Go's, and then that clock goes on past it, so
// whatever the case does next is newer.
func redate(t *testing.T, c *carrier) {
	t.Helper()
	lists, err := filepath.Glob(filepath.Join(c.root, "var/lib/dpkg/info/*.list"))
	must(t, err)
	clock := filepath.Join(c.dir, "clock")
	tick := func() time.Time {
		must(t, os.WriteFile(clock, nil, 0o600))
		fi, err := os.Stat(clock)
		must(t, err)
		return fi.ModTime()
	}
	now := tick()
	for _, l := range lists {
		must(t, os.Chtimes(l, now, now))
	}
	for !tick().After(now) {
		runtime.Gosched()
	}
}

// missing is the lines of a that aren't in b.
func missing(a, b string) string {
	in := strings.Split(b, "\n")
	return strings.Join(slices.DeleteFunc(strings.Split(a, "\n"), func(l string) bool { return slices.Contains(in, l) }), "\n")
}

// shape is every path of the new system with what's there, but for the
// sizes in the carry's own last lines, which a file system decides.
func (c *carrier) shape(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	must(t, filepath.WalkDir(c.root, func(p string, _ fs.DirEntry, err error) error {
		switch rel, _ := filepath.Rel(c.root, p); rel {
		case carryPrevious, carryLowers, "run":
			return filepath.SkipDir
		case ".", carryMove + "/carry.done", carryMove + "/packages.log":
		default:
			out.WriteString(rel + " " + c.at(t, rel) + "\n")
		}
		return err
	}))
	return out.String()
}
