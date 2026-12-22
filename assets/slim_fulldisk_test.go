package assets

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// reservedFile is what the kernel shows of the blocks that ext4 keeps back
// on the harness's VM disk.
const reservedFile = "sys/fs/ext4/vda/reserved_clusters"

// tightMount is mountFake on a full disk. An overlay with an upper folder
// needs the blocks that ext4 keeps back, or it comes up read-only without
// an error, and room for three files, which only the spare ones give it,
// or it fails. $T/full says which the disk is full of. Each overlay's try
// is logged, with what ext4 kept back at the time.
const tightMount = `case "$*" in
"-t overlay overlay -o "*upperdir=*)
  for at; do :; done
  kept=$(/bin/cat "$R/` + reservedFile + `" 2>/dev/null)
  echo "try kept=$kept ${at#"$R"}" >> "$T/calls"
  case $(/bin/cat "$T/full" 2>/dev/null) in
  blocks) [ "$kept" = 0 ] || { /bin/chmod 500 "$at"; echo "$at" >> "$T/mounted"; exit 0; } ;;
  files) [ ! -e "$R/` + stackDisk + `spare/1" ] && [ ! -e "$R/` + stackDisk + `spare/8" ] && [ ! -f "$T/no-spares" ] ||
    { echo "mount: No space left on device" >&2; exit 32; } ;;
  esac ;;
esac
` + mountFake

// tightShim is shimHarness on a VM that booted before, its disk since full
// of what.
func tightShim(t *testing.T, what string) *slimHarness {
	t.Helper()
	h := shimHarness(t)
	h.fake(t, "mount", tightMount)
	h.fake(t, "umount", `/bin/chmod 700 "$1"`)
	h.put(t, reservedFile, "4096\n")
	h.put(t, "../full", what)
	disk := "dev/vda.tree/"
	h.put(t, disk+"system/stack", rootKey+"\n")
	h.put(t, disk+"system/upper/var/lib/devvm/vm-id", "x\n")
	for i := range 8 {
		h.put(t, fmt.Sprintf("%sspare/%d", disk, i+1), "")
	}
	return h
}

// spareFiles is the names in h's folder of spare files.
func spareFiles(t *testing.T, h *slimHarness) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.root, stackDisk, "spare"))
	must(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// allSpares is the names of the shim's spare files, as spareFiles gives them.
func allSpares() []string { return []string{"1", "2", "3", "4", "5", "6", "7", "8"} }

// A full disk mounts its overlays: with the blocks that ext4 keeps back,
// which it has again once each is mounted, and with the shim's spare
// files, which are there again for the next boot.
func TestShimBootsAFullDisk(t *testing.T) {
	for full, tries := range map[string]int{"": 2, "blocks": 2, "files": 4} {
		runShim(t, func() *slimHarness { return tightShim(t, full) }, func(h *slimHarness, out string, ok bool) {
			calls := h.calls(t)
			if !ok || !hasCall(calls, "chroot . /sbin/init") {
				t.Fatalf("%q: it didn't boot:\n%s", full, out)
			}
			n := 0
			for _, c := range calls {
				if strings.HasPrefix(c, "try ") {
					n++
					if !strings.HasPrefix(c, "try kept=0 ") {
						t.Errorf("%q: %s", full, c)
					}
				}
			}
			if n != tries {
				t.Errorf("%q: %d tries, want %d:\n%s", full, n, tries, strings.Join(calls, "\n"))
			}
			if got := h.read(t, stackDisk+"../root/"+reservedFile) + h.read(t, reservedFile); got != "4096\n" {
				t.Errorf("%q: ext4 keeps back %q after the boot", full, got)
			}
			if got := spareFiles(t, h); !slices.Equal(got, allSpares()) {
				t.Errorf("%q: spare files %q", full, got)
			}
		})
	}
}

// An overlay that can't be had on a full disk stops the boot, naming how
// the disk is full, whether its mount failed or came up read-only, and
// one on a disk with room says only what failed.
func TestShimFullDiskStops(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness)
		full   string
		df     string
		says   string
	}{
		"no spare files": {
			func(t *testing.T, h *slimHarness) { h.put(t, "../no-spares", "") }, "files", fakeDf("4046848", "0"),
			"devvm-shim: the VM's disk is full of files, so it can't mount the root overlay. On the host, grow it with devvm size --disk.",
		},
		"read-only": {
			func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, reservedFile))) }, "blocks", fakeDf("0", "200000"),
			"devvm-shim: the VM's disk is full, so it can't mount the root overlay. On the host, grow it with devvm size --disk.",
		},
		"room": {
			func(t *testing.T, h *slimHarness) { h.put(t, "../no-spares", "") }, "files", fakeDf("4046848", "200000"),
			"devvm-shim: can't mount the root overlay",
		},
		"a folder in the root": {
			func(t *testing.T, h *slimHarness) {
				h.fake(t, "mkdir", `case "$*" in *"/mnt/root/run") exit 1 ;; esac; exec /bin/mkdir "$@"`)
			}, "blocks", fakeDf("0", "200000"),
			"devvm-shim: the VM's disk is full, so it can't make /run. On the host, grow it with devvm size --disk.",
		},
	} {
		runShim(t, func() *slimHarness {
			h := tightShim(t, tc.full)
			h.fake(t, "df", tc.df)
			tc.change(t, h)
			return h
		}, func(h *slimHarness, out string, _ bool) {
			calls := h.calls(t)
			if hasCall(calls, "chroot") || !hasCall(calls, "poweroff -f") || !strings.Contains(out, tc.says+"\n") {
				t.Errorf("%s: want a stop saying %q:\n%s", name, tc.says, out)
			}
		})
	}
}

