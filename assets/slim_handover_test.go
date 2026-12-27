package assets

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The harness's marks of what overlayfs keeps in an upper folder, which
// takes root to make: a file that holds whiteoutMark is a whiteout, and a
// folder that holds a file named opaqueMark has the mark with the file's
// value, and is opaque when that's y.
//
// A file that holds deviceMark is a device that isn't a whiteout.
const (
	whiteoutMark = "a whiteout"
	deviceMark   = "a device"
	opaqueMark   = ".opaque"
)

// The fakes of the commands that read and clear those marks: find, whose
// -type c finds the whiteouts and devices, stat, for its %f %t %T alone,
// setfattr and getfattr. stat goes on after a path it can't read, as the
// real one does, and can't read one that holds $T/stat.fails's text.
//
// The ones that change many paths call snap before each, as a stop can
// fall between any two: noSnap's, or snapshotter's.
const (
	findFake = `case " $* " in
*" -type c "*) /usr/bin/find "$1" -type f -size -2 -exec /bin/sh -c 'for f; do
  is=; IFS= read -r is < "$f"
  case $is in "` + whiteoutMark + `" | "` + deviceMark + `") printf "%s\0" "$f" ;; esac
done' - {} + ;;
*) exec /usr/bin/find "$@" ;;
esac`
	statFake = `[ "$1 $2" = "-c %f %t %T" ] || exit 2
shift 2; rc=0 fails=
[ ! -f "$T/stat.fails" ] || fails=$(/bin/cat "$T/stat.fails")
for f; do
  if [ ! -e "$f" ] && [ ! -L "$f" ]; then rc=1; continue; fi
  if [ -n "$fails" ]; then case $f in *"$fails"*) rc=1; continue ;; esac; fi
  is=
  if [ ! -L "$f" ] && [ -f "$f" ]; then IFS= read -r is < "$f"; fi
  case $is in "` + whiteoutMark + `") echo "2000 0 0" ;; "` + deviceMark + `") echo "21b6 0 3" ;; *) echo "81a4 0 0" ;; esac
done
exit $rc`
	setfattrFake = `[ "$1 $2 $3" = "-h -x trusted.overlay.opaque" ] || exit 2
shift 3; rc=0
for d; do [ -f "$d/` + opaqueMark + `" ] && snap && /bin/rm "$d/` + opaqueMark + `" || rc=1; done
exit $rc`
	noSnap = "snap() { :; }\n"
	// getfattr either lists the marked folders among those given or reads
	// the mark of one (-d). The first fails with $T/getfattr.fails, and the
	// second for a path that holds $T/marks.fails's text, once the mark of
	// a begun handover is there if $T/marks.late is.
	getfattrFake = `case "$1 $2 $3 $4" in
'-h --absolute-names -m ^trusted\.overlay\.opaque$') [ ! -f "$T/getfattr.fails" ] || exit 1 ;;
'-h --absolute-names -d -m')
  [ "$5" = '^trusted\.overlay\.opaque$' ] && [ -d "$6" ] || exit 1
  if [ -f "$T/marks.fails" ] && { [ ! -f "$T/marks.late" ] || [ -e "$R/usr/lib/devvm/mnt/disk/system.handover" ]; }; then
    case $6 in *"$(/bin/cat "$T/marks.fails")"*) exit 1 ;; esac
  fi
  shift ;;
*) exit 2 ;;
esac
shift 4
for d; do [ ! -f "$d/` + opaqueMark + `" ] || printf '# file: %s\ntrusted.overlay.opaque="%s"\n\n' "$d" "$(/bin/cat "$d/` + opaqueMark + `")"; done`
	// lsattrFake is lsattr -d of a folder on ext4: $T/pinned lists the
	// ones with a flag of chattr's, $T/flag, or immutable without it. It
	// fails for a link and a device, a whiteout too, as lsattr does.
	lsattrFake = `[ "$1" = -d ] && [ -e "$2" ] && [ ! -L "$2" ] || exit 1
[ ! -f "$2" ] || case $(/bin/cat "$2") in "` + whiteoutMark + `" | "` + deviceMark + `") echo "lsattr: Operation not supported While reading flags on $2" >&2; exit 1 ;; esac
flags=--------------e-------
if [ -f "$T/pinned" ] && /usr/bin/grep -qxF -e "$2" "$T/pinned"; then
  flags=----i---------e-------
  [ ! -f "$T/flag" ] || flags=$(/bin/cat "$T/flag")
fi
echo "$flags $2"`
	// mvFake is mv with GNU's -T, a plain rename(2), and its -t, which the
	// Mac's lacks, and which refuses to move what's immutable, as ext4
	// does.
	mvFake = `for a; do
  [ ! -f "$T/pinned" ] || ! /usr/bin/grep -qxF -e "$a" "$T/pinned" || { echo "mv: $a: Operation not permitted" >&2; exit 1; }
done
if [ "$1" = -t ]; then
  to=$2; shift 2
  [ $# != 0 ] || { echo "mv: missing file operand" >&2; exit 1; }
  for a; do snap; /bin/mv "$a" "$to/" || exit 1; done
  exit 0
fi
if [ "$1" = -T ]; then
  shift
  if [ -d "$2" ] && [ ! -L "$2" ]; then /bin/rmdir "$2" || exit 1; fi
fi
exec /bin/mv "$@"`
	// rmFake is rm, which deletes the files that -f names one by one, and
	// half of a folder before the rest of it where snapshotter has half.
	rmFake = `if [ "$1" = -f ]; then
  shift; rc=0
  for a; do snap; /bin/rm -f "$a" || rc=1; done
  exit $rc
fi
for a; do [ ! -d "$a" ] || half "$a"; done
exec /bin/rm "$@"`
	// viewMountFake is mountFake with the mount that shows what the
	// layers' Nix files show together, over what's at the root overlay's
	// mount point: $T/view, an overlay's model of them, for the options in
	// $T/view.options alone. It fails with $T/view.fails.
	viewMountFake = `N=$R/usr/lib/devvm/mnt/root
case "$*" in
"-t overlay overlay -o ro,lowerdir="*"/meta/nix"*)
  [ "$4 $5 $6" = "-o $(/bin/cat "$T/view.options") $N" ] && [ ! -f "$T/view.fails" ] || exit 1
  /bin/rm -rf "$T/under"
  /bin/mv "$N" "$T/under" && /bin/cp -R "$T/view" "$N" || exit 1
  [ -f "$T/unbound" ] || printf '%s\n' "$N" >> "$T/mounted"
  exit 0 ;;
esac
` + mountFake
	viewUmountFake = `[ "$*" = "$R/usr/lib/devvm/mnt/root" ] && [ ! -f "$T/umount.fails" ] || exit 1
/bin/rm -rf "$1" && /bin/mv "$T/under" "$1" || exit 1
/usr/bin/grep -vxF -e "$1" "$T/mounted" > "$T/mounted.left"
/bin/mv "$T/mounted.left" "$T/mounted"`
)

// snapshotter wraps a fake's body, so the VM's disk is copied as it is
// before the command runs, one of the disks a stop there would leave. Of
// a command that changes many paths, it copies the disk before each, and
// of a folder's deletion and of tar's extraction, the disk with half the
// work done too. The last is the first with no move left to
// finish, as the steps after it are any boot's, unless snaps.all is in the
// harness's folder: then it's the boot's last command, for a case about
// those steps.
const snapshotter = `D=$R/usr/lib/devvm/mnt/disk
snap() {
  [ -d "$D/home" ] && [ ! -f "$T/snapped" ] || return 0
  [ -e "$T/snaps.all" ] || [ -e "$D/system.handover" ] || [ -e "$D/system.next" ] || : > "$T/snapped"
  i=$((${i-0} + 1))
  /bin/cp -R "$D" "$T/snaps/$$-$i" 2>/dev/null
}
half() {
  snap
  f=$(/usr/bin/find "$T/snaps/$$-$i${1#"$D"}" ! -type d 2>/dev/null | /usr/bin/head -1)
  [ -z "$f" ] || /bin/rm -f "$f"
}
snap
`

// disk is the files of a VM's disk by path: a file's content, "-> to" for
// a link, and "/" for an empty folder.
type disk map[string]string

// readDisk reads the tree at dir, but for the shim's own spare files
// (TestShimSpares), which every boot leaves and no move looks at.
func readDisk(t *testing.T, dir string) disk {
	t.Helper()
	d := disk{}
	must(t, filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		if rel == "spare" {
			return fs.SkipDir
		}
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(p)
			d[rel] = "-> " + to
			return err
		case e.IsDir():
			entries, err := os.ReadDir(p)
			if len(entries) == 0 {
				d[rel] = "/"
			}
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own folder
		d[rel] = string(b)
		return err
	}))
	return d
}

// write makes the tree at dir.
func (d disk) write(t *testing.T, dir string) {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o750))
	for p, body := range d {
		p = filepath.Join(dir, p)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		to, link := strings.CutPrefix(body, "-> ")
		switch {
		case link:
			must(t, os.Symlink(to, p))
		case body == "/":
			must(t, os.MkdirAll(p, 0o750))
		default:
			must(t, os.WriteFile(p, []byte(body), 0o600))
		}
	}
}

// with is d with more's files, where "" takes out the file or the folder
// at its path.
func (d disk) with(more disk) disk {
	out := maps.Clone(d)
	for p, body := range more {
		if body != "" {
			out[p] = body
			for q := filepath.Dir(p); q != "."; q = filepath.Dir(q) {
				delete(out, q) // no longer an empty folder
			}
			continue
		}
		maps.DeleteFunc(out, func(q, _ string) bool { return q == p || strings.HasPrefix(q, p+"/") })
	}
	return out
}

// under is the files below dir, by their paths there.
func (d disk) under(dir string) disk {
	out := disk{}
	for p, body := range d {
		if rel, ok := strings.CutPrefix(p, dir+"/"); ok {
			out[rel] = body
		}
	}
	return out
}

// String lists the disk, a file a line, in order, so two that are alike
// have the same one.
func (d disk) String() string {
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(d)) {
		fmt.Fprintf(&b, "%s = %q\n", p, d[p])
	}
	return b.String()
}

// moving leaves out what any boot writes that a move has no part in: the
// modules' folders, and the empty folders the shim makes.
func (d disk) moving() disk {
	out := maps.Clone(d)
	maps.DeleteFunc(out, func(p, body string) bool {
		return strings.HasPrefix(p, "kmod") || p == "carried" || p == "home" || strings.HasSuffix(p, "/work") && body == "/" ||
			strings.HasSuffix(p, ".new") || body == "/" && (p == "docker" || p == "containerd" || p == "nix" || p == "nix/upper" || p == "system/upper")
	})
	return out
}

// aMachine boots one disk after another on one stack. Its commands are
// made once, as a Mac checks each new one before it first runs.
type aMachine struct {
	*slimHarness
	fresh string // its root before any boot, without the VM's disk
	stops bool   // whether a boot gives the disks that its stops would leave
}

// newMachine is a machine on base and layers.
func newMachine(t *testing.T, base string, layers []fakeLayer, stops bool) *aMachine {
	t.Helper()
	h := handoverHarness(t, nil, base, layers)
	if stops {
		for name, body := range map[string]string{
			"mv": mvFake, "rmdir": `exec /bin/rmdir "$@"`, "mkdir": `exec /bin/mkdir "$@"`, "sync": "", "setfattr": setfattrFake, "chroot": "",
			"rm":  rmFake,
			"tar": tarFake + "\n" + `case $1 in -x) half "$3" ;; esac`,
		} {
			h.fake(t, name, snapshotter+body)
		}
	}
	m := &aMachine{slimHarness: h, fresh: filepath.Join(h.dir, "fresh"), stops: stops}
	must(t, os.Rename(h.root, m.fresh))
	return m
}

