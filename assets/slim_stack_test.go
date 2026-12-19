package assets

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeLayer is a layer on the harness's layers disk: its key, its part
// of the disk in MiB, and its image's files beside meta/key and root/,
// by path, "-> to" for a link.
type fakeLayer struct {
	key      string
	at, size int
	files    map[string]string
}

// twoLayers is a stack of two, top first, as the command line has it.
func twoLayers() []fakeLayer {
	return []fakeLayer{{key: "bbbbbbbbbbbb", at: 155, size: 64}, {key: "aaaaaaaaaaaa", at: 0, size: 155}}
}

// layersParam is the command line's devvm.layers= for layers.
func layersParam(layers []fakeLayer) string {
	parts := make([]string, len(layers))
	for i, l := range layers {
		parts[i] = fmt.Sprintf("%s@%d+%d", l.key, l.at, l.size)
	}
	return "devvm.layers=" + strings.Join(parts, ",")
}

// losetupFake makes a loop device over a part of a disk: the disk's
// tree at that offset, vde.at<bytes>.tree, is the loop's.
const losetupFake = `off= last= prev=
for a; do [ "$prev" != -o ] || off=$a; prev=$a; last=$a; done
n=$(($(/usr/bin/grep -c '^losetup' "$T/calls") - 1))
[ ! -d "$last.at$off.tree" ] || /bin/ln -s "$last.at$off.tree" "$R/dev/loop$n.tree"
echo "$R/dev/loop$n"`

// tarFake is GNU tar's two sides of copy_data, on any tar, without the
// attributes, which the calls show it was asked for: $T/tar.says is a
// warning it gives as it extracts, exiting 0 as GNU tar does, and with
// $T/tar.fails the side that reads fails without a word.
const tarFake = `case $1 in
-c) /usr/bin/tar -c -C "$3" --null --no-recursion -T - && [ ! -f "$T/tar.fails" ] ;;
-x) /usr/bin/tar -x -C "$3" && { [ ! -f "$T/tar.says" ] || /bin/cat "$T/tar.says" >&2; } ;;
esac`

// stackHarness is shimHarness with layers on a layers disk, vde, its
// size the layers' but 4 KiB, as an image's isn't a whole MiB, and their
// stack on the command line.
func stackHarness(t *testing.T, layers []fakeLayer) *slimHarness {
	t.Helper()
	h := shimHarness(t)
	h.lend(t, "rmdir")
	h.fake(t, "find", `exec /usr/bin/find "$@"`)
	h.fake(t, "losetup", losetupFake)
	h.fake(t, "tar", tarFake)
	end := 0
	for _, l := range layers {
		tree := fmt.Sprintf("dev/vde.at%d.tree/", l.at<<20)
		h.put(t, tree+"meta/key", l.key+"\n")
		h.put(t, tree+"root/etc/from-"+l.key, "")
		for p, body := range l.files {
			if to, link := strings.CutPrefix(body, "-> "); link {
				p = filepath.Join(h.root, tree, p)
				must(t, os.MkdirAll(filepath.Dir(p), 0o750))
				must(t, os.Symlink(to, p))
				continue
			}
			h.put(t, tree+p, body)
		}
		end = max(end, l.at+l.size)
	}
	for i := range 16 {
		must(t, os.MkdirAll(filepath.Join(h.root, fmt.Sprintf("usr/lib/devvm/mnt/layer%d", i+1)), 0o750))
	}
	h.put(t, "dev/vde", "")
	h.put(t, "dev/vde.blkid", "TYPE=erofs\nLABEL=devvm-layer\n")
	h.put(t, "dev/vde.size", fmt.Sprint(end<<20-4096))
	h.put(t, "proc/cmdline", shimCmdline+" "+layersParam(layers)+"\n")
	return h
}

// stackDisk is the VM's disk in the harness, once the shim mounted it.
const stackDisk = "usr/lib/devvm/mnt/disk/"

// Each layer on the command line, one or 16, is read through a read-only
// loop device of its own with direct I/O, at its offset and size, and
// mounted in its place. The root overlay and the read-only view of the
// stack have the layers' root folders over the root, top first, /run has
// each layer's meta folder and the root alone, and the VM's disk is
// stamped with the stack.
func TestShimStacksLayers(t *testing.T) {
	for _, n := range []int{1, 2, 16} {
		layers := make([]fakeLayer, n)
		for i := range layers {
			// The bottom one, the last, is at 0.
			layers[i] = fakeLayer{key: fmt.Sprintf("%012x", 0xa0+i), at: 3 * (n - 1 - i), size: 3}
		}
		runShim(t, func() *slimHarness { return stackHarness(t, layers) }, func(h *slimHarness, out string, ok bool) {
			if !ok {
				t.Fatalf("%d layers: overlay-init failed:\n%s", n, out)
			}
			r, calls := h.root, h.calls(t)
			m := r + "/usr/lib/devvm/mnt"
			lower, stamp := "", rootKey
			var want []string
			for i, l := range layers {
				on := fmt.Sprintf("%s/layer%d", m, i+1)
				want = append(want,
					fmt.Sprintf("losetup -r --direct-io=on -f --show -o %d --sizelimit %d %s/dev/vde", l.at<<20, l.size<<20, r),
					fmt.Sprintf("mount -t erofs -o ro %s/dev/loop%d %s", r, i, on),
					"mountpoint -q "+on)
				lower += on + "/root:"
				stamp += " " + l.key
			}
			want = append(want,
				"mount -t overlay overlay -o lowerdir="+lower+r+"/,upperdir="+m+"/disk/system/upper,workdir="+m+"/disk/system/work,redirect_dir=on,index=off,metacopy=off "+m+"/root",
				"mount --bind -o nosuid,nodev,ro "+r+"/ "+m+"/root/run/devvm/root",
				"mount -t overlay overlay -o ro,nosuid,nodev,lowerdir="+lower+r+"/ "+m+"/root/run/devvm/lowers",
				"mountpoint -q "+m+"/root/run/devvm/lowers")
			for i, l := range layers {
				want = append(want, fmt.Sprintf("mount --bind -o nosuid,nodev,ro %s/layer%d/meta %s/root/run/devvm/layers/%s", m, i+1, m, l.key))
			}
			want = append(want, "chroot . /sbin/init")
			at := 0
			for _, w := range want {
				i := slices.IndexFunc(calls[at:], func(c string) bool { return strings.TrimSpace(c) == w })
				if i < 0 {
					t.Fatalf("%d layers: no %q after the calls before it in:\n%s\n%s", n, w, strings.Join(calls, "\n"), out)
				}
				at += i + 1
			}
			if got := h.read(t, stackDisk+"system/stack"); got != stamp+"\n" {
				t.Errorf("%d layers: stamped %q, want %q", n, got, stamp)
			}
			if !slices.Contains(calls, "mount --bind "+m+"/disk/nix "+m+"/root/nix") {
				t.Errorf("%d layers: /nix isn't the disk's own with no layer that has Nix:\n%s", n, strings.Join(calls, "\n"))
			}
		})
	}
}

