package assets

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// carryRealEnv has the carry's cases run with the machine's own commands,
// as root, on real owners, attributes and whiteouts: what a container of
// Ubuntu, Debian or Alpine is for (contributing/tests.md). Without it, the
// commands that need root or Linux are the pack's fakes, over marks.
const carryRealEnv = "DEVVM_CARRY_REAL"

func carryReal() bool { return os.Getenv(carryRealEnv) != "" }

// Where the script finds what it reads and leaves, below the root.
const (
	carryPrevious = "var/lib/devvm/previous"
	carryLowers   = "run/devvm/lowers"
	carryAside    = "var/lib/devvm/carried"
	carryMove     = "var/lib/devvm/move"
	carryBase     = "aaaaaaaaaaaa"
)

// node is a file, a folder, a link or a whiteout of a carry's tree. What
// it doesn't say is root's, with mode 0644 or 0755, and has no attributes.
type node struct {
	kind  byte // f, d, l, p for a pipe, s for a socket, and c for a device
	body  string
	perm  fs.FileMode
	owner string
	attrs map[string]string
	same  string // the path that it's another name of
}

func aFile(body string) node { return node{kind: 'f', body: body, perm: 0o644} }
func aDir() node             { return node{kind: 'd', perm: 0o755} }
func aLink(to string) node   { return node{kind: 'l', body: to} }
func aGap() node             { return node{kind: 'c', body: "0:0"} }
func aName(of string) node   { return node{same: of} }

func (n node) mode(m fs.FileMode) node { n.perm = m; return n }
func (n node) own(o string) node       { n.owner = o; return n }
func (n node) attr(k, v string) node {
	n.attrs = maps.Clone(n.attrs)
	if n.attrs == nil {
		n.attrs = map[string]string{}
	}
	n.attrs[k] = v
	return n
}

// opaque is a folder that the VM deleted and made again, or made where a
// stack had none.
func anOpaque() node { return aDir().attr("trusted.overlay.opaque", "y") }

type forest map[string]node

// with is f with more, each path of more over f's own.
func (f forest) with(more forest) forest {
	out := maps.Clone(f)
	maps.Copy(out, more)
	return out
}

// over is what an overlay shows of top over f.
func (f forest) over(top forest) forest {
	out := maps.Clone(f)
	for _, p := range slices.Sorted(maps.Keys(top)) {
		n := top[p]
		if n.kind != 'd' || n.attrs["trusted.overlay.opaque"] != "" {
			maps.DeleteFunc(out, func(q string, _ node) bool { return q == p || strings.HasPrefix(q, p+"/") })
		}
		if n.kind == 'c' && n.body == "0:0" {
			continue
		}
		out[p] = n
	}
	return out
}

// carryVM is a VM that moved: the old stack, what the VM changed over it,
// the new stack, and what the new system has made since it started.
type carryVM struct {
	old, changed, stack, made forest
	first                     string // move/first-boot, on 0.2.1's root alone
	units                     string // the units that run
}

// carrier is the machine of a carryVM.
type carrier struct {
	*slimHarness
	vm carryVM
}

// The accounts: app is another number in the new system, and bob is only
// in the old one.
const (
	oldUsers  = "root:x:0:0:root:/root:/bin/bash\napp:x:777:777::/:/bin/false\nme:x:1000:1000::/home/me:/bin/bash\n"
	newUsers  = "root:x:0:0:root:/root:/bin/bash\napp:x:888:888::/:/bin/false\nstack:x:777:777::/:/bin/false\nme:x:1000:1000::/home/me:/bin/bash\n"
	oldGroup  = "root:x:0:\napp:x:777:\nme:x:1000:\nsudo:x:27:me\n"
	newGroup  = "root:x:0:\napp:x:888:\nstack:x:777:\nme:x:1000:\nsudo:x:27:me\n"
	oldShadow = "root:*:1::::::\napp:!:1::::::\nme:!:1::::::\n"
	newShadow = "root:*:2::::::\napp:!:2::::::\nstack:!:2::::::\nme:!:2::::::\n"
)

// carryRenumbered is what every report here says of app.
const carryRenumbered = "user app was number 777 and is 888 now, and so are its files, but for those in /home and in Docker's volumes\n" +
	"group app was number 777 and is 888 now, and so are its files, but for those in /home and in Docker's volumes\n"

