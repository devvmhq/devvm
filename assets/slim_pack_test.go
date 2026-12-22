package assets

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/exectest"
)

// Where the pack's harness has things: the VM's disk and its system
// layer, the parent stack, and the packed layer's image.
const (
	packDisk   = "dev/vda.tree/"
	packUpper  = packDisk + "system/upper/"
	packMnt    = "usr/lib/devvm/mnt/"
	packLowers = packMnt + "pack-lowers/"
	packKey    = "0123456789ab"
	packTime   = "20261201T000000Z"
	packEpoch  = 1796083200 // packTime's
	packStore  = "nix/store/"
)

// A store path of the parent stack's, and two of the layer's.
const (
	parentPath = "00000000000000000000000000000000-parent-1.0"
	layerPath  = "11111111111111111111111111111111-layer-1.0"
	otherPath  = "22222222222222222222222222222222-other-1.0"
)

// packAccounts is a build VM's account files, with its user cj, as the
// parent stack's are without it.
func packAccounts() map[string][2]string {
	return map[string][2]string{
		"passwd":  {"root:x:0:0:root:/root:/bin/bash\n", "cj:x:501:1000:cj:/home/cj.guest:/bin/bash\n"},
		"shadow":  {"root:*:20000:0:99999:7:::\n", "cj:!:20441:0:99999:7:::\n"},
		"group":   {"root:x:0:\nadm:x:4:\nsystemd-journal:x:999:\n", "cj:x:1000:\n"},
		"gshadow": {"root:*::\nadm:*::\nsystemd-journal:!::\n", "cj:!::\n"},
		"subuid":  {"", "cj:100000:65536\n"},
		"subgid":  {"", "cj:100000:65536\n"},
	}
}

// packHarness is a slim layer's build VM once a script that changed
// nothing has run: base's root, with the pack's tools its only ones, the
// parent stack, a disk with what the VM's boot writes to its system layer
// and its user's home, and base's processes. The merged system's own PATH
// has the stack's systemctl and systemd-run, and tools of the layer's
// that fail.
func packHarness(t *testing.T) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	tools := filepath.Join(h.root, "usr/bin")
	must(t, os.MkdirAll(tools, 0o750))
	self, err := os.Executable()
	must(t, err)
	script := func(dir, name, body string) {
		must(t, exectest.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nT="+shellQuote(h.dir)+"\n"+body+"\n"), 0o700))
	}
	as := func(name string) string {
		return fakeEnv + "=" + name + " " + fakeDirEnv + `="$T" exec ` + shellQuote(self) + ` "$@"`
	}
	stand := func(name string) string { return `printf '%s\n' "` + name + ` $*" >> "$T/calls"` + "\n" + as(name) }
	for _, n := range []string{"cat", "awk", "sed", "sort", "tr", "cmp", "ls", "mkdir", "rmdir", "ln", "chmod", "readlink", "grep", "head", "wc", "env", "cut", "xargs"} {
		p, err := exec.LookPath(n)
		must(t, err)
		must(t, os.Symlink(p, filepath.Join(tools, n)))
	}
	must(t, os.Symlink(slimBash(t), filepath.Join(tools, "bash")))
	for _, n := range []string{"tar", "find", "stat", "getfattr", "setfattr", "mount", "umount", "mkfs.erofs", "losetup", "rm", "comm", "du", "touch", "date", "sha256sum"} {
		script(tools, n, stand(n))
	}
	script(tools, "blkid", `printf '%s\n' "blkid $*" >> "$T/calls"
case "$*" in *TYPE*vda) echo ext4 ;; *LABEL*vda) echo devvm-disk ;; *TYPE*) echo erofs ;; *) echo devvm-root ;; esac`)
	script(tools, "mountpoint", `[ -L "$2" ]`)
	script(tools, "chown", `printf '%s\n' "chown $*" >> "$T/calls"`)
	script(tools, "sleep", "")
	// As the real one, it fails on what has no flags, such as a link. The
	// paths with a flag are lines of $T/flags.
	script(tools, "lsattr", `[ "$1 $2" = "-d --" ] && [ ! -f "$T/lsattr.fails" ] || exit 2
shift 2
for p; do
  if [ -L "$p" ] || { [ ! -f "$p" ] && [ ! -d "$p" ]; }; then
    echo "lsattr: Operation not supported While reading flags on $p" >&2
    exit 1
  fi
  f=--------------e-------
  ! grep -qxF -- "$(pwd -P)/${p#./}" "$T/flags" 2>/dev/null || f=----i---------e-------
  printf '%s %s\n' "$f" "$p"
done`)
	script(tools, "pgrep", `[ "$2" = "$(cat "$T/daemon" 2>/dev/null)" ]`)
	script(tools, "kill", `printf '%s\n' "kill $*" >> "$T/calls"
[ "$(cat "$T/deaf" 2>/dev/null)" = any ] || { [ "$1" = -TERM ] && [ "$(cat "$T/deaf" 2>/dev/null)" = "$2" ]; } || rm -rf "$T/root/proc/$2"`)

	h.lend(t, "head")
	script(h.bin, "systemctl", `printf '%s\n' "systemctl $*" >> "$T/calls"
case $1 in
list-units) while read -r u s _; do echo "$u loaded active $s a unit"; done < "$T/units" ;;
show) u=; for u; do :; done; while read -r n _ names; do [ "$n" != "$u" ] || echo "$n $names"; done < "$T/units" ;;
stop) `+as("systemctl")+` ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac`)
	script(h.bin, "systemd-run", stand("systemd-run"))
	for _, n := range []string{"tar", "getfattr", "setfattr", "mkfs.erofs", "find", "sort", "touch"} {
		script(h.bin, n, "echo \"the layer's own "+n+" ran\" >&2; exit 1")
	}
	h.env = []string{"DEVVM_LAYER_KEY=" + packKey, "SUDO_USER=cj"}

	// Base's root, its units and the mount points.
	for _, d := range []string{"tmp", packMnt + "pack-disk", packMnt + "pack-work", packMnt + "pack-image", "proc/self", "dev"} {
		must(t, os.MkdirAll(filepath.Join(h.root, d), 0o700))
	}
	h.put(t, "dev/vda", "")
	h.put(t, "dev/vdb", "")
	for _, r := range []string{"", "../vm/run/devvm/root/"} {
		for _, u := range []string{"ssh.service", "getty@.service", "user@.service", "dbus.service", "fstrim.timer"} {
			h.put(t, r+"usr/lib/systemd/system/"+u, "")
		}
	}
	h.units(t, "ssh.service running", "getty@tty1.service running", "user@501.service running", "lima-guestagent.service running",
		"fstrim.timer waiting", "sshd-unix-local.socket listening", "layer-once.service exited")
	h.put(t, "proc/self/cgroup", "0::/system.slice/run-p9-i9.service\n")
	h.process(t, 1, 0, "systemd", "0::/init.scope")
	h.process(t, 2, 0, "kthreadd", "0::/")
	h.process(t, 3, 2, "kworker/0:0", "0::/")
	h.process(t, 40, 1, "sshd", "0::/system.slice/ssh.service")
	h.process(t, 41, 1, "agetty", "0::/system.slice/system-getty.slice/getty@tty1.service")
	h.process(t, 42, 1, "lima-guestagent", "0::/system.slice/lima-guestagent.service")
	h.process(t, 43, 1, "sshd-session", "0::/user.slice/user-501.slice/session-1.scope")
	must(t, os.Symlink("/usr/lib/openssh/sshd-session", filepath.Join(h.root, "proc/43/exe")))

	// The parent stack: base's account files, its /etc/skel and dpkg's lists.
	for f, lines := range packAccounts() {
		h.put(t, packLowers+"etc/"+f, lines[0])
		own := lines[0] + lines[1]
		if f == "group" || f == "gshadow" {
			own = strings.Replace(own, "999:\n", "999:cj\n", 1) // Lima's
		}
		h.put(t, packUpper+"etc/"+f, own)
		h.put(t, packUpper+"etc/"+f+"-", own)
	}
	for f, body := range map[string]string{
		"etc/skel/.bashrc": "base's\n", "etc/skel/.profile": "profile\n", "etc/skel/.config/base": "b\n", "etc/skel/.omb/theme": "t\n",
		"etc/environment": "BASH_ENV=x\n", "etc/hosts": "127.0.0.1 localhost\n", "etc/ld.so.cache": "cache",
		"usr/share/old/file": "old\n", "usr/share/old/sub/deep": "deep\n", "usr/bin/tool": "tool\n",
		"var/lib/dpkg/info/base.list": "/.\n/usr\n/usr/bin\n/usr/bin/tool\n", "etc/machine-id": "", "var/lib/apt/x": "",
	} {
		h.put(t, packLowers+f, body)
	}

	// What the VM's boot writes, Lima's part of it included.
	for f, body := range map[string]string{ //nolint:gosec // G101: a made-up proxy's password, which the layer mustn't have
		"etc/environment": "BASH_ENV=x\n#LIMA-START\nhttp_proxy=http://u:secret@192.0.2.1:3128\n#LIMA-END\n",
		"etc/hosts":       "127.0.0.1 localhost\n192.168.5.2\thost.lima.internal\n",
		"etc/ld.so.cache": "cache", "etc/hostname": "lima-x\n", "etc/fstab": "", "etc/timezone": "UTC\n", "etc/machine-id": "0123\n",
		"etc/.updated": "", "var/.updated": "", "etc/.pwd.lock": "", "etc/sudoers.d/90-devvm-users": "cj ALL\n",
		"etc/ssh/ssh_host_ed25519_key": "k", "etc/ssh/devvm/authorized_keys/cj": "k", "var/lib/devvm/vm-id": "0\n",
		"etc/systemd/system/lima-guestagent.service": "", "etc/sysctl.d/99-lima.conf": "", "usr/local/bin/lima-guestagent": "",
		"var/lib/systemd/linger/cj": "", "var/lib/systemd/random-seed": "r", "var/lib/systemd/timers/stamp-x.timer": "",
		"var/lib/apt/lists/a_Packages": "", "var/cache/apt/pkgcache.bin": "", "var/log/journal/0123/system.journal": "j",
		"var/log/wtmp": "w", "var/tmp/x": "", "tmp/x": "", "usr/share/devvm/image-packages": "base arm64 1 installed\n",
	} {
		h.put(t, packUpper+f, body)
	}
	lima := "# Lima BEGIN\n# Make sure iptables and mount.fuse3 are available\nPATH=x\nexport PATH\n# Lima END\n"
	for f, body := range map[string]string{
		".bashrc": "base's\n" + lima, ".profile": "profile\n" + lima, ".zshrc": lima, ".config/base": "b\n", ".omb/theme": "t\n",
		".cache/motd.legal-displayed": "", ".ssh/authorized_keys": "k",
	} {
		h.put(t, packDisk+"home/cj.guest/"+f, body)
	}
	for _, d := range []string{"nix", "docker", "containerd"} {
		must(t, os.MkdirAll(filepath.Join(h.root, packDisk+d), 0o700))
	}
	// The marks of the VM's own overlay.
	h.mark(t, packUpper+"etc", "trusted.overlay.impure", "y")
	h.mark(t, packUpper+"etc", "trusted.overlay.origin", "handle")
	h.mark(t, packUpper+"etc/hosts", "trusted.overlay.origin", "handle")
	return h
}

// units sets the active units that systemctl lists: each a name, its
// state and the other names it has.
func (h *slimHarness) units(t *testing.T, lines ...string) {
	t.Helper()
	h.put(t, "../units", strings.Join(lines, "\n")+"\n")
}

// process puts a process in the harness's /proc.
func (h *slimHarness) process(t *testing.T, pid, parent int, name, cgroup string) {
	t.Helper()
	d := fmt.Sprintf("proc/%d/", pid)
	h.put(t, d+"cgroup", cgroup+"\n")
	h.put(t, d+"comm", name+"\n")
	h.put(t, d+"status", fmt.Sprintf("Name:\t%s\nState:\tS (sleeping)\nPPid:\t%d\n", name, parent))
}

// mark gives a path under the root an overlay attribute.
func (h *slimHarness) mark(t *testing.T, path, name, value string) {
	t.Helper()
	m := readMarks(h.dir)
	m.set(filepath.Join(h.root, path), name, value)
	m.write(h.dir)
}