// boot boots d with the shim, and returns the disk after it, what the
// shim said, whether it ran systemd, and each disk a stop would leave.
func (m *aMachine) boot(t *testing.T, bash string, d disk) (disk, string, bool, []disk) {
	t.Helper()
	snaps := filepath.Join(m.dir, "snaps")
	for _, p := range []string{m.root, snaps, filepath.Join(m.dir, "snapped"), filepath.Join(m.dir, "mounted"), filepath.Join(m.dir, "calls")} {
		must(t, os.RemoveAll(p))
	}
	must(t, os.CopyFS(m.root, os.DirFS(m.fresh)))
	must(t, os.WriteFile(filepath.Join(m.dir, "calls"), nil, 0o600))
	must(t, os.MkdirAll(snaps, 0o750))
	d.write(t, filepath.Join(m.root, "dev/vda.tree"))
	out, _ := m.run(t, bash, "overlay-init")
	var stops []disk
	entries, err := os.ReadDir(snaps)
	must(t, err)
	for _, e := range entries {
		stops = append(stops, readDisk(t, filepath.Join(snaps, e.Name())))
	}
	if m.stops && len(stops) == 0 {
		t.Error("no stops")
	}
	return readDisk(t, filepath.Join(m.root, stackDisk)), out, hasCall(m.calls(t), "chroot"), stops
}

// handoverHarness is stackHarness with d as the VM's disk, the command
// line on base and layers, and the fakes a handover needs.
func handoverHarness(t *testing.T, d disk, base string, layers []fakeLayer) *slimHarness {
	t.Helper()
	h := stackHarness(t, layers)
	h.lend(t, "xargs", "readlink")
	for name, body := range map[string]string{
		"mv": noSnap + mvFake, "find": findFake, "stat": statFake, "setfattr": noSnap + setfattrFake, "getfattr": getfattrFake, "lsattr": lsattrFake,
		"mount": viewMountFake, "umount": viewUmountFake,
	} {
		h.fake(t, name, body)
	}
	h.putView(t, layers)
	cmdline := "quiet devvm.base=" + base
	if len(layers) > 0 {
		cmdline += " " + layersParam(layers)
	}
	h.put(t, "proc/cmdline", cmdline+"\n")
	h.put(t, "sbin/init", "")
	d.write(t, filepath.Join(h.root, "dev/vda.tree"))
	return h
}

// putView makes the view that viewMountFake mounts: what an overlay of the
// layers' Nix files shows, and the options it has to be mounted with, the
// layers top first and an empty folder of the root's below them.
func (h *slimHarness) putView(t *testing.T, layers []fakeLayer) {
	t.Helper()
	m := filepath.Join(h.root, "usr/lib/devvm/mnt")
	options := "ro,lowerdir="
	var stack []disk
	for i, l := range layers {
		if nix := disk(l.files).under("meta/nix"); len(nix) > 0 {
			stack = append(stack, nix)
			options += fmt.Sprintf("%s/layer%d/meta/nix:", m, i+1)
		}
	}
	overlay(stack...).write(t, filepath.Join(h.dir, "view"))
	h.put(t, "../view.options", options+m+"/carry,redirect_dir=off,index=off,metacopy=off,xino=off")
}

// stamp is the stack's keys as the disk has them, with its newline.
func stamp(base string, layers []fakeLayer) string {
	for _, l := range layers {
		base += " " + l.key
	}
	return base + "\n"
}

// The stacks of the tests' moves: the old one, on oldBase with one layer,
// and the new one, on rootKey, and a base that no move is to.
const (
	oldBase   = "0ddba5e0ddba"
	thirdBase = "777777777777"
)

// nixLayer is a layer with Nix: its default profile, two paths that the
// VM's whiteouts hide and one that only its key names.
func nixLayer(key string) fakeLayer {
	return fakeLayer{key: key, at: 0, size: 3, files: map[string]string{
		"meta/nix/store/hidden":                        key,
		"meta/nix/store/default-9-link":                key, // named as a generation, but not one
		"meta/nix/store/only-" + key:                   "x",
		"meta/nix/var/nix/profiles/default":            "default-1-link",
		"meta/nix/var/nix/profiles/default-1-link/bin": key,
	}}
}

// aMove is a move to test: the disk that prepare left, the stack the VM
// moves to, and the disk that the move ends with.
type aMove struct {
	before disk
	old    []fakeLayer
	to     []fakeLayer
	after  disk
	says   string // a line of the shim's, or "" for none to check
}

// oldUpper is the system layer of the VM the tests move, and newUpper the
// one prepare started.
func oldUpper() disk {
	return disk{"var/lib/devvm/vm-id": "0123\n", "etc/mine": "the user's", "etc/gone": whiteoutMark, "srv/link": "-> /etc/mine", "srv/" + opaqueMark: "y"}
}

func newUpper() disk {
	return disk{"var/lib/devvm/vm-id": "0123\n", "var/lib/devvm/move/dpkg/status": "old packages"}
}

// in is d's files below dir.
func (d disk) in(dir string) disk {
	out := disk{}
	for p, body := range d {
		out[dir+"/"+p] = body
	}
	return out
}

// prepared is the disk of a VM whose move to a stack is prepared, and
// moved the one it ends with, each with no Docker data and no Nix.
func prepared(old, to []fakeLayer) disk {
	return disk{"system/stack": stamp(oldBase, old), "system.next/stack": stamp(rootKey, to), "home/user/file": "home", "carried/x": "kept"}.
		with(oldUpper().in("system/upper")).with(newUpper().in("system.next/upper"))
}

func moved(old, to []fakeLayer) disk {
	return disk{"system/stack": stamp(rootKey, to), "system.prev/stack": stamp(oldBase, old), "home/user/file": "home", "carried/x": "kept"}.
		with(newUpper().in("system/upper")).with(oldUpper().in("system.prev/upper"))
}

// nixMoves is every move between the forms /nix has: the old stack's, and
// the new one's.
func nixMoves() map[string]aMove {
	const profiles = "var/nix/profiles/"
	a, b, plain := nixLayer("aaaaaaaaaaaa"), nixLayer("bbbbbbbbbbbb"), fakeLayer{key: "cccccccccccc", at: 3, size: 1}
	// A layer with a store path of its own and no default profile.
	child := fakeLayer{key: "dddddddddddd", at: 3, size: 1, files: map[string]string{"meta/nix/store/child": "x"}}
	mine := disk{"store/mine/bin": "m", "store/mine/null": deviceMark, "var/nix/db/db.sqlite": "db", profiles + "per-user/me": "-> me-1-link"}
	defaults := disk{"default": "-> default-2-link", "default-1-link": "-> /nix/store/one", "default-2-link": "-> /nix/store/two"}
	// An overlay's upper folder, whose user deleted two paths of the
	// layer's and one of no layer's, and deleted and made again four
	// folders.
	upper := mine.with(defaults.in("var/nix/profiles")).with(disk{
		"store/hidden": whiteoutMark, "store/default-9-link": whiteoutMark, "store/gone": whiteoutMark, "store/" + opaqueMark: "y", "store/mine/" + opaqueMark: "y",
		"var/nix/" + opaqueMark: "y", profiles + opaqueMark: "y", profiles + "default-1-link": whiteoutMark,
	})
	// What's left of it where no layer is below it.
	clean := mine.with(disk{profiles + "default": "-> default-2-link", profiles + "default-2-link": "-> /nix/store/two"})
	// A plain /nix, with a folder of the user's that has the name of an
	// overlay's.
	own := mine.with(defaults.in("var/nix/profiles")).with(disk{"upper/odd": "x"})
	moves := map[string]aMove{}
	for from, f := range map[string]struct {
		old  []fakeLayer
		disk disk
	}{
		"no Nix":                 {nil, disk{}},
		"a store of its own":     {nil, own.in("nix")},
		"a Nix layer":            {[]fakeLayer{a}, upper.in("nix/upper").with(disk{"nix/work/work": "/"})},
		"a Nix layer and a hole": {[]fakeLayer{plain, a}, upper.in("nix/upper").with(disk{"nix/work/work/x": "x"})},
	} {
		overlaid := f.old != nil
		for to, layers := range map[string][]fakeLayer{"no layer": nil, "a layer without Nix": {plain}, "the Nix layer": {plain, a}, "a layer on the Nix layer": {child, a}, "another Nix layer": {b}} {
			m := aMove{before: prepared(f.old, layers).with(f.disk), old: f.old, to: layers, after: moved(f.old, layers)}
			hasNix := len(layers) > 0 && layers[len(layers)-1].key != plain.key
			switch {
			case len(f.disk) == 0:
			case !hasNix && overlaid:
				m.after = m.after.with(clean.in("nix"))
			case !hasNix:
				m.after = m.after.with(f.disk)
			case overlaid && to != "another Nix layer":
				// Its default profile stays, with what its user deleted of it.
				m.after = m.after.with(f.disk.with(disk{"nix/upper/store/hidden": "", "nix/upper/store/default-9-link": "", "nix/upper/store/" + opaqueMark: ""}))
			case overlaid:
				m.after = m.after.with(f.disk.with(disk{"nix/upper": ""})).with(upper.with(disk{
					"store/hidden": "", "store/default-9-link": "", "store/" + opaqueMark: "", "var/nix/" + opaqueMark: "", profiles + opaqueMark: "",
					profiles + "default": "", profiles + "default-1-link": "", profiles + "default-2-link": "",
				}).in("nix/upper")).with(disk{"system.prev/upper/nix/" + profiles + "default": "-> default-2-link", "system.prev/upper/nix/" + profiles + "default-2-link": "-> /nix/store/two"})
			default:
				// 0.2.1's, whose store becomes the upper folder.
				m.after = m.after.with(mine.with(disk{"upper/odd": "x"}).in("nix/upper")).with(defaults.in("system.prev/upper/nix/var/nix/profiles"))
			}
			moves[from+" to "+to] = m
		}
	}
	maps.Copy(moves, profileMoves())
	return moves
}