// carryStack is a stack with two packages, git and tool, at version, and
// files of devvm's own.
func carryStack(version string) forest {
	return forest{
		"bin": aLink("usr/bin"), "root": aDir().mode(0o700), "root/.bashrc": aFile("root's " + version), "srv": aDir(), "opt": aDir(), "home": aDir(), "nix": aDir(), "tmp": aDir().mode(0o777 | fs.ModeSticky),
		"etc/git.conf": aFile("git " + version + "\n"), "etc/tool.conf": aFile("tool\n"), "etc/hosts": aFile("127.0.0.1 localhost\n"),
		"etc/environment": aFile("PATH=/usr/bin\n"), "etc/fstab": aFile("# devvm\n"), "etc/plain": aFile("plain"), "etc/moded": aFile("moded"), "etc/link": aLink("plain"),
		"etc/cron.weekly/stock": aFile("stock"), "etc/skel/.bashrc": aFile("bashrc"), "etc/skel/.new" + version: aFile("new in " + version),
		"etc/ssh/sshd_config": aFile("Port 22 # " + version + "\n"),
		"usr/bin/git":         aFile("git " + version).mode(0o755), "usr/bin/tool": aFile("tool").mode(0o755), "usr/bin/vim.tiny": aFile("vi").mode(0o755), "usr/bin/nano": aFile("nano").mode(0o755),
		"usr/lib/python3/mod.py": aFile("mod"), "usr/local/bin/ours": aFile("devvm's").mode(0o755), "usr/local/share": aDir(), "usr/share/doc/git/readme": aFile("readme"),
		"usr/bin/editor": aLink("/etc/alternatives/editor"), "etc/alternatives/editor": aLink("/usr/bin/nano"),
		"var/lib/dpkg/alternatives/editor": aFile("auto\n/usr/bin/editor\n\n/usr/bin/nano\n40\n/usr/bin/vim.tiny\n10\n\n"),
		"var/lib/dpkg/status": aFile("Package: git\nStatus: install ok installed\nArchitecture: amd64\nVersion: " + version + "\nConffiles:\n /etc/git.conf " + md5Of("git "+version+"\n") + "\n\n" +
			"Package: tool\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5\nConffiles:\n /etc/tool.conf " + md5Of("tool\n") + "\n\n"),
		"var/lib/dpkg/info/git.list":           aFile("/.\n/bin\n/bin/git\n/etc\n/etc/git.conf\n/usr\n/usr/share\n/usr/share/doc\n/usr/share/doc/git\n/usr/share/doc/git/readme\n"),
		"var/lib/dpkg/info/git.md5sums":        aFile(md5Of("git "+version) + "  bin/git\n" + md5Of("readme") + "  usr/share/doc/git/readme\n"),
		"var/lib/dpkg/info/tool:amd64.list":    aFile("/.\n/etc\n/etc/tool.conf\n/usr\n/usr/bin\n/usr/bin/tool\n/usr/lib\n/usr/lib/python3\n/usr/lib/python3/mod.py\n"),
		"var/lib/dpkg/info/tool:amd64.md5sums": aFile(md5Of("tool") + "  usr/bin/tool\n" + md5Of("mod") + "  usr/lib/python3/mod.py\n"),
		"var/lib/ucf/hashfile":                 aFile(md5Of("Port 22 # "+version+"\n") + "  /etc/ssh/sshd_config\n"),
		"etc/passwd":                           aFile("root:x:0:0:root:/root:/bin/bash\n"), "etc/group": aFile("root:x:0:\n"),
		"var/log": aDir(), "var/tmp": aDir().mode(0o777 | fs.ModeSticky), "var/lib/systemd": aDir(), "var/cache": aDir(),
	}
}

// movedVM is a VM that moved from version 1 to 2 of that stack, with what it
// had changed besides its accounts, which devvm-init writes in every VM.
func movedVM(changed forest) carryVM {
	return carryVM{
		old: carryStack("1"), stack: carryStack("2"),
		changed: forest{
			"etc": aDir(), "etc/passwd": aFile(oldUsers), "etc/group": aFile(oldGroup), "etc/shadow": aFile(oldShadow).mode(0o640),
			"etc/hostname": aFile("vm\n"), "var/lib/devvm/vm-id": aFile("id\n"), "home": aDir(),
		}.with(changed),
		made: forest{
			"etc/passwd": aFile(newUsers), "etc/group": aFile(newGroup), "etc/shadow": aFile(newShadow).mode(0o640),
			"etc/hostname": aFile("vm\n"), "home/me": aDir().own("1000:1000"), "var/lib/devvm/vm-id": aFile("id\n"),
		},
	}
}