// whiteout makes a path under the root a whiteout.
func (h *slimHarness) whiteout(t *testing.T, path string) {
	t.Helper()
	h.put(t, path, "")
	m := readMarks(h.dir)
	m.Whiteouts[whole(filepath.Join(h.root, path))] = true
	m.write(h.dir)
}

// program writes a fake command under the root, with its folders.
func (h *slimHarness) program(t *testing.T, path, body string) {
	t.Helper()
	p := filepath.Join(h.root, path)
	must(t, os.MkdirAll(filepath.Dir(p), 0o750))
	must(t, exectest.WriteFile(p, []byte(body), 0o700))
}

// link makes a link under the root.
func (h *slimHarness) link(t *testing.T, to, path string) {
	t.Helper()
	p := filepath.Join(h.root, path)
	must(t, os.MkdirAll(filepath.Dir(p), 0o750))
	must(t, os.Symlink(to, p))
}

// packedLayer is what a pack left: its output but the image, its exit
// code, the image's bytes, and the image's paths, each with what's in it,
// "dir", "-> TARGET" or "whiteout".
type packedLayer struct {
	out   string
	code  int
	image string
	files map[string]string
	marks map[string]map[string]string // by path in the image
}

// pack runs build.sh pack-layer and reads the image it made, which the
// harness's mkfs.erofs makes as a tree, which its losetup keeps in
// image.tree as the loop device goes.
func (h *slimHarness) pack(t *testing.T, name string) packedLayer {
	t.Helper()
	b, err := fs.ReadFile(FS, "slim/build.sh")
	must(t, err)
	script := filepath.Join(h.dir, "build.sh")
	must(t, os.WriteFile(script, b, 0o600))
	cmd := exec.CommandContext(t.Context(), slimBash(t), script, "pack-layer", name, packTime) //nolint:gosec // G204: devvm's own embedded script
	cmd.Env = append([]string{"DEVVM_SLIM_TEST=" + h.dir, "PATH=" + h.bin}, h.env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	p := packedLayer{files: map[string]string{}, marks: map[string]map[string]string{}}
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	p.code, p.out, p.image = cmd.ProcessState.ExitCode(), stderr.String(), stdout.String()
	if p.code != 0 {
		return p
	}
	at := whole(filepath.Join(h.dir, "image.tree"))
	// The line before the image: the layer's key, the image's size, and what
	// its Docker data takes, a block for each path as the harness's du has it.
	var seed []string
	if _, err := os.Stat(filepath.Join(at, "meta/seed")); err == nil {
		seed, err = tree(filepath.Join(at, "meta/seed"))
		must(t, err)
	}
	line, image, _ := strings.Cut(p.image, "\n")
	if want := fmt.Sprintf("devvm-layer %s %d %d", packKey, len(image), 4096*len(seed)); line != want {
		t.Fatalf("the line before the image is %q, want %q", line, want)
	}
	p.image = image
	names, err := tree(at)
	must(t, err)
	m := readMarks(h.dir)
	for _, n := range names {
		fi, err := os.Lstat(filepath.Join(at, n))
		must(t, err)
		if a := m.Attrs[filepath.Join(at, n)]; len(a) > 0 {
			p.marks[n] = a
		}
		switch {
		case m.Whiteouts[filepath.Join(at, n)]:
			p.files[n] = "whiteout"
		case fi.IsDir():
			p.files[n] = "dir"
		case fi.Mode()&fs.ModeSymlink != 0:
			l, err := os.Readlink(filepath.Join(at, n))
			must(t, err)
			p.files[n] = "-> " + l
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(filepath.Join(at, n)) //nolint:gosec // G304: the harness's own tree
			must(t, err)
			p.files[n] = string(b)
		default:
			p.files[n] = fi.Mode().Type().String()
		}
	}
	return p
}

// want checks paths of the image: what each holds, as in files, or "" for
// one that isn't there.
func (p packedLayer) want(t *testing.T, files map[string]string) {
	t.Helper()
	if p.code != 0 {
		t.Fatalf("exit %d: %s", p.code, p.out)
	}
	for f, want := range files {
		if got, ok := p.files[f]; got != want || ok != (want != "") {
			t.Errorf("%s is %q (there: %v), want %q", f, got, ok, want)
		}
	}
}

// refused checks that a pack failed with code, saying each of says, made
// no image, and left no mount, loop device or file of its own.
func (p packedLayer) refused(t *testing.T, h *slimHarness, code int, says ...string) {
	t.Helper()
	if p.code != code || p.image != "" {
		t.Errorf("exit %d with %d bytes of an image, want %d and none: %s", p.code, len(p.image), code, p.out)
	}
	for _, s := range says {
		if !strings.Contains(p.out, s) {
			t.Errorf("doesn't say %q: %s", s, p.out)
		}
	}
	h.clean(t)
}

// clean checks that a pack left nothing on the disk, no image mounted and
// no loop device.
func (h *slimHarness) clean(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(h.root, packDisk+"pack")); err == nil {
		t.Error("the pack's folder is still on the disk")
	}
	if fi, err := os.Lstat(filepath.Join(h.root, packMnt+"pack-image")); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		t.Error("the image is still mounted")
	}
	loops := 0
	for _, c := range h.calls(t) {
		if strings.HasPrefix(c, "losetup -r") {
			loops++
		} else if strings.HasPrefix(c, "losetup -d") {
			loops--
		}
	}
	if loops != 0 {
		t.Errorf("%d loop devices are still there", loops)
	}
}

// A script that changes nothing packs to a layer with no file but the
// package list and the layer's own record: nothing of the VM's boot,
// Lima's or devvm-init's, of its identity or of its user is in it.
func TestPackNothing(t *testing.T) {
	h := packHarness(t)
	p := h.pack(t, "null")
	p.want(t, map[string]string{
		"meta/key": packKey + "\n", "meta/name": "null\n", "meta/groups": "", "meta/nix": "", "meta/seed": "", "meta/nix-registrations": "",
		"root/usr/share/devvm/image-packages": "base arm64 1 installed\n", "root/etc/skel": "",
	})
	for f, body := range p.files {
		if body != "dir" && f != "root/usr/share/devvm/image-packages" && !strings.HasPrefix(f, "meta/") {
			t.Errorf("the layer has %s: %q", f, body)
		}
	}
	if len(p.marks) != 0 {
		t.Errorf("the build VM's marks are in the layer: %v", p.marks)
	}
	h.clean(t)

	// Without dpkg's lists, every path is the layer's.
	h = packHarness(t)
	must(t, os.RemoveAll(filepath.Join(h.root, packLowers, "var/lib/dpkg/info")))
	h.put(t, packUpper+"usr/bin/tool", "new")
	p = h.pack(t, "null")
	if p.code != 0 || !strings.Contains(p.files["meta/owned"], "/usr/bin/tool\x00") || strings.Contains(p.out, "find:") {
		t.Errorf("exit %d, owned %q: %s", p.code, p.files["meta/owned"], p.out)
	}

	// Lists of dpkg's whose last lines have no end: those paths are still the
	// packages', and the whiteouts stay out.
	h = packHarness(t)
	h.put(t, packLowers+"var/lib/dpkg/info/base.list", "/.\n/usr/bin/tool")
	h.put(t, packLowers+"var/lib/dpkg/info/other.list", "/usr/bin/other")
	h.put(t, packUpper+"usr/bin/tool", "new")
	h.put(t, packUpper+"usr/bin/other", "new")
	h.whiteout(t, packUpper+"etc/gone")
	p = h.pack(t, "null")
	if o := p.files["meta/owned"]; p.code != 0 || strings.Contains(o, "/usr/bin/") || strings.Contains(o, "/etc/gone\x00") {
		t.Errorf("exit %d, owned %q: %s", p.code, o, p.out)
	}
}