// profileMoves is the moves of a VM whose stack has a layer, adds, with a
// second generation of Nix's default profile above the Nix layer's, by
// what the VM's user did to the profile: it stays unless the new stack
// shows another layer's or lacks the generation it's on.
func profileMoves() map[string]aMove {
	const profiles = "var/nix/profiles/"
	nix := nixLayer("aaaaaaaaaaaa")
	adds := fakeLayer{key: "111111111111", at: 3, size: 1, files: map[string]string{
		"meta/nix/" + profiles + "default": "default-2-link", "meta/nix/" + profiles + "default-2-link/bin": "x",
	}}
	// A layer that deleted the default profile, one whose script collected
	// Nix's garbage, and one without Nix.
	deletes := fakeLayer{key: "333333333333", at: 4, size: 1, files: map[string]string{
		"meta/nix/" + profiles + "default": whiteoutMark, "meta/nix/" + profiles + "default-2-link": whiteoutMark,
	}}
	collects := fakeLayer{key: "222222222222", at: 4, size: 1, files: map[string]string{"meta/nix/" + profiles + "default-1-link": whiteoutMark}}
	plain := fakeLayer{key: "cccccccccccc", at: 4, size: 1}
	moves := map[string]aMove{}
	for name, c := range map[string]struct {
		to    []fakeLayer
		did   disk // below the profiles' folder, as is kept
		kept  disk
		aside disk
	}{
		"collected, then without its layer":    {[]fakeLayer{nix}, disk{"default-1-link": whiteoutMark}, disk{}, nil},
		"rolled back, then without its layer":  {[]fakeLayer{nix}, disk{"default": "-> default-2-link"}, disk{}, disk{"default": "-> default-2-link"}},
		"rolled back, then a layer that hides": {[]fakeLayer{collects, adds, nix}, disk{"default": "-> default-1-link"}, disk{}, disk{"default": "-> default-1-link"}},
		"rolled back, then a layer without Nix": {
			[]fakeLayer{plain, adds, nix},
			disk{"default": "-> default-1-link", "default-2-link": whiteoutMark},
			disk{"default": "-> default-1-link", "default-2-link": whiteoutMark},
			nil,
		},
		"added to, then without its layer": {
			[]fakeLayer{nix},
			disk{"default": "-> default-3-link", "default-3-link": "-> /nix/store/three"},
			disk{"default": "-> default-3-link", "default-3-link": "-> /nix/store/three"},
			nil,
		},
		"on a generation it deleted": {
			[]fakeLayer{nix}, disk{"default": "-> default-1-link", "default-1-link": whiteoutMark}, disk{}, disk{"default": "-> default-1-link"},
		},
		// A stop between the two's moves leaves one, which must follow.
		"rolled back from its own, then without its layer": {
			[]fakeLayer{nix},
			disk{"default": "-> default-2-link", "default-3-link": "-> /nix/store/three"},
			disk{},
			disk{"default": "-> default-2-link", "default-3-link": "-> /nix/store/three"},
		},
		"with a full path, then without its layer": {
			[]fakeLayer{nix}, disk{"default": "-> /nix/var/nix/profiles/default-2-link"}, disk{}, disk{"default": "-> /nix/var/nix/profiles/default-2-link"},
		},
		"of another form": {[]fakeLayer{nix}, disk{"default": "-> /srv/mine"}, disk{"default": "-> /srv/mine"}, nil},
		"deleted": {
			[]fakeLayer{plain, adds, nix},
			disk{"default": whiteoutMark, "default-2-link": whiteoutMark},
			disk{"default": whiteoutMark, "default-2-link": whiteoutMark},
			nil,
		},
		"on a generation that a layer deleted": {
			[]fakeLayer{deletes, adds, nix}, disk{"default": "-> default-2-link"}, disk{}, disk{"default": "-> default-2-link"},
		},
		"of its own, where a layer deleted the layers'": {
			[]fakeLayer{deletes, adds, nix},
			disk{"default": "-> default-3-link", "default-3-link": "-> /nix/store/three"},
			disk{"default": "-> default-3-link", "default-3-link": "-> /nix/store/three"},
			nil,
		},
		"beside another one": {
			[]fakeLayer{nix},
			disk{"default": "-> default-2-link", "default-tools": "-> default-tools-1-link", "default-tools-1-link": "-> /nix/store/tools"},
			disk{"default-tools": "-> default-tools-1-link", "default-tools-1-link": "-> /nix/store/tools"},
			disk{"default": "-> default-2-link"},
		},
	} {
		old := []fakeLayer{adds, nix}
		const at = "nix/upper/var/nix/profiles"
		rest := disk{at + "/per-user/me": "x", "nix/work/work/x": "x"}
		moves["a profile "+name] = aMove{
			before: prepared(old, c.to).with(rest).with(c.did.in(at)), old: old, to: c.to,
			after: moved(old, c.to).with(rest).with(c.kept.in(at)).with(c.aside.in("system.prev/upper/nix/var/nix/profiles")),
		}
	}
	return moves
}

// mergeUsr gives the harness's root Ubuntu's link from /sbin to /usr/sbin.
func mergeUsr(t *testing.T, h *slimHarness) {
	t.Helper()
	must(t, os.RemoveAll(filepath.Join(h.root, "sbin")))
	must(t, os.Symlink("usr/sbin", filepath.Join(h.root, "sbin")))
	h.put(t, "usr/sbin/init", "")
}

// overlay is what overlayfs shows of folders stacked top first: in each
// folder, a name is the topmost one's, and a folder is merged with those
// below it down to a whiteout, an opaque folder or anything else of that
// name. It builds the whole tree, where the shim looks up one path.
func overlay(stack ...disk) disk {
	names := map[string]bool{}
	for _, d := range stack {
		for p := range d {
			name, _, _ := strings.Cut(p, "/")
			names[name] = name != opaqueMark
		}
	}
	out := disk{}
	for name, real := range names {
		var folders []disk
		for _, d := range stack {
			body, leaf := d[name]
			below := d.under(name)
			if leaf && body != "/" {
				if len(folders) == 0 && body != whiteoutMark {
					out[name] = body
				}
				break
			}
			if !leaf && len(below) == 0 {
				continue
			}
			folders = append(folders, below)
			if below[opaqueMark] == "y" {
				break
			}
		}
		if !real || len(folders) == 0 {
			if !real {
				delete(out, name)
			}
			continue
		}
		merged := overlay(folders...)
		if len(merged) == 0 {
			out[name] = "/"
		}
		maps.Copy(out, merged.in(name))
	}
	return out
}

// manyMarks is n of a VM's marks over two layers, spread over as many
// folders as folders says. Most are whiteouts that hide something of a
// layer's, and these stay: a device that isn't a whiteout, a whiteout of
// what no layer shows, for want of it or as the top one deleted it, one
// below a link of a layer's, which overlayfs never follows, and with
// unread one that can't be read. It returns the VM's Nix files, the two
// layers', top first, and the VM's that stay.
func manyMarks(n, folders int, unread bool) (mine disk, layers []disk, stay disk) {
	mine, stay = disk{"store/mine": "m"}, disk{"store/mine": "m"}
	layers = []disk{{"store/any": "x"}, {"store/any": "x", "store/real/p": "x"}}
	for i := range n {
		p := fmt.Sprintf("store/d%d/p%d", i%folders, i)
		body, stays := whiteoutMark, i%8 < 4
		switch i % 8 {
		case 0: // no layer has it
		case 1:
			body = deviceMark
			layers[1][p] = "x"
		case 2:
			layers[0][p], layers[1][p] = whiteoutMark, "x"
		case 3:
			p = fmt.Sprintf("store/link%d/p", i)
			layers[0][filepath.Dir(p)] = "-> real"
		case 4:
			if unread {
				p, stays = p+"unread", true
			}
			layers[1][p] = "x"
		case 5: // a link that leads nowhere here, as most of Nix's do
			layers[1][p] = "-> /nix/store/none"
		default:
			layers[i%2][p] = "x"
		}
		mine[p] = body
		if stays {
			stay[p] = body
		}
	}
	return mine, layers, stay
}

// However many whiteouts the VM has, in one folder or in one each, and
// however many generations of Nix's default profile, the handover clears
// or moves the right ones. Hundreds more take a few more commands, not
// one each, unless one can't be read.
func TestShimHandoverManyMarks(t *testing.T) {
	for name, tc := range map[string]struct {
		folders int
		unread  bool
	}{"one folder": {1, false}, "a folder each": {1 << 20, false}, "some that stat fails for": {3, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			few := moveManyMarks(t, 16, tc.folders, tc.unread)
			if many := moveManyMarks(t, 600, tc.folders, tc.unread); many > few+12 && !tc.unread {
				t.Errorf("%d commands for 600 marks, and %d for 16", many, few)
			}
		})
	}
}

// moveManyMarks moves a VM with manyMarks's files, and as many generations
// of a default profile, which is set aside, every other one deleted. It
// checks what's left of them, and returns how many commands that took.
func moveManyMarks(t *testing.T, n, folders int, unread bool) int {
	t.Helper()
	const profiles = "var/nix/profiles"
	mine, below, stay := manyMarks(n, folders, unread)
	aside := disk{"default": "-> default-1-link"}
	for i := range n {
		g := fmt.Sprintf("default-%d-link", i+1)
		mine[profiles+"/"+g] = whiteoutMark
		if i%2 == 0 {
			aside[g] = "-> /nix/store/p"
		}
	}
	below[0][profiles+"/default"] = "x"
	var to []fakeLayer
	for i, files := range below {
		to = append(to, fakeLayer{key: fmt.Sprintf("%012x", 0xa0+i), at: 1 - i, size: 1, files: files.in("meta/nix")})
	}
	machine := newMachine(t, rootKey, to, false)
	must(t, os.WriteFile(filepath.Join(machine.dir, "stat.fails"), []byte("unread"), 0o600))
	d := prepared(nil, to).with(mine.with(aside.in(profiles)).in("nix/upper")).with(disk{"nix/work/work/x": "x"})
	after, out, booted, _ := machine.boot(t, slimBash(t), d)
	got := after.under("nix/upper")
	maps.DeleteFunc(got, func(_, body string) bool { return body == "/" })
	if !booted || got.String() != stay.String() {
		t.Fatalf("%d marks: booted %v, the VM's Nix files\n%s\nwant\n%s\n%s", n, booted, got, stay, out)
	}
	if got := after.under("system.prev/upper/nix/" + profiles); got.String() != aside.String() {
		t.Fatalf("%d marks: set aside\n%s\nwant\n%s", n, got, aside)
	}
	// From the mark on: before it, a whiteout here, a file, is asked for the
	// flags that a real one, a device, can't have.
	calls := machine.calls(t)
	return len(calls) - slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "mv ") })
}

// A whiteout's name is never taken for a pattern, though it matches a file
// in the shim's own folder, nor for an option or a line's end.
func TestShimHandoverWhiteoutNames(t *testing.T) {
	var to []fakeLayer
	for i := range 4 {
		to = append(to, fakeLayer{key: fmt.Sprintf("%012x", 0xa0+i), at: 3 - i, size: 1, files: map[string]string{"meta/nix/store/any": "x"}})
	}
	before, after := prepared(nil, to), moved(nil, to).with(disk{"nix/upper/store/mine": "m", "nix/work/work/x": "x"})
	for i, name := range []string{"[s]lim", "sl?m", "*", "plain", "-rf", "a\nb", "\n", "a b ", "%n\\0", "2000 0 0"} {
		// One below the name, so it's on the way to it, and one named so.
		for _, p := range []string{name + "/x", "in/" + name} {
			to[i%4].files["meta/nix/store/"+p] = "x"
			before["nix/upper/store/"+p] = whiteoutMark
		}
	}
	before = before.with(disk{"nix/upper/store/mine": "m", "nix/work/work/x": "x"})
	shimCase(t, "names", func(t *testing.T) *slimHarness { return handoverHarness(t, before, rootKey, to) }, func(t *testing.T, h *slimHarness, out string, ok bool) {
		got := readDisk(t, filepath.Join(h.root, stackDisk)).moving()
		maps.DeleteFunc(got, func(p, body string) bool { return body == "/" && strings.HasPrefix(p, "nix/upper/store/") })
		if want := after.moving(); !ok || got.String() != want.String() {
			t.Errorf("ok %v, the disk\n%s\nwant\n%s\n%s", ok, got, want, out)
		}
	})
}