// The spare files are made at any boot with room, once the rest of the
// boot has what it needs. Only the empty files of the shim's are ever
// deleted: a file with something in it, a folder and a link at their
// names stay, and nothing is made or deleted through a link at spare.
func TestShimSpares(t *testing.T) {
	runShim(t, func() *slimHarness { return shimHarness(t) }, func(h *slimHarness, out string, ok bool) {
		if got := spareFiles(t, h); !ok || !slices.Equal(got, allSpares()) {
			t.Errorf("a new VM: ok %v, spare files %q:\n%s", ok, got, out)
		}
	})
	runShim(t, func() *slimHarness {
		h := tightShim(t, "files")
		h.put(t, "dev/vda.tree/spare/2", "the user's")
		h.put(t, "dev/vda.tree/spare/9", "")
		must(t, os.Remove(filepath.Join(h.root, "dev/vda.tree/spare/3")))
		must(t, os.Mkdir(filepath.Join(h.root, "dev/vda.tree/spare/3"), 0o700))
		must(t, os.Remove(filepath.Join(h.root, "dev/vda.tree/spare/4")))
		must(t, os.Symlink("../home/x", filepath.Join(h.root, "dev/vda.tree/spare/4")))
		must(t, os.Remove(filepath.Join(h.root, "dev/vda.tree/spare/5")))
		must(t, os.Symlink("9", filepath.Join(h.root, "dev/vda.tree/spare/5"))) // to an empty file
		return h
	}, func(h *slimHarness, out string, ok bool) {
		if !ok || h.read(t, stackDisk+"spare/2") != "the user's" || !slices.Equal(spareFiles(t, h), append(allSpares(), "9")) {
			t.Errorf("ok %v, spare files %q:\n%s", ok, spareFiles(t, h), out)
		}
		for name, mode := range map[string]os.FileMode{"3": os.ModeDir, "4": os.ModeSymlink, "5": os.ModeSymlink} {
			if fi, err := os.Lstat(filepath.Join(h.root, stackDisk, "spare", name)); err != nil || fi.Mode().Type() != mode {
				t.Errorf("spare/%s: %v, %v", name, fi, err)
			}
		}
		if fileExists(filepath.Join(h.root, stackDisk, "home/x")) {
			t.Error("made a file through a link")
		}
	})
	runShim(t, func() *slimHarness {
		h := tightShim(t, "files")
		must(t, os.RemoveAll(filepath.Join(h.root, "dev/vda.tree/spare")))
		h.put(t, "dev/vda.tree/home/kept/1", "")
		must(t, os.Symlink("home/kept", filepath.Join(h.root, "dev/vda.tree/spare")))
		h.fake(t, "mount", mountFake+"\n"+`case "$*" in *upperdir=*) [ -f "$T/tried" ] || { : > "$T/tried"; exit 32; } ;; esac`)
		return h
	}, func(h *slimHarness, out string, ok bool) {
		entries, err := os.ReadDir(filepath.Join(h.root, stackDisk, "home/kept"))
		must(t, err)
		if !ok || len(entries) != 1 {
			t.Errorf("a link at spare: ok %v, behind it %v:\n%s", ok, entries, out)
		}
	})
}

// fillDisk makes h's VM a disk with no room for a new file outside /run,
// df saying free KiB and files: mktemp fails there, and so do new links,
// accounts, host keys and the CAs' bundle. What's there can still be
// renamed and deleted, as on a full ext4.
func fillDisk(t *testing.T, h *slimHarness, free, files string) {
	t.Helper()
	h.fake(t, "df", fakeDf(free, files))
	h.fake(t, "mktemp", `case $1 in "$R"/run/*) ;; *) echo "mktemp: No space left on device" >&2; exit 1 ;; esac
f=${1%XXXXXX}$$; : > "$f"; echo "$f"`)
	for _, name := range []string{"ln", "useradd", "ssh-keygen", "update-ca-certificates"} {
		h.fake(t, name, `echo "`+name+`: No space left on device" >&2; exit 1`)
	}
}

// emptyDisk gives a full disk its room back.
func emptyDisk(t *testing.T, h *slimHarness) {
	t.Helper()
	for _, name := range []string{"mktemp", "ln"} {
		must(t, os.Remove(filepath.Join(h.bin, name)))
		h.lend(t, name)
	}
	h.fake(t, "update-ca-certificates", "")
	h.fake(t, "df", fakeDf("4000000", "200000"))
}

// keptBoot boots h's VM once with room, so its disk has all that a boot
// leaves there, and forgets that boot's calls and its shares' mounts.
func keptBoot(t *testing.T, h *slimHarness, bash string) {
	t.Helper()
	mounted := filepath.Join(h.dir, "mounted")
	before, err := os.ReadFile(mounted) //nolint:gosec // G304: the harness's own folder
	must(t, err)
	if out, ok := h.run(t, bash, "devvm-init"); !ok {
		t.Fatalf("a boot with room failed:\n%s", out)
	}
	must(t, os.WriteFile(mounted, before, 0o600))
	must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
}