// newCarrier builds vm's machine.
func newCarrier(t *testing.T, vm carryVM) *carrier {
	t.Helper()
	c := &carrier{newSlimHarness(t), vm}
	c.commands(t)
	// The old stack's records are the ones that prepare.sh makes of it.
	c.plant(t, "old", vm.old)
	must(t, os.MkdirAll(filepath.Join(c.root, carryMove), 0o755)) //nolint:gosec // G301: as the shim's
	c.records(t)
	must(t, c.remove(filepath.Join(c.root, "old")))
	c.packaged(t)
	if vm.first != "" {
		c.put(t, carryMove+"/first-boot", vm.first+"\n")
	}
	for _, d := range []string{carryAside, "run/systemd/system"} {
		must(t, os.MkdirAll(filepath.Join(c.root, d), 0o755)) //nolint:gosec // G301: as the shim's
	}
	c.plant(t, carryPrevious, vm.changed)
	c.plant(t, carryLowers, vm.stack)
	c.plant(t, "", vm.stack.over(vm.made))
	return c
}

func (c *carrier) remove(p string) error {
	m := readMarks(c.dir)
	err := m.remove(p)
	m.write(c.dir)
	return err
}

// plant makes the files of f below the root, a folder's mode and owner
// after what's in it.
func (c *carrier) plant(t *testing.T, at string, f forest) {
	t.Helper()
	m := readMarks(c.dir)
	base := filepath.Join(c.root, at)
	must(t, os.MkdirAll(base, 0o755)) //nolint:gosec // G301: as a system's
	paths := slices.Sorted(maps.Keys(f))
	for _, p := range paths {
		n, to := f[p], filepath.Join(base, p)
		must(t, os.MkdirAll(filepath.Dir(to), 0o755)) //nolint:gosec // G301: as a system's
		switch {
		case n.same != "":
			must(t, os.Link(filepath.Join(base, n.same), to))
			continue
		case n.kind == 'd':
			must(t, os.MkdirAll(to, 0o755)) //nolint:gosec // G301: as a system's
		case n.kind == 'l':
			must(t, os.Symlink(n.body, to))
		case n.kind == 'p':
			must(t, syscall.Mkfifo(to, 0o600))
		case n.kind == 's':
			c.socket(t, to)
		case n.kind == 'c' && carryReal():
			major, minor, _ := strings.Cut(n.body, ":")
			out, err := exec.CommandContext(t.Context(), "mknod", to, "c", major, minor).CombinedOutput() //nolint:gosec // G204: the test's own path
			if err != nil {
				t.Fatalf("mknod: %v: %s", err, out)
			}
		default:
			must(t, os.WriteFile(to, []byte(n.body), 0o600))
		}
		if n.kind == 'c' && !carryReal() {
			if n.body == "0:0" {
				m.Whiteouts[whole(to)] = true
			} else {
				m.set(to, charDevMark, n.body)
			}
		}
	}
	for _, p := range slices.Backward(paths) {
		n, to := f[p], filepath.Join(base, p)
		if n.same != "" {
			continue
		}
		if n.owner != "" {
			if carryReal() {
				u, g, _ := strings.Cut(n.owner, ":")
				uid, _ := strconv.Atoi(u)
				gid, _ := strconv.Atoi(g)
				must(t, os.Lchown(to, uid, gid))
			} else {
				m.set(to, ownerMark, n.owner)
			}
		}
		if n.perm != 0 {
			must(t, os.Chmod(to, n.perm))
		}
		for k, v := range n.attrs {
			if carryReal() {
				out, err := exec.CommandContext(t.Context(), "setfattr", "-h", "-n", k, "-v", v, to).CombinedOutput() //nolint:gosec // G204: the test's own attribute
				if err != nil {
					t.Fatalf("setfattr %s %s: %v: %s", k, p, err, out)
				}
			} else {
				m.set(to, k, v)
			}
		}
	}
	for _, p := range paths {
		if f[p].same != "" {
			must(t, m.copyMarks(filepath.Join(base, f[p].same), filepath.Join(base, p)))
		}
	}
	m.write(c.dir)
}