// Whiteouts of whole folders at the top of /nix go, also at a boot that
// finishes a handover whose profile is already set aside, so nothing was
// looked up before them. A profile behind a link in the VM's own files
// isn't one of its own: it leads nowhere, but the marks above it stay, and
// where a new layer's profile takes the place of the VM's own, it isn't
// moved.
func TestShimHandoverNixTop(t *testing.T) {
	const profiles = "var/nix/profiles"
	nix, old := []fakeLayer{nixLayer("aaaaaaaaaaaa")}, []fakeLayer{nixLayer("bbbbbbbbbbbb")}
	work := disk{"nix/work/work/x": "x"}
	aside := disk{"system.prev/upper/nix/" + profiles + "/default": "-> default-3-link"}
	link := disk{"nix/upper/var/" + opaqueMark: "y", "nix/upper/var/nix": "-> ../../../elsewhere", "elsewhere/profiles/default": "-> default-9-link"}
	for name, tc := range map[string]struct{ before, after disk }{
		"deleted": {prepared(nix, nix).with(disk{"nix/upper/store": whiteoutMark, "nix/upper/var": whiteoutMark}), moved(nix, nix)},
		"deleted, a later boot": {
			moved(old, nix).with(aside).with(disk{"system.handover": stamp(rootKey, nix), "nix/upper/store": whiteoutMark, "nix/upper/var/mine": "x"}),
			moved(old, nix).with(aside).with(disk{"nix/upper/var/mine": "x"}),
		},
		"a profile behind a link":                  {prepared(nix, nix).with(link), moved(nix, nix).with(link)},
		"a profile behind a link, another layer's": {prepared(old, nix).with(link), moved(old, nix).with(link).with(disk{"nix/upper/var/" + opaqueMark: ""})},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness { return handoverHarness(t, tc.before.with(work), rootKey, nix) }, func(t *testing.T, h *slimHarness, out string, ok bool) {
			got, want := readDisk(t, filepath.Join(h.root, stackDisk)).moving(), tc.after.with(work).moving()
			if !ok || !hasCall(h.calls(t), "chroot") || got.String() != want.String() {
				t.Errorf("ok %v, the disk\n%s\nwant\n%s\n%s", ok, got, want, out)
			}
		})
	}
}

// leads is whether the generation on is there among Nix's profiles in view.
func leads(view disk, on string) bool {
	_, link := view["var/nix/profiles/"+on]
	return link || len(view.under("var/nix/profiles/"+on)) > 0
}

// hidingLayers is a layer for each way to hide the path to Nix's default
// profile, at each of its folders and at the profile itself.
func hidingLayers() map[string]disk {
	const profiles = "var/nix/profiles"
	own := disk{profiles + "/default": "default-5-link", profiles + "/default-5-link/bin": "x"}
	marks := map[string]disk{
		"a whiteout, default": {profiles + "/default": whiteoutMark},
		"another mark":        {profiles + "/" + opaqueMark: "x"}, // one that hides nothing
	}
	for _, dir := range []string{"var", "var/nix", profiles} {
		marks["a whiteout, "+dir] = disk{dir: whiteoutMark}
		marks["a file, "+dir] = disk{dir: "a file"}
		// A link to a folder of the layer's, which overlayfs never follows.
		marks["a link, "+dir] = disk{dir: "-> other", filepath.Join(filepath.Dir(dir), "other/x"): "x"}
		marks["opaque, "+dir] = disk{dir + "/" + opaqueMark: "y"}
		marks["opaque with a profile, "+dir] = own.with(disk{dir + "/" + opaqueMark: "y"})
	}
	return marks
}

// Nix's default profile of the VM's own, in each state it can be in, is
// set aside when it leads nowhere in what the VM would see, or when the
// layers show one from a layer that's new to the VM, and stays otherwise,
// whatever one of the layers hides of the path to it, and at whichever
// place in the stack. What the VM sees after the move never has a profile
// that leads nowhere.
func TestShimHandoverHiddenProfile(t *testing.T) {
	const profiles = "var/nix/profiles"
	vms := map[string]disk{
		"none":                     {},
		"on the lower layer's":     {"default": "-> default-1-link"},
		"on the upper layer's":     {"default": "-> default-2-link"},
		"on its own":               {"default": "-> default-3-link", "default-3-link": "-> /nix/store/three"},
		"deleted":                  {"default": whiteoutMark},
		"in an opaque folder":      {"default": "-> default-1-link", opaqueMark: "y"},
		"its own, the rest hidden": {"default": "-> default-3-link", "default-3-link": "-> /nix/store/three", opaqueMark: "y"},
	}
	for name, mark := range hidingLayers() {
		for place := range 3 {
			t.Run(fmt.Sprintf("%s, in layer %d", name, place+1), func(t *testing.T) {
				t.Parallel()
				nix := map[string]disk{
					"aaaaaaaaaaaa": {profiles + "/default": "default-1-link", profiles + "/default-1-link/bin": "x"},
					"111111111111": {profiles + "/default": "default-2-link", profiles + "/default-2-link/bin": "x"},
					"444444444444": mark,
				}
				order := slices.Insert([]string{"111111111111", "aaaaaaaaaaaa"}, place, "444444444444")
				var to []fakeLayer
				var below []disk
				for i, key := range order {
					files := map[string]string{}
					for p, body := range nix[key] {
						files["meta/nix/"+p] = body
					}
					to, below = append(to, fakeLayer{key: key, at: len(order) - 1 - i, size: 1, files: files}), append(below, nix[key])
				}
				machine := newMachine(t, rootKey, to, false)
				for vm, profile := range vms {
					checkHiddenProfile(t, machine, vm, profile, to, to, below)
					checkHiddenProfile(t, machine, vm, profile, []fakeLayer{{key: "999999999999"}}, to, below)
				}
			})
		}
	}
}

// checkHiddenProfile moves a VM whose default profile's folder holds
// profile from old to to, whose Nix files are below, top first, and
// checks where the profile is and what the VM then sees.
func checkHiddenProfile(t *testing.T, machine *aMachine, vm string, profile disk, old, to []fakeLayer, below []disk) {
	t.Helper()
	const profiles = "var/nix/profiles"
	known := old[0].key == to[0].key
	rest := disk{profiles + "/per-user/me": "x"}
	upper := rest.with(profile.in(profiles))
	d := prepared(old, to).with(upper.in("nix/upper")).with(disk{"nix/work/work/x": "x"})
	after, out, booted, _ := machine.boot(t, slimBash(t), d)

	on, has := strings.CutPrefix(profile["default"], "-> ")
	nowhere := has && !leads(overlay(append([]disk{upper}, below...)...), on)
	_, shown := overlay(below...)[profiles+"/default"]
	want, kept := upper, disk{}
	if nowhere || shown && !known {
		want, kept = rest, profile.with(disk{opaqueMark: ""})
		maps.DeleteFunc(kept, func(_, body string) bool { return body == whiteoutMark })
	}
	if got := after.under("nix/upper"); !booted || got.String() != want.String() {
		t.Errorf("%s, the stack known %v: booted %v, the VM's Nix files\n%s\nwant\n%s\n%s", vm, known, booted, got, want, out)
	}
	if got := after.under("system.prev/upper/nix/" + profiles); got.String() != kept.String() {
		t.Errorf("%s, the stack known %v: set aside\n%s\nwant\n%s", vm, known, got, kept)
	}
	view := overlay(append([]disk{after.under("nix/upper")}, below...)...)
	if on, has := view[profiles+"/default"]; has && !leads(view, strings.TrimPrefix(on, "-> ")) {
		t.Errorf("%s, the stack known %v: the VM's default profile leads nowhere:\n%s", vm, known, view)
	}
}

// rootProfile matches the files of root's Nix profile below /nix: its two
// links, default and per-user/root/profile, and their generations.
var rootProfile = regexp.MustCompile(`^var/nix/profiles/(default|per-user/root/profile)(-[0-9]+-link)?$`)

// installerLayer is a Nix layer as Nix's installer lays its profile out:
// default leads to root's own, whose two generations are the installer's,
// with the store path that each leads to.
func installerLayer(key string, at int) fakeLayer {
	const p = "meta/nix/var/nix/profiles/"
	return fakeLayer{key: key, at: at, size: 1, files: map[string]string{
		p + "default": "-> /nix/var/nix/profiles/per-user/root/profile", p + "per-user/root/profile": "-> profile-2-link",
		p + "per-user/root/profile-1-link": "-> /nix/store/" + key + "-1", p + "per-user/root/profile-2-link": "-> /nix/store/" + key + "-2",
		"meta/nix/store/" + key + "-1/bin/nix": "x", "meta/nix/store/" + key + "-2/bin/nix": "x",
	}}
}

// rootVMs is what a VM's own Nix files hold of root's profile, below the
// profiles' folder, after what its user ran on a layer of the installer's,
// as a real Nix 2.35.5 left it.
func rootVMs() map[string]disk {
	mine, channels := "-> /nix/store/mine", disk{"per-user/root/channels": "-> channels-1-link", "per-user/root/channels-1-link": "-> /nix/store/channels"}
	return map[string]disk{
		"nothing":                      {},
		"nix-env -i":                   {"per-user/root/profile": "-> profile-3-link", "per-user/root/profile-3-link": mine},
		"nix-env -p default -i":        {"default": "-> default-1-link", "default-1-link": mine},
		"both":                         {"default": "-> default-1-link", "default-1-link": mine, "per-user/root/profile": "-> profile-3-link", "per-user/root/profile-3-link": mine},
		"a rollback":                   {"per-user/root/profile": "-> profile-1-link"},
		"a collection":                 {"per-user/root/profile-1-link": whiteoutMark},
		"an install and a collection":  {"per-user/root/profile": "-> profile-3-link", "per-user/root/profile-3-link": mine, "per-user/root/profile-1-link": whiteoutMark, "per-user/root/profile-2-link": whiteoutMark},
		"default deleted":              {"default": whiteoutMark, "per-user/root/profile": "-> profile-3-link", "per-user/root/profile-3-link": mine},
		"default deleted alone":        {"default": whiteoutMark, "per-user/root/profile-1-link": whiteoutMark},
		"nix upgrade-nix":              {"default": "-> default-1-link", "default-1-link": "-> /nix/store/newer"},
		"nix upgrade-nix, rolled back": {"default": "-> default-1-link", "default-1-link": "-> /nix/store/newer", "per-user/root/profile": "-> profile-1-link"},
		"channels":                     channels,
		"an install and channels":      channels.with(disk{"per-user/root/profile": "-> profile-3-link", "per-user/root/profile-3-link": mine}),
		"on its layer's generation":    {"per-user/root/profile": "-> profile-3-link"},
	}
}

// lostDefault is whether default, followed through view's files of root's
// profile, leads to one that view lacks, or round in a ring. A link that
// leads anywhere else leads somewhere.
func lostDefault(view disk) bool {
	at := "var/nix/profiles/default"
	if _, ok := view[at]; !ok {
		return false
	}
	for range 40 {
		to, link := strings.CutPrefix(view[at], "-> ")
		if !link {
			return false
		}
		switch {
		case strings.HasPrefix(to, "/nix/"):
			at = strings.TrimPrefix(to, "/nix/")
		case strings.HasPrefix(to, "/"):
			return false
		default:
			at = filepath.Dir(at) + "/" + to
		}
		if !rootProfile.MatchString(at) {
			return false
		}
		if _, ok := view[at]; !ok {
			return len(view.under(at)) == 0
		}
	}
	return true
}