// A VM that booted before boots again when its disk has no free block,
// or no free inode: nothing it needs is written again, so nothing fails,
// and its shares are mounted.
func TestDevvmInitBootsAFullDisk(t *testing.T) {
	for name, df := range map[string][2]string{"blocks": {"0", "200000"}, "inodes": {"4000000", "0"}} {
		for _, variant := range []string{"virtiofs", "cacerts"} {
			for _, bash := range bashes(t) {
				h := initHarness(t, variant)
				h.put(t, "usr/share/zoneinfo/Etc/UTC", "TZif")
				keptBoot(t, h, bash)
				fillDisk(t, h, df[0], df[1])
				// Every key is there, so the real one writes nothing.
				h.fake(t, "ssh-keygen", "")
				out, ok := h.run(t, bash, "devvm-init")
				calls := h.calls(t)
				if !ok || strings.Contains(out, "No space") || strings.Contains(out, "can't") {
					t.Errorf("%s, %s with %s: ok %v:\n%s", name, variant, bash, ok, out)
				}
				for _, c := range []string{"ln", "useradd", "update-ca-certificates", "tune2fs"} {
					if hasCall(calls, c) {
						t.Errorf("%s, %s with %s: ran %s again:\n%s", name, variant, bash, c, strings.Join(calls, "\n"))
					}
				}
				if variant == "virtiofs" && !slices.Contains(calls, "mount -t virtiofs -o rw,nofail lima-9cf5fa26c68f7d7c "+h.root+"/tmp/slimcid/proj/my project") {
					t.Errorf("%s with %s: the project isn't mounted:\n%s", name, bash, strings.Join(calls, "\n"))
				}
			}
		}
	}
}

// What a VM works without stays as it was on a full disk, and the boot
// goes on: the hostname's file, whose name the kernel still gets, the
// time zone and fstab. The console says what stayed.
func TestDevvmInitKeepsWhatItCantWrite(t *testing.T) {
	for _, bash := range bashes(t) {
		h := initHarness(t, "virtiofs")
		keptBoot(t, h, bash)
		h.put(t, "etc/hostname", "old\n")
		h.put(t, "etc/timezone", "Etc/UTC\n")
		h.put(t, "etc/fstab", "# the root's own line\n")
		must(t, os.Remove(filepath.Join(h.root, "etc/localtime")))
		must(t, os.Symlink("/usr/share/zoneinfo/Etc/UTC", filepath.Join(h.root, "etc/localtime")))
		h.put(t, "proc/sys/kernel/hostname", "old")
		fillDisk(t, h, "0", "200000")
		h.fake(t, "ssh-keygen", "")
		out, ok := h.run(t, bash, "devvm-init")
		if !ok {
			t.Fatalf("%s: the boot stopped:\n%s", bash, out)
		}
		for path, want := range map[string]string{
			"etc/hostname": "old\n", "etc/timezone": "Etc/UTC\n", "etc/fstab": "# the root's own line\n",
			"proc/sys/kernel/hostname": "lima-vz1",
		} {
			if got := h.read(t, path); got != want {
				t.Errorf("%s: %s is %q, want %q", bash, path, got, want)
			}
		}
		for _, f := range []string{"/etc/hostname", "/etc/localtime", "/etc/fstab"} {
			if !strings.Contains(out, "can't write "+f+", so it stays as it was") {
				t.Errorf("%s: nothing said of %s:\n%s", bash, f, out)
			}
		}
		if !hasCall(h.calls(t), "mount -t virtiofs") {
			t.Errorf("%s: its shares aren't mounted", bash)
		}
	}
}

// A write that fails once it has its temporary file leaves none behind,
// so boots of a full disk don't fill it further.
func TestDevvmInitLeavesNoTempFile(t *testing.T) {
	for _, bash := range bashes(t) {
		h := initHarness(t, "virtiofs")
		keptBoot(t, h, bash)
		h.put(t, "etc/hostname", "old\n")
		h.fake(t, "mv", "exit 1")
		if out, ok := h.run(t, bash, "devvm-init"); !ok || h.read(t, "etc/hostname") != "old\n" {
			t.Errorf("%s: ok %v, etc/hostname %q:\n%s", bash, ok, h.read(t, "etc/hostname"), out)
		}
		if left, err := filepath.Glob(filepath.Join(h.root, "etc/.devvm-init.*")); err != nil || len(left) != 0 {
			t.Errorf("%s: left %q, %v", bash, left, err)
		}
	}
}