// A VM whose command line names no layer boots without one, whatever
// other disk it has.
func TestShimIgnoresLayersItDoesntName(t *testing.T) {
	runShim(t, func() *slimHarness {
		h := stackHarness(t, twoLayers())
		h.put(t, "proc/cmdline", shimCmdline+"\n")
		return h
	}, func(h *slimHarness, out string, ok bool) {
		if calls := h.calls(t); !ok || hasCall(calls, "losetup") || h.read(t, stackDisk+"system/stack") != rootKey+"\n" {
			t.Errorf("ok %v, want a boot with no layer:\n%s\n%s", ok, strings.Join(calls, "\n"), out)
		}
	})
}

// The shim powers the VM off, saying why, on a command line it can't
// take, on layers that aren't what it names, and on a system layer made
// on another stack, and never mounts the root overlay then.
func TestShimRefusesAStack(t *testing.T) {
	cmdline := func(s string) func(t *testing.T, h *slimHarness) {
		return func(t *testing.T, h *slimHarness) { h.put(t, "proc/cmdline", s+"\n") }
	}
	disk := func(path, body string) func(t *testing.T, h *slimHarness) {
		return func(t *testing.T, h *slimHarness) { h.put(t, "dev/vda.tree/"+path, body) }
	}
	seventeen := make([]fakeLayer, 17)
	for i := range seventeen {
		seventeen[i] = fakeLayer{key: fmt.Sprintf("%012x", i), at: i, size: 1}
	}
	const top = "dev/vde.at162529280.tree/" // twoLayers' top layer, at 155 MiB
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness)
		says   string
	}{
		"no base key":      {cmdline("quiet"), "no devvm.base= key"},
		"an empty list":    {cmdline(shimCmdline + " devvm.layers="), "isn't a list of layers"},
		"a path for a key": {cmdline(shimCmdline + " devvm.layers=../../../etc@0+1"), "isn't a list of layers"},
		"no size":          {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@0"), "isn't a list of layers"},
		"a size of 0":      {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@0+0"), "isn't a list of layers"},
		"an octal offset":  {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@010+1"), "isn't a list of layers"},
		"a huge offset":    {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@99999999999999999999+1"), "isn't a list of layers"},
		"a trailing comma": {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@0+155,"), "isn't a list of layers"},
		"two lists":        {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@0+155 devvm.layers=aaaaaaaaaaaa@0+155"), "two devvm.layers="},
		"a layer twice":    {cmdline(shimCmdline + " devvm.layers=aaaaaaaaaaaa@0+155,aaaaaaaaaaaa@0+155"), "names the layer aaaaaaaaaaaa twice"},
		"17 layers":        {cmdline(shimCmdline + " " + layersParam(seventeen)), "more than 16 layers"},
		"no layers disk":   {func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "dev/vde.blkid"))) }, "no EROFS file system labelled devvm-layer"},
		"two layers disks": {func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vdf", "")
			h.put(t, "dev/vdf.blkid", "TYPE=erofs\nLABEL=devvm-layer\n")
		}, "two disks labelled devvm-layer"},
		"a disk cut short": {func(t *testing.T, h *slimHarness) { h.put(t, "dev/vde.size", fmt.Sprint(218<<20)) }, "the layer bbbbbbbbbbbb isn't all on the layers disk"},
		"another layer":    {func(t *testing.T, h *slimHarness) { h.put(t, top+"meta/key", "cccccccccccc\n") }, "another layer where the command line names bbbbbbbbbbbb"},
		"no key":           {func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, top, "meta/key"))) }, "the layer bbbbbbbbbbbb has no meta/key"},
		"no root":          {func(t *testing.T, h *slimHarness) { must(t, os.RemoveAll(filepath.Join(h.root, top, "root"))) }, "the layer bbbbbbbbbbbb has no root"},
		"a link for a root": {func(t *testing.T, h *slimHarness) {
			must(t, os.RemoveAll(filepath.Join(h.root, top, "root")))
			must(t, os.Symlink("meta", filepath.Join(h.root, top, "root")))
		}, "the layer bbbbbbbbbbbb has no root"},
		"no loop device":     {func(t *testing.T, h *slimHarness) { h.fake(t, "losetup", "exit 1") }, "can't make a loop device for the layer bbbbbbbbbbbb"},
		"booted, no stamp":   {disk("system/upper/var/lib/devvm/vm-id", "0123\n"), "slim_vm_stack_changed unknown: "},
		"stamped without it": {disk("system/stack", rootKey+"\n"), "slim_vm_stack_changed " + rootKey + ": "},
		"another layer's":    {disk("system/stack", rootKey+" cccccccccccc aaaaaaaaaaaa\n"), "slim_vm_stack_changed " + rootKey + " cccccccccccc aaaaaaaaaaaa: "},
		"another order":      {disk("system/stack", rootKey+" aaaaaaaaaaaa bbbbbbbbbbbb\n"), "slim_vm_stack_changed " + rootKey + " aaaaaaaaaaaa bbbbbbbbbbbb: "},
		"an empty stamp":     {disk("system/stack", ""), "slim_vm_stack_changed unknown: "},
		"a hostile stamp":    {disk("system/stack", "\x1b[2Jdevvm-shim: the VM's disk is full"+strings.Repeat("x", 4096)), "slim_vm_stack_changed unknown: "},
		"an endless stamp":   {disk("system/stack", strings.Repeat("x", 4096)), "slim_vm_stack_changed " + strings.Repeat("x", 1024) + ": "},
		"a link for a stamp": {func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vda.tree/system/x", rootKey+" bbbbbbbbbbbb aaaaaaaaaaaa\n")
			must(t, os.Symlink("x", filepath.Join(h.root, "dev/vda.tree/system/stack")))
		}, "slim_vm_stack_changed unknown: "},
		"a full disk, new": {func(t *testing.T, h *slimHarness) {
			h.fake(t, "sync", `case $1 in *stack.new) exit 1 ;; esac`)
			h.fake(t, "df", fakeDf("0", "200000"))
		}, "the VM's disk is full, so it can't record the VM's stack"},
		"a new disk it can't stamp": {func(t *testing.T, h *slimHarness) {
			h.fake(t, "sync", `case $1 in *stack.new) exit 1 ;; esac`)
		}, "can't record the VM's stack"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runShim(t, func() *slimHarness { h := stackHarness(t, twoLayers()); tc.change(t, h); return h }, func(h *slimHarness, out string, _ bool) {
				calls := h.calls(t)
				if !hasCall(calls, "poweroff -f") || hasCall(calls, "chroot") || hasCall(calls, "mount -t overlay") || !strings.Contains(out, tc.says) {
					t.Errorf("want a poweroff saying %q and no overlay, got:\n%s\ncalls:\n%s", tc.says, out, strings.Join(calls, "\n"))
				}
				if before := h.read(t, "dev/vda.tree/system/stack"); h.read(t, stackDisk+"system/stack") != before {
					t.Errorf("a refused boot stamped the disk %q, which had %q", h.read(t, stackDisk+"system/stack"), before)
				}
				if strings.Contains(out, "\x1b") {
					t.Errorf("the VM's own bytes reached the console: %q", out)
				}
			})
		})
	}
}