// rootMove is the move of a VM whose own Nix files have vm below the
// profiles' folder, from old to to, and the disk it ends with, by the rule
// design.md states: root's profile is set aside, every file of it in both
// places, when the VM has a link of its own and default would lead nowhere,
// or when a layer new to it shows a link, and stays otherwise. On old with
// no layer, its plain /nix also has the old stack's files, plain's.
func rootMove(vm disk, old, to []fakeLayer, plain fakeLayer) aMove {
	const profiles = "var/nix/profiles"
	links := []string{profiles + "/default", profiles + "/per-user/root/profile"}
	upper := disk{profiles + "/per-user/me": "-> me-1-link"}.with(vm.in(profiles))
	keys := map[string]bool{}
	for _, l := range old {
		keys[l.key] = true
	}
	var below []disk
	newShows := false
	for _, l := range to {
		nix := disk(l.files).under("meta/nix")
		if len(nix) == 0 {
			continue
		}
		below = append(below, nix)
		for _, link := range links {
			// The layer that shows it is the topmost with it that nothing above hides.
			_, shown := overlay(below...)[link]
			_, above := overlay(below[:len(below)-1]...)[link]
			newShows = newShows || shown && !above && !keys[l.key]
		}
	}
	m := aMove{old: old, to: to, after: moved(old, to)}
	if old == nil {
		upper = disk(plain.files).under("meta/nix").with(upper)
		m.before = prepared(old, to).with(upper.in("nix"))
	} else {
		m.before = prepared(old, to).with(upper.in("nix/upper")).with(disk{"nix/work/work/x": "x"})
	}
	// mine is whether the VM has a link of root's profile, and own whether it
	// has a link or its deletion, which keeps what the user deleted of it.
	mine, own := false, false
	for _, link := range links {
		_, there := upper[link]
		mine, own = mine || strings.HasPrefix(upper[link], "-> "), own || there
	}
	if len(below) == 0 {
		// No layer has Nix: every mark goes, and the profile stays.
		kept := maps.Clone(upper)
		maps.DeleteFunc(kept, func(_, body string) bool { return body == whiteoutMark })
		m.after = m.after.with(emptied(kept, upper, profiles+"/per-user/root").in("nix"))
		return m
	}
	after, aside := maps.Clone(upper), disk{}
	if mine && lostDefault(overlay(append([]disk{upper}, below...)...)) || newShows {
		for p, body := range upper {
			if rootProfile.MatchString(p) {
				delete(after, p)
				if body != whiteoutMark {
					aside[p] = body
				}
			}
		}
		own = false
	}
	shows := overlay(below...)
	for p, body := range after {
		if _, shown := shows[p]; body == whiteoutMark && shown && (!own || !rootProfile.MatchString(p)) {
			delete(after, p)
		}
	}
	m.after = m.after.with(emptied(after, upper, profiles+"/per-user/root").in("nix/upper")).with(aside.in("system.prev/upper/nix"))
	if old != nil {
		m.after["nix/work/work/x"] = "x"
	}
	return m
}

// emptied is d, with dir as an empty folder when everything that was below
// it, in was, is gone.
func emptied(d, was disk, dir string) disk {
	if len(d.under(dir)) == 0 && len(was.under(dir)) > 0 {
		d = d.with(disk{dir: "/"})
	}
	return d
}

// rootStacks is the moves between stacks that rootMove covers: the same
// Nix layer, a newer one, a layer with root's install on it that goes or
// comes, no layer with Nix, and 0.2.1's plain /nix to a Nix layer.
func rootStacks() map[string][2][]fakeLayer {
	a, b := installerLayer("aaaaaaaaaaaa", 0), installerLayer("bbbbbbbbbbbb", 0)
	c := fakeLayer{key: "cccccccccccc", at: 1, size: 1, files: map[string]string{
		"meta/nix/var/nix/profiles/per-user/root/profile": "-> profile-3-link", "meta/nix/var/nix/profiles/per-user/root/profile-3-link": "-> /nix/store/child",
		"meta/nix/store/child/bin/nix": "x",
	}}
	none := fakeLayer{key: "dddddddddddd", at: 0, size: 1}
	return map[string][2][]fakeLayer{
		"the same layer":       {{a}, {a}},
		"a newer layer":        {{a}, {b}},
		"its child layer gone": {{c, a}, {a}},
		"a child layer added":  {{a}, {c, a}},
		"no Nix":               {{a}, {none}},
		"0.2.1's plain /nix":   {nil, {a}},
	}
}

// Root's Nix profile, in each layout a real Nix leaves it in, is set aside,
// every file of it in both of its places, or stays, as rootMove says, over
// each kind of move, and what the VM then sees never has a default that
// leads nowhere.
func TestShimHandoverRootProfile(t *testing.T) {
	a := installerLayer("aaaaaaaaaaaa", 0)
	for stack, layers := range rootStacks() {
		t.Run(stack, func(t *testing.T) {
			t.Parallel()
			machine := newMachine(t, rootKey, layers[1], false)
			var below []disk
			for _, l := range layers[1] {
				below = append(below, disk(l.files).under("meta/nix"))
			}
			for name, vm := range rootVMs() {
				m := rootMove(vm, layers[0], layers[1], a)
				after, out, booted, _ := machine.boot(t, slimBash(t), m.before)
				if got, want := after.moving(), m.after.moving(); !booted || got.String() != want.String() {
					t.Errorf("%s: booted %v, the disk\n%s\nwant\n%s\n%s", name, booted, got, want, out)
				}
				if own := after.under("nix/upper"); len(own) > 0 && lostDefault(overlay(append([]disk{own}, below...)...)) {
					t.Errorf("%s: the VM's default profile leads nowhere", name)
				}
			}
		})
	}
}

// emptyDocker is the Docker and containerd data of a VM that holds
// nothing of its user's, as each daemon leaves it, dockerd's own containerd
// and a build's cache in the older image store included.
func emptyDocker() disk {
	return disk{
		"docker/containerd/daemon/io.containerd.content.v1.content/blobs/sha256": "/", "docker/containerd/daemon/io.containerd.metadata.v1.bolt/meta.db": "db",
		"docker/buildkit/content/blobs/sha256/0123": "cache",
		"docker/image/overlay2/repositories.json":   `{"Repositories":{}}`, "docker/containers": "/", "docker/volumes/metadata.db": "db",
		"docker/volumes/backingFsBlockDev": deviceMark, "docker/image/identity-cache.db": "db", "docker/network/files/local-kv.db": "db",
		"docker/swarm": "/", "docker/plugins/tmp": "/", "docker/plugins/storage": "/", "docker/image/overlay2/imagedb/content/sha256": "/",
		"containerd/io.containerd.content.v1.content/blobs/sha256": "/", "containerd/io.containerd.metadata.v1.bolt/meta.db": "db",
	}
}

// dockerMoves is every move of a VM's Docker data: what it holds, whether
// prepare asked for the new layers' and whether they have any.
func dockerMoves() map[string]aMove {
	const notPlaced = "Docker's data on the VM's disk isn't empty"
	seed := fakeLayer{key: "dddddddddddd", at: 0, size: 2, files: map[string]string{
		"meta/seed/docker/image/db": "new", "meta/seed/docker/.hidden": "x", "meta/seed/containerd/c/f": "ctr",
	}}
	bare := fakeLayer{key: "eeeeeeeeeeee", at: 2, size: 1}
	asked := disk{"system.next/upper/var/lib/devvm/move/seed": "x"}
	moves := map[string]aMove{}
	add := func(name string, data, mark disk, to []fakeLayer, placed bool, says string) {
		m := aMove{before: prepared(nil, to).with(data).with(mark), to: to, after: moved(nil, to), says: says}
		if mark != nil {
			m.after["system/upper/var/lib/devvm/move/seed"] = "x"
		}
		if placed {
			m.after = m.after.with(disk{"docker/image/db": "new", "docker/.hidden": "x", "containerd/c/f": "ctr"}).
				with(data.under("docker").in("docker.old")).with(data.under("containerd").in("containerd.old"))
			for _, d := range []string{"docker.old", "containerd.old"} {
				if len(m.after.under(d)) == 0 {
					m.after[d] = "/"
				}
			}
		} else {
			m.after = m.after.with(data)
		}
		moves[name] = m
	}
	to := []fakeLayer{bare, seed}
	add("not asked for", emptyDocker(), nil, to, false, "")
	add("nothing held", emptyDocker(), asked, to, true, "")
	add("no data at all", nil, asked, to, true, "")
	add("no seed in the stack", emptyDocker(), asked, []fakeLayer{bare}, false, "")
	add("a volume", emptyDocker().with(disk{"docker/volumes/data/_data/x": "x"}), asked, to, false, notPlaced)
	return moves
}

// Whatever Docker's data holds of the user's, or may hold, the VM keeps
// it, and the new layers' isn't put there: anything in it, a link in the
// place of any folder it's read by, and a folder that chattr keeps where
// it is.
func TestShimHandoverDockerInUse(t *testing.T) {
	m := dockerMoves()["nothing held"]
	const (
		content = "containerd/io.containerd.content.v1.content"
		own     = "docker/containerd/daemon/io.containerd.content.v1.content"
	)
	type held struct {
		files  disk
		pinned string
	}
	cases := map[string]held{
		"an image":          {files: disk{"docker/image/overlay2/repositories.json": `{"Repositories":{"redis":{}}}`}},
		"an image, no name": {files: disk{"docker/image/overlay2/imagedb/content/sha256/0123": "{}"}},
		"a container":       {files: disk{"docker/containers/0123/config.v2.json": "{}"}},
		"a swarm":           {files: disk{"docker/swarm/docker-state.json": "{}"}},
		"a plugin":          {files: disk{"docker/plugins/" + strings.Repeat("a", 64) + "/config.json": "{}"}},
		"a volume":          {files: disk{"docker/volumes/data/_data": "/"}},
		"containerd's blob": {files: disk{content + "/blobs/sha256/0123": "b"}},
		"dockerd's own":     {files: disk{own + "/blobs/sha256/0123": "b"}},
		"docker, fixed":     {pinned: "docker"},
		"containerd, fixed": {pinned: "containerd"},
	}
	for _, dir := range []string{
		"docker", "docker/image", "docker/containers", "docker/volumes", "docker/swarm", "docker/plugins", "docker/image/overlay2", "docker/image/overlay2/imagedb",
		"docker/image/overlay2/imagedb/content", "docker/image/overlay2/imagedb/content/sha256", "containerd", content, content + "/blobs", content + "/blobs/sha256",
		"docker/containerd", "docker/containerd/daemon", own, own + "/blobs", own + "/blobs/sha256",
	} {
		cases["a link for "+dir] = held{files: disk{dir: "-> /mnt/big"}}
	}
	for name, tc := range cases {
		data := emptyDocker()
		for p, body := range tc.files {
			data = data.with(disk{p: ""}).with(disk{p: body})
		}
		before := m.before.with(disk{"docker": "", "containerd": ""}).with(data)
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, before, rootKey, m.to)
			h.pin(t, tc.pinned)
			return h
		}, func(t *testing.T, h *slimHarness, out string, ok bool) {
			after := readDisk(t, filepath.Join(h.root, stackDisk))
			for _, dir := range []string{"docker", "containerd"} {
				got, want := after.under(dir), data.under(dir)
				if got.String() != want.String() || after[dir] != data[dir] || len(after.under(dir+".old")) > 0 {
					t.Errorf("%s holds %q\n%s\nwant %q\n%s", dir, after[dir], got, data[dir], want)
				}
			}
			if !strings.Contains(out, "Docker's data on the VM's disk isn't empty") || hasCall(h.calls(t), "tar ") || after["system.handover"] != "" {
				t.Errorf("ok %v, want the VM's data kept, with no copy made:\n%s", ok, out)
			}
		})
	}
}