// The layer has what a script did to the system and the home: files, a
// whiteout for what it removed, an opaque folder for one it replaced, a
// renamed one whole and opaque, whatever it's called, its account, its
// groups and its log folders. The home's files go to /etc/skel, with none
// of devvm's or an agent's. One VM packs to the same bytes twice.
func TestPackKeepsChanges(t *testing.T) {
	h := packHarness(t)
	for f, body := range map[string]string{
		"etc/app.conf": "app\n", "etc/environment": "BASH_ENV=x\n#LIMA-START\nA=b\n#LIMA-END\nMINE=1\n",
		"etc/hosts": "127.0.0.1 localhost\n10.0.0.9 mine\n192.168.5.2\thost.lima.internal\n10.0.0.10 host.lima.internal.mine\n10.0.0.11 host.lima.internal\n",
		"opt/-dash": "d", "opt/sp ace": "s", "opt/new\nline": "n", "opt/back\\nslash": "b", "opt/x\ntrusted.overlay.origin2": "o",
		"etc/opq/new": "new\n", "var/log/nginx/access.log": "l", "var/lib/systemd/linger/other": "x",
		"usr/bin/app": "app\n", "usr/bin/moved.distrib": "m", "var/lib/dpkg/info/app.list": "/.\n/usr/bin/app\n/bin/inbin\n/lib64/ld.so\n/usr/bin/moved\n", "usr/lib64/ld.so": "l",
		"usr/bin/inbin": "i", "var/lib/dpkg/diversions": "/usr/bin/moved\n/usr/bin/moved.distrib\n:\n",
		"usr/share/new2/added": "added\n",
	} {
		h.put(t, packUpper+f, body)
	}
	for f, line := range map[string]string{"passwd": "svc:x:990:990::/:/bin/false\n", "shadow": "svc:!:20441::::::\nexpired:!:0::::::\n", "group": "svc:x:990:\ndocker:x:991:cj,svc\n", "gshadow": "docker:!:cj:svc,cj\n"} { //nolint:gosec // G101: account files' lines, which hold no password
		h.put(t, packUpper+"etc/"+f, h.read(t, packUpper+"etc/"+f)+line)
	}
	h.whiteout(t, packUpper+"etc/issue.net")
	h.put(t, packUpper+"opt/dev/null", "")
	h.mark(t, packUpper+"opt/dev/null", charDevMark, "y")
	h.put(t, "run/devvm/layers/bbbbbbbbbbbb/groups", "theirs") // a parent's, which the pack reads without its line's end
	h.put(t, packUpper+"etc/group", h.read(t, packUpper+"etc/group")+"theirs:x:992:cj\n")
	h.put(t, packUpper+"etc/subuid", "cj:100000:65536\n501:200000:65536\n")
	h.link(t, "devvm-lima-1.pem", packUpper+"etc/ssl/certs/0a1b2c3d.0") // Lima's CA's, by its hash
	h.mark(t, packUpper+"etc/opq", "trusted.overlay.opaque", "y")
	h.mark(t, packUpper+"usr/share/new2", "trusted.overlay.redirect", "/usr/share/old")
	h.mark(t, packUpper+"usr/share/new2", "trusted.overlay.origin", "handle")
	h.whiteout(t, packUpper+"usr/share/old")
	h.whiteout(t, packUpper+"usr/share/new2/file")
	for _, n := range []string{"opt/-dash", "opt/sp ace", "opt/new\nline", "opt/back\\nslash", "opt/x\ntrusted.overlay.origin2", "etc/issue.net"} {
		for _, a := range []string{"origin", "impure", "uuid", "nlink"} {
			h.mark(t, packUpper+n, "trusted.overlay."+a, "x")
		}
	}
	// A link's marks are the link's, and not its target's.
	h.link(t, "app.conf", packUpper+"etc/link")
	h.mark(t, packUpper+"etc/link", "trusted.overlay.origin", "x")
	must(t, syscall.Mkfifo(filepath.Join(h.root, packUpper, "opt/fifo"), 0o600))
	home := packDisk + "home/cj.guest/"
	for f, body := range map[string]string{
		".bashrc": "base's\n# Lima BEGIN\nPATH=x\n# Lima END\nalias mine=1\n", ".config/mine/a": "a", ".omb/theme": "t\n", ".omb/cache/new": "n",
		".claude/settings.json": "{}", ".config/opencode/x": "x", ".config/devvm/env": "secret", ".local/state/devvm/x": "x",
	} {
		h.put(t, home+f, body)
	}
	h.link(t, "/usr/lib", home+".lib")
	h.put(t, packDisk+"home/other/file", "o")
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, f := range []string{packUpper + "etc/app.conf", home + ".config/mine/a"} {
		must(t, os.Chtimes(filepath.Join(h.root, f), old, old))
	}

	p := h.pack(t, "app")
	p.want(t, map[string]string{
		"root/etc/app.conf": "app\n", "root/etc/environment": "BASH_ENV=x\nMINE=1\n", "root/etc/link": "-> app.conf",
		"root/etc/hosts":                "127.0.0.1 localhost\n10.0.0.9 mine\n10.0.0.10 host.lima.internal.mine\n10.0.0.11 host.lima.internal\n",
		"root/etc/ssl/certs/0a1b2c3d.0": "", "root/opt/-dash": "d", "root/opt/new\nline": "n", "root/opt/back\\nslash": "b", "root/opt/x\ntrusted.overlay.origin2": "o", "root/opt/fifo": fs.ModeNamedPipe.String(),
		"root/etc/issue.net": "whiteout", "root/usr/share/old": "whiteout", "root/usr/share/new2/file": "",
		"root/usr/share/new2/sub/deep": "deep\n", "root/usr/share/new2/added": "added\n",
		"root/var/log/nginx": "dir", "root/var/log/nginx/access.log": "", "root/var/log/journal": "", "root/var/log/wtmp": "",
		"root/var/lib/systemd/linger/other": "x", "root/var/lib/systemd/linger/cj": "", "root/etc/passwd-": "",
		"root/etc/passwd":  packAccounts()["passwd"][0] + "svc:x:990:990::/:/bin/false\n",
		"root/etc/shadow":  packAccounts()["shadow"][0] + fmt.Sprintf("svc:!:%d::::::\nexpired:!:0::::::\n", packEpoch/86400),
		"root/etc/group":   packAccounts()["group"][0] + "svc:x:990:\ndocker:x:991:svc\ntheirs:x:992:\n",
		"root/etc/gshadow": packAccounts()["gshadow"][0] + "docker:!::svc\n",
		"root/etc/subuid":  "", "meta/groups": "docker\n",
		"root/etc/skel/.bashrc": "base's\nalias mine=1\n", "root/etc/skel/.profile": "", "root/etc/skel/.zshrc": "", "root/etc/skel/.config/mine/a": "a",
		"root/etc/skel/.config/base": "", "root/etc/skel/.omb/theme": "", "root/etc/skel/.omb/cache/new": "n", "root/etc/skel/.lib": "-> /usr/lib",
		"root/etc/skel/.claude": "", "root/etc/skel/.config/opencode": "", "root/etc/skel/.config/devvm": "", "root/etc/skel/.local/state/devvm": "", "root/etc/skel/.ssh": "",
		"root/home": "",
	})
	for path, want := range map[string]map[string]string{
		"root/etc/opq": {"trusted.overlay.opaque": "y"}, "root/usr/share/new2": {"trusted.overlay.opaque": "y"},
		"root/etc": {"trusted.overlay.origin": ""}, "root/usr/share": {"trusted.overlay.origin": ""},
	} {
		if fmt.Sprint(p.marks[path]) != fmt.Sprint(want) {
			t.Errorf("%s's marks are %v, want %v", path, p.marks[path], want)
		}
		delete(p.marks, path)
	}
	delete(p.marks, "root/opt/dev/null")
	if len(p.marks) != 0 {
		t.Errorf("marks left: %v", p.marks)
	}
	for _, says := range []string{"leaves out ~/.claude,", "leaves out ~/.ssh,", "leaves out ~/.config/opencode,", "leaves out /home/other,"} {
		if !strings.Contains(p.out, says) {
			t.Errorf("doesn't say %q: %s", says, p.out)
		}
	}
	// A file has its own time, and what the pack wrote the snapshot's.
	for f, want := range map[string]int64{"root/etc/app.conf": old.Unix(), "root/etc/skel/.config/mine/a": old.Unix(), "root/etc/passwd": packEpoch, "root/etc/skel": packEpoch, "root/etc": packEpoch, "meta/key": packEpoch, "meta": packEpoch, ".": packEpoch} {
		fi, err := os.Stat(filepath.Join(h.dir, "image.tree", f))
		must(t, err)
		if fi.ModTime().Unix() != want {
			t.Errorf("%s has the time %d, want %d", f, fi.ModTime().Unix(), want)
		}
	}
	// What no package has, without dpkg's own files, a file it diverted and whiteouts.
	owned := strings.Split(strings.TrimSuffix(p.files["meta/owned"], "\x00"), "\x00")
	if !slices.IsSorted(owned) {
		t.Errorf("owned isn't in order: %q", owned)
	}
	for path, want := range map[string]bool{"/opt/dev/null": true, "/etc/app.conf": true, "/opt/new\nline": true, "/etc/skel/.config/mine/a": true, "/usr/bin/app": false, "/usr/bin/inbin": false, "/usr/lib64/ld.so": false, "/usr/bin/moved.distrib": false, "/etc/issue.net": false} {
		if slices.Contains(owned, path) != want {
			t.Errorf("owned has %q: %v, want %v", path, !want, want)
		}
	}
	h.clean(t)
	if again := strings.Split(h.pack(t, "app").image, "\n"); strings.Join(again, "\n") != p.image || p.image == "" {
		for i, l := range strings.Split(p.image, "\n") {
			if i >= len(again) || again[i] != l {
				t.Fatalf("another image of the same VM, from line %d: %s\n%s", i, l, strings.Join(again[min(i, len(again)):min(i+2, len(again))], "\n"))
			}
		}
	}
	if want := "IMAGE --quiet -L devvm-layer -T1796083200 --mkfs-time -U64657676-6d2d-8000-8000-" + packKey + " -zlz4hc,12 -C65536 epoch=\n"; !strings.HasPrefix(p.image, want) {
		t.Errorf("mkfs.erofs had other options: %s", p.image)
	}
}

// Lima's lines come out only between its own marks, each a line of its
// own: without the second, or with marks of another form, every line
// stays, so no line of the layer's is ever lost.
func TestPackKeepsLinesAroundLimas(t *testing.T) {
	for name, c := range map[string][2]string{
		"a block cut short":   {"A=1\n#LIMA-START\nB=2\n", "A=1\n#LIMA-START\nB=2\n"},
		"other marks":         {"A=1\n# LIMA-START\nB=2\n# LIMA-END\n", "A=1\n# LIMA-START\nB=2\n# LIMA-END\n"},
		"a start before one":  {"#LIMA-START\nA=1\n#LIMA-START\nB=2\n#LIMA-END\nC=3\n", "#LIMA-START\nA=1\nC=3\n"},
		"an end without any":  {"A=1\n#LIMA-END\nB=2\n", "A=1\n#LIMA-END\nB=2\n"},
		"lines on both sides": {"A=1\n#LIMA-START\nB=2\n#LIMA-END\nC=3\n", "A=1\nC=3\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			h.put(t, packUpper+"etc/environment", c[0])
			h.pack(t, "x").want(t, map[string]string{"root/etc/environment": c[1]})
		})
	}
}

// The unit has the design's properties and gets its script on standard
// input, and nothing of the merged system's is run in it: the layer's own
// tar, find and mkfs.erofs, first on the PATH, fail. The disk is mounted
// read-write once and then bound read-only, never mounted read-only,
// which the kernel refuses beside the shim's mount.
func TestPackUnit(t *testing.T) {
	h := packHarness(t)
	h.put(t, "../vm/nix/var/nix/db/db.sqlite", "")
	h.program(t, "../vm/nix/var/nix/profiles/default/bin/nix-store", "#!/bin/sh\necho \"\\$HOME 'quoted' \\\"and\\\" \\`date\\`\"\n")
	if p := h.pack(t, "x"); p.code != 0 || strings.Contains(p.out, "the layer's own") {
		t.Fatalf("exit %d: %s", p.code, p.out)
	}
	calls := h.calls(t)
	want := "systemd-run --pipe --wait --collect --quiet -p RootDirectory=/run/devvm/root -p MountAPIVFS=yes" +
		" -p BindReadOnlyPaths=/run/devvm/lowers:/usr/lib/devvm/mnt/pack-lowers -p BindReadOnlyPaths=-/run/devvm/layers:/run/devvm/layers" +
		" -- /usr/bin/env -i PATH=/usr/sbin:/usr/bin LC_ALL=C.UTF-8 /usr/bin/bash -s"
	if !slices.Contains(calls, want) {
		t.Errorf("no %q in:\n%s", want, strings.Join(calls, "\n"))
	}
	m := filepath.Join(h.root, packMnt)
	rw := slices.Index(calls, "mount -t ext4 "+h.root+"/dev/vda "+m+"/pack-work")
	ro := slices.Index(calls, "mount --bind -o ro "+m+"/pack-work "+m+"/pack-disk")
	if rw < 0 || ro < rw {
		t.Errorf("the disk isn't mounted and then bound read-only:\n%s", strings.Join(calls, "\n"))
	}
	if !slices.Contains(calls, "mount --bind "+m+"/pack-work/pack/tmp "+h.root+"/tmp") {
		t.Error("/tmp isn't the disk's")
	}
	script := string(must1(os.ReadFile(filepath.Join(h.dir, "unit.sh")))(t))
	if !strings.HasSuffix(script, "\npack_main\n") || !strings.Contains(script, "pack_dump=") {
		t.Errorf("the unit's script ends in %q", script[max(0, len(script)-80):])
	}
}

// must1 is v, once err is nil.
func must1[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		must(t, err)
		return v
	}
}

// What the layer's script left running is stopped before anything is
// copied: units that aren't base's, by systemctl stop alone, so they stay
// enabled, and those that stopping one started, then processes with no
// unit, with SIGKILL when they ignore SIGTERM. Base's, Lima's, the
// kernel's, ssh's and the step's own stay. What won't stop fails the
// pack, which names it.
func TestPackStopsWriters(t *testing.T) {
	h := packHarness(t)
	h.units(t, "ssh.service running", "dbus-broker.service running dbus.service", "nginx.service running", "postgresql@18-main.service running",
		"app.socket listening", "app.timer waiting", "app.path waiting", "user@501.service running", "once.service exited", "lima-guestagent.service running")
	h.put(t, "../starts", "postgres-helper.service running\n")
	h.process(t, 100, 1, "redis-server", "0::/user.slice/user-501.slice/session-1.scope")
	h.process(t, 101, 1, "stubborn", "0::/system.slice/cron.service")
	h.process(t, 102, 1, "sshd", "0::/user.slice/user-501.slice/session-1.scope") // by its name alone
	h.process(t, 104, 1, "beside PID 1", "0::/init.scope")
	h.process(t, 106, 1, "beside the kernel's", "0::/")
	h.process(t, 105, 1, "dbus-broker", "0::/system.slice/dbus-broker.service") // base's, by its other name
	h.process(t, 103, 1, "gone", "0::/system.slice/x.service")
	h.put(t, "proc/103/status", "State:\tZ (zombie)\nPPid:\t1\n")
	h.put(t, "../deaf", "101")
	p := h.pack(t, "x")
	if p.code != 0 {
		t.Fatalf("exit %d: %s", p.code, p.out)
	}
	var stops, kills []string
	for _, c := range h.calls(t) {
		switch {
		case strings.HasPrefix(c, "systemctl stop"):
			stops = append(stops, c)
		case strings.HasPrefix(c, "systemctl ") && !strings.HasPrefix(c, "systemctl list-units") && !strings.HasPrefix(c, "systemctl show"):
			t.Errorf("not a stop: %s", c)
		case strings.HasPrefix(c, "kill "):
			kills = append(kills, c)
		case strings.HasPrefix(c, "tar ") && len(kills) != 6:
			t.Fatalf("copied before everything was stopped: %v", kills)
		}
	}
	if want := []string{
		"systemctl stop -- nginx.service postgresql@18-main.service app.socket app.timer app.path user@501.service",
		"systemctl stop -- postgres-helper.service",
	}; !slices.Equal(stops, want) {
		t.Errorf("stopped %q, want %q", stops, want)
	}
	if want := []string{"kill -TERM 100", "kill -TERM 101", "kill -TERM 102", "kill -TERM 104", "kill -TERM 106", "kill -KILL 101"}; !slices.Equal(kills, want) {
		t.Errorf("killed %q, want %q", kills, want)
	}

	for name, c := range map[string]struct {
		set  func(h *slimHarness)
		says string
	}{
		"a unit": {func(h *slimHarness) {
			h.units(t, "nginx.service running")
			h.put(t, "../stubborn", "nginx.service")
		}, "these units won't stop, so the layer's files could change as they're copied: nginx.service"},
		"a process": {func(h *slimHarness) {
			h.process(t, 100, 1, "redis-server", "0::/user.slice/x.scope")
			h.put(t, "../deaf", "any")
		}, `these processes won't stop, so the layer's files could change as they're copied: 100\ redis-server`},
		"dockerd":    {func(h *slimHarness) { h.put(t, "../daemon", "dockerd") }, "dockerd still runs"},
		"nix-daemon": {func(h *slimHarness) { h.put(t, "../daemon", "nix-daemon") }, "nix-daemon still runs"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			c.set(h)
			h.pack(t, "x").refused(t, h, 1, c.says)
			if hasCall(h.calls(t), "tar ") {
				t.Error("copied all the same")
			}
		})
	}
}