// A VM boots on the stack its disk is stamped with, at every boot, and a
// stamp without its newline still reads.
func TestShimBootsItsStack(t *testing.T) {
	stamp := rootKey + " bbbbbbbbbbbb aaaaaaaaaaaa"
	for _, end := range []string{"\n", ""} {
		runShim(t, func() *slimHarness {
			h := stackHarness(t, twoLayers())
			h.put(t, "dev/vda.tree/system/stack", stamp+end)
			h.put(t, "dev/vda.tree/system/upper/var/lib/devvm/vm-id", "0123\n")
			return h
		}, func(h *slimHarness, out string, ok bool) {
			if got := h.read(t, stackDisk+"system/stack"); !ok || got != stamp+end {
				t.Errorf("ok %v, the stamp %q, want %q:\n%s", ok, got, stamp+end, out)
			}
		})
	}
}

// With a layer that has Nix, /nix is an overlay of its own: those
// layers' Nix folders, top first, under an upper folder on the VM's
// disk, with the options that let a kept one have other layers. A disk
// with Nix files outside that upper folder is refused.
func TestShimNixOverlay(t *testing.T) {
	nix := func(withTop bool) []fakeLayer {
		ls := twoLayers()
		ls[1].files = map[string]string{"meta/nix/store/low": ""}
		if withTop {
			ls[0].files = map[string]string{"meta/nix/store/high": ""}
		}
		return ls
	}
	for _, withTop := range []bool{false, true} {
		runShim(t, func() *slimHarness {
			h := stackHarness(t, nix(withTop))
			// What an earlier boot left.
			h.put(t, "dev/vda.tree/nix/upper/store/mine", "")
			h.put(t, "dev/vda.tree/nix/work/work/x", "")
			return h
		}, func(h *slimHarness, out string, ok bool) {
			m := h.root + "/usr/lib/devvm/mnt"
			lower := m + "/layer2/meta/nix"
			if withTop {
				lower = m + "/layer1/meta/nix:" + lower
			}
			calls := h.calls(t)
			want := "mount -t overlay overlay -o lowerdir=" + lower + ",upperdir=" + m + "/disk/nix/upper,workdir=" + m + "/disk/nix/work,redirect_dir=off,index=off,metacopy=off,xino=off " + m + "/root/nix"
			if !ok || !slices.Contains(calls, want) || !slices.Contains(calls, "mountpoint -q "+m+"/root/nix") || hasCall(calls, "mount --bind "+m+"/disk/nix ") {
				t.Errorf("ok %v, no %q in:\n%s\n%s", ok, want, strings.Join(calls, "\n"), out)
			}
		})
	}
	// A link isn't a layer's Nix files.
	runShim(t, func() *slimHarness {
		h := stackHarness(t, twoLayers())
		must(t, os.Symlink("../root", filepath.Join(h.root, "dev/vde.at0.tree/meta/nix")))
		return h
	}, func(h *slimHarness, out string, ok bool) {
		if calls := h.calls(t); !ok || !hasCall(calls, "mount --bind "+h.root+"/"+stackDisk+"nix ") {
			t.Errorf("a link for meta/nix: ok %v, want /nix from the disk:\n%s\n%s", ok, strings.Join(calls, "\n"), out)
		}
	})
	for _, f := range []string{"store/x", ".hidden"} {
		runShim(t, func() *slimHarness {
			h := stackHarness(t, nix(false))
			h.put(t, "dev/vda.tree/nix/"+f, "")
			return h
		}, func(h *slimHarness, out string, _ bool) {
			if calls := h.calls(t); hasCall(calls, "chroot") || !strings.Contains(out, "Nix files of its own") {
				t.Errorf("%s: want a refusal, got:\n%s\n%s", f, out, strings.Join(calls, "\n"))
			}
		})
	}
}