// socket leaves a socket at p, which can be longer than an address may be.
func (c *carrier) socket(t *testing.T, p string) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	must(t, err)
	short := filepath.Join("/tmp", fmt.Sprintf("devvm-carry-%d", os.Getpid()))
	if runtime.GOOS == "linux" {
		d, err := os.Open(filepath.Dir(p))
		must(t, err)
		defer func() { must(t, d.Close()) }()
		short = fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), filepath.Base(p))
	}
	must(t, syscall.Bind(fd, &syscall.SockaddrUnix{Name: short}))
	must(t, syscall.Close(fd))
	if runtime.GOOS != "linux" {
		must(t, os.Rename(short, p))
	}
}

// commands fills the script's PATH.
func (c *carrier) commands(t *testing.T) {
	t.Helper()
	c.lend(t, "bash", "cat", "head", "tail", "tr", "awk", "grep", "cmp", "readlink", "xargs", "paste", "wc", "env", "pwd", "ln", "touch")
	c.fake(t, "systemctl", `case "$1 $2" in
"is-active --quiet") grep -qxF "$3" "$T/units" ;;
"stop "*) shift; for u; do grep -vxF "$u" "$T/units" > "$T/units.new"; /bin/mv "$T/units.new" "$T/units"; done ;;
"start "*) echo "$2" >> "$T/units" ;;
esac`)
	must(t, os.WriteFile(filepath.Join(c.dir, "units"), []byte(cmp.Or(c.vm.units, "multi-user.target\n")), 0o600))
	c.fake(t, "update-ca-certificates", "")
	c.fake(t, "ldconfig", "")
	c.fake(t, "update-alternatives", "")
	c.fake(t, "chattr", `echo "in $(env pwd -P)" >> "$T/calls"`)
	c.fake(t, "flock", "")
	c.fake(t, "df", `echo header
case $2 in -i) echo "/dev/vda 1000000 1 $(/bin/cat "$T/inodes" 2>/dev/null || echo 900000) 1% /" ;; *) echo "/dev/vda 1 1 $(/bin/cat "$T/free" 2>/dev/null || echo 9000000) 1% /" ;; esac`)
	// The user's own commands run as whoever runs the test.
	c.fake(t, "runuser", `[ "$1 $2 $3" = "-u me --" ] || exit 1
shift 3; exec "$@"`)
	// jq isn't here: the few cases whose VM has a file that the carry reads with it lend it themselves, so every
	// other case takes the same path on every host, a container that has none included.
	if carryReal() {
		c.lend(t, "sed", "sort", "sha256sum", "md5sum", "find", "stat", "tar", "getfattr", "setfattr", "comm", "mv", "rm", "mkdir", "cp", "chown", "chmod", "sync", "id", "unshare", "mount")
		// tar reads the names of accounts in /etc, which here is the harness's.
		c.fake(t, "tar", `exec unshare --mount /bin/sh -c 'for f in passwd group; do mount --bind "$0/etc/$f" /etc/$f; done; exec '`+c.behind(t, "tar")+`' "$@"' "$R" "$@"`)
		return
	}
	// On Linux, sed and sort are the host's, as the carry runs with Ubuntu's own (hostSedSort); their fakes are for
	// macOS's, which lack GNU's options, and each is a process start the many runs of the stop cases make fewer.
	if runtime.GOOS == "linux" {
		if err := hostSedSort(); err != nil {
			t.Fatal(err)
		}
		c.lend(t, "sed", "sort")
	} else {
		c.fakes(t, "sed", "sort")
	}
	c.fakes(t, "sha256sum", "md5sum", "find", "stat", "tar", "getfattr", "setfattr", "comm", "mv", "rm", "chown", "chmod", "cp")
	c.lend(t, "mkdir")
	c.fake(t, "sync", "")
	c.fake(t, "id", `echo "${FAKE_UID-0}"`)
	// The old accounts are over the new ones for the one command that runs in
	// mounts of its own.
	c.fake(t, "mount", `[ "$1" = --bind ] && echo "$3 $2" >> "$T/bound"`)
	c.fake(t, "unshare", `[ "$1" = --mount ] || exit 1
shift; "$@"; rc=$?; /bin/rm -f "$T/bound"; exit $rc`)
}

// hostSedSort checks, once a process, that this Linux host's sed and sort
// are the kinds that the carry runs with: GNU's sed, and GNU's sort or the
// uutils sort that Ubuntu 26.04 ships, which the slim guest and CI's
// container of it have. Another kind, such as BusyBox's, lacks options the
// carry uses, so a case would prove nothing of the guest's.
var hostSedSort = sync.OnceValue(func() error {
	for name, kinds := range map[string][]string{"sed": {"GNU sed"}, "sort": {"GNU coreutils", "uutils coreutils"}} {
		out, err := exec.Command(name, "--version").Output() //nolint:gosec // G204: sed or sort, by the table above
		if err != nil {
			return fmt.Errorf("%s --version: %w", name, err)
		}
		if !slices.ContainsFunc(kinds, func(k string) bool { return strings.Contains(string(out), k) }) {
			return fmt.Errorf("the carry's cases lend this host's %s, which must be %s, as the guest's is, and its --version says\n%s", name, strings.Join(kinds, " or "), out)
		}
	}
	return nil
})