// nixRecord is a path's record in nix-store --dump-db.
func nixRecord(path string, refs ...string) string {
	r := fmt.Sprintf("/nix/store/%s\n%064d\n624\n\n%d\n", path, 7, len(refs))
	for _, ref := range refs {
		r += "/nix/store/" + ref + "\n"
	}
	return r
}

// nixBuild gives the harness a build VM with Nix whose database's dump is
// dump, and the layer's two store paths in from, the folder of the disk
// that its script wrote to, beside what Nix's daemon and database left.
func nixBuild(t *testing.T, from, dump string) *slimHarness {
	t.Helper()
	h := packHarness(t)
	h.put(t, "../dump", dump)
	h.put(t, "../vm/nix/var/nix/db/db.sqlite", "")
	h.program(t, "../vm/nix/var/nix/profiles/default/bin/nix-store", "#!/bin/sh\n[ \"$*\" = --dump-db ] && cat "+shellQuote(filepath.Join(h.dir, "dump"))+"\n")
	h.lend(t, "cat")
	for f, body := range map[string]string{
		packStore[4:] + layerPath + "/bin/x": "x", packStore[4:] + otherPath: "o", packStore[4:] + ".links/abc": "",
		"var/nix/builds/1/x":   "x", // a build that was cut short
		"var/nix/db/db.sqlite": "", "var/nix/db/devvm-loaded": "unfinished\n", "var/nix/gc.lock": "", "var/nix/temproots/12": "", "var/nix/userpool/30001": "",
	} {
		h.put(t, packDisk+from+"/"+f, body)
	}
	h.link(t, "/nix/var/nix/profiles/per-user/root/profile", packDisk+from+"/var/nix/profiles/default")
	return h
}

// The first layer with Nix and a child of one each ship what they made
// under /nix but the database and the daemon's files, a collector's root
// for each store path of their own, and exactly those paths' records, in
// the dump's order. A child that adds no store path ships none, nor
// devvm's record of the layers that the build VM's database holds.
func TestPackNix(t *testing.T) {
	dump := nixRecord(parentPath) + nixRecord(otherPath, layerPath, parentPath) + nixRecord(layerPath)
	want := map[string]string{
		"meta/nix/store/" + layerPath + "/bin/x": "x", "meta/nix/store/.links/abc": "", "meta/nix/var/nix/db": "", "meta/nix/var/nix/gc.lock": "",
		"meta/nix/var/nix/temproots": "", "meta/nix/var/nix/userpool": "", "meta/nix/var/nix/profiles/default": "-> /nix/var/nix/profiles/per-user/root/profile",
		"meta/nix/var/nix/gcroots/devvm-layer-nix/" + layerPath:  "-> /nix/store/" + layerPath,
		"meta/nix/var/nix/gcroots/devvm-layer-nix/" + parentPath: "",
		"meta/nix/var/nix/gcroots/devvm-layer-nix/old":           "", "meta/nix/var/nix/builds/1": "",
		"meta/nix-registrations": nixRecord(otherPath, layerPath, parentPath) + nixRecord(layerPath),
	}
	delete(want, "meta/nix/store/.links/abc") // an empty file, as one that isn't there reads
	bottom := nixBuild(t, "nix", dump)
	gcroots := "var/nix/gcroots"
	bottom.put(t, packDisk+"nix/"+gcroots+"/devvm-layer-nix/old", "x") // the script's own, under the pack's name
	must(t, os.MkdirAll(filepath.Join(bottom.root, packDisk, "nix", gcroots), 0o750))
	must(t, os.Chmod(filepath.Join(bottom.root, packDisk, "nix", gcroots), 0o755|fs.ModeSetgid)) //nolint:gosec // G302: the mode under test
	bottom.pack(t, "nix").want(t, want)
	if fi, err := os.Stat(filepath.Join(bottom.dir, "image.tree/meta/nix", gcroots, "devvm-layer-nix")); err != nil || fi.Mode()&fs.ModeSetgid != 0 {
		t.Errorf("the layer's roots are %v (%v)", fi.Mode(), err)
	} else if fi.ModTime().Unix() != packEpoch {
		t.Errorf("the layer's roots have the time %v, and not the snapshot's", fi.ModTime())
	}

	child := nixBuild(t, "nix/upper", dump)
	child.put(t, "run/devvm/layers/bbbbbbbbbbbb/nix/store/"+parentPath, "")
	child.whiteout(t, packDisk+"nix/upper/store/"+parentPath)
	child.mark(t, packDisk+"nix/upper/store", "trusted.overlay.impure", "y")
	want["meta/nix/store/"+parentPath] = "whiteout"
	p := child.pack(t, "nix")
	p.want(t, want)
	if got := fmt.Sprint(p.marks); got != fmt.Sprint(map[string]map[string]string{"meta/nix/store": {"trusted.overlay.origin": ""}}) {
		t.Errorf("the marks are %s", got)
	}

	none := packHarness(t)
	none.put(t, "../vm/nix/var/nix/db/db.sqlite", "")
	none.put(t, "run/devvm/layers/bbbbbbbbbbbb/nix/store/"+parentPath, "")
	none.put(t, packDisk+"nix/upper/var/nix/db/devvm-loaded", "bbbbbbbbbbbb\n")
	none.put(t, packDisk+"nix/upper/var/nix/db/db.sqlite", "")
	p = none.pack(t, "docker")
	p.want(t, map[string]string{"meta/nix-registrations": "", "meta/nix/var/nix/db": "", "meta/nix/var/nix/gcroots": ""})
	for f := range p.files {
		if strings.Contains(f, "devvm-loaded") || strings.Contains(f, "db.sqlite") {
			t.Errorf("the layer has %s", f)
		}
	}
}

// A store path that Nix has no record of, a name that can't be one, a
// store with no database, a dump that isn't of records, and one past the
// bound each fail the pack, which names it.
func TestPackNixRefused(t *testing.T) {
	whole := nixRecord(layerPath) + nixRecord(otherPath)
	for name, c := range map[string]struct {
		dump string
		set  func(h *slimHarness)
		says string
	}{
		"a path with no record": {nixRecord(layerPath), nil, "the layer has /nix/store/" + otherPath + ", which Nix has no record of"},
		"a name that isn't one": {whole, func(h *slimHarness) { h.put(t, packDisk+"nix/store/odd\nname", "") }, `$'/nix/store/odd\nname', which Nix has no record of`},
		"no database":           {whole, func(h *slimHarness) { must(t, os.Remove(filepath.Join(h.dir, "vm/nix/var/nix/db/db.sqlite"))) }, "no Nix database says what they are"},
		"a path outside":        {"/etc/passwd\nh\n1\n\n0\n" + whole, nil, "line 1 of the dump of the Nix database is not a store path"},
		"a bad count":           {strings.Replace(whole, "\n0\n", "\nx\n", 1), nil, "line 5 of the dump of the Nix database is not a count of references"},
		"a count past the end":  {nixRecord(layerPath) + strings.Replace(nixRecord(otherPath), "\n0\n", "\n9\n", 1), nil, "ends inside a record"},
		"a store that's a link": {whole, func(h *slimHarness) {
			must(t, os.RemoveAll(filepath.Join(h.root, packDisk+"nix/store")))
			h.link(t, "/etc", packDisk+"nix/store")
		}, "/nix/store isn't a folder"},
		"a planted link": {whole, func(h *slimHarness) { h.link(t, "../../../../../..", packDisk+"nix/var/nix/gcroots") }, "something else where the folder /meta/nix/var/nix/gcroots goes"},
		"nix-store failing": {whole, func(h *slimHarness) {
			h.program(t, "../vm/nix/var/nix/profiles/default/bin/nix-store", "#!/bin/sh\necho 'error: no database' >&2; exit 1\n")
		}, "error: no database\ndevvm: build.sh: nix-store couldn't dump"},
		"a dump past the bound": {whole, func(h *slimHarness) {
			h.program(t, "../vm/nix/var/nix/profiles/default/bin/nix-store", "#!/bin/sh\nexec /usr/bin/head -c 67108865 /dev/zero | /usr/bin/tr '\\0' x\n")
		}, "more than 67108864 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := nixBuild(t, "nix", c.dump)
			if c.set != nil {
				c.set(h)
			}
			h.pack(t, "nix").refused(t, h, 1, c.says)
		})
	}
}

// Docker's data goes into the layer whole, with its own overlays' marks,
// when the build made an image, a container or a volume that the parent
// stack's data hasn't, but for the daemon's ID, networks and swarm. A
// daemon that only started, and a parent's data alone, give none.
func TestPackSeed(t *testing.T) {
	const blob = "containerd/io.containerd.content.v1.content/blobs/sha256/"
	daemon := map[string]string{"docker/engine-id": "id", "docker/network/files/local-kv.db": "n", "docker/swarm/state": "s", "docker/volumes/metadata.db": "m", "docker/buildkit/cache.db": "c", "containerd/io.containerd.grpc.v1.introspection/uuid": "u"}
	for name, c := range map[string]struct {
		files, parent map[string]string
		seed          bool
	}{
		"a daemon that started": {nil, nil, false},
		"an image":              {map[string]string{blob + "aa": "a"}, nil, true},
		"a volume":              {map[string]string{"docker/volumes/v/_data/f": "f"}, nil, true},
		"a container":           {map[string]string{"docker/containers/c1/config": "c"}, nil, true},
		"dockerd's containerd":  {map[string]string{"docker/containerd/daemon/io.containerd.content.v1.content/blobs/sha256/aa": "a"}, nil, true},
		"an older store's":      {map[string]string{"docker/image/overlay2/imagedb/content/sha256/aa": "a"}, nil, true},
		"the parent's alone":    {map[string]string{blob + "aa": "a"}, map[string]string{blob + "aa": "a"}, false},
		"one beside them":       {map[string]string{blob + "aa": "a", blob + "bb": "b"}, map[string]string{blob + "aa": "a"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			for _, files := range []map[string]string{daemon, c.files} {
				for f, body := range files {
					h.put(t, packDisk+f, body)
				}
			}
			for f, body := range c.parent {
				h.put(t, "run/devvm/layers/bbbbbbbbbbbb/seed/"+f, body)
			}
			h.whiteout(t, packDisk+"containerd/snap/gone")
			h.mark(t, packDisk+"containerd/snap", "trusted.overlay.opaque", "y")
			h.mark(t, packDisk+"containerd/snap", "trusted.overlay.origin", "docker's")
			p := h.pack(t, "x")
			want := map[string]string{"meta/seed": "", "meta/seed/docker/engine-id": "", "meta/seed/docker/network/files/local-kv.db": "", "meta/seed/docker/swarm/state": "", "meta/seed/containerd/io.containerd.grpc.v1.introspection/uuid": ""}
			if c.seed {
				want["meta/seed"], want["meta/seed/docker/buildkit/cache.db"], want["meta/seed/containerd/snap/gone"] = "dir", "c", "whiteout"
				for f, body := range c.files {
					want["meta/seed/"+f] = body
				}
			}
			p.want(t, want)
			if c.seed && p.marks["meta/seed/containerd/snap"]["trusted.overlay.opaque"] != "y" {
				t.Errorf("Docker's own marks are %v", p.marks["meta/seed/containerd/snap"])
			}
		})
	}
}