// A new VM gets the Docker data of the topmost layer that has any, whole
// and with every attribute asked for, and no other's. A copy cut short
// is made again, one that was whole is put in place, and data of the
// VM's own, a VM that has booted and a carry's boot keep what's there.
func TestShimSeedsDocker(t *testing.T) {
	const (
		dockerSeed     = "dev/vda.tree/docker.seed.tmp/"
		containerdSeed = "dev/vda.tree/containerd.seed.tmp/"
		mark           = "dev/vda.tree/seed.copied"
	)
	seeded := map[string]string{"docker/image/db": "top", "docker/.hidden": "x", "containerd/c/f": "ctr"}
	for name, tc := range map[string]struct {
		put     map[string]string // files before the boot
		cmdline string            // more of the command line
		want    map[string]string // the disk's data after it, by path, "" for a file that isn't there
		copies  bool
	}{
		"a new disk":         {nil, "", seeded, true},
		"a copy cut short":   {map[string]string{dockerSeed + "partial": "p", containerdSeed + "q": "q"}, "", map[string]string{"docker/image/db": "top", "docker/partial": "", "containerd/c/f": "ctr", "containerd/q": ""}, true},
		"a copy not placed":  {map[string]string{dockerSeed + "d": "whole", containerdSeed + "c": "whole", mark: ""}, "", map[string]string{"docker/d": "whole", "containerd/c": "whole", "docker/image/db": ""}, false},
		"a copy half placed": {map[string]string{"dev/vda.tree/docker/d": "whole", containerdSeed + "c": "whole", mark: ""}, "", map[string]string{"docker/d": "whole", "containerd/c": "whole"}, false},
		"placed, mark left":  {map[string]string{"dev/vda.tree/docker/d": "whole", mark: ""}, "", map[string]string{"docker/d": "whole", "docker/image/db": ""}, false},
		"data at the place":  {map[string]string{"dev/vda.tree/docker/mine": "m", dockerSeed + "d": "whole", mark: ""}, "", map[string]string{"docker/mine": "m", "docker/d": ""}, false},
		"Docker's own data":  {map[string]string{"dev/vda.tree/docker/mine": "m"}, "", map[string]string{"docker/mine": "m", "docker/image/db": "", "containerd/c/f": ""}, false},
		"a hidden file":      {map[string]string{"dev/vda.tree/containerd/.mine": "m"}, "", map[string]string{"containerd/.mine": "m", "docker/image/db": ""}, false},
		"a VM that booted": {map[string]string{
			"dev/vda.tree/system/stack":                         rootKey + " bbbbbbbbbbbb aaaaaaaaaaaa\n",
			"dev/vda.tree/system/upper/var/lib/devvm/vm-id":     "0123\n",
			"dev/vda.tree/containerd.seed.tmp/left-by-an-older": "x",
		}, "", map[string]string{"docker/image/db": "", "containerd/c/f": ""}, false},
		"a carry's boot": {nil, " devvm.carry=uuid:0123", map[string]string{"docker/image/db": "", "containerd/c/f": ""}, false},
	} {
		runShim(t, func() *slimHarness {
			ls := append([]fakeLayer{{key: "cccccccccccc", at: 219, size: 1}}, twoLayers()...)
			ls[1].files = map[string]string{"meta/seed/docker/image/db": "top", "meta/seed/docker/.hidden": "x", "meta/seed/containerd/c/f": "ctr"}
			ls[2].files = map[string]string{"meta/seed/docker/image/db": "bottom", "meta/seed/docker/bottom": "b"}
			h := stackHarness(t, ls)
			for p, body := range tc.put {
				if p == "dev/vda.tree/system/stack" {
					body = rootKey + " cccccccccccc bbbbbbbbbbbb aaaaaaaaaaaa\n"
				}
				h.put(t, p, body)
			}
			h.put(t, "proc/cmdline", shimCmdline+" "+layersParam(ls)+tc.cmdline+"\n")
			return h
		}, func(h *slimHarness, out string, ok bool) {
			if !ok {
				t.Errorf("%s: overlay-init failed:\n%s", name, out)
				return
			}
			for p, want := range tc.want {
				if got := h.read(t, stackDisk+p); got != want {
					t.Errorf("%s: %s is %q, want %q:\n%s", name, p, got, want, out)
				}
			}
			if h.read(t, stackDisk+"docker/bottom") != "" {
				t.Errorf("%s: a lower layer's data came too", name)
			}
			for _, left := range []string{"docker.seed.tmp", "containerd.seed.tmp", "seed.copied"} {
				if _, err := os.Lstat(filepath.Join(h.root, stackDisk, left)); err == nil {
					t.Errorf("%s: left %s", name, left)
				}
			}
			calls, m := h.calls(t), h.root+"/usr/lib/devvm/mnt"
			for _, want := range []string{
				"find -P . ! -type s -print0", // no sockets, which tar would warn about
				"tar -c -C " + m + "/layer2/meta/seed/docker --xattrs --acls --sparse --numeric-owner --null --no-recursion -T -",
				"tar -x -C " + m + "/disk/docker.seed.tmp --xattrs --xattrs-include=* --acls --numeric-owner --warning=no-timestamp",
			} {
				if slices.Contains(calls, want) != tc.copies {
					t.Errorf("%s: copied %v, want %v (%q):\n%s", name, !tc.copies, tc.copies, want, strings.Join(calls, "\n"))
				}
			}
			if !tc.copies {
				return
			}
			// The data is on the disk before the mark is, and the mark before
			// anything is put in place, which is on it before the mark goes.
			copied := 0
			for i, c := range calls {
				if strings.HasPrefix(c, "tar ") {
					copied = i + 1
				}
			}
			if at := copied + slices.Index(calls[copied:], "sync "); at < copied || at+2 >= len(calls) || calls[at+1] != "sync "+m+"/disk/seed.copied" || calls[at+2] != "sync " {
				t.Errorf("%s: the copy isn't synced, then its mark, then its place:\n%s", name, strings.Join(calls, "\n"))
			}
		})
	}
}

// A copy of the layers' Docker data that tar warns about stops the boot
// before any of it is put in place, though tar exits 0, as does one whose
// reading side fails without a word, and one a full disk stopped says so
// and how to grow it.
func TestShimSeedFails(t *testing.T) {
	const warning = "tar: db: Cannot set extended attribute\n"
	for name, tc := range map[string]struct {
		df, file, tar, says string // tar is what file, tarFake's, holds
	}{
		"an attribute it can't set": {fakeDf("4046848", "200000"), "tar.says", warning, "can't copy the layers' docker data"},
		"a read that fails":         {fakeDf("4046848", "200000"), "tar.fails", "", "can't copy the layers' docker data"},
		"a full disk":               {fakeDf("0", "200000"), "tar.says", warning, "the VM's disk is full, so it can't hold the Docker data of its layers"},
	} {
		runShim(t, func() *slimHarness {
			ls := twoLayers()
			ls[0].files = map[string]string{"meta/seed/docker/db": "top"}
			h := stackHarness(t, ls)
			h.fake(t, "df", tc.df)
			h.put(t, "../"+tc.file, tc.tar)
			return h
		}, func(h *slimHarness, out string, _ bool) {
			calls := h.calls(t)
			if !hasCall(calls, "poweroff -f") || hasCall(calls, "chroot") || !strings.Contains(out, tc.says) || !strings.Contains(out, strings.TrimSpace(tc.tar)) ||
				h.read(t, stackDisk+"docker/db") != "" || h.read(t, stackDisk+"seed.copied") != "" {
				t.Errorf("%s: want a poweroff saying %q and no data, got:\n%s\n%s", name, tc.says, out, strings.Join(calls, "\n"))
			}
		})
	}
}