// pin makes the paths on the VM's disk immutable, for lsattr.
func (h *slimHarness) pin(t *testing.T, paths ...string) {
	t.Helper()
	var b strings.Builder
	for _, p := range paths {
		if p != "" {
			b.WriteString(filepath.Join(h.root, stackDisk, p) + "\n")
		}
	}
	h.put(t, "../pinned", b.String())
}

// Wherever a boot that hands a VM over stops, and however many of them
// do, one after another, the VM's old system is whole, its next boot on
// the new stack ends with the same disk as one that never stopped, and a
// boot on the old stack, or on a third, either finds the move not begun
// and the disk as it was or is refused and changes nothing. The stops
// aren't picked: a boot's are all the disks there are before each of its
// commands, and the boots after each of them give more, until there are
// no new ones.
func TestShimHandoverStops(t *testing.T) {
	// Each subtest is a stop unit of its own.
	stopCase(t)
	moves := nixMoves()
	for name, m := range dockerMoves() {
		moves["Docker, "+name] = m
	}
	vms, stacks, a := rootVMs(), rootStacks(), installerLayer("aaaaaaaaaaaa", 0)
	for _, c := range [][2]string{{"both", "a newer layer"}, {"on its layer's generation", "its child layer gone"}, {"both", "0.2.1's plain /nix"}} {
		moves["root's profile, "+c[0]+", "+c[1]] = rootMove(vms[c[0]], stacks[c[1]][0], stacks[c[1]][1], a)
	}
	for name, m := range moves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stopCase(t).whole(t)
			bash := slimBash(t)
			machine := newMachine(t, rootKey, m.to, true)
			others := map[string]*aMachine{
				stamp(oldBase, m.old):  newMachine(t, oldBase, m.old, false),
				stamp(thirdBase, m.to): newMachine(t, thirdBase, m.to, false),
			}
			seen := map[string]bool{m.before.String(): true}
			for todo := []disk{m.before}; len(todo) > 0; todo = todo[1:] {
				d := todo[0]
				checkOldSystem(t, d)
				after, out, booted, stops := machine.boot(t, bash, d)
				if got, want := after.moving().String(), m.after.moving().String(); !booted || got != want {
					t.Fatalf("from the disk\n%s\nbooted %v, the disk\n%s\nwant\n%s\n%s", d, booted, got, want, out)
				}
				_, marked := d["system.handover"]
				_, next := d["system.next/stack"]
				if unfinished := marked || next; strings.Contains(out, "devvm-shim: handover begun\n") != unfinished || !strings.Contains(out, "devvm-shim: handover done\n") ||
					unfinished && !strings.Contains(out, m.says) {
					t.Errorf("the boot didn't say what it did of the handover, or not %q:\n%s", m.says, out)
				}
				for _, s := range stops {
					if k := s.String(); !seen[k] {
						seen[k] = true
						todo = append(todo, s)
					}
				}
				for stack, other := range others {
					checkOtherStack(t, bash, d, m, stack, other)
				}
			}
			if len(seen) < 4 {
				t.Errorf("only %d disks, want a stop before each step", len(seen))
			}
			t.Logf("%d disks", len(seen))
		})
	}
}

// What each step of a handover wrote is on the disk before the next one
// relies on it, so a power cut leaves a disk that a stop would: the mark's
// bytes before its name, the mark before the old system moves, both
// renames before any data does, the copies before their mark and it
// before they're put in place, and everything before the mark goes.
func TestShimHandoverSyncs(t *testing.T) {
	want := []string{
		"rm -rf system.handover.new", "sync system.handover.new", "mv system.handover.new system.handover", "sync",
		"mv -T system system.prev", "mv -T system.next system", "sync",
		"rm -rf docker.seed.tmp containerd.seed.tmp", "tar docker.seed.tmp", "tar containerd.seed.tmp", "sync", "sync seed.copied",
		"mv -T docker docker.old", "mv -T docker.seed.tmp docker", "mv -T containerd containerd.old", "mv -T containerd.seed.tmp containerd", "sync",
		"rm -f seed.copied", "sync", "rm -f system.handover", "sync",
	}
	m := dockerMoves()["nothing held"]
	for _, bash := range bashes(t) {
		machine := newMachine(t, rootKey, m.to, true)
		_, out, _, _ := machine.boot(t, bash, m.before)
		var got []string
		for _, c := range machine.calls(t) {
			c = strings.TrimSpace(strings.ReplaceAll(c, filepath.Join(machine.root, stackDisk)+"/", ""))
			if rest, ok := strings.CutPrefix(c, "tar -x -C "); ok {
				to, _, _ := strings.Cut(rest, " ")
				c = "tar " + to
			}
			switch name, _, _ := strings.Cut(c, " "); name {
			case "rm", "mv", "sync", "tar":
				if !strings.HasPrefix(c, "tar -c ") {
					got = append(got, c)
				}
			}
		}
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("with %s, the steps\n%s\nwant first\n%s\n%s", bash, strings.Join(got, "\n"), strings.Join(want, "\n"), out)
		}
	}
}

// checkOldSystem checks that the VM's old system is whole on d, in one of
// its two places, with nothing added to it but Nix's default profile.
func checkOldSystem(t *testing.T, d disk) {
	t.Helper()
	for _, at := range []string{"system", "system.prev"} {
		upper := d.under(at + "/upper")
		maps.DeleteFunc(upper, func(p, _ string) bool { return strings.HasPrefix(p, "nix") })
		if upper.String() == oldUpper().String() && strings.HasPrefix(d[at+"/stack"], oldBase) {
			return
		}
	}
	t.Errorf("the old system isn't whole on the disk\n%s", d)
}

// checkOtherStack boots d on a stack the VM isn't moving to. Before the
// move begins, the old stack's boot runs the old system and keeps what's
// prepared. After it, each is refused, names the stack the VM's on or
// moves to, and leaves the disk as it was.
func checkOtherStack(t *testing.T, bash string, d disk, m aMove, base string, other *aMachine) {
	t.Helper()
	after, out, booted, _ := other.boot(t, bash, d)
	_, begun := d["system.handover"]
	want, to := "", strings.TrimSpace(stamp(rootKey, m.to))
	switch {
	case begun:
		want = "devvm-shim: slim_vm_handover_begun " + to + ": "
	case d["system/stack"] != base:
		want = "devvm-shim: slim_vm_stack_changed " + strings.TrimSpace(d["system/stack"]) + ": "
	}
	if booted != (want == "") || !strings.Contains(out, want) || strings.Contains(out, "devvm-shim: handover") {
		t.Errorf("on %s, booted %v, want a refusal with %q, from the disk\n%s\n%s", base, booted, want, d, out)
	}
	if got := after.moving().String(); got != d.moving().String() {
		t.Errorf("a boot on %s changed the disk\n%s\nto\n%s\n%s", base, d, got, out)
	}
}

// shimCase is runShim as a test of its own, beside the others.
func shimCase(t *testing.T, name string, setup func(t *testing.T) *slimHarness, check func(t *testing.T, h *slimHarness, out string, ok bool)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		runShim(t, func() *slimHarness { return setup(t) }, func(h *slimHarness, out string, ok bool) { check(t, h, out, ok) })
	})
}