// A boot that would leave a VM with another boot's identity, user, sudo,
// ssh keys or CAs stops, its last line saying that the disk is full, of
// data or of files, or what failed when there's room. Each is done by
// the next boot with room, so none stays as it was.
func TestDevvmInitStopsOnAFullDisk(t *testing.T) {
	const ca = "usr/local/share/ca-certificates/devvm-lima-1.crt"
	for name, tc := range map[string]struct {
		variant string
		change  func(t *testing.T, h *slimHarness)
		says    string
		path    string // what the next boot with room puts right
		want    string
	}{
		"another VM's ID": {"virtiofs", func(t *testing.T, h *slimHarness) {
			h.put(t, "var/lib/devvm/vm-id", "fedcba9876543210fedcba9876543210\n")
		}, "make the VM's ssh host keys", "var/lib/devvm/vm-id", "0123456789abcdef0123456789abcdef\n"},
		"sudo": {"virtiofs", func(t *testing.T, h *slimHarness) {
			must(t, os.Remove(filepath.Join(h.root, "etc/sudoers.d/90-devvm-users")))
			h.put(t, "etc/sudoers.d/90-devvm-users", "other ALL=(ALL) NOPASSWD:ALL\n")
		}, "give the user devvm its sudo", "etc/sudoers.d/90-devvm-users", "devvm ALL=(ALL) NOPASSWD:ALL\n"},
		"ssh keys": {"virtiofs", func(t *testing.T, h *slimHarness) {
			h.put(t, "etc/ssh/devvm/authorized_keys/devvm", "ssh-ed25519 OLD lima\n")
		}, "write the VM's ssh keys", "etc/ssh/devvm/authorized_keys/devvm", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILq3Knxjal/oJbKUvPdJqYEsx0ByvAQBsdCslAohFF2c lima\n"},
		"a CA that went": {"nomounts", func(t *testing.T, h *slimHarness) {
			h.put(t, ca, "a CA Lima no longer gives\n")
		}, "change the CAs the VM trusts", ca, ""},
	} {
		for how, df := range map[string][2]string{"full": {"0", "200000"}, "full of files": {"4000000", "0"}, "": {"4000000", "200000"}} {
			for _, bash := range bashes(t) {
				h := initHarness(t, tc.variant)
				keptBoot(t, h, bash)
				tc.change(t, h)
				fillDisk(t, h, df[0], df[1])
				if name != "another VM's ID" {
					h.fake(t, "ssh-keygen", "")
				}
				want := "devvm-init: can't " + tc.says
				if how != "" {
					want = "devvm-init: the VM's disk is " + how + ", so it can't " + tc.says + ". On the host, grow it with devvm size --disk."
				}
				// Each boot of the full disk stops, not only the first.
				for range 2 {
					out, ok := h.run(t, bash, "devvm-init")
					lines := strings.Split(strings.TrimSpace(out), "\n")
					if ok || lines[len(lines)-1] != want {
						t.Errorf("%s, %q with %s: ok %v, want its last line %q:\n%s", name, how, bash, ok, want, out)
					}
				}
				emptyDisk(t, h)
				h.fake(t, "ssh-keygen", "")
				if out, ok := h.run(t, bash, "devvm-init"); !ok || h.read(t, tc.path) != tc.want {
					t.Errorf("%s, %q with %s, with room: ok %v, %s is %q, want %q:\n%s", name, how, bash, ok, tc.path, h.read(t, tc.path), tc.want, out)
				}
			}
		}
	}
}

// A CA's change whose bundle can't be made stops each boot until one has
// room for it, though the CAs' files are as they should be by then.
func TestDevvmInitFinishesACAChange(t *testing.T) {
	for _, bash := range bashes(t) {
		h := initHarness(t, "nomounts")
		keptBoot(t, h, bash)
		h.put(t, "usr/local/share/ca-certificates/devvm-lima-1.crt", "a CA Lima no longer gives\n")
		h.fake(t, "df", fakeDf("0", "200000"))
		h.fake(t, "update-ca-certificates", "exit 1")
		for range 2 {
			if out, ok := h.run(t, bash, "devvm-init"); ok || !strings.Contains(out, "the VM's disk is full, so it can't update the CAs the VM trusts") {
				t.Errorf("%s: ok %v:\n%s", bash, ok, out)
			}
		}
		h.fake(t, "update-ca-certificates", "")
		for range 2 {
			if out, ok := h.run(t, bash, "devvm-init"); !ok {
				t.Errorf("%s: with room it failed:\n%s", bash, out)
			}
		}
		calls := strings.Join(h.calls(t), "\n")
		if n := strings.Count(calls, "update-ca-certificates"); n != 3 {
			t.Errorf("%s: update-ca-certificates ran %d times, want 3", bash, n)
		}
		// The new bundle is on the disk before the mark goes.
		if n := strings.Count(calls, "sync marked"); n != 1 {
			t.Errorf("%s: synced %d times with the mark there, want 1:\n%s", bash, n, calls)
		}
	}
}

// A user that isn't made whole stops each boot until one makes it again
// from nothing, whether useradd failed, ended well without the whole home
// or was cut short with its group there, and though userdel needs room
// too. A home folder that was there before stays, with what's in it.
func TestDevvmInitHalfMadeUser(t *testing.T) {
	// The harness always sets R, which is empty in a VM.
	if b, err := fs.ReadFile(FS, "slim/devvm-init"); err != nil || strings.Contains(string(b), "${R:?") {
		t.Errorf("devvm-init stops where R is empty, as it is in a VM (%v)", err)
	}
	const (
		marks   = "var/lib/devvm/user."
		profile = "home/devvm.linux/.profile"
		account = `echo "devvm:x:501:501::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"; echo "devvm:x:501:" >> "$R/etc/group"
[ -e "$R/home/devvm.linux/.profile" ] || { mkdir -p "$R/home/devvm.linux"; `
		half  = account + `echo half > "$R/home/devvm.linux/.profile"; }` + "\n"
		whole = account + `echo whole > "$R/home/devvm.linux/.profile"; }`
		// noAccount and noGroup take the user out of what they name.
		noAccount = `echo "root:x:0:0:root:/root:/bin/bash" > "$R/etc/passwd"`
		noGroup   = `echo "root:x:0:" > "$R/etc/group"`
	)
	for name, tc := range map[string]struct {
		useradd, userdel string // as the disk is full
		home             bool   // there before
		says             string // each full boot's last line, after "can't "
		dels             string // what takes it back once there's room
	}{
		"useradd fails":             {half + "exit 12", "exit 1", false, "make the user devvm", "userdel devvm"},
		"it fails on a home kept":   {half + "exit 12", "exit 1", true, "make the user devvm", "userdel devvm"},
		"it ends well with half":    {half, "exit 1", false, "make the home folder of the user devvm", "userdel devvm"},
		"userdel leaves the group":  {half + "exit 12", noAccount + "; exit 10", false, "make the user devvm", "groupdel devvm"},
		"useradd writes no account": {"exit 1", "exit 6", false, "make the user devvm", ""},
	} {
		for _, bash := range bashes(t) {
			h := initHarness(t, "virtiofs")
			h.put(t, "etc/skel/.profile", "whole\n")
			if tc.home {
				h.put(t, profile, "kept\n")
			}
			h.fake(t, "df", fakeDf("0", "200000"))
			h.fake(t, "useradd", tc.useradd)
			h.fake(t, "userdel", tc.userdel)
			h.fake(t, "groupdel", "exit 10")
			for i := range 2 {
				out, ok := h.run(t, bash, "devvm-init")
				lines := strings.Split(strings.TrimSpace(out), "\n")
				says := tc.says
				if i > 0 {
					says = "make the user devvm"
				}
				if want := "devvm-init: the VM's disk is full, so it can't " + says + ". On the host, grow it with devvm size --disk."; ok || lines[len(lines)-1] != want {
					t.Errorf("%s with %s: full boot %d: ok %v, want its last line %q:\n%s", name, bash, i, ok, want, out)
				}
			}
			h.fake(t, "df", fakeDf("4000000", "200000"))
			h.fake(t, "useradd", whole)
			h.fake(t, "userdel", noAccount+"; "+noGroup)
			h.fake(t, "groupdel", noGroup)
			must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
			for range 2 {
				if out, ok := h.run(t, bash, "devvm-init"); !ok {
					t.Errorf("%s with %s: with room it failed:\n%s", name, bash, out)
				}
			}
			calls := strings.Join(h.calls(t), "\n")
			if strings.Count(calls, "useradd ") != 1 || strings.Contains(calls, "userdel ") != (tc.dels == "userdel devvm") || strings.Contains(calls, "groupdel ") != (tc.dels == "groupdel devvm") {
				t.Errorf("%s with %s: with room, want %q, then useradd once:\n%s", name, bash, tc.dels, calls)
			}
			want := "whole\n"
			if tc.home {
				want = "kept\n"
			}
			if got := h.read(t, profile); got != want {
				t.Errorf("%s with %s: the home's .profile is %q, want %q", name, bash, got, want)
			}
			if n := strings.Count(h.read(t, "etc/passwd"), "devvm:"); n != 1 {
				t.Errorf("%s with %s: %d accounts in passwd", name, bash, n)
			}
			if left, err := filepath.Glob(filepath.Join(h.root, marks+"*")); err != nil || len(left) != 0 {
				t.Errorf("%s with %s: marks left %q, %v", name, bash, left, err)
			}
		}
	}
}

// A home that useradd copied whole passes, though it points a link into
// /etc/skel at the home and copies a fifo as one. One with anything left
// out or cut short stops the boot on a full disk. With room it's made
// again once, and a boot that finds no more to mend goes on, unless
// there's no account or home at all. The home is on the disk before the
// mark goes.
func TestDevvmInitHomeWhole(t *testing.T) {
	const (
		copied = `H=$R/home/devvm.linux; [ ! -e "$H/.config" ] || exit 1
mkdir -p "$H/.config/a b"
echo one > "$H/.config/a b/one"; : > "$H/.config/empty"; ln -s /home/devvm.linux/.config "$H/.link"; mkfifo "$H/.fifo"
echo "devvm:x:501:501::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"; echo "devvm:x:501:" >> "$R/etc/group"
`
		taken = `echo "root:x:0:0:root:/root:/bin/bash" > "$R/etc/passwd"; echo "root:x:0:" > "$R/etc/group"`
		home  = "make the home folder of the user devvm"
		user  = "make the user devvm"
	)
	for name, tc := range map[string]struct {
		change string
		undone string // what a full disk's boot can't do, "" when nothing
		adds   int    // how often a boot with room runs useradd
		ok     bool   // whether that one goes on
	}{
		"whole":                      {"", "", 1, true},
		"more in it":                 {`: > "$H/more"`, "", 1, true},
		"a file short":               {`printf on > "$H/.config/a b/one"`, home, 2, true},
		"a file changed by a script": {`echo more >> "$H/.config/a b/one"`, home, 2, true},
		"a file gone":                {`rm "$H/.config/empty"`, home, 2, true},
		"a link gone":                {`rm "$H/.link"`, home, 2, true},
		"a fifo gone":                {`rm "$H/.fifo"`, home, 2, true},
		"short the first time":       {`[ -e "$T/again" ] || rm "$H/.fifo"; : > "$T/again"`, home, 2, true},
		"no home":                    {`rm -r "$H"`, home, 2, false},
		"a script that fails":        {"exit 1", user, 2, true},
		"and no home":                {`rm -r "$H"; exit 1`, user, 2, false},
		"and no account":             {`echo "root:x:0:0:root:/root:/bin/bash" > "$R/etc/passwd"; exit 1`, user, 2, false},
		"and no group":               {`echo "root:x:0:" > "$R/etc/group"; exit 1`, user, 2, false},
	} {
		for _, bash := range bashes(t) {
			for _, full := range []bool{true, false} {
				h := initHarness(t, "virtiofs")
				h.lend(t, "mkfifo")
				h.put(t, "etc/skel/.config/a b/one", "one\n")
				h.put(t, "etc/skel/.config/empty", "")
				must(t, os.Symlink("/etc/skel/.config", filepath.Join(h.root, "etc/skel/.link")))
				must(t, syscall.Mkfifo(filepath.Join(h.root, "etc/skel/.fifo"), 0o600))
				h.fake(t, "useradd", copied+tc.change)
				// As one whose own script fails.
				h.fake(t, "userdel", taken+"; exit 1")
				says, adds, goesOn := "", tc.adds, tc.ok
				h.fake(t, "df", fakeDf("4000000", "200000"))
				if full {
					h.fake(t, "df", fakeDf("0", "200000"))
					adds, goesOn = 1, tc.undone == ""
				}
				switch {
				case !goesOn && full:
					says = "devvm-init: the VM's disk is full, so it can't " + tc.undone + ". "
				case !goesOn:
					says = "devvm-init: can't " + tc.undone + "\n"
				case adds == 2 && name != "short the first time":
					says = "devvm-init: can't " + tc.undone + " whole, though the disk has room"
				}
				out, ok := h.run(t, bash, "devvm-init")
				calls := strings.Join(h.calls(t), "\n")
				if ok != goesOn || !strings.Contains(out, says) || says == "" && strings.Contains(out, "can't make the") || strings.Count(calls, "useradd ") != adds {
					t.Errorf("%s with %s, full %v: ok %v, want useradd %d times and %q:\n%s\n%s", name, bash, full, ok, adds, says, calls, out)
				}
				left, err := filepath.Glob(filepath.Join(h.root, "var/lib/devvm/user.*"))
				if err != nil || (len(left) == 0) != goesOn || strings.Contains(calls, "sync user.new-home") != goesOn {
					t.Errorf("%s with %s, full %v: marks left %q, %v:\n%s", name, bash, full, left, err, calls)
				}
			}
		}
	}
}

// Nothing is asked of a home when /etc/skel is missing, or is a link, from
// which useradd copies nothing. When the two can't be compared, the home
// is taken for one that isn't whole.
func TestDevvmInitSkel(t *testing.T) {
	const made = `mkdir -p "$R/home/devvm.linux"; echo "devvm:x:501:501::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"; echo "devvm:x:501:" >> "$R/etc/group"`
	for name, tc := range map[string]struct {
		skel func(t *testing.T, h *slimHarness)
		ok   bool
	}{
		"none": {func(*testing.T, *slimHarness) {}, true},
		"a link": {func(t *testing.T, h *slimHarness) {
			h.put(t, "srv/skel/.profile", "whole\n")
			must(t, os.Symlink(filepath.Join(h.root, "srv/skel"), filepath.Join(h.root, "etc/skel")))
		}, true},
		"no comm": {func(t *testing.T, h *slimHarness) {
			must(t, os.MkdirAll(filepath.Join(h.root, "etc/skel"), 0o750))
			h.fake(t, "comm", "exit 127")
		}, false},
	} {
		for _, bash := range bashes(t) {
			h := initHarness(t, "virtiofs")
			h.fake(t, "df", fakeDf("0", "200000"))
			h.fake(t, "useradd", made)
			tc.skel(t, h)
			if out, ok := h.run(t, bash, "devvm-init"); ok != tc.ok || strings.Contains(out, "can't make the home folder") == ok {
				t.Errorf("%s with %s: ok %v, want %v:\n%s", name, bash, ok, tc.ok, out)
			}
		}
	}
}

// What a half-made user's boot can't take back or make doesn't stop a boot
// with room, as no other boot could either: a home that's a link to a folder
// that isn't there, an account or a group that a script keeps, and the locks
// that a power cut left. An account that's kept stops one on a full disk.
func TestDevvmInitUserStays(t *testing.T) {
	const (
		users = "root:x:0:0:root:/root:/bin/bash\ndevvm:x:501:1000::/home/devvm.linux:/bin/bash\n"
		group = "root:x:0:\ndevvm:x:1000:\n"
		add   = `echo "devvm:x:501:1000::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"; [ "$2" != -U ] || echo "devvm:x:1000:" >> "$R/etc/group"
mkdir -p "$R/home/devvm.linux"`
		noAccount = `echo "root:x:0:0:root:/root:/bin/bash" > "$R/etc/passwd"`
		noGroup   = `echo "root:x:0:" > "$R/etc/group"`
	)
	for name, tc := range map[string]struct {
		mark              string // what an earlier boot left, with its user, "" for none
		useradd           string
		userdel, groupdel string
		link              bool // the home is a link to nothing
		full              bool
		calls             []string // what the boot runs of the accounts' commands, by their first words
		ok                bool
		kept              bool // whether the console says the user stays as it is
	}{
		"a home that's a link": {
			"", add + "; exit 12", noAccount + "; " + noGroup, "", true, false,
			[]string{"useradd -m -U", "userdel devvm", "useradd -m -U"},
			true, true,
		},
		"an account that's kept": {
			"user.new-home", add, "exit 1", "", false, false,
			[]string{"userdel devvm"},
			true, true,
		},
		"and a full disk": {
			"user.new-home", add, "exit 1", "", false, true,
			[]string{"userdel devvm"},
			false, false,
		},
		"a group that's kept": {
			"user.new-home", add, noAccount, "exit 1", false, false,
			[]string{"userdel devvm", "groupdel devvm", "useradd -m -g devvm"},
			true, false,
		},
		"a groupdel script that fails": {
			"user.new-home", add, noAccount, noGroup + "; exit 1", false, false,
			[]string{"userdel devvm", "groupdel devvm", "useradd -m -U"},
			true, false,
		},
	} {
		for _, bash := range bashes(t) {
			h := initHarness(t, "virtiofs")
			if tc.mark != "" {
				h.put(t, "var/lib/devvm/"+tc.mark, "")
				h.put(t, "etc/passwd", users)
				h.put(t, "etc/group", group)
				h.put(t, "home/devvm.linux/.profile", "half\n")
				for _, f := range []string{"passwd", "shadow", "group", "gshadow", "subuid", "subgid"} {
					h.put(t, "etc/"+f+".lock", "1")
				}
			}
			if tc.link {
				must(t, os.MkdirAll(filepath.Join(h.root, "home"), 0o750))
				must(t, os.Symlink(filepath.Join(h.root, "gone"), filepath.Join(h.root, "home/devvm.linux")))
			}
			// As the real ones fail while another process holds a lock.
			locked := `for l in "$R"/etc/*.lock; do [ ! -e "$l" ] || { echo locked >> "$T/calls"; exit 1; }; done` + "\n"
			h.fake(t, "useradd", locked+tc.useradd)
			h.fake(t, "userdel", locked+tc.userdel)
			h.fake(t, "groupdel", locked+tc.groupdel)
			h.fake(t, "df", fakeDf(map[bool]string{true: "0", false: "4000000"}[tc.full], "200000"))
			out, ok := h.run(t, bash, "devvm-init")
			var got []string
			for _, c := range h.calls(t) {
				if strings.HasPrefix(c, "useradd ") || strings.HasPrefix(c, "userdel ") || strings.HasPrefix(c, "groupdel ") || c == "locked" {
					got = append(got, c)
				}
			}
			if ok != tc.ok || strings.Contains(out, "so it stays as it is") != tc.kept || !slices.EqualFunc(got, tc.calls, strings.HasPrefix) {
				t.Errorf("%s with %s: ok %v, want %q:\n%s\n%s", name, bash, ok, tc.calls, strings.Join(got, "\n"), out)
			}
			if left, err := filepath.Glob(filepath.Join(h.root, "var/lib/devvm/user.*")); err != nil || (len(left) == 0) != ok {
				t.Errorf("%s with %s: marks left %q, %v", name, bash, left, err)
			}
			// What the boot goes on with keeps the home that it has.
			if tc.mark != "" && tc.calls[len(tc.calls)-1] == "userdel devvm" && h.read(t, "home/devvm.linux/.profile") != "half\n" {
				t.Errorf("%s with %s: the home went, though its account stays", name, bash)
			}
		}
	}
}

// A user that's made again gets the old system's number for the group
// again, or the home's, though the first try left its group there.
func TestDevvmInitHalfMadeGroup(t *testing.T) {
	const added = `echo "$3:x:$2:" >> "$R/etc/group"`
	for name, tc := range map[string]struct {
		was  string // the group file of the system that the VM moved from, "" for none
		mark string
	}{
		"a move":        {"devvm:x:1000:\n", "user.new-home"},
		"a home's kept": {"", "user.kept-home"},
	} {
		for _, bash := range bashes(t) {
			h := initHarness(t, "virtiofs")
			if tc.was != "" {
				h.put(t, "var/lib/devvm/previous/etc/group", tc.was)
			} else {
				h.put(t, "home/devvm.linux/.profile", "kept\n")
			}
			h.fake(t, "stat", "echo 1000")
			h.fake(t, "groupadd", `[ -e "$R/var/lib/devvm/`+tc.mark+`" ] || exit 1`+"\n"+added)
			h.fake(t, "groupdel", `echo "root:x:0:" > "$R/etc/group"`)
			h.fake(t, "df", fakeDf("0", "200000"))
			h.fake(t, "useradd", "exit 1")
			if out, ok := h.run(t, bash, "devvm-init"); ok || h.read(t, "etc/group") != "root:x:0:\ndevvm:x:1000:\n" {
				t.Errorf("%s with %s: the full boot: ok %v, groups %q:\n%s", name, bash, ok, h.read(t, "etc/group"), out)
			}
			h.fake(t, "df", fakeDf("4000000", "200000"))
			h.fake(t, "useradd", `mkdir -p "$R/home/devvm.linux"; echo "devvm:x:501:1000::/home/devvm.linux:/bin/bash" >> "$R/etc/passwd"`)
			must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
			out, ok := h.run(t, bash, "devvm-init")
			calls := h.calls(t)
			if !ok || !slices.Contains(calls, "groupdel devvm") || !slices.Contains(calls, "groupadd -g 1000 devvm") || !hasCall(calls, "useradd -m -g devvm ") || h.read(t, "etc/group") != "root:x:0:\ndevvm:x:1000:\n" {
				t.Errorf("%s with %s: ok %v, groups %q:\n%s\n%s", name, bash, ok, h.read(t, "etc/group"), strings.Join(calls, "\n"), out)
			}
		}
	}
}

// A group of the user's name that was there before any user was made is a
// system's or a layer's: each boot refuses it, and it stays.
func TestDevvmInitGroupThere(t *testing.T) {
	for _, bash := range bashes(t) {
		h := initHarness(t, "virtiofs")
		h.put(t, "etc/group", "root:x:0:\ndevvm:x:27:\n")
		h.fake(t, "groupdel", "")
		for range 2 {
			if out, ok := h.run(t, bash, "devvm-init"); ok || !strings.Contains(out, "the group devvm is here without its user, so it isn't Lima's") {
				t.Errorf("%s: ok %v:\n%s", bash, ok, out)
			}
		}
		if calls := h.calls(t); hasCall(calls, "useradd") || hasCall(calls, "groupdel") {
			t.Errorf("%s: ran %q", bash, calls)
		}
	}
}

// What's right is left alone, its inode too, and what only looks right is
// written again: a file with another mode, a link to one that reads the
// same, one with more after a NUL, and a fifo, which is never read.
func TestDevvmInitWritesOnlyWhatDiffers(t *testing.T) {
	const keys = "etc/ssh/devvm/authorized_keys/devvm"
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness, p string)
		again  bool
	}{
		"as it was":    {func(*testing.T, *slimHarness, string) {}, false},
		"another mode": {func(t *testing.T, _ *slimHarness, p string) { must(t, os.Chmod(p, 0o666)) }, true}, //nolint:gosec // G302: the mode the boot must put right
		"a link": {func(t *testing.T, h *slimHarness, p string) {
			must(t, os.Rename(p, filepath.Join(h.root, "home-keys")))
			must(t, os.Symlink(filepath.Join(h.root, "home-keys"), p))
		}, true},
		"more after a NUL": {func(t *testing.T, h *slimHarness, _ string) {
			h.put(t, keys, h.read(t, keys)+"\x00ssh-ed25519 OTHER\n")
		}, true},
		"more lines": {func(t *testing.T, h *slimHarness, _ string) { h.put(t, keys, h.read(t, keys)+"ssh-ed25519 OTHER\n") }, true},
		"a fifo": {func(t *testing.T, _ *slimHarness, p string) {
			must(t, os.Remove(p))
			must(t, syscall.Mkfifo(p, 0o600))
		}, true},
	} {
		for _, bash := range bashes(t) {
			h := initHarness(t, "virtiofs")
			keptBoot(t, h, bash)
			p, want := filepath.Join(h.root, keys), h.read(t, keys)
			tc.change(t, h, p)
			before, err := os.Lstat(p)
			must(t, err)
			out, ok := h.run(t, bash, "devvm-init")
			after, err := os.Lstat(p)
			must(t, err)
			if !ok || h.read(t, keys) != want || after.Mode() != 0o644 {
				t.Errorf("%s with %s: ok %v, %q, %v:\n%s", name, bash, ok, h.read(t, keys), after.Mode(), out)
			}
			if os.SameFile(before, after) == tc.again {
				t.Errorf("%s with %s: written again %v, want %v", name, bash, !tc.again, tc.again)
			}
		}
	}
}