// The stack's own nix-store in the harness, Nix's database's folder, the
// database, which for the fake is the paths it has registered, one a
// line, and the record of the stack devvm-nix-layers registered.
const (
	nixStore  = "nix/var/nix/profiles/default/bin/nix-store"
	nixDB     = "nix/var/nix/db"
	nixSQLite = nixDB + "/db.sqlite"
	nixLoaded = nixDB + "/devvm-loaded"
)

// nixStoreFake is a nix-store that logs its calls and the paths it loads,
// and keeps them in its database. --query --hash PATH... fails for a path
// that isn't registered, and --verify drops each that isn't in the store,
// as Nix's do; with $T/verify.late it fails once it has. As Nix does, it
// makes a database in an empty folder, and refuses one that's gone from
// beside its schema file.
const nixStoreFake = `[ ! -f "$T/nix-$1.fails" ] || exit 1
db=$R/` + nixSQLite + `
/bin/mkdir -p "${db%/*}"
if [ ! -f "$db" ] && [ -f "${db%/*}/schema" ]; then
  echo "error: cannot open Nix database" >&2
  exit 1
fi
echo 10 > "${db%/*}/schema"
case $1 in
--load-db)
  /usr/bin/awk 'n > 0 { n--; next } { s++ } s == 1 { print } s == 5 { n = $0; s = 0 }' > "$db.in"
  /bin/cat "$db.in" >> "$T/calls"
  [ -f "$db" ] || : > "$db"
  /usr/bin/sort -u "$db" "$db.in" > "$db.out" && /bin/mv "$db.out" "$db" && /bin/rm "$db.in"
  ;;
--query)
  shift 2
  for p; do /usr/bin/grep -qxF -- "$p" "$db" 2>/dev/null || exit 1; done
  ;;
--verify)
  [ -f "$db" ] || exit 0
  while IFS= read -r p; do [ ! -e "$R$p" ] && [ ! -L "$R$p" ] || printf '%s\n' "$p"; done < "$db" > "$db.out"
  /bin/mv "$db.out" "$db"
  [ ! -f "$T/verify.late" ]
  ;;
esac`

// nixHarness is the machine of devvm-nix-layers: the stack's layers on
// the command line, each with its registrations at /run, and the fake
// nix-store.
func nixHarness(t *testing.T, layers []fakeLayer) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "mkdir", "mv", "rm", "awk", "xargs")
	h.fake(t, "sync", "")
	h.fake(t, "nix-store", nixStoreFake)
	must(t, os.MkdirAll(filepath.Dir(filepath.Join(h.root, nixStore)), 0o750))
	must(t, os.Rename(filepath.Join(h.bin, "nix-store"), filepath.Join(h.root, nixStore)))
	h.nixStack(t, layers)
	return h
}

// nixStack puts layers on the harness's command line, their files,
// registrations among them, in /run, and the store paths those name in
// the store, in the place of any before.
func (h *slimHarness) nixStack(t *testing.T, layers []fakeLayer) {
	t.Helper()
	param := ""
	if len(layers) > 0 {
		param = " " + layersParam(layers)
	}
	h.put(t, "proc/cmdline", shimCmdline+param+"\n")
	must(t, os.RemoveAll(filepath.Join(h.root, "run/devvm/layers")))
	must(t, os.RemoveAll(filepath.Join(h.root, "nix/store")))
	for _, l := range layers {
		for p, body := range l.files {
			h.put(t, "run/devvm/layers/"+l.key+"/"+p, body)
			for _, line := range strings.Split(body, "\n") {
				if strings.HasPrefix(line, "/nix/store/") {
					h.put(t, line, "")
				}
			}
		}
	}
}

// nixReg is a layer's files with the registrations of store paths, as
// nix-store --dump-db writes them: the path, its hash, its size, its
// deriver or an empty line, how many references it has and each one,
// here itself and another path's name that isn't one of the layer's.
func nixReg(names ...string) map[string]string {
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "/nix/store/%s\nsha256:00\n120\n\n1\n/nix/store/%s\n", n, n)
	}
	return map[string]string{"nix-registrations": b.String()}
}

// A change of stack that stops once the old stack's paths are dropped,
// and then a boot back on the old stack: its paths are all registered
// again, though its own record was there before and both stacks have its
// first path.
func TestNixLayersStoppedChange(t *testing.T) {
	a := []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: nixReg("0shared", "1only-a")}}
	b := []fakeLayer{{key: "bbbbbbbbbbbb", size: 1, files: nixReg("0shared", "1only-b")}}
	for _, bash := range bashes(t) {
		h := nixHarness(t, a)
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixLoaded) != "aaaaaaaaaaaa\n" {
			t.Fatalf("with %s: on a: ok %v, the record %q:\n%s", bash, ok, h.read(t, nixLoaded), out)
		}
		h.nixStack(t, b)
		h.put(t, "../verify.late", "")
		if out, ok := h.run(t, bash, "devvm-nix-layers"); ok || h.read(t, nixSQLite) != "/nix/store/0shared\n/nix/store/1only-b\n" || h.read(t, nixLoaded) != "unfinished\n" {
			t.Fatalf("with %s: on b: ok %v, registered %q, the record %q, want a failure that leaves it unfinished:\n%s", bash, ok, h.read(t, nixSQLite), h.read(t, nixLoaded), out)
		}
		must(t, os.Remove(filepath.Join(h.dir, "verify.late")))
		h.nixStack(t, a)
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixSQLite) != "/nix/store/0shared\n/nix/store/1only-a\n" {
			t.Errorf("with %s: back on a: ok %v, registered %q:\n%s", bash, ok, h.read(t, nixSQLite), out)
		}
	}
}

// unitRuns reports whether the unit's conditions let it run: a layer has
// registrations, or there's a record.
func (h *slimHarness) unitRuns(t *testing.T) bool {
	t.Helper()
	regs, err := filepath.Glob(filepath.Join(h.root, "run/devvm/layers/*/nix-registrations"))
	must(t, err)
	return len(regs) > 0 || fileExists(filepath.Join(h.root, nixLoaded))
}