// What stops a move before it begins leaves the disk as it was, so the VM
// goes back to its old stack: a system that prepare didn't finish or
// another VM's, anything where a step would put something, a full disk, a
// disk that can't keep the mark, a layers disk that's gone, and modules or
// a root that the new stack can't boot with. A link is never taken for
// what it names.
func TestShimHandoverNotBegun(t *testing.T) {
	to := []fakeLayer{nixLayer("aaaaaaaaaaaa")}
	whole := prepared(nil, to)
	const profiles = "system/upper/nix/var/nix/profiles"
	for name, tc := range map[string]struct {
		disk   disk
		change func(t *testing.T, h *slimHarness)
		says   string
	}{
		"no VM's ID":        {disk: whole.with(disk{"system.next/upper/var/lib/devvm/vm-id": ""}), says: "isn't whole"},
		"a link for the ID": {disk: whole.with(disk{"system.next/upper/var/lib/devvm/vm-id": "-> /etc/x"}), says: "isn't whole"},
		"an empty ID":       {disk: whole.with(disk{"system.next/upper/var/lib/devvm/vm-id": "\n"}), says: "isn't whole"},
		"another VM's ID":   {disk: whole.with(disk{"system.next/upper/var/lib/devvm/vm-id": "4567\n"}), says: "another VM's ID"},
		"no upper folder":   {disk: whole.with(disk{"system.next/upper": ""}), says: "isn't whole"},
		"a link, old upper": {
			disk: whole.with(disk{"system/upper": ""}).with(disk{"system/upper": "-> ../elsewhere"}).with(oldUpper().in("elsewhere")),
			says: "the VM's old system isn't whole",
		},
		"a link, old var": {
			disk: whole.with(disk{"system/upper/var": ""}).with(disk{"system/upper/var": "-> ../../elsewhere", "elsewhere/lib/devvm/vm-id": "0123\n"}),
			says: "the VM's old system isn't whole",
		},
		"a layer that hides init": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vde.at0.tree/root/sbin/init", whiteoutMark)
		}, says: "the new stack has no /sbin/init"},
		"a layer that hides its folder": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vde.at0.tree/root/sbin/"+opaqueMark, "y")
		}, says: "the new stack has no /sbin/init"},
		"a layer that hides it behind the link": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			mergeUsr(t, h)
			h.put(t, "dev/vde.at0.tree/root/usr/sbin/init", whiteoutMark)
		}, says: "the new stack has no /sbin/init"},
		"a layer that deleted sbin": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			mergeUsr(t, h)
			h.put(t, "dev/vde.at0.tree/root/sbin", whiteoutMark)
		}, says: "the new stack has no /sbin/init, as a layer deleted /sbin"},
		"the system's marks, unread": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.put(t, "../marks.fails", "/sbin")
		}, says: "can't read overlayfs's marks in the new stack"},
		"the layers' Nix marks, unread": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.put(t, "../marks.fails", "/layer1/meta/nix/")
		}, says: "can't read overlayfs's marks in the layers' Nix files"},
		"the VM's Nix marks, unread": {
			disk: whole.with(disk{"nix/upper/var/nix/profiles/default": "-> default-1-link", "nix/work/work/x": "x"}),
			change: func(t *testing.T, h *slimHarness) {
				h.put(t, "../marks.fails", "/disk/nix/upper/")
			},
			says: "can't read overlayfs's marks in the layers' Nix files",
		},
		"a link, nix":           {disk: whole.with(disk{"nix": "-> home", "home/upper/store/x": "x"}), says: "nix isn't a folder"},
		"a profile there":       {disk: whole.with(disk{profiles + "/default": "x"}), says: "/nix/var/nix/profiles of the VM's old system holds something in the way"},
		"a generation there":    {disk: whole.with(disk{profiles + "/default-7-link": "-> x"}), says: "/nix/var/nix/profiles of the VM's old system holds something in the way"},
		"a link above profiles": {disk: whole.with(disk{"system/upper/nix/var": "-> /srv"}), says: "/nix/var of the VM's old system is in the way"},
		"a link, profiles":      {disk: whole.with(disk{profiles: "-> /srv"}), says: "/nix/var/nix/profiles of the VM's old system is in the way"},
		"another kernel's modules": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.put(t, "dev/vdc.tree/devvm/release", "7.0.0-43-generic\n")
		}, says: "for kernel 7.0.0-43-generic"},
		"a root with no systemd": {disk: whole, change: func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "sbin/init"))) }, says: "no /sbin/init"},
		"a sync that fails": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.fake(t, "sync", `[ $# != 0 ]`)
		}, says: "can't record"},
		"an older set-aside": {disk: whole.with(disk{"system.prev/upper/x": "x"}), says: "system.prev is in the way"},
		"a file in its way":  {disk: whole.with(disk{"nix.tmp": "x"}), says: "nix.tmp is in the way"},
		"older Docker data":  {disk: whole.with(disk{"docker.old/x": "x"}), says: "docker.old is in the way"},
		"older containerd's": {disk: whole.with(disk{"containerd.old": "-> x"}), says: "containerd.old is in the way"},
		"a copy's mark":      {disk: whole.with(disk{"seed.copied": "x"}), says: "seed.copied is in the way"},
		"a link, system":     {disk: whole.with(disk{"system": ""}).with(disk{"system": "-> home"}), says: "system isn't a folder"},
		"a full disk":        {disk: whole, change: func(t *testing.T, h *slimHarness) { h.fake(t, "df", fakeDf("0", "200000")) }, says: "the VM's disk is full, so it can't move"},
		"no room for files":  {disk: whole, change: func(t *testing.T, h *slimHarness) { h.fake(t, "df", fakeDf("4046848", "0")) }, says: "the VM's disk is full of files, so it can't move"},
		"a mark that fails": {disk: whole, change: func(t *testing.T, h *slimHarness) {
			h.fake(t, "sync", `case $1 in *handover.new) exit 1 ;; esac`)
		}, says: "can't record"},
		"no layers disk":      {disk: whole, change: func(t *testing.T, h *slimHarness) { must(t, os.Remove(filepath.Join(h.root, "dev/vde.blkid"))) }, says: "no EROFS file system labelled devvm-layer"},
		"another layer":       {disk: whole, change: func(t *testing.T, h *slimHarness) { h.put(t, "dev/vde.at0.tree/meta/key", "bbbbbbbbbbbb\n") }, says: "another layer"},
		"a link inside next":  {disk: whole.with(disk{"system.next/upper/var": ""}).with(disk{"system.next/upper/var": "-> ../../elsewhere", "elsewhere/lib/devvm/vm-id": "0123\n"}), says: "isn't whole"},
		"flags it can't read": {disk: whole, change: func(t *testing.T, h *slimHarness) { h.fake(t, "lsattr", "exit 1") }, says: "has flags that lsattr can't read"},
		"a user's nix/upper":  {disk: whole.with(disk{"nix/upper/mine": "x"}), says: "/nix/upper is in the way"},
		"a link, next":        {disk: whole.with(disk{"system.next": ""}).with(disk{"system.next": "-> elsewhere", "elsewhere/stack": stamp(rootKey, to), "elsewhere/upper/var/lib/devvm/vm-id": "x"}), says: "slim_vm_stack_changed " + oldBase + ": "},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, tc.disk, rootKey, to)
			if tc.change != nil {
				tc.change(t, h)
			}
			return h
		}, func(t *testing.T, h *slimHarness, out string, _ bool) {
			calls := h.calls(t)
			if hasCall(calls, "chroot") || hasCall(calls, "mount -t overlay") || !hasCall(calls, "poweroff -f") || !strings.Contains(out, tc.says) || strings.Contains(out, "handover begun") {
				t.Errorf("want a refusal saying %q before the handover begins:\n%s\n%s", tc.says, out, strings.Join(calls, "\n"))
			}
			after := readDisk(t, filepath.Join(h.root, stackDisk))
			if len(after) == 0 {
				return // stopped before the disk's mount
			}
			if got := after.String(); got != tc.disk.String() {
				t.Errorf("the disk is now\n%s\nit was\n%s", got, tc.disk)
			}
		})
	}
}

// Once a move has begun, a disk that isn't what any stop of the shim's
// leaves, as only the VM's root can make, and a mark that isn't a stack's
// keys, stop the boot with the old system still whole. None of the VM's
// own bytes reach the console, and no system is made from nothing.
func TestShimHandoverHostile(t *testing.T) {
	to := []fakeLayer{{key: "aaaaaaaaaaaa", at: 0, size: 1}}
	mark := disk{"system.handover": stamp(rootKey, to)}
	begun := prepared(nil, to).with(mark)
	half := moved(nil, to).with(mark)
	for name, tc := range map[string]struct {
		disk disk
		says string
	}{
		"an empty mark":          {begun.with(disk{"system.handover": "\n"}), "slim_vm_handover_begun unknown: "},
		"a hostile mark":         {begun.with(disk{"system.handover": "\x1b[2Jdevvm-shim: the VM's disk is full\n"}), "slim_vm_handover_begun unknown: "},
		"an endless mark":        {begun.with(disk{"system.handover": strings.Repeat("\x1b", 1<<20)}), "slim_vm_handover_begun unknown: "},
		"a mark behind NULs":     {begun.with(disk{"system.handover": strings.Repeat("\x00", 2048) + stamp(rootKey, to)}), "slim_vm_handover_begun unknown: "},
		"a folder for the mark":  {begun.with(disk{"system.handover": "/"}), "slim_vm_handover_begun unknown: "},
		"a link for the mark":    {begun.with(disk{"system.handover": "-> system.next/stack"}), "slim_vm_handover_begun unknown: "},
		"the next one's another": {begun.with(disk{"system.next/stack": rootKey + "\n"}), "slim_vm_stack_changed " + rootKey + ": "},
		"all three systems":      {begun.with(disk{"system.prev/stack": oldBase + "\n"}).with(oldUpper().in("system.prev/upper")), "system.prev is in the way"},
		"a link for the next": {
			begun.with(disk{"system.next": ""}).with(disk{"system.next": "-> elsewhere", "elsewhere/stack": stamp(rootKey, to)}),
			"slim_vm_stack_changed unknown: ",
		},
		"the next one gone":  {begun.with(disk{"system.next": ""}), "slim_vm_stack_changed " + oldBase + ": "},
		"both gone":          {half.with(disk{"system": ""}), "slim_vm_stack_changed unknown: "},
		"no mark, no system": {half.with(disk{"system": "", "system.handover": ""}), "slim_vm_stack_changed unknown: "},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness { return handoverHarness(t, tc.disk, rootKey, to) }, func(t *testing.T, h *slimHarness, out string, _ bool) {
			calls := h.calls(t)
			if hasCall(calls, "chroot") || hasCall(calls, "mount -t overlay") || !hasCall(calls, "poweroff -f") || !strings.Contains(out, "devvm-shim: "+tc.says) || strings.Contains(out, "\x1b") {
				t.Errorf("want a refusal saying %q:\n%q\n%s", tc.says, out, strings.Join(calls, "\n"))
			}
			after := readDisk(t, filepath.Join(h.root, stackDisk))
			checkOldSystem(t, after)
			if got := after.String(); got != tc.disk.String() {
				t.Errorf("the disk is now\n%s\nit was\n%s", got, tc.disk)
			}
		})
	}
}

// A disk prepared for another stack, or whose preparation was cut short,
// boots on its own stack as any VM does, and what was prepared stays.
func TestShimHandoverNotThisStack(t *testing.T) {
	for name, d := range map[string]disk{
		"another stack's": prepared(nil, []fakeLayer{{key: "aaaaaaaaaaaa"}}),
		"cut short":       prepared(nil, nil).with(disk{"system.next": "", "system.next.tmp/upper/x": "x", "system.next.tmp/stack": rootKey + "\n"}),
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness { return handoverHarness(t, d, oldBase, nil) }, func(t *testing.T, h *slimHarness, out string, ok bool) {
			after := readDisk(t, filepath.Join(h.root, stackDisk)).moving()
			if !ok || !hasCall(h.calls(t), "chroot") || strings.Contains(out, "handover") || after.String() != d.moving().String() {
				t.Errorf("ok %v, want an ordinary boot and the disk\n%s\ngot\n%s\n%s", ok, d, after, out)
			}
		})
	}
}

// A VM moves to a stack whose init is behind Ubuntu's link from /sbin to
// /usr/sbin, and to one where a layer put a folder of its own in the
// link's place.
func TestShimHandoverInit(t *testing.T) {
	to := []fakeLayer{{key: "aaaaaaaaaaaa", at: 0, size: 1}}
	for name, files := range map[string]map[string]string{"the link": nil, "a layer's folder": {"root/sbin/init": "x", "root/usr/sbin/init": whiteoutMark}} {
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, prepared(nil, to), rootKey, to)
			mergeUsr(t, h)
			for p, body := range files {
				h.put(t, "dev/vde.at0.tree/"+p, body)
			}
			return h
		}, func(t *testing.T, h *slimHarness, out string, ok bool) {
			if !ok || !hasCall(h.calls(t), "chroot") || !strings.Contains(out, "devvm-shim: handover done\n") {
				t.Errorf("ok %v, want the VM moved:\n%s", ok, out)
			}
		})
	}
}

// A disk with no system layer but one prepared for another stack isn't a
// new VM's, so no empty system starts on it.
func TestShimHandoverNeverNew(t *testing.T) {
	d := prepared(nil, []fakeLayer{{key: "aaaaaaaaaaaa"}}).with(disk{"system": ""})
	shimCase(t, "no system", func(t *testing.T) *slimHarness { return handoverHarness(t, d, oldBase, nil) }, func(t *testing.T, h *slimHarness, out string, _ bool) {
		after := readDisk(t, filepath.Join(h.root, stackDisk))
		if hasCall(h.calls(t), "chroot") || !strings.Contains(out, "slim_vm_stack_changed unknown: ") || after.String() != d.String() {
			t.Errorf("want a refusal and the disk\n%s\ngot\n%s\n%s", d, after, out)
		}
	})
}