// A file with an immutable or append-only flag, which a layer can't keep,
// fails the pack with an exit code of its own, once every such file is
// named: one set through the root's overlay, wherever it is, or on a file
// of the home's or the store's own file system.
func TestPackFlags(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(h *slimHarness)
		says []string
	}{
		"through the overlay": {func(h *slimHarness) {
			h.put(t, packUpper+"etc/a b", "")
			h.put(t, packUpper+"etc/c", "")
			h.mark(t, packUpper+"etc/a b", "trusted.overlay.protattr", "i")
			h.mark(t, packUpper+"etc/c", "trusted.overlay.protattr", "a")
		}, []string{`flag on /etc/a\ b`, "flag on /etc/c"}},
		"in a renamed folder": {func(h *slimHarness) {
			h.put(t, packUpper+"usr/share/new2/f", "")
			h.mark(t, packUpper+"usr/share/new2", "trusted.overlay.redirect", "/usr/share/old")
			h.mark(t, packUpper+"usr/share/new2/f", "trusted.overlay.protattr", "i")
		}, []string{"flag on /usr/share/new2/f"}},
		"in the home": {func(h *slimHarness) {
			h.link(t, "gone", packDisk+"home/cj.guest/link")
			h.flag(t, packDisk+"home/cj.guest/.omb/theme")
		}, []string{"flag on /home/cj.guest/.omb/theme"}},
		"on files that are otherwise the parent stack's": {func(h *slimHarness) {
			h.mark(t, packUpper+"etc/hosts", "trusted.overlay.protattr", "i")
			h.mark(t, packUpper+"etc/passwd", "trusted.overlay.protattr", "i")
		}, []string{"flag on /etc/hosts\n", "flag on /etc/passwd\n"}},
		"in a child's /nix": {func(h *slimHarness) {
			h.put(t, "run/devvm/layers/bbbbbbbbbbbb/nix/x", "")
			h.put(t, packDisk+"nix/upper/x/g", "")
			h.mark(t, packDisk+"nix/upper/x/g", "trusted.overlay.protattr", "i")
		}, []string{"flag on /nix/x/g\n"}},
		"in /nix": {func(h *slimHarness) {
			h.flag(t, packDisk+"nix/var/nix/f")
		}, []string{"flag on /nix/var/nix/f"}},
		"in a volume": {func(h *slimHarness) {
			h.flag(t, packDisk+"docker/volumes/v/_data/f g")
		}, []string{`flag on /var/lib/docker/volumes/v/_data/f\ g`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			c.set(h)
			h.pack(t, "x").refused(t, h, 78, c.says...)
		})
	}
	// So it is when systemd-run lost the bus, and says 0 of every unit.
	lost := packHarness(t)
	lost.put(t, "../bus.lost", "")
	lost.flag(t, packDisk+"home/cj.guest/mine")
	lost.pack(t, "x").refused(t, lost, 78, "flag on /home/cj.guest/mine")
	// One on a file that the layer leaves out is nothing of the layer's.
	h := packHarness(t)
	h.flag(t, packDisk+"home/cj.guest/.ssh/authorized_keys")
	h.pack(t, "x").want(t, map[string]string{"meta/name": "x\n"})
}

// The pack reads the paths' attributes many at a time. Every path that has
// one is still found, wherever it falls among them and whatever it's
// called, and the build VM's own marks are taken off each.
func TestPackReadsInBatches(t *testing.T) {
	t.Parallel()
	const n = 700
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("opt/many/%03d", i)
	}
	names[1], names[300], names[511] = "opt/many/-dash", "opt/many/b\n# file: x\ntrusted.overlay.opaque", "opt/many/sp ace"
	at := []int{0, 1, 127, 128, 255, 256, 300, 511, 512, n - 1}
	fill := func() *slimHarness {
		h := packHarness(t)
		for _, f := range names {
			h.put(t, packUpper+f, "x")
		}
		return h
	}
	h := fill()
	for _, i := range at {
		h.mark(t, packUpper+names[i], "trusted.overlay.origin", "handle")
	}
	p := h.pack(t, "x")
	p.want(t, map[string]string{"root/" + names[300]: "x", "root/" + names[n-1]: "x"})
	if len(p.marks) != 0 {
		t.Errorf("marks left: %v", p.marks)
	}
	reads := slices.DeleteFunc(h.calls(t), func(c string) bool { return !strings.HasPrefix(c, "getfattr ") })
	if len(reads) > n/2 {
		t.Errorf("%d reads of %d paths' attributes", len(reads), n)
	}
	// Each batch starts empty, so no read has more than 256 paths.
	for _, c := range reads {
		if got := strings.Count(c, "/opt/many/"); got > 256 {
			t.Errorf("a read of %d paths", got)
		}
	}

	// Long paths end a batch sooner, as one command takes only so much.
	long := packHarness(t)
	deep := packUpper + "opt/" + strings.Repeat(strings.Repeat("d", 100)+"/", 5)
	for i := range 260 {
		long.put(t, fmt.Sprintf("%s%03d", deep, i), "x")
	}
	long.mark(t, deep+"259", "trusted.overlay.origin", "handle")
	if p := long.pack(t, "x"); p.code != 0 || len(p.marks) != 0 {
		t.Errorf("exit %d, marks left: %v: %s", p.code, p.marks, p.out)
	}
	for _, c := range long.calls(t) {
		if strings.HasPrefix(c, "getfattr ") && len(c) > 102000 {
			t.Errorf("a read of %d characters of paths", len(c))
		}
	}

	h = fill()
	says := make([]string, 0, len(at))
	for _, i := range at {
		h.mark(t, packUpper+names[i], "trusted.overlay.protattr", "i")
		if i != 300 {
			says = append(says, "flag on /"+strings.ReplaceAll(names[i], " ", `\ `)+"\n")
		}
	}
	h.pack(t, "x").refused(t, h, 78, append(says, `flag on $'/opt/many/b\n# file: x\ntrusted.overlay.opaque'`)...)
}

// flag gives a file under the root an immutable flag, making it when it
// isn't there.
func (h *slimHarness) flag(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(h.root, path)); err != nil {
		h.put(t, path, "")
	}
	b, _ := os.ReadFile(filepath.Join(h.dir, "flags"))
	h.put(t, "../flags", string(b)+whole(filepath.Join(h.root, path))+"\n")
}

// A script's own change to /etc/skel stays, beside Lima's lines in the
// home's copy of the same file, and in an /etc/skel it made anew. Where it
// changed a file in both, the home's is kept, and the log says so.
func TestPackKeepsSkel(t *testing.T) {
	t.Parallel()
	const skel = packUpper + "etc/skel/"
	h := packHarness(t)
	for f, body := range map[string]string{
		skel + ".bashrc": "base's\nexport X=1\n", skel + ".zshrc": "z\n", skel + ".both": "skel's", packDisk + "home/cj.guest/.both": "home's",
		skel + ".config/new": "n", packDisk + "home/cj.guest/.config/mine": "m",
	} {
		h.put(t, f, body)
	}
	p := h.pack(t, "x")
	p.want(t, map[string]string{
		"root/etc/skel/.bashrc": "base's\nexport X=1\n", "root/etc/skel/.zshrc": "z\n", "root/etc/skel/.both": "home's",
		"root/etc/skel/.config/new": "n", "root/etc/skel/.config/mine": "m", "root/etc/skel/.profile": "",
	})
	if strings.Count(p.out, "in both /etc/skel and the home") != 1 || !strings.Contains(p.out, "the layer changed .both in both") {
		t.Errorf("doesn't name the file that's in both, and only it: %s", p.out)
	}

	anew := packHarness(t)
	anew.put(t, skel+".profile", "profile\n")
	anew.mark(t, packUpper+"etc/skel", "trusted.overlay.opaque", "y")
	anew.pack(t, "x").want(t, map[string]string{"root/etc/skel/.profile": "profile\n", "root/etc/skel/.bashrc": ""})

	// A folder deleted from both, and made again in the home alone, hides the
	// parent stack's, and one that was never there isn't opaque.
	both := packHarness(t)
	both.whiteout(t, skel+".omb")
	both.put(t, packDisk+"home/cj.guest/.omb/mine", "m")
	both.put(t, packDisk+"home/cj.guest/.new/mine", "m")
	p = both.pack(t, "x")
	p.want(t, map[string]string{"root/etc/skel/.omb/mine": "m", "root/etc/skel/.new/mine": "m"})
	if p.marks["root/etc/skel/.omb"]["trusted.overlay.opaque"] != "y" || p.marks["root/etc/skel/.new"] != nil {
		t.Errorf("the marks are %v", p.marks)
	}

	// A folder in the place of a link, the parent stack's or the script's
	// own, has every file that the home's has, those that are the parent
	// stack's behind the link or under it too. A link in a folder's place,
	// and a name that sorts between a folder and what's in it, stay too.
	links := packHarness(t)
	links.put(t, packLowers+"etc/skel/dot/opts", "o")
	links.link(t, "dot", packLowers+"etc/skel/.linked")
	links.put(t, packLowers+"etc/skel/.app/theme", "t")
	links.link(t, "/opt/app", skel+".app")
	links.put(t, skel+".folder/a", "a")
	home := packDisk + "home/cj.guest/"
	for f, body := range map[string]string{"dot/opts": "o", ".linked/opts": "o", ".linked/init": "new", ".app/theme": "t", ".app/new": "n", ".app-b": "b"} {
		links.put(t, home+f, body)
	}
	links.link(t, "dot", home+".folder")
	// The script's /etc/skel has a link to a folder of its own where the
	// home has a folder: nothing is deleted or changed through the link.
	links.put(t, skel+"dotfiles/config/nvim/init", "i")
	links.link(t, "dotfiles/config", skel+".cfg")
	links.link(t, "../dot", home+".cfg/nvim")
	outside := filepath.Join(links.root, packDisk, "outside/victim/file")
	links.put(t, packDisk+"outside/victim/file", "f")
	links.link(t, filepath.Join(links.root, packDisk, "outside"), skel+".out")
	links.put(t, home+".out/victim", "v")
	p = links.pack(t, "x")
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("the pack deleted through a link: %v", err)
	}
	p.want(t, map[string]string{
		"root/etc/skel/dotfiles/config/nvim/init": "i", "root/etc/skel/.cfg/nvim": "-> ../dot", "root/etc/skel/.out/victim": "v",
		"root/etc/skel/.linked/opts": "o", "root/etc/skel/.linked/init": "new", "root/etc/skel/.app/theme": "t", "root/etc/skel/.app/new": "n",
		"root/etc/skel/.folder": "-> dot", "root/etc/skel/.app-b": "b", "root/etc/skel/dot": "",
	})
	if strings.Count(p.out, "the layer changed .app in both") != 1 || strings.Count(p.out, "the layer changed .folder in both") != 1 {
		t.Errorf("doesn't name each once: %s", p.out)
	}

	// What the script deleted from /etc/skel alone, or put a link in the
	// place of, stays so: the home, as the parent stack has it, isn't a change.
	alone := packHarness(t)
	alone.put(t, packLowers+"etc/skel/.two/f", "f")
	alone.put(t, home+".two/f", "f")
	alone.whiteout(t, skel+".omb")
	alone.link(t, "/opt/two", skel+".two")
	p = alone.pack(t, "x")
	p.want(t, map[string]string{"root/etc/skel/.omb": "whiteout", "root/etc/skel/.omb/theme": "", "root/etc/skel/.two": "-> /opt/two"})
	if strings.Contains(p.out, "in both") {
		t.Errorf("says the home changed: %s", p.out)
	}

	// The whole of /etc/skel deleted: it stays so when nothing in the home
	// changed, and any change brings the home, and nothing of the parent's.
	for _, changed := range []bool{false, true} {
		del := packHarness(t)
		del.whiteout(t, packUpper+"etc/skel")
		if !changed {
			del.pack(t, "x").want(t, map[string]string{"root/etc/skel": "whiteout"})
			continue
		}
		del.put(t, home+".config/mine", "m")
		p = del.pack(t, "x")
		p.want(t, map[string]string{
			"root/etc/skel": "dir", "root/etc/skel/.config/mine": "m", "root/etc/skel/.config/base": "b\n",
			"root/etc/skel/.bashrc": "base's\n", "root/etc/skel/.zshrc": "",
		})
		if p.marks["root/etc/skel"]["trusted.overlay.opaque"] != "y" {
			t.Errorf("the parent stack's would show: %v", p.marks)
		}
	}

	// What a layer leaves out of the home, in a folder of the script's: one
	// that's a link is the script's, as is one with anything else in it, or
	// one that the parent stack has and the script changed.
	out := packHarness(t)
	out.put(t, home+"data/share/opencode/auth", "a")
	out.link(t, "data", home+".local")
	p = out.pack(t, "x")
	p.want(t, map[string]string{"root/etc/skel/.local": "-> data", "root/etc/skel/data/share/opencode/auth": "a", "root/etc/skel/.cache": ""})
	if strings.Contains(p.out, "leaves out ~/.local") {
		t.Errorf("says it leaves out what it has: %s", p.out)
	}
	out = packHarness(t)
	out.put(t, home+".local/share/opencode/auth", "a")
	out.put(t, home+".local/bin/tool", "t")
	must(t, os.MkdirAll(filepath.Join(out.root, packLowers, "etc/skel/.cache"), 0o750))
	must(t, os.Chmod(filepath.Join(out.root, home, ".cache"), 0o700)) //nolint:gosec // G302: the mode under test
	out.pack(t, "x").want(t, map[string]string{"root/etc/skel/.local/bin/tool": "t", "root/etc/skel/.local/share": "", "root/etc/skel/.cache": "dir"})

	// The parent stack's is what's at a path, and not what a link leads to,
	// and its pipe is the home's. Lima's lines go from each of a file's names.
	seen := packHarness(t)
	seen.put(t, packLowers+"etc/skel/real/b", "b")
	seen.link(t, "real", packLowers+"etc/skel/a")
	seen.put(t, skel+"a/own", "s")
	seen.mark(t, skel+"a", "trusted.overlay.opaque", "y")
	for f, body := range map[string]string{"real/b": "b", "a/b": "b", "a/c": "c"} {
		seen.put(t, home+f, body)
	}
	for _, d := range []string{packLowers + "etc/skel/", home} {
		must(t, syscall.Mkfifo(filepath.Join(seen.root, d, "pipe"), 0o600))
	}
	must(t, os.Link(filepath.Join(seen.root, home, ".bashrc"), filepath.Join(seen.root, home, ".bash_profile")))
	must(t, os.Link(filepath.Join(seen.root, home, ".zshrc"), filepath.Join(seen.root, home, ".zlogin")))
	p = seen.pack(t, "x")
	p.want(t, map[string]string{
		"root/etc/skel/a/b": "b", "root/etc/skel/a/c": "c", "root/etc/skel/a/own": "s", "root/etc/skel/real": "", "root/etc/skel/pipe": "",
		"root/etc/skel/.bash_profile": "base's\n", "root/etc/skel/.bashrc": "", "root/etc/skel/.zshrc": "",
	})
	if _, ok := p.files["root/etc/skel/.zlogin"]; !ok {
		t.Error("the script's own name for .zshrc is gone")
	}

	// A parent stack without one, as a layer below deleted it.
	none := packHarness(t)
	must(t, os.RemoveAll(filepath.Join(none.root, packLowers, "etc/skel")))
	must(t, os.Chmod(filepath.Join(none.root, packUpper, "etc"), 0o755|fs.ModeSetgid)) //nolint:gosec // G302: the mode under test
	defer func() {
		if fi, err := os.Stat(filepath.Join(none.dir, "image.tree/root/etc/skel")); err != nil || fi.Mode() != fs.ModeDir|0o755 {
			t.Errorf("the new /etc/skel is %v (%v)", fi.Mode(), err)
		}
	}()
	none.pack(t, "x").want(t, map[string]string{"root/etc/skel/.bashrc": "base's\n", "root/etc/skel/.zshrc": ""})
}