// devvm-init lima runs Lima's boot.sh with the unit's PATH and ends as it
// does. When boot.sh never said that the VM takes logins, or only an
// earlier boot's did, it says so with this boot's ID, as Lima waits for it.
func TestDevvmInitLima(t *testing.T) {
	unit, err := os.ReadFile("slim/devvm-lima-boot.service")
	must(t, err)
	if !strings.Contains(string(unit), "\nExecStart=/usr/lib/devvm/devvm-init lima\n") {
		t.Errorf("Lima's boot.sh runs without it:\n%s", unit)
	}
	const iid = "iid-1764000000"
	for name, tc := range map[string]struct {
		boot, was string
		code      int
		says      bool
	}{
		"it said so":                      {`echo ` + iid + ` > "$R/run/lima-ssh-ready"`, "", 0, false},
		"a full disk":                     {"exit 1", "", 1, true},
		"an earlier boot":                 {"exit 1", "iid-1\n", 1, true},
		"said, and a later script failed": {`echo ` + iid + ` > "$R/run/lima-ssh-ready"; exit 1`, "", 1, false},
	} {
		for _, bash := range bashes(t) {
			h := newSlimHarness(t)
			h.put(t, "mnt/lima-cidata/lima.env", "LIMA_CIDATA_NAME=x\nLIMA_CIDATA_IID="+iid+"\nLIMA_CIDATA_USER=devvm\n")
			must(t, os.MkdirAll(filepath.Join(h.root, "run"), 0o750))
			if tc.was != "" {
				h.put(t, "run/lima-ssh-ready", tc.was)
			}
			h.fake(t, "boot.sh", `[ "$PATH" = "$T/bin" ] || exit 9`+"\n"+tc.boot)
			must(t, os.Rename(filepath.Join(h.bin, "boot.sh"), filepath.Join(h.root, "mnt/lima-cidata/boot.sh")))
			out, code := h.exit(t, bash, "devvm-init", "lima")
			if code != tc.code || h.read(t, "run/lima-ssh-ready") != iid+"\n" || strings.Contains(out, "takes logins") != tc.says {
				t.Errorf("%s with %s: exit %d, lima-ssh-ready %q:\n%s", name, bash, code, h.read(t, "run/lima-ssh-ready"), out)
			}
		}
	}
}