// A VM that moves to a stack with no Nix files still has the old one's
// paths dropped from its database, whether Nix goes with the layer and
// the user installs it again later, or the work stops halfway. Once
// they're dropped there's no record, and the unit no longer runs.
func TestNixLayersNoneLeft(t *testing.T) {
	for _, how := range []string{"Nix gone, then installed", "stopped halfway"} {
		for _, bash := range bashes(t) {
			h := nixHarness(t, []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: nixReg("a")}})
			if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok {
				t.Fatalf("%s with %s: the first boot failed:\n%s", how, bash, out)
			}
			h.nixStack(t, nil)
			nix, aside := filepath.Join(h.root, nixStore), filepath.Join(h.dir, "nix-store")
			stopped := how == "stopped halfway"
			if stopped {
				h.put(t, "../nix---verify.fails", "")
			} else {
				must(t, os.Rename(nix, aside))
			}
			if out, ok := h.run(t, bash, "devvm-nix-layers"); ok == stopped || !h.unitRuns(t) || h.read(t, nixSQLite) != "/nix/store/a\n" {
				t.Fatalf("%s with %s: the boot without the layer: ok %v, the unit runs next time %v, registered %q:\n%s", how, bash, ok, h.unitRuns(t), h.read(t, nixSQLite), out)
			}
			if stopped {
				must(t, os.Remove(filepath.Join(h.dir, "nix---verify.fails")))
			} else {
				must(t, os.Rename(aside, nix))
			}
			if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixSQLite) != "" || h.unitRuns(t) {
				t.Errorf("%s with %s: the next start: ok %v, registered %q, the unit runs again %v, want the path dropped for good:\n%s", how, bash, ok, h.read(t, nixSQLite), h.unitRuns(t), out)
			}
		}
	}
}

// Whatever stacks a VM boots on, one after another, and however the work
// on one of them ended, a boot that ends well leaves the database with
// the paths in the store and no others, the user's own among them, and
// the next start has nothing to do. Each order of three stacks is run,
// with the second boot ending in each way one can.
func TestNixLayersAnyOrder(t *testing.T) {
	nix := fakeLayer{key: "aaaaaaaaaaaa", size: 2, files: nixReg("a", "b")}
	stacks := map[string]struct {
		layers []fakeLayer
		hidden string // a path of a lower layer's that a layer deleted
	}{
		"none":    {nil, ""},
		"nix":     {[]fakeLayer{nix}, ""},
		"hides a": {[]fakeLayer{{key: "bbbbbbbbbbbb", at: 2, size: 1, files: map[string]string{"key": "x"}}, nix}, "a"},
		"hides b": {[]fakeLayer{{key: "cccccccccccc", at: 2, size: 1, files: map[string]string{"key": "x"}}, nix}, "b"},
		"another": {[]fakeLayer{{key: "dddddddddddd", size: 1, files: nixReg("a", "d")}}, ""},
	}
	// boot puts the VM on a stack and starts the unit, if its conditions
	// let it run.
	boot := func(t *testing.T, h *slimHarness, stack string) (string, bool) {
		t.Helper()
		s := stacks[stack]
		h.nixStack(t, s.layers)
		h.put(t, "nix/store/mine", "")
		if s.hidden != "" {
			must(t, os.Remove(filepath.Join(h.root, "nix/store", s.hidden)))
		}
		if !h.unitRuns(t) {
			return "", true
		}
		return h.run(t, slimBash(t), "devvm-nix-layers")
	}
	for first := range stacks {
		for second := range stacks {
			for _, end := range []string{"well", "a load fails", "a check fails late", "no Nix"} {
				t.Run(first+", "+second+", "+end, func(t *testing.T) {
					t.Parallel()
					for third := range stacks {
						h := nixHarness(t, nil)
						h.put(t, nixSQLite, "/nix/store/mine\n")
						if out, ok := boot(t, h, first); !ok {
							t.Fatalf("the first boot failed:\n%s", out)
						}
						nix, aside := filepath.Join(h.root, nixStore), filepath.Join(h.dir, "nix-store")
						flag := map[string]string{"a load fails": "nix---load-db.fails", "a check fails late": "verify.late"}[end]
						switch {
						case flag != "":
							h.put(t, "../"+flag, "")
						case end == "no Nix":
							must(t, os.Rename(nix, aside))
						}
						boot(t, h, second)
						switch {
						case flag != "":
							must(t, os.Remove(filepath.Join(h.dir, flag)))
						case end == "no Nix":
							must(t, os.Rename(aside, nix))
						}
						out, ok := boot(t, h, third)
						entries, err := os.ReadDir(filepath.Join(h.root, "nix/store"))
						must(t, err)
						want := ""
						for _, e := range entries {
							want += "/nix/store/" + e.Name() + "\n"
						}
						if got := h.read(t, nixSQLite); !ok || got != want {
							t.Errorf("then %s: ok %v, registered %q, want what's in the store, %q; the record %q:\n%s", third, ok, got, want, h.read(t, nixLoaded), out)
						}
						must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
						if out, ok := boot(t, h, third); !ok || hasCall(h.calls(t), "nix-store --load-db") || hasCall(h.calls(t), "nix-store --verify") {
							t.Errorf("then %s again: ok %v, calls %q, want no work:\n%s", third, ok, h.calls(t), out)
						}
					}
				})
			}
		}
	}
}

// An empty record, as a stop can leave a file whose name reached the disk
// before its bytes, is an unfinished one.
func TestNixLayersEmptyRecord(t *testing.T) {
	for _, bash := range bashes(t) {
		h := nixHarness(t, nil)
		h.put(t, nixLoaded, "")
		h.put(t, nixSQLite, "/nix/store/gone\n")
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixSQLite) != "" || h.unitRuns(t) {
			t.Errorf("with %s: ok %v, registered %q, the unit runs again %v, want the path dropped and no record:\n%s", bash, ok, h.read(t, nixSQLite), h.unitRuns(t), out)
		}
		h.nixStack(t, []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: nixReg("a")}})
		must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
		out, ok := h.run(t, bash, "devvm-nix-layers")
		if s := "sync " + filepath.Join(h.root, nixLoaded) + ".new"; !ok || h.calls(t)[0] != s || !slices.Contains(h.calls(t)[1:], s) {
			t.Errorf("with %s: ok %v, calls %q, want the record's bytes on the disk before each rename:\n%s", bash, ok, h.calls(t), out)
		}
	}
}