// skelEntry is a path's kind and mode, and a file's contents or a link's
// target.
type skelEntry struct {
	mode fs.FileMode
	body string
}

// skelTree is the paths of a folder of /etc/skel's.
type skelTree map[string]skelEntry

// in is the paths of the tree at d and below it.
func (s skelTree) in(d string) []string {
	return slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
		for p := range s {
			if (p == d || strings.HasPrefix(p, d+"/")) && !yield(p, true) {
				return
			}
		}
	})))
}

// put makes one of the tree's paths in the folder at.
func (s skelTree) put(t *testing.T, at, p string) {
	t.Helper()
	e, to := s[p], filepath.Join(at, p)
	switch {
	case e.mode.IsDir():
		must(t, os.MkdirAll(to, 0o700))
	case e.mode&fs.ModeSymlink != 0:
		must(t, os.Symlink(e.body, to))
		return
	default:
		must(t, os.WriteFile(to, []byte(e.body), 0o600))
	}
	must(t, os.Chmod(to, e.mode.Perm()))
}

// skelWant is what a new home holds by the pack's one rule: a path is the
// home's if it isn't as base has it, or if it's in a folder with such a
// path that the script's hasn't, and otherwise it's the script's.
func skelWant(base, script, home skelTree) skelTree {
	take := map[string]bool{}
	for p, e := range home {
		if was, ok := base[p]; ok && was == e {
			continue
		}
		take[p] = true
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			if !script[d].mode.IsDir() {
				for _, in := range home.in(d) {
					take[in] = true
				}
			}
		}
		if e.mode.IsDir() && !script[p].mode.IsDir() {
			for _, in := range home.in(p) {
				take[in] = true
			}
		}
	}
	want := maps.Clone(script)
	for _, p := range slices.Sorted(maps.Keys(take)) {
		if !home[p].mode.IsDir() {
			for _, in := range want.in(p) {
				delete(want, in)
			}
		}
		want[p] = home[p]
	}
	return want
}

// Every combination of a path that's missing, a file, a link or a folder,
// with one mode or another and one file or another in it, in the parent
// stack's /etc/skel, the script's and the home, gives a new home what the
// rule says, each in a folder of its own.
func TestPackMergesSkel(t *testing.T) {
	t.Parallel()
	file, dir := skelEntry{0o644, "1"}, skelEntry{fs.ModeDir | 0o755, ""}
	states := []skelTree{
		{},
		{"x": file},
		{"x": {fs.ModeSymlink, "r"}},
		{"x": dir, "x/c": file},
		{"x": {fs.ModeDir | 0o700, ""}, "x/c": file},
		{"x": dir, "x/c": {0o600, "2"}},
	}
	h := packHarness(t)
	must(t, os.RemoveAll(filepath.Join(h.root, packLowers, "etc/skel")))
	must(t, os.RemoveAll(filepath.Join(h.root, packDisk, "home/cj.guest")))
	m := readMarks(h.dir)
	want, cases := skelTree{}, map[string]string{}
	for b, base := range states {
		for s, script := range states {
			for o, home := range states {
				n := fmt.Sprintf("c%d%d%d", b, s, o)
				cases[n] = fmt.Sprintf("base %v, script %v, home %v", base, script, home)
				want[n], want[n+"/r"], want[n+"/r/c"] = dir, dir, file // what the link leads to
				for p, e := range skelWant(base, script, home) {
					want[n+"/"+p] = e
				}
				var at [3]string
				for i, d := range []string{packLowers + "etc/skel/", packUpper + "etc/skel/", packDisk + "home/cj.guest/"} {
					at[i] = filepath.Join(h.root, d, n)
					must(t, os.MkdirAll(at[i], 0o755)) //nolint:gosec // G301: the mode under test
				}
				for _, d := range []string{at[0], at[2]} {
					beside := skelTree{"r": dir, "r/c": file}
					beside.put(t, d, "r")
					beside.put(t, d, "r/c")
				}
				for _, p := range base.in("x") {
					base.put(t, at[0], p)
				}
				for _, p := range home.in("x") {
					home.put(t, at[2], p)
				}
				// The script's, as the upper folder of an overlay has it.
				for _, p := range script.in("x") {
					was, ok := base[p]
					if ok && was == script[p] && !was.mode.IsDir() {
						continue
					}
					script.put(t, at[1], p)
					if ok && script[p].mode.IsDir() && !was.mode.IsDir() {
						m.set(filepath.Join(at[1], p), "trusted.overlay.opaque", "y")
					}
				}
				if _, ok := script["x"]; !ok && len(base) > 0 {
					must(t, os.WriteFile(filepath.Join(at[1], "x"), nil, 0o600))
					m.Whiteouts[whole(filepath.Join(at[1], "x"))] = true
				}
			}
		}
	}
	m.write(h.dir)
	if p := h.pack(t, "x"); p.code != 0 {
		t.Fatalf("exit %d: %s", p.code, p.out)
	}
	seen := filepath.Join(t.TempDir(), "seen")
	must(t, readMarks(h.dir).overlay(seen, filepath.Join(h.dir, "image.tree/root/etc/skel"), filepath.Join(h.root, packLowers, "etc/skel")))
	got := skelTree{}
	for _, p := range must1(tree(seen))(t) {
		if p == "." {
			continue
		}
		at := filepath.Join(seen, p)
		e := skelEntry{mode: must1(os.Lstat(at))(t).Mode()}
		switch {
		case e.mode&fs.ModeSymlink != 0:
			e.mode, e.body = fs.ModeSymlink, must1(os.Readlink(at))(t)
		case e.mode.IsRegular():
			e.body = string(must1(os.ReadFile(at))(t)) //nolint:gosec // G304: the harness's own tree
		}
		got[p] = e
	}
	for n, c := range cases {
		for _, p := range slices.Compact(slices.Sorted(slices.Values(append(got.in(n), want.in(n)...)))) {
			if got[p] != want[p] {
				t.Errorf("%s: %s is %v, want %v", c, p, got[p], want[p])
			}
		}
	}
}

// The seal's checks read nothing through a link, whichever of their paths
// it's at: each is named.
func TestPackRefusesLinks(t *testing.T) {
	t.Parallel()
	h := packHarness(t)
	paths := []string{
		"root/.ssh", "etc/ssh/devvm", "etc/skel/.ssh", "etc/environment", "etc/apt/apt.conf", "etc/apt/apt.conf.d", "etc/apt/sources.list",
		"etc/apt/sources.list.d", "etc/apt/preferences.d", "etc/ssl/certs/ca-certificates.crt", "etc/sudoers.d", "var/lib/dbus",
		"var/lib/systemd", "usr/sbin", "usr/share/ca-certificates", "usr/local/share/ca-certificates",
	}
	for _, f := range paths {
		must(t, os.RemoveAll(filepath.Join(h.root, packUpper, f)))
		h.link(t, "/elsewhere", packUpper+f)
	}
	says := make([]string, 0, len(paths))
	for _, f := range paths {
		says = append(says, "a link at /"+f+", where")
	}
	h.pack(t, "x").refused(t, h, 1, says...)
}

// What the pack stamps may be more paths than one command takes.
func TestPackStampsMany(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(FS, "slim/build.sh")
	must(t, err)
	stamp := regexp.MustCompile(`(?m)^pack_stamp\(\) .*$`).Find(b)
	h := newSlimHarness(t)
	h.lend(t, "xargs")
	h.fake(t, "touch", `shift 4; echo "$#" >> "$T/stamped"`)
	script := string(stamp) + "\nSOURCE_DATE_EPOCH=1 n=" + strings.Repeat("x", 200) + "\npack_stamp $(for ((i = 0; i < 20000; i++)); do echo $i-$n; done)\n"
	cmd := exec.CommandContext(t.Context(), slimBash(t), "-c", script) //nolint:gosec // G204: devvm's own function, on the test's paths
	cmd.Env = []string{"PATH=" + h.bin}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %.300s", err, out)
	}
	counts, total := strings.Fields(string(must1(os.ReadFile(filepath.Join(h.dir, "stamped")))(t))), 0
	for _, c := range counts {
		total += must1(strconv.Atoi(c))(t)
	}
	if total != 20000 || len(counts) < 2 {
		t.Errorf("stamped %d paths in %d commands, want 20000 in more than one", total, len(counts))
	}
}