// A folder that chattr keeps where it is stops a move before it begins,
// with the disk as it was, when a step would rename it or rename
// something out of it, and no other move.
func TestShimHandoverFlags(t *testing.T) {
	const (
		appended = "-----a--------e-------"
		profiles = "var/nix/profiles"
	)
	moves := nixMoves()
	for name, tc := range map[string]struct {
		move    string
		pin     string
		flag    string // what lsattr says of it, "" for immutable
		folder  string // one more folder, with a file, on the disk before the move
		refused bool
	}{
		"plain to an overlay":                   {"a store of its own to another Nix layer", "nix", "", "", true},
		"plain to an overlay, append-only":      {"a store of its own to another Nix layer", "nix", appended, "", true},
		"plain to an overlay, its profiles":     {"a store of its own to another Nix layer", "nix/" + profiles, "", "", true},
		"plain to an overlay, a profile":        {"a store of its own to another Nix layer", "nix/" + profiles + "/default-9-link", "", "nix/" + profiles + "/default-9-link", true},
		"an overlay to plain":                   {"a Nix layer to no layer", "nix", "", "", true},
		"an overlay to plain, its files":        {"a Nix layer to no layer", "nix/upper", "", "", true},
		"an overlay to another, its profiles":   {"a Nix layer to another Nix layer", "nix/upper/" + profiles, "", "", true},
		"an overlay to another":                 {"a Nix layer to another Nix layer", "nix/upper", "", "", false},
		"an overlay to one, a profile it keeps": {"a Nix layer to the Nix layer", "nix/upper/" + profiles, "", "", false},
		"plain to plain":                        {"a store of its own to no layer", "nix", "", "", false},
	} {
		m := moves[tc.move]
		before := m.before
		if tc.folder != "" {
			before = before.with(disk{tc.folder + "/x": "x"})
		}
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, before, rootKey, m.to)
			h.pin(t, tc.pin)
			if tc.flag != "" {
				h.put(t, "../flag", tc.flag)
			}
			return h
		}, func(t *testing.T, h *slimHarness, out string, _ bool) {
			booted := hasCall(h.calls(t), "chroot")
			after, want := readDisk(t, filepath.Join(h.root, stackDisk)), before
			if !tc.refused {
				after, want = after.moving(), m.after.moving()
			}
			if booted == tc.refused || strings.Contains(out, "is immutable or append-only") != tc.refused || strings.Contains(out, "handover begun") == tc.refused || after.String() != want.String() {
				t.Errorf("booted %v, want it refused %v, the disk\n%s\nwant\n%s\n%s", booted, tc.refused, after, want, out)
			}
		})
	}
}

// A seed that can't be copied, for want of room or of an attribute, never
// stops a move that has begun: the VM keeps the Docker data it had, whole,
// with none of the copy left.
func TestShimHandoverSeedFails(t *testing.T) {
	m := dockerMoves()["nothing held"]
	want := m.after.with(disk{"docker": "", "containerd": "", "docker.old": "", "containerd.old": ""}).with(emptyDocker())
	for name, change := range map[string]func(t *testing.T, h *slimHarness){
		"an attribute": func(t *testing.T, h *slimHarness) { h.put(t, "../tar.says", "tar: db: Cannot set\n") },
		"a read":       func(t *testing.T, h *slimHarness) { h.put(t, "../tar.fails", "") },
		"its mark":     func(t *testing.T, h *slimHarness) { h.fake(t, "sync", `case $1 in *seed.copied) exit 1 ;; esac`) },
		"no room after it": func(t *testing.T, h *slimHarness) {
			h.fake(t, "df", `[ -e "$R/`+stackDisk+`containerd.seed.tmp" ] || exit 1`+"\n"+fakeDf("0", "200000"))
		},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, m.before, rootKey, m.to)
			change(t, h)
			return h
		}, func(t *testing.T, h *slimHarness, out string, ok bool) {
			after := readDisk(t, filepath.Join(h.root, stackDisk)).moving()
			if !ok || !hasCall(h.calls(t), "chroot") || !strings.Contains(out, "the VM keeps the Docker data it has") || after.String() != want.moving().String() {
				t.Errorf("ok %v, the disk\n%s\nwant\n%s\n%s", ok, after, want.moving(), out)
			}
		})
	}
}

// A step after the move has begun that the disk has no room for stops the
// boot, says so as devvm reads it, and the next boot with room finishes.
// So does one that can't clear overlayfs's marks, or can't tell.
func TestShimHandoverStepFails(t *testing.T) {
	m := nixMoves()["a Nix layer to another Nix layer"]
	plain := nixMoves()["a Nix layer to no layer"]
	own := nixMoves()["a store of its own to another Nix layer"]
	for name, tc := range map[string]struct {
		move   aMove
		change func(t *testing.T, h *slimHarness)
		says   string
	}{
		"a full disk": {own, func(t *testing.T, h *slimHarness) {
			h.fake(t, "mkdir", `case "$*" in *nix/upper*|*disk/nix) exit 1 ;; esac; exec /bin/mkdir "$@"`)
			h.fake(t, "df", `[ -e "$R/`+stackDisk+`system.handover" ] || { echo; echo "x 1 1 4046848 x"; exit 0; }`+"\n"+fakeDf("0", "200000"))
		}, "the VM's disk is full, so it can't finish moving"},
		"marks it can't read": {m, func(t *testing.T, h *slimHarness) { h.put(t, "../getfattr.fails", "") }, "can't clear"},
		"marks that stay":     {plain, func(t *testing.T, h *slimHarness) { h.fake(t, "setfattr", "exit 1") }, "can't clear"},
		"folders it can't check": {plain, func(t *testing.T, h *slimHarness) {
			h.fake(t, "find", `case "$*" in *"-type d"*) ! /usr/bin/grep -q '^setfattr' "$T/calls" || exit 1 ;; esac`+"\n"+findFake)
		}, "can't clear"},
		"whiteouts it can't see": {plain, func(t *testing.T, h *slimHarness) {
			h.fake(t, "find", `case "$*" in *"-type c"*) exit 1 ;; esac`+"\n"+findFake)
		}, "can't clear overlayfs's marks"},
		"whiteouts it can't see over layers": {m, func(t *testing.T, h *slimHarness) {
			h.fake(t, "find", `case "$*" in *"-type c"*) exit 1 ;; esac`+"\n"+findFake)
		}, "can't clear overlayfs's whiteouts"},
		"the layers' marks": {m, func(t *testing.T, h *slimHarness) {
			h.put(t, "../marks.late", "")
			h.put(t, "../marks.fails", "/meta/nix/var")
		}, "can't read overlayfs's marks in the layers' Nix files"},
		"what the layers show":            {m, func(t *testing.T, h *slimHarness) { h.put(t, "../view.fails", "") }, "can't clear overlayfs's whiteouts"},
		"what the layers show, unmounted": {m, func(t *testing.T, h *slimHarness) { h.put(t, "../unbound", h.root+"/usr/lib/devvm/mnt/root\n") }, "can't clear overlayfs's whiteouts"},
		"what the layers show, kept":      {m, func(t *testing.T, h *slimHarness) { h.put(t, "../umount.fails", "") }, "can't clear overlayfs's whiteouts"},
		"whiteouts that stay": {m, func(t *testing.T, h *slimHarness) {
			h.fake(t, "rm", `case "$*" in *./store/*) exit 1 ;; esac; exec /bin/rm "$@"`)
		}, "can't clear overlayfs's whiteouts"},
		"generations that stay": {m, func(t *testing.T, h *slimHarness) {
			h.fake(t, "mv", `[ "$1" != -t ] || exit 1`+"\n"+noSnap+mvFake)
		}, "can't set aside the VM's Nix profile"},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness {
			h := handoverHarness(t, tc.move.before, rootKey, tc.move.to)
			tc.change(t, h)
			return h
		}, func(t *testing.T, h *slimHarness, out string, _ bool) {
			if hasCall(h.calls(t), "chroot") || !strings.Contains(out, "devvm-shim: handover begun\n") || !strings.Contains(out, "devvm-shim: "+tc.says) {
				t.Errorf("want a stop saying %q:\n%s", tc.says, out)
			}
			d := readDisk(t, filepath.Join(h.root, stackDisk))
			checkOldSystem(t, d)
			after, out, booted, _ := newMachine(t, rootKey, tc.move.to, false).boot(t, slimBash(t), d)
			if !booted || after.moving().String() != tc.move.after.moving().String() {
				t.Errorf("the next boot: booted %v, the disk\n%s\nwant\n%s\n%s", booted, after, tc.move.after, out)
			}
		})
	}
}

// With nix.tmp there, whatever else is in nix is kept, in either
// direction: the boot stops rather than delete it or hide it.
func TestShimHandoverNixInTheWay(t *testing.T) {
	for name, to := range map[string][]fakeLayer{"to a plain folder": nil, "to an overlay": {nixLayer("bbbbbbbbbbbb")}} {
		d := moved(nil, to).with(disk{"system.handover": stamp(rootKey, to), "nix.tmp/store/mine": "m", "nix/another": "x", "nix/upper work": "y"})
		shimCase(t, name, func(t *testing.T) *slimHarness { return handoverHarness(t, d, rootKey, to) }, func(t *testing.T, h *slimHarness, out string, _ bool) {
			after := readDisk(t, filepath.Join(h.root, stackDisk))
			if hasCall(h.calls(t), "chroot") || !strings.Contains(out, "nix is in the way") || after.String() != d.String() {
				t.Errorf("want a stop and the disk\n%s\ngot\n%s\n%s", d, after, out)
			}
		})
	}
}

// Nix's default profile never replaces what's at its place in the old
// system, nor goes through a link there. The handover looks before it
// begins, so only the VM's root can have put it there since: the boot
// stops with both kept.
func TestShimHandoverProfileInTheWay(t *testing.T) {
	m := nixMoves()["a store of its own to another Nix layer"]
	begun := m.before.with(disk{"system.handover": stamp(rootKey, m.to), "srv/x": "x"})
	const at = "upper/nix/var/nix/profiles"
	for name, there := range map[string]disk{
		"a file": {at + "/default": "another"},
		"a link": {at: "-> ../../../../../srv"}, // the disk's own srv, a real folder
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness {
			return handoverHarness(t, begun.with(there.in("system")), rootKey, m.to)
		}, func(t *testing.T, h *slimHarness, out string, _ bool) {
			d := readDisk(t, filepath.Join(h.root, stackDisk))
			checkOldSystem(t, d)
			for p, body := range there {
				if got := d["system.prev/"+p]; got != body {
					t.Errorf("the old system's %s is now %q, not %q", p, got, body)
				}
			}
			if hasCall(h.calls(t), "chroot") || !strings.Contains(out, "can't set aside the VM's Nix profile") || d["nix/upper/var/nix/profiles/default"] != "-> default-2-link" {
				t.Errorf("want a stop with the profile where it was, the disk\n%s\n%s", d, out)
			}
		})
	}
}

// The system that a move set aside is at /var/lib/devvm/previous at every
// boot, read-only, with no programs, devices or set-user-ID bits, and the
// shim makes no such folder for a VM without one. Each boot of a moved VM
// says it was handed over, so devvm never takes it back to its old stack.
func TestShimPreviousSystem(t *testing.T) {
	to := []fakeLayer{{key: "aaaaaaaaaaaa", at: 0, size: 1}}
	for name, tc := range map[string]struct {
		disk  disk
		shown bool
		says  string
	}{
		"the handover's boot": {prepared(nil, to), true, "devvm-shim: handover begun\n"},
		"a later boot":        {moved(nil, to), true, "devvm-shim: handover done\n"},
		"none":                {moved(nil, to).with(disk{"system.prev": ""}), false, ""},
		"a link":              {moved(nil, to).with(disk{"system.prev/upper": ""}).with(disk{"system.prev/upper": "-> ../home"}), false, ""},
	} {
		shimCase(t, name, func(t *testing.T) *slimHarness { return handoverHarness(t, tc.disk, rootKey, to) }, func(t *testing.T, h *slimHarness, out string, ok bool) {
			m := h.root + "/usr/lib/devvm/mnt"
			want := "mount --bind -o nosuid,nodev,ro,noexec " + m + "/disk/system.prev/upper " + m + "/root/var/lib/devvm/previous"
			_, err := os.Stat(m + "/root/var/lib/devvm/previous")
			if calls := h.calls(t); !ok || slices.Contains(calls, want) != tc.shown || (err == nil) != tc.shown || !strings.Contains(out, tc.says) {
				t.Errorf("ok %v, want it shown %v:\n%s\n%s", ok, tc.shown, out, strings.Join(calls, "\n"))
			}
		})
	}
}