// fakes puts the test binary on the PATH as each of the carry's commands
// named, by a link of that name, which it stands for (carryFakeName): a
// shell before each would double what the many runs of the cases that stop
// the carry start.
func (c *carrier) fakes(t *testing.T, names ...string) {
	t.Helper()
	self, err := os.Executable()
	must(t, err)
	if !slices.Contains(c.env, fakeDirEnv+"="+c.dir) {
		c.env = append(c.env, fakeDirEnv+"="+c.dir)
	}
	for _, n := range names {
		must(t, os.RemoveAll(filepath.Join(c.bin, n)))
		must(t, os.Symlink(self, filepath.Join(c.bin, n)))
	}
}

// records runs prepare.sh's own records over the old stack.
func (c *carrier) records(t *testing.T) {
	t.Helper()
	s := "set -euo pipefail\nexport LC_ALL=C\ndie() { echo \"$*\" >&2; exit 1; }\nrefuse() { die \"$@\"; }\nbase=" + carryBase + " W=" + shellQuote(c.dir) + "\n" +
		scriptPart(t, "guest/prepare.sh", "records") + "\n" + scriptPart(t, "guest/prepare.sh", "unpackaged") + "\n" +
		"m=" + shellQuote(filepath.Join(c.root, carryMove)) + "\nrecords " + shellQuote(filepath.Join(c.root, "old")) + " " + shellQuote(filepath.Join(c.root, "old")) + " \"$m\"\necho $base > \"$m/stack\"\n"
	c.fake(t, "dpkg-query", `d=${1#--admindir=}
/usr/bin/awk '/^Package:/ { p = $2 } /^Architecture:/ { a = $2 } /^Version:/ { print p, a, $2, "installed" }' "$d/status"`)
	cmd := exec.CommandContext(t.Context(), slimBash(t), "-c", s) //nolint:gosec // G204: devvm's own script
	cmd.Env = append([]string{"PATH=" + c.bin}, c.env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare's records: %v\n%s", err, out)
	}
}

func (c *carrier) carry(t *testing.T, more ...string) (string, int) {
	t.Helper()
	return c.exitOf(t, slimBash(t), "guest/carry.sh", append([]string{"user=me"}, more...)...)
}

// carried runs vm's carry, which must be whole.
func carried(t *testing.T, vm carryVM) *carrier {
	t.Helper()
	c := newCarrier(t, vm)
	c.whole(t)
	return c
}

func (c *carrier) whole(t *testing.T, more ...string) string {
	t.Helper()
	out, code := c.carry(t, more...)
	if code != 0 || !strings.HasSuffix(out, "\ndevvm-carry done\n") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if left, _ := filepath.Glob(filepath.Join(c.root, carryMove, "carry", "*")); len(left) > 0 {
		t.Errorf("its own work is left: %v", left)
	}
	if _, err := os.Lstat(filepath.Join(c.root, carryAside, ".devvm-carry")); err == nil {
		t.Error("its own work is left in carried")
	}
	if _, err := os.Lstat(filepath.Join(c.root, "var/cache/apt/devvm-carry")); err == nil {
		t.Error("its downloads are left in apt's cache")
	}
	return out
}

// kinds is each path's kind, by the carry's own record.
func (c *carrier) kinds(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for l := range strings.SplitSeq(strings.TrimSuffix(c.read(t, carryMove+"/kinds"), "\x00"), "\x00") {
		k, p, _ := strings.Cut(l, " ")
		p = strings.TrimPrefix(p, "./")
		if out[p] != "" {
			t.Errorf("%q has two kinds", p)
		}
		out[p] = k
	}
	return out
}

func (c *carrier) report(t *testing.T) string {
	t.Helper()
	return c.read(t, carryMove+"/report")
}