// A folder that the script renamed, or renamed and put back, is made
// whole before anything else is done to the layer, so what's left out and
// changed elsewhere is in it too: nothing of the VM's identity, of Lima's
// or of its user comes back, and the home's files still go in.
func TestPackRenamedBack(t *testing.T) {
	t.Parallel()
	h := packHarness(t)
	for _, d := range []string{"etc/skel", "var/lib/systemd", "etc/sudoers.d", "var/log/apt.old"} {
		h.put(t, packLowers+strings.TrimSuffix(d, ".old")+"/base", "b")
		must(t, os.MkdirAll(filepath.Join(h.root, packUpper, d), 0o700))
		h.mark(t, packUpper+d, "trusted.overlay.redirect", "/"+strings.TrimSuffix(d, ".old"))
	}
	h.put(t, packLowers+"var/log/apt/history.log", "h")
	h.put(t, packLowers+"var/log/apt/sub/x", "x")
	for _, f := range []string{"var/lib/systemd/credential.secret", "etc/skel/.added", "etc/sudoers.d/mine"} {
		h.put(t, packUpper+f, "x")
	}
	h.put(t, packDisk+"home/cj.guest/.config/mine", "m")
	h.put(t, packDisk+"home/cj.guest/.bashrc", "base's\nmine\n")
	p := h.pack(t, "x")
	if strings.Contains(p.out, "in both /etc/skel and the home") {
		t.Errorf("calls a file that's only whole in the renamed /etc/skel changed: %s", p.out)
	}
	p.want(t, map[string]string{
		"root/etc/skel/base": "b", "root/etc/skel/.added": "x", "root/etc/skel/.config/mine": "m", "root/etc/skel/.bashrc": "base's\nmine\n", "root/etc/skel/.profile": "profile\n",
		"root/var/lib/systemd/base": "b", "root/var/lib/systemd/credential.secret": "", "root/var/lib/systemd/random-seed": "",
		"root/var/lib/systemd/linger/cj": "", "root/var/lib/systemd/timers/stamp-x.timer": "",
		"root/etc/sudoers.d/base": "b", "root/etc/sudoers.d/mine": "x", "root/etc/sudoers.d/90-devvm-users": "",
		"root/var/log/apt.old": "dir", "root/var/log/apt.old/sub": "dir", "root/var/log/apt.old/history.log": "",
	})
	for _, d := range []string{"root/etc/skel", "root/var/lib/systemd", "root/etc/sudoers.d", "root/var/log/apt.old"} {
		if p.marks[d]["trusted.overlay.opaque"] != "y" {
			t.Errorf("%s isn't opaque: %v", d, p.marks[d])
		}
	}
}

// A file that's the parent stack's but for an ACL or an attribute stays,
// an account file and one of the home's alike, and a set-user-ID program
// of the home's, which would be root's in /etc/skel, loses the bit.
func TestPackKeepsAttributes(t *testing.T) {
	t.Parallel()
	const acl = "system.posix_acl_access"
	h := packHarness(t)
	// useradd copied neither attribute to the home, which is no change of
	// the script's, while a missing ACL is. A folder around a change keeps
	// what the parent stack's has.
	h.mark(t, packLowers+"etc/skel/.bashrc", "user.note", "n")
	h.mark(t, packLowers+"etc/skel/.config/base", "security.capability", "c")
	h.mark(t, packLowers+"etc/skel/.profile", acl, "a")
	h.mark(t, packLowers+"etc/skel/.config", "system.posix_acl_default", "d")
	for _, d := range []string{"etc/skel", "etc/skel/.omb"} {
		h.mark(t, packLowers+d, "user.note", d)
		h.mark(t, packLowers+d, ownerMark, "0:42")
	}
	h.mark(t, packUpper+"etc/shadow", acl, "backup")
	h.mark(t, packUpper+"etc/gshadow", ownerMark, "0:42")
	h.mark(t, packDisk+"home/cj.guest/.omb/theme", "user.note", "n")
	tool := packDisk + "home/cj.guest/bin/tool"
	h.put(t, tool, "t")
	h.mark(t, tool, ownerMark, "501:1000")
	must(t, os.Chmod(filepath.Join(h.root, tool), 0o755|fs.ModeSetuid|fs.ModeSetgid)) //nolint:gosec // G302: the mode under test
	// A folder without the set-group-ID bit, in one that has it.
	for d, mode := range map[string]fs.FileMode{"srv/shared": 0o775 | fs.ModeSetgid, "srv/shared/plain": 0o700} {
		must(t, os.MkdirAll(filepath.Join(h.root, packUpper, d), 0o700))
		must(t, os.Chmod(filepath.Join(h.root, packUpper, d), mode))
	}
	defer func() {
		for d, want := range map[string]fs.FileMode{"srv/shared": 0o775 | fs.ModeSetgid, "srv/shared/plain": 0o700} {
			if fi, err := os.Stat(filepath.Join(h.dir, "image.tree/root", d)); err != nil || fi.Mode()&^fs.ModeDir != want {
				t.Errorf("%s is %v (%v), want %v", d, fi.Mode(), err, want)
			}
		}
	}()
	p := h.pack(t, "x")
	p.want(t, map[string]string{"root/etc/shadow": packAccounts()["shadow"][0], "root/etc/group": "", "root/etc/skel/.omb/theme": "t\n", "root/etc/skel/.config": "", "root/etc/skel/bin/tool": "t", "root/etc/skel/.bashrc": "", "root/etc/skel/.profile": "profile\n"})
	for _, d := range []string{"etc/skel", "etc/skel/.omb"} {
		if a := p.marks["root/"+d]; a["user.note"] != d || a[ownerMark] != "0:42" {
			t.Errorf("/%s isn't as the parent stack's: %v", d, a)
		}
		if fi, err := os.Stat(filepath.Join(h.dir, "image.tree/root", d)); err != nil || fi.ModTime().Unix() != packEpoch {
			t.Errorf("/%s has the time %v (%v), and not the snapshot's", d, fi.ModTime(), err)
		}
	}
	if p.marks["root/etc/shadow"][acl] != "backup" || p.marks["root/etc/skel/.omb/theme"]["user.note"] != "n" {
		t.Errorf("the attributes are gone: %v", p.marks)
	}
	fi, err := os.Stat(filepath.Join(h.dir, "image.tree/root/etc/skel/bin/tool"))
	must(t, err)
	if fi.Mode() != 0o755 || !strings.Contains(p.out, "the set-ID bits of /home/cj.guest/bin/tool") {
		t.Errorf("the program is %v: %s", fi.Mode(), p.out)
	}
	if p.files["root/etc/gshadow"] == "" || p.marks["root/etc/gshadow"][ownerMark] != "0:42" || p.marks["root/etc/skel/bin/tool"][ownerMark] != "" {
		t.Errorf("a changed owner is gone, or the home's files aren't root's: %v", p.marks)
	}
}

// In a folder that's opaque, as /etc is once a script put a copy in its
// place or renamed it and back, nothing of the parent stack's shows
// through. So what's as the parent stack has it stays, and what a layer
// leaves out is the parent stack's, such as the empty machine ID, and
// never the VM's.
func TestPackOpaqueEtc(t *testing.T) {
	for _, how := range [][2]string{{"trusted.overlay.opaque", "y"}, {"trusted.overlay.redirect", "/etc"}} {
		t.Run(how[0], func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			h.mark(t, packUpper+"etc", how[0], how[1])
			h.put(t, packLowers+"etc/hostname", "localhost\n")
			h.put(t, packLowers+"var/lib/systemd/timers/stamp-base.timer", "not hidden")
			p := h.pack(t, "x")
			want := map[string]string{
				"root/etc/environment": "BASH_ENV=x\n", "root/etc/hosts": "127.0.0.1 localhost\n", "root/etc/ld.so.cache": "cache",
				"root/etc/hostname": "localhost\n", "root/etc/sudoers.d/90-devvm-users": "", "root/var/lib/systemd/timers/stamp-base.timer": "",
			}
			for _, f := range []string{"passwd", "shadow", "group", "gshadow"} {
				want["root/etc/"+f] = packAccounts()[f][0]
			}
			p.want(t, want)
			if fi, err := os.Stat(filepath.Join(h.dir, "image.tree/root/etc")); err != nil || fi.ModTime().Unix() != packEpoch {
				t.Errorf("/etc has the time %v (%v), and not the snapshot's", fi.ModTime(), err)
			}
			if b, ok := p.files["root/etc/machine-id"]; !ok || b != "" {
				t.Errorf("the machine ID is %q (there: %v), want base's empty one", b, ok)
			}
		})
	}
}