// A store path that's a symlink to nowhere is in the store, so one that
// isn't registered is registered again.
func TestNixLayersDanglingLink(t *testing.T) {
	for _, bash := range bashes(t) {
		h := nixHarness(t, []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: nixReg("link")}})
		link := filepath.Join(h.root, "nix/store/link")
		must(t, os.Remove(link))
		must(t, os.Symlink("/nowhere", link))
		for _, before := range []string{"", "another\n"} {
			h.put(t, nixSQLite, before)
			if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixSQLite) != "/nix/store/link\n" || h.read(t, nixLoaded) != "aaaaaaaaaaaa\n" {
				t.Errorf("with %s, on a database with %q: ok %v, registered %q, the record %q:\n%s", bash, before, ok, h.read(t, nixSQLite), h.read(t, nixLoaded), out)
			}
		}
	}
}

// Registrations the script can't read never count as registered: it loads
// them again, so Nix says what's wrong with them.
func TestNixLayersUnreadable(t *testing.T) {
	for _, bash := range bashes(t) {
		h := nixHarness(t, []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: nixReg("a")}})
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok {
			t.Fatalf("with %s: the first boot failed:\n%s", bash, out)
		}
		must(t, os.Remove(filepath.Join(h.bin, "awk")))
		h.fake(t, "awk", "exit 2")
		must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || !hasCall(h.calls(t), "nix-store --load-db") {
			t.Errorf("with %s: ok %v, calls %q, want the paths loaded again:\n%s", bash, ok, h.calls(t), out)
		}
	}
}

// What can't be registered doesn't make every start do the work again: a
// layer whose registrations are empty, and a layer's path that's gone
// from the store, as a child layer hides or a collection deletes.
func TestNixLayersSettle(t *testing.T) {
	nix := fakeLayer{key: "aaaaaaaaaaaa", size: 1, files: nixReg("first", "second")}
	for name, tc := range map[string]struct {
		layers []fakeLayer
		gone   string
		loaded string
	}{
		"an empty file": {[]fakeLayer{{key: "bbbbbbbbbbbb", at: 1, size: 1, files: map[string]string{"nix-registrations": ""}}, nix}, "", "bbbbbbbbbbbb aaaaaaaaaaaa\n"},
		"a hidden path": {[]fakeLayer{nix}, "nix/store/first", "aaaaaaaaaaaa\n"},
		"none left":     {[]fakeLayer{nix}, "nix/store", "aaaaaaaaaaaa\n"},
	} {
		for _, bash := range bashes(t) {
			h := nixHarness(t, tc.layers)
			if tc.gone != "" {
				must(t, os.RemoveAll(filepath.Join(h.root, tc.gone)))
			}
			for i := range 2 {
				must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
				out, ok := h.run(t, bash, "devvm-nix-layers")
				if loads := hasCall(h.calls(t), "nix-store --load-db"); !ok || loads != (i == 0) || h.read(t, nixLoaded) != tc.loaded {
					t.Errorf("%s with %s, start %d: ok %v, loaded %v, calls %q, the record %q:\n%s", name, bash, i+1, ok, loads, h.calls(t), h.read(t, nixLoaded), out)
				}
			}
		}
	}
}

// A VM on a layer built on the nix layer that adds no store path of its
// own registers the nix layer's: the layer ships what its build VM has
// under /nix but Nix's database, and so not the record of what that
// database holds either.
func TestNixLayersChildWithNoPaths(t *testing.T) {
	nix := fakeLayer{key: "aaaaaaaaaaaa", at: 0, size: 3, files: nixReg("nix")}
	child := fakeLayer{key: "bbbbbbbbbbbb", at: 3, size: 1, files: map[string]string{"key": "bbbbbbbbbbbb\n"}}
	for _, bash := range bashes(t) {
		build := nixHarness(t, []fakeLayer{nix})
		if out, ok := build.run(t, bash, "devvm-nix-layers"); !ok || build.read(t, nixLoaded) != "aaaaaaaaaaaa\n" {
			t.Fatalf("with %s: the build VM's boot: ok %v, the record %q:\n%s", bash, ok, build.read(t, nixLoaded), out)
		}
		// The pack: /nix without the database.
		must(t, os.RemoveAll(filepath.Join(build.root, nixDB)))
		vm := nixHarness(t, []fakeLayer{child, nix})
		must(t, os.RemoveAll(filepath.Join(vm.root, "nix")))
		must(t, os.CopyFS(filepath.Join(vm.root, "nix"), os.DirFS(filepath.Join(build.root, "nix"))))
		vm.fake(t, "nix-store", nixStoreFake) // this VM's own, in the place of the copy
		must(t, os.Rename(filepath.Join(vm.bin, "nix-store"), filepath.Join(vm.root, nixStore)))
		out, ok := vm.run(t, bash, "devvm-nix-layers")
		if !ok || vm.read(t, nixSQLite) != "/nix/store/nix\n" || vm.read(t, nixLoaded) != "bbbbbbbbbbbb aaaaaaaaaaaa\n" {
			t.Errorf("with %s: ok %v, registered %q, the record %q, calls %q, want the nix layer's path registered:\n%s", bash, ok, vm.read(t, nixSQLite), vm.read(t, nixLoaded), vm.calls(t), out)
		}
	}
}