// at describes what's at a path below the root: its kind, its mode, its
// owner and what it holds, then its attributes; "" when there's nothing.
func (c *carrier) at(t *testing.T, path string) string {
	t.Helper()
	p := filepath.Join(c.root, path)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return ""
	}
	must(t, err)
	m := readMarks(c.dir)
	st, _ := fi.Sys().(*syscall.Stat_t)
	owner := fmt.Sprintf("%d:%d", st.Uid, st.Gid)
	attrs := map[string]string{}
	if !carryReal() {
		owner = cmp.Or(m.Attrs[whole(p)][ownerMark], "0:0")
		for k, v := range m.Attrs[whole(p)] {
			if !strings.HasPrefix(k, "!") {
				attrs[k] = v
			}
		}
	} else if fi.Mode()&fs.ModeSymlink == 0 {
		out, err := exec.CommandContext(t.Context(), "getfattr", "-h", "-d", "-e", "text", "-m", "^(user|trusted|security.capability)", "--absolute-names", p).Output() //nolint:gosec // G204: the test's own path
		must(t, err)
		for l := range strings.Lines(string(out)) {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
				attrs[k] = strings.Trim(v, `"`)
			}
		}
	}
	var s string
	switch {
	case fi.IsDir():
		s = "d"
	case fi.Mode()&fs.ModeSymlink != 0:
		to, err := os.Readlink(p)
		must(t, err)
		return "l " + owner + " " + to
	case fi.Mode()&fs.ModeNamedPipe != 0:
		s = "p"
	case fi.Mode()&fs.ModeCharDevice != 0, m.Whiteouts[whole(p)], m.Attrs[whole(p)][charDevMark] != "":
		s = "c"
	default:
		s = "f"
	}
	s += fmt.Sprintf(" %o %s", st.Mode&0o7777, owner)
	if s[0] == 'f' {
		b, err := os.ReadFile(p) //nolint:gosec // G304: the harness's own root
		must(t, err)
		s += " " + string(b)
	}
	for _, k := range slices.Sorted(maps.Keys(attrs)) {
		s += " " + k + "=" + attrs[k]
	}
	return s
}

// expect is what a case wants of one path: its kind, what's at its place
// in the new system, what's below carried, and words of the report's line
// for it, or "" for none.
type expect struct {
	kind, place, aside, said string
}

func (c *carrier) expect(t *testing.T, want map[string]expect) {
	t.Helper()
	kinds, report := c.kinds(t), c.report(t)
	for _, p := range slices.Sorted(maps.Keys(want)) {
		w := want[p]
		if kinds[p] != w.kind {
			t.Errorf("%q is %q, want %q", p, kinds[p], w.kind)
		}
		if got := c.at(t, p); got != w.place {
			t.Errorf("%q in its place is\n%q, want\n%q", p, got, w.place)
		}
		if got := c.at(t, carryAside+"/"+p); got != w.aside {
			t.Errorf("%q aside is\n%q, want\n%q", p, got, w.aside)
		}
		line := ""
		for l := range strings.Lines(report) {
			if strings.HasPrefix(l, "/"+escaped(p)+": ") {
				line += l
			}
		}
		if (w.said == "") != (line == "") || !strings.Contains(line, w.said) {
			t.Errorf("the report says %q of %q, want %q", line, p, w.said)
		}
	}
	if t.Failed() {
		t.Log("the report:\n" + report)
	}
}

func escaped(p string) string {
	return strings.NewReplacer("%", "%25", "\t", "%09", "\n", "%0A").Replace(p)
}

// everyKind checks that each path that vm changed has one kind, but for
// the folders that the trees have only for what's in them.
func (c *carrier) everyKind(t *testing.T) {
	t.Helper()
	kinds := c.kinds(t)
	var paths []string
	must(t, filepath.WalkDir(filepath.Join(c.root, carryPrevious), func(p string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(filepath.Join(c.root, carryPrevious), p); rel != "." {
			paths = append(paths, rel)
		}
		return err
	}))
	for _, p := range paths {
		if !slices.Contains([]string{"place", "aside", "dpkg", "again", "wait"}, kinds[p]) || kinds[p] == "wait" && c.read(t, carryMove+"/carry/waiting") == "" {
			t.Errorf("%q has the kind %q", p, kinds[p])
		}
		delete(kinds, p)
	}
	for p := range kinds {
		t.Errorf("%q has a kind and isn't there", p)
	}
}

// onLinux skips a test that needs what only Linux's file systems do.
func onLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.NotOS("linux"), "it makes a name that macOS's file system doesn't take")
	}
}

// later is a time after any that a test's files have, so they look older
// than the VM's first boot.
func later() string { return strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) }