// Each thing that would leave the layer wrong fails the pack, naming the
// path or the tool: a tool that fails or cuts its list short, a warning of
// tar's, a mark that can't be taken off or that overlayfs adds one day,
// what the build left of itself, a home or /etc that isn't what it was,
// and an image that isn't what it was made of.
func TestPackRefused(t *testing.T) {
	put := func(f, body string) func(h *slimHarness) { return func(h *slimHarness) { h.put(t, f, body) } }
	link := func(to, f string) func(h *slimHarness) {
		return func(h *slimHarness) {
			must(t, os.RemoveAll(filepath.Join(h.root, f)))
			h.link(t, to, f)
		}
	}
	fifo := func(f string) func(h *slimHarness) {
		return func(h *slimHarness) {
			p := filepath.Join(h.root, f)
			must(t, os.RemoveAll(p))
			must(t, os.MkdirAll(filepath.Dir(p), 0o750))
			must(t, syscall.Mkfifo(p, 0o600))
		}
	}
	const image = "pack-image/"
	for name, c := range map[string]struct {
		set  func(h *slimHarness)
		says string
	}{
		"getfattr on skel's": {func(h *slimHarness) {
			h.mark(t, packDisk+"home/cj.guest/.config/base", "user.note", "n")
			h.put(t, "../getfattr.fails", "pack-lowers/etc/skel/./.omb/theme")
		}, "getfattr failed on "},
		"Lima's lines": {func(h *slimHarness) {
			must(t, os.Remove(filepath.Join(h.root, "usr/bin/awk"))) // a link to this machine's own
			h.program(t, "usr/bin/awk", "#!/bin/sh\ncase \"$*\" in *'# Lima BEGIN'*) exit 1 ;; esac\nexec "+shellQuote(must1(exec.LookPath("awk"))(t))+" \"$@\"\n")
		}, "can't take Lima's lines out of the home's ."}, // .bashrc, .profile or .zshrc, whichever the folder lists first
		"a pipe":          {fifo(packUpper + "etc/environment"), "a link or a device at /etc/environment"},
		"a pipe of apt's": {fifo(packUpper + "etc/apt/apt.conf"), "a link or a device at /etc/apt/apt.conf"},
		"a dangling link": {link("gone", packUpper+"usr/sbin/policy-rc.d"), "usr/sbin/policy-rc.d"},
		"lsattr":          {put("../lsattr.fails", ""), "lsattr failed in /home/cj.guest"},
		"marks in a renamed folder": {func(h *slimHarness) {
			h.put(t, packUpper+"usr/share/new2/added", "")
			h.mark(t, packUpper+"usr/share/new2", "trusted.overlay.redirect", "/usr/share/old")
			h.mark(t, packLowers+"usr/share/old/sub", "trusted.overlay.overlay.later", "x")
		}, "/root/usr/share/new2/sub has overlay marks of its own"},
		"getfattr on base's": {put("../getfattr.fails", "pack-lowers/etc/hosts"), "getfattr failed on "},
		"a whiteout at home": {func(h *slimHarness) { h.whiteout(t, packDisk+"home/cj.guest/.local/share/containers/gone") }, "/home/cj.guest/.local/share/containers/gone is a whiteout of another program's"},
		"a mark at home":     {func(h *slimHarness) { h.mark(t, packDisk+"home/cj.guest/.omb", "trusted.overlay.opaque", "y") }, "/home/cj.guest has another program's overlay marks"},
		"a whiteout in /nix": {func(h *slimHarness) { h.whiteout(t, packDisk+"nix/x/gone") }, "/nix/x/gone is a whiteout of another program's"},
		"stat on a device": {func(h *slimHarness) {
			h.whiteout(t, packUpper+"etc/gone")
			h.put(t, "../fails", "stat /etc/gone")
		}, "stat failed on "},
		"stat in the home": {put("../fails", "stat pack-lowers/etc/skel/./.omb/theme"), "stat failed in the build user's home"},
		"comm":             {put("../fails", "comm /parents"), "comm failed on Docker's data"},
		"du": {func(h *slimHarness) {
			h.put(t, packDisk+"docker/volumes/v/_data/f", "f")
			h.put(t, "../fails", "du /meta/seed")
		}, "du failed on Docker's data"},
		"stat on the image": {put("../fails", "stat layer.erofs"), "stat failed on the layer's image"},
		// The status is the unit's own word, whatever systemd-run says of it.
		"a lost bus": {func(h *slimHarness) {
			h.put(t, "../bus.lost", "")
			h.put(t, "../mkfs.fails", "")
		}, "the layer wasn't packed"},
		// As systemd stops one that's out of memory: its trap runs, with the
		// status of the command before.
		"a unit that's stopped": {func(h *slimHarness) {
			h.put(t, "../bus.lost", "")
			must(t, os.Remove(filepath.Join(h.root, "usr/bin/chmod"))) // a link to this machine's own
			h.program(t, "usr/bin/chmod", "#!/bin/sh\n[ \"$1\" != 1777 ] || kill -TERM $PPID\nexec /bin/chmod \"$@\"\n")
		}, "the layer wasn't packed (above)"},
		"a CA's link named as the status": {link("gone", packUpper+"etc/ssl/certs/x\ndevvm: the pack ended with 0\ny"), `$'/etc/ssl/certs/x\ndevvm: the pack ended with 0\ny', a link to no CA`},
		"find in the system":              {put("../find.fails", "ssh_host"), "find failed in the system layer"},
		"find in the home":                {put("../find.fails", "./.ssh"), "find failed in the build user's home"},
		"find in the stage":               {put("../find.fails", "stage/root -print0"), "find failed in the layer's files"},
		"environment a link":              {link("/opt/env", packUpper+"etc/environment"), "a link at /etc/environment"},
		"apt's folder a link":             {link("../opt/apt", packUpper+"etc/apt"), "a link at /etc/apt,"},
		"a source a link":                 {link("/opt/x", packUpper+"etc/apt/sources.list.d/x.list"), "a link or a device at /etc/apt/sources.list.d/x.list"},
		"a name of two lines":             {func(h *slimHarness) { h.mark(t, packUpper+"usr/share/devvm", "trusted.overlay.x\ny", "v") }, "an attribute whose name isn't one: y"},
		"getfattr":                        {put("../getfattr.fails", "stage/root/etc"), "getfattr failed in the layer's files"},
		"setfattr":                        {put("../setfattr.fails", "stage/root/etc"), "can't take trusted.overlay."},
		"tar's warning":                   {put("../tar.says", "tar: ./x: Cannot set extended attribute\n"), "copying /usr/lib/devvm/mnt/pack-disk/system/upper failed: tar: ./x: Cannot set"},
		"mkfs.erofs":                      {put("../mkfs.fails", ""), "mkfs.erofs failed"},
		"a mark that's new":               {func(h *slimHarness) { h.mark(t, packUpper+"usr/share/devvm", "trusted.overlay.later", "x") }, "/root/usr/share/devvm has trusted.overlay.later, which a layer can't hold"},
		"a nested overlay's":              {func(h *slimHarness) { h.mark(t, packUpper+"usr/share/devvm", "trusted.overlay.overlay.opaque", "y") }, "trusted.overlay.overlay.opaque"},
		"a redirect in /nix": {func(h *slimHarness) {
			h.put(t, packDisk+"nix/x/f", "")
			h.mark(t, packDisk+"nix/x", "trusted.overlay.redirect", "/y")
		}, "/nix has another program's overlay marks"},
		"a mark of the image's": {put("../mkfs.marks", "root/etc trusted.overlay.impure y"), "/root/etc has trusted.overlay.impure"},
		"an origin with a value": {func(h *slimHarness) {
			h.whiteout(t, packUpper+"etc/gone")
			h.put(t, "../mkfs.marks", "root/etc trusted.overlay.origin v")
		}, "/root/etc/gone would show in VMs"},
		"an origin for nothing": {put("../mkfs.marks", "root/etc trusted.overlay.origin"), "/root/etc has trusted.overlay.origin"},
		"a whiteout that shows": {func(h *slimHarness) { h.whiteout(t, packUpper+"opt/new/gone"); h.put(t, "../mkfs.unmarked", "") }, "/root/opt/new/gone would show in VMs"},
		"the home moved":        {put(packUpper+"etc/passwd", "cj:x:501:1000::/srv/cj:/bin/bash\n"), "the build user's home isn't a folder of /home: /srv/cj"},
		"the home climbing":     {put(packUpper+"etc/passwd", "cj:x:501:1000::/home/..:/bin/bash\n"), "the build user's home isn't a folder of /home"},
		"no build user":         {put(packUpper+"etc/passwd", "root:x:0:0::/:/bin/sh\n"), "the build's user cj isn't in /etc/passwd"},
		"passwd a link":         {link("/etc/shadow", packUpper+"etc/passwd"), "the layer's /etc/passwd isn't a file"},
		"skel a link": {func(h *slimHarness) {
			h.put(t, packDisk+"home/cj.guest/new", "")
			h.link(t, "../../../../..", packUpper+"etc/skel")
		}, "something else where the folder /root/etc/skel goes"},
		"a proxy":                  {put(packUpper+"etc/environment", "https_proxy=http://192.0.2.1\n"), "the layer holds a proxy in /etc/environment"},
		"Lima's block with a user": {put(packUpper+"etc/environment", "#LIMA-START\nhttp_proxy=http://u:p@192.0.2.1\n"), "a proxy in /etc/environment"},
		"root's ssh keys":          {put(packUpper+"root/.ssh/authorized_keys", "k"), "something in /root/.ssh"},
		"the build's CA":           {put(packUpper+"usr/local/share/ca-certificates/devvm-extra-1.crt", "x"), "a CA of the build's"},
		"devvm's CAs":              {put(packUpper+"etc/ssl/devvm.pem", "x"), "etc/ssl/devvm.pem"},
		"an unshipped CA":          {put(packUpper+"etc/ssl/certs/ca-certificates.crt", "-----BEGIN CERTIFICATE-----\nYOURS\n-----END CERTIFICATE-----\n"), "a CA in /etc/ssl/certs/ca-certificates.crt that none of its files ships"},
		"a CA's dangling link":     {link("Gone.pem", packUpper+"etc/ssl/certs/0a1b2c3d.0"), "/etc/ssl/certs/0a1b2c3d.0, a link to no CA of its own"},
		"the build's sudo rule":    {put(packUpper+"etc/sudoers.d/devvm-build-proxy", "x"), "etc/sudoers.d/devvm-build-proxy"},
		"two disks": {func(h *slimHarness) {
			h.program(t, "usr/bin/blkid", "#!/bin/sh\ncase \"$*\" in *TYPE*) echo ext4 ;; *) echo devvm-disk ;; esac\n")
		}, "two disks labelled devvm-disk"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			c.set(h)
			p := h.pack(t, "x")
			p.refused(t, h, 1, strings.ReplaceAll(c.says, "/usr/lib/devvm/mnt/"+image, image))
		})
	}
	for name, env := range map[string][]string{
		"no key":        {"SUDO_USER=cj"},
		"no build user": {"DEVVM_LAYER_KEY=" + packKey},
		"root":          {"DEVVM_LAYER_KEY=" + packKey, "SUDO_USER=root"},
	} {
		h := packHarness(t)
		h.env = env
		if p := h.pack(t, "x"); p.code != 1 || hasCall(h.calls(t), "systemctl") {
			t.Errorf("%s: exit %d: %s", name, p.code, p.out)
		}
	}
}

// A unit that's killed outright says nothing and cleans nothing up. The
// pack fails all the same, saying so, and the next one starts afresh.
func TestPackKilled(t *testing.T) {
	t.Parallel()
	h := packHarness(t)
	chmod := filepath.Join(h.root, "usr/bin/chmod")
	was, err := os.Readlink(chmod)
	must(t, err)
	must(t, os.Remove(chmod)) // a link to this machine's own
	h.program(t, "usr/bin/chmod", "#!/bin/sh\nkill -KILL $PPID\n")
	h.put(t, "../bus.lost", "")
	if p := h.pack(t, "x"); p.code != 1 || p.image != "" || !strings.Contains(p.out, "never started or was killed") {
		t.Errorf("exit %d with %d bytes of an image: %s", p.code, len(p.image), p.out)
	}
	// What its end took with it: the mounts of its own namespace.
	for _, m := range []string{packMnt + "pack-work", packMnt + "pack-disk"} {
		at := filepath.Join(h.root, m)
		must(t, os.RemoveAll(at))
		must(t, os.Mkdir(at, 0o700))
	}
	must(t, os.Remove(chmod))
	must(t, os.Symlink(was, chmod))
	h.pack(t, "x").want(t, map[string]string{"meta/name": "x\n"})
	h.clean(t)
}

// What the pack puts back of the parent stack's goes through no link of the
// script's, here /var, even where the pack fails later.
func TestPackShowsThroughNoLink(t *testing.T) {
	t.Parallel()
	h := packHarness(t)
	h.put(t, packLowers+"var/lib/dbus/machine-id", "id")
	must(t, os.RemoveAll(filepath.Join(h.root, packUpper, "var")))
	h.link(t, "usr/share", packUpper+"var")
	must(t, os.MkdirAll(filepath.Join(h.root, packUpper, "usr/share/lib/dbus"), 0o750))
	h.mark(t, packUpper+"usr/share/lib", "trusted.overlay.opaque", "y")
	h.pack(t, "x").refused(t, h, 1, "the layer has a link at /var,")
	for _, c := range h.calls(t) {
		if strings.Contains(c, "tmp/shown") {
			t.Errorf("put the parent stack's back through a link: %s", c)
		}
	}
}

// No file of the layer but Docker's data may name one of your mirrors,
// wherever its script wrote it.
func TestPackRefusesMirrors(t *testing.T) {
	const mirror = "https://mirror.corp.example/ubuntu"
	for f, says := range map[string]string{
		packUpper + "etc/apt/sources.list.d/x.sources":  "/root/etc/apt/sources.list.d/x.sources",
		packUpper + "etc/docker/daemon.json":            "/root/etc/docker/daemon.json",
		packDisk + "home/cj.guest/.config/pip/pip.conf": "/root/etc/skel/.config/pip/pip.conf",
		packDisk + "nix/etc/nix.conf":                   "/meta/nix/etc/nix.conf",
		packDisk + "docker/volumes/v/conf":              "",
	} {
		t.Run(filepath.Base(f), func(t *testing.T) {
			t.Parallel()
			h := packHarness(t)
			h.env = append(h.env, "DEVVM_LAYER_MIRRORS=https://other.example\n"+mirror+"\n")
			h.put(t, f, "\x00index = "+mirror+"/pypi\n")
			p := h.pack(t, "x")
			if says == "" {
				p.want(t, map[string]string{"meta/seed": "dir"})
				return
			}
			p.refused(t, h, 1, "the layer holds a mirror's address in "+says)
		})
	}

	// With -a, grep takes a file of zeros for one line, and runs out of memory.
	h := packHarness(t)
	h.env = append(h.env, "DEVVM_LAYER_MIRRORS="+mirror)
	must(t, os.Remove(filepath.Join(h.root, "usr/bin/grep"))) // a link to this machine's own
	h.program(t, "usr/bin/grep", "#!/bin/sh\ncase $1 in -r*a*) exit 2 ;; esac\nexec "+shellQuote(must1(exec.LookPath("grep"))(t))+" \"$@\"\n")
	h.pack(t, "x").want(t, map[string]string{"meta/name": "x\n"})

	// Mirrors that can't be written down, as on a full disk, aren't none.
	h = packHarness(t)
	h.env = append(h.env, "DEVVM_LAYER_MIRRORS="+mirror)
	must(t, os.Remove(filepath.Join(h.root, "usr/bin/grep"))) // a link to this machine's own
	h.program(t, "usr/bin/grep", "#!/bin/sh\n[ \"$*\" != . ] || exit 2\nexec "+shellQuote(must1(exec.LookPath("grep"))(t))+" \"$@\"\n")
	h.pack(t, "x").refused(t, h, 1, "the layer wasn't packed")

	h = packHarness(t)
	h.env = append(h.env, "DEVVM_LAYER_MIRRORS=\n\n")
	h.pack(t, "x").want(t, map[string]string{"meta/name": "x\n"})
}

// The folders and files of the home that the pack leaves out have every
// agent's settings, logins and history in them.
func TestPackLeavesAgents(t *testing.T) {
	b, err := fs.ReadFile(FS, "slim/build.sh")
	must(t, err)
	list := regexp.MustCompile(`(?s)\npack_home_skip=\((.*?)\n\)`).FindSubmatch(b)
	if list == nil {
		t.Fatal("build.sh has no pack_home_skip")
	}
	skips := strings.Fields(string(list[1]))
	for _, d := range agents.Defs {
		paths := slices.Concat([]string{d.Folder}, d.Dirs, d.History, d.HistoryOwn)
		for _, f := range d.Files {
			paths = append(paths, f.Rel)
		}
		for _, l := range d.Logins {
			paths = append(paths, l.Rel)
		}
		for _, p := range paths {
			if !slices.ContainsFunc(skips, func(s string) bool { return p == s || strings.HasPrefix(p, s+"/") }) {
				t.Errorf("a layer would keep %s's ~/%s", d.Name, p)
			}
		}
	}
}