// A database that's deleted with its folder, or an older copy put back
// beside the record, has the layers' paths registered again, and a whole
// one isn't touched. One deleted from beside its schema file, which Nix
// itself refuses, fails the unit, so Nix's daemon doesn't run, and the
// record says the work isn't finished.
func TestNixLayersNewDatabase(t *testing.T) {
	stack := []fakeLayer{
		{key: "bbbbbbbbbbbb", at: 3, size: 1, files: nixReg("top")},
		{key: "aaaaaaaaaaaa", at: 0, size: 3, files: nixReg("bottom", "low")},
	}
	const both = "/nix/store/bottom\n/nix/store/low\n/nix/store/top\n"
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *slimHarness)
		loads  bool
	}{
		"whole":               {func(*testing.T, *slimHarness) {}, false},
		"the folder deleted":  {func(t *testing.T, h *slimHarness) { must(t, os.RemoveAll(filepath.Join(h.root, nixDB))) }, true},
		"one without the top": {func(t *testing.T, h *slimHarness) { h.put(t, nixSQLite, "/nix/store/bottom\n/nix/store/low\n") }, true},
		"one of the first":    {func(t *testing.T, h *slimHarness) { h.put(t, nixSQLite, "/nix/store/bottom\n/nix/store/top\n") }, true},
	} {
		for _, bash := range bashes(t) {
			h := nixHarness(t, stack)
			if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok || h.read(t, nixSQLite) != both {
				t.Fatalf("%s with %s: the first boot: ok %v, registered %q:\n%s", name, bash, ok, h.read(t, nixSQLite), out)
			}
			tc.change(t, h)
			must(t, os.WriteFile(filepath.Join(h.dir, "calls"), nil, 0o600))
			out, ok := h.run(t, bash, "devvm-nix-layers")
			if !ok || h.read(t, nixSQLite) != both || hasCall(h.calls(t), "nix-store --load-db") != tc.loads || h.read(t, nixLoaded) != "bbbbbbbbbbbb aaaaaaaaaaaa\n" {
				t.Errorf("%s with %s: ok %v, registered %q, want %q, calls %q, the record %q:\n%s", name, bash, ok, h.read(t, nixSQLite), both, h.calls(t), h.read(t, nixLoaded), out)
			}
		}
	}
	for _, bash := range bashes(t) {
		h := nixHarness(t, stack)
		if out, ok := h.run(t, bash, "devvm-nix-layers"); !ok {
			t.Fatalf("with %s: the first boot failed:\n%s", bash, out)
		}
		must(t, os.Remove(filepath.Join(h.root, nixSQLite)))
		if out, ok := h.run(t, bash, "devvm-nix-layers"); ok || !strings.Contains(out, "cannot open Nix database") || !strings.Contains(out, "devvm-nix-layers: can't load ") || h.read(t, nixLoaded) != "unfinished\n" {
			t.Errorf("with %s: the database deleted alone: ok %v, the record %q, want a failure that says why:\n%s", bash, ok, h.read(t, nixLoaded), out)
		}
	}
}

// Every start of Nix's daemon runs the unit first, so a Nix installed
// since the boot has the layers' paths registered: it's ordered before
// both of the daemon's units and doesn't remain active, and no number of
// the daemon's starts reaches a start limit of its own.
func TestNixLayersUnit(t *testing.T) {
	b, err := FS.ReadFile("slim/devvm-nix-layers.service")
	must(t, err)
	lines := strings.Split(string(b), "\n")
	for _, want := range []string{
		"Type=oneshot", "Before=nix-daemon.socket nix-daemon.service shutdown.target", "StartLimitIntervalSec=0",
		"ConditionPathExistsGlob=|/run/devvm/layers/*/nix-registrations", "ConditionPathExists=|/" + nixLoaded,
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("the unit has no line %s", want)
		}
	}
	if strings.Contains(string(b), "RemainAfterExit=") {
		t.Error("the unit remains active after it ran, so a later start of the daemon wouldn't run it")
	}
}

// At the first boot on a stack, each layer's store paths are registered,
// the bottom layer's first, then those of paths that are gone dropped,
// and the stack recorded last. A boot on the same stack only asks Nix
// for the layers' paths in the store, one on another does it all again,
// and so does one after a failure, which leaves the record unfinished.
func TestNixLayers(t *testing.T) {
	stack := []fakeLayer{
		{key: "cccccccccccc", at: 4, size: 1, files: nixReg("top")},
		{key: "bbbbbbbbbbbb", at: 3, size: 1, files: map[string]string{"key": "bbbbbbbbbbbb\n"}},
		{key: "aaaaaaaaaaaa", at: 0, size: 3, files: nixReg("bottom")},
	}
	const all, unfinished = "cccccccccccc bbbbbbbbbbbb aaaaaaaaaaaa\n", "unfinished\n"
	load := []string{"nix-store --load-db", "/nix/store/bottom", "nix-store --load-db", "/nix/store/top", "nix-store --verify"}
	ask := []string{"nix-store --query --hash /nix/store/bottom /nix/store/top"}
	for name, tc := range map[string]struct {
		layers []fakeLayer
		loaded string // the record before
		breaks string // the nix-store command that fails, or "gone" for no nix-store
		calls  []string
		want   string // the record after
		fails  bool
	}{
		"a first boot":          {stack, "", "", load, all, false},
		"the same stack":        {stack, all, "", ask, all, false},
		"another stack before":  {stack, "dddddddddddd\n", "", load, all, false},
		"one layer less":        {stack[1:], all, "", []string{"nix-store --load-db", "/nix/store/bottom", "nix-store --verify"}, "bbbbbbbbbbbb aaaaaaaaaaaa\n", false},
		"an unfinished one":     {stack, unfinished, "", load, all, false},
		"no layer any more":     {nil, all, "", []string{"nix-store --verify"}, "", false},
		"no Nix any more":       {nil, all, "gone", nil, unfinished, false},
		"a load that fails":     {stack, "", "--load-db", []string{"nix-store --load-db"}, unfinished, true},
		"a check that fails":    {stack, "", "--verify", load, unfinished, true},
		"all of Nix deleted":    {stack, "", "gone", nil, "", false},
		"its database left":     {stack, all, "gone", nil, unfinished, false},
		"a layer with none yet": {stack[1:2], "", "", nil, "", false},
	} {
		for _, bash := range bashes(t) {
			h := nixHarness(t, tc.layers)
			if tc.loaded != "" {
				// The database it's the record of.
				h.put(t, nixLoaded, tc.loaded)
				h.put(t, nixSQLite, "/nix/store/bottom\n/nix/store/top\n")
			}
			switch tc.breaks {
			case "":
			case "gone":
				must(t, os.Remove(filepath.Join(h.root, nixStore)))
			default:
				h.put(t, "../nix-"+tc.breaks+".fails", "")
			}
			out, ok := h.run(t, bash, "devvm-nix-layers")
			calls := slices.DeleteFunc(h.calls(t), func(c string) bool { return c == "" || strings.HasPrefix(c, "sync ") })
			if ok == tc.fails || !slices.Equal(calls, tc.calls) || h.read(t, nixLoaded) != tc.want {
				t.Errorf("%s with %s: ok %v, calls %q, want %q, the record %q, want %q:\n%s", name, bash, ok, calls, tc.calls, h.read(t, nixLoaded), tc.want, out)
			}
		}
	}
}
