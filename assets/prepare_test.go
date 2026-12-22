package assets

import (
	"cmp"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
)

// The VM that the tests prepare: its ID, its machine ID and the mount of
// its disk in prepare's own mounts.
const (
	prepID      = "0123456789abcdef0123456789abcdef"
	prepMachine = "fedcba9876543210fedcba9876543210"
	prepUUID    = "9845831b-b638-43bd-9446-0549b7c8cf90"
	prepDisk    = "run/devvm-prepare/disk"
)

// immutableMark is a file that makes the folder it's in immutable, as
// chattr does: nothing renames that folder or deletes what's in it.
const immutableMark = ".immutable"

// The fakes of the commands that prepare runs and a test can't, over the
// marks that the handover's tests use.
const (
	// A mount puts a link to what's mounted in its target's place: a
	// disk's tree, the part of one at an offset, or the view of the stack
	// that the harness made.
	prepMountFake = `last= prev=
for a; do prev=$last; last=$a; done
case $0 in *umount) /bin/rm "$last" && exec /bin/mkdir "$last" ;; esac
case "$*" in
*"-t overlay"*) src=$T/view.${last##*/} ;;
*offset=*) at=$*; at=${at#*offset=}; src=$prev.at${at%%,*}.tree ;;
*) src=$prev.tree ;;
esac
[ -d "$src" ] && /bin/rmdir "$last" && exec /bin/ln -s "$src" "$last"`
	prepFindFake = `case " $* " in
*" -type c "*) # only to leave whiteouts out
  a=$2 x=
  /usr/bin/find -P "$a" -mindepth 1 -maxdepth 1 ! -name .links -exec /bin/sh -c '[ -f "$1" ] && [ ! -L "$1" ] && [ "$(/bin/cat "$1")" = "` + whiteoutMark + `" ] || printf "%s\0" "$1"' - {} \; ;;
*" -printf "*) ` + fakeEnv + `=etc-list exec "$T/self" ;;
*) exec /usr/bin/find "$@" ;;
esac`
	// stat answers for a whiteout's numbers, a time of change, which
	// $T/times has by a path's end, 1000 for the others, and a size.
	prepStatFake = `case $2 in
%Z) t=1000; while read -r p at; do case $3 in *"$p") t=$at ;; esac; done < "$T/times"; echo "$t" ;;
%s) shift 2; for f; do if [ -L "$f" ] || [ -d "$f" ]; then echo 1; else /usr/bin/wc -c < "$f"; fi; done ;;
*) ` + statFake + ` ;;
esac`
	// Changing an owner of a file in /nix copies it up, each folder on its
	// way first.
	prepChownFake = `[ "$1 $2" = "-h :" ] || exit 2
shift 2
[ ! -f "$T/chown.fails" ] || exit 1
up=$R/dev/vda.tree/nix/upper
put() {
  [ ! -e "$up/$1" ] && [ ! -L "$up/$1" ] || return 0
  case $1 in */*) put "${1%/*}" ;; esac
  if [ -L "$R/nix/$1" ]; then /bin/ln -s "$(/usr/bin/readlink "$R/nix/$1")" "$up/$1"
  elif [ -d "$R/nix/$1" ]; then /bin/mkdir "$up/$1"
  else /bin/cp -p "$R/nix/$1" "$up/$1"; fi
}
[ -f "$T/chown.skips" ] && exit 0
for f; do put "${f#"$R/nix/"}"; [ -z "${D-}" ] || snap; done` // a stop between two, when prepSnapshots goes before it
	prepLsattrFake = `[ "$1" = -d ] && [ ! -L "$2" ] || exit 1
if [ -e "$2/` + immutableMark + `" ]; then echo "----i---------e------- $2"; else echo "--------------e------- $2"; fi`
	prepChattrFake = `case $1 in
-R) for a; do d=$a; done; [ -f "$T/chattr.fails" ] || /usr/bin/find "$d" -name ` + immutableMark + ` -exec /bin/rm {} + ;;
*) for a; do d=$a; done; /bin/rm "$d/` + immutableMark + `" ;;
esac`
	prepRmFake = `for a; do
  [ ! -d "$a" ] || [ -L "$a" ] || [ -z "$(/usr/bin/find "$a/" -name ` + immutableMark + ` 2>/dev/null)" ] || { echo "rm: $a: Operation not permitted" >&2; exit 1; }
done
exec /bin/rm "$@"`
	prepMvFake = `for a; do [ ! -e "$a/` + immutableMark + `" ] || { echo "mv: $a: Operation not permitted" >&2; exit 1; }; done
if [ "$1" = -T ]; then
  shift
  if [ -d "$2" ] && [ ! -L "$2" ]; then /bin/rmdir "$2" || exit 1; fi
fi
exec /bin/mv "$@"`
	// df's free KiB and inodes are $T/free and $T/inodes.
	prepDfFake = `echo header
case $2 in -i) echo "/dev/vda 1000000 1 $(/bin/cat "$T/inodes") 1% /" ;; *) echo "/dev/vda 1 1 $(/bin/cat "$T/free") 1% /" ;; esac`
	prepDpkgQuery = `d=${1#--admindir=}; [ "$2" = -W ] && [ -f "$d/status" ] || exit 1
/usr/bin/awk '/^Package:/ { p = $2 } /^Version:/ { print p, "amd64", $2, "installed" }' "$d/status"`
	// The VM's own Nix: its database's dump is $T/dump, and what a profile's
	// list evaluates to is what the list's file holds.
	prepNixFake = `#!/bin/sh
case "${0##*/} $*" in
"nix-store --store local --dump-db") exec /bin/cat %[1]s/dump ;;
"nix-instantiate --store local --option restrict-eval false --eval --strict --json --argstr f "*)
  for a; do [ "$p" != f ] || f=$a; p=$a; done
  exec /usr/bin/awk 'BEGIN { printf "\"" } { printf "%%s%%s", sep, $0; sep = "\\n" } END { print "\"" }' "$f" ;;
esac
echo "unexpected: $*" >&2
exit 1
`
)

// prepSnapshots wraps a fake's body so the VM's disk is copied before the
// command runs, as one that a stop there would leave. Of a deletion and a
// copy, it copies the disk with half the work done too, which a rename on
// one disk never leaves.
const prepSnapshots = `D=$R/dev/vda.tree
snap() { i=$((${i-0} + 1)); /bin/cp -R "$D" "$T/snaps/$$-$i" 2>/dev/null; }
snap
for a; do
  case $0 in */mv) break ;; esac
  case $a in "$R/` + prepDisk + `/"*) ;; *) continue ;; esac
  [ -d "$a" ] && [ ! -L "$a" ] || continue
  snap
  f=$(/usr/bin/find "$T/snaps/$$-$i/${a#"$R/` + prepDisk + `/"}/" ! -type d 2>/dev/null | /usr/bin/head -1)
  [ -z "$f" ] || /bin/rm -f "$f"
done
`

// prepVM is a VM to prepare: its disk, its old stack and what the new one
// is. A VM that isn't released is on a root of today's, which lists its
// packages and has the shim's stamp.
type prepVM struct {
	disk     disk
	released bool // on 0.2.1's root
	root     disk // more of the old root, or less of it ("")
	layers   []fakeLayer
	to       []fakeLayer
	args     []string
	seed     string // what the new layers' Docker data takes, 0 without it
	made     string // when devvm made the VM, before its first boot without it
	dump     string // what its Nix says of its database
	shown    disk   // more of the files that it shows, outside /nix
}

// preparer prepares one disk after another of a VM.
type preparer struct {
	*slimHarness
	vm    prepVM
	stops bool
}

// prepRoot is the old stack's root.
func prepRoot(released bool) disk {
	d := disk{
		"devvm/base-key":               oldBase + "\n",
		"var/lib/dpkg/status":          "Package: git\nVersion: 1:2.0\n",
		"var/lib/dpkg/info/git.list":   "/.\n/bin\n/bin/git\n/etc\n/etc/git.conf\n/usr\n/usr/share\n/usr/share/git\n/var\n/var/lib\n",
		"var/lib/dpkg/diversions":      "/usr/share/git\n/usr/share/git.ours\nours\n",
		"var/lib/dpkg/alternatives/vi": "auto\n/usr/bin/vi\n",
		"var/lib/ucf/registry":         "openssh-server /etc/ssh/sshd_config\n",
		"var/lib/ucf/hashfile":         "0123  /etc/ssh/sshd_config\n",
		"var/lib/apt/extended_states":  "Package: git\nAuto-Installed: 1\n",
		"etc/git.conf":                 "stock\n",
		"etc/odd name\n":               "x",
		"etc/skel/.bashrc":             "bashrc",
		"etc/vtrgb":                    "-> /etc/alternatives/vtrgb",
		"bin":                          "-> usr/bin",
		"usr/bin/git":                  "git",
		"usr/share/git.ours":           "diverted",
		"usr/local/bin/ours":           "devvm's",
	}
	if !released {
		d["usr/share/devvm/image-packages"] = "git amd64 1:2.0 installed\n"
	}
	return d
}

// prepSystem is the VM's old system on its disk, with a stamp but on
// 0.2.1's root.
func prepSystem(released bool, layers []fakeLayer) disk {
	d := disk{
		"system/upper/var/lib/devvm/vm-id": prepID + "\n", "system/upper/etc/mine": "the user's", "system/upper/etc/gone": whiteoutMark,
		"home/user/file": "home",
	}
	if !released {
		d["system/stack"] = stamp(oldBase, layers)
	}
	return d
}

// newPreparer is the machine of vm, whose stops a test can ask for.
func newPreparer(t *testing.T, vm prepVM, stops bool) *preparer {
	t.Helper()
	p := &preparer{newSlimHarness(t), vm, stops}
	p.lend(t, "head", "cat", "chmod", "readlink", "xargs", "awk", "sed", "sort", "tr", "wc", "grep", "du", "env")
	self, err := os.Executable()
	must(t, err)
	must(t, exectest.WriteFile(filepath.Join(p.dir, "self"), []byte("#!/bin/sh\nexec "+shellQuote(self)+" \"$@\"\n"), 0o700))
	changes := map[string]string{
		"mv": prepMvFake, "rm": prepRmFake, "mkdir": `exec /bin/mkdir "$@"`, "cp": `exec /bin/cp "$@"`, "chown": prepChownFake,
		"chattr": prepChattrFake, "sync": "",
	}
	for name, body := range changes {
		if stops {
			body = prepSnapshots + body
		}
		p.fake(t, name, body)
	}
	for name, body := range map[string]string{
		"mount": prepMountFake, "umount": prepMountFake, "mountpoint": `[ -L "$2" ]`, "find": prepFindFake, "stat": prepStatFake,
		"lsattr": prepLsattrFake, "df": prepDfFake, "dpkg-query": prepDpkgQuery, "flock": `[ ! -f "$T/locked" ]`,
		"blkid": `last=; for a; do last=$a; done; case "$*" in *"-s UUID -o value"*) echo ` + prepUUID + ` ;; *) [ -f "$last.blkid" ] && exec /bin/cat "$last.blkid" ;; esac`,
		// The units that run are $T/units, and root's daemons $T/daemons. As
		// any is stopped, $T/late runs, which is what the VM did meanwhile. A
		// unit in $T/stuck doesn't stop, one in $T/starting is on its way,
		// one that had prepare's setting at the last reload doesn't start, nor
		// does a socket whose service runs, $R/mute keeps it from saying what
		// runs, $T/cut kills prepare as it starts any, and $T/requires has each
		// unit that stops with another and starts it, or doesn't start when
		// that can't, and that one.
		"systemctl": `c=$1; shift
case $c in
daemon-reload)
  [ ! -f "$T/reload.fails" ] || exit 1
  /bin/rm -rf "$R/loaded"; /bin/mkdir "$R/loaded"
  for f in "$R"/run/systemd/system/*.d/devvm-prepare.conf; do [ ! -f "$f" ] || { f=${f%.d/*}; : > "$R/loaded/${f##*/}"; }; done ;;
is-active)
  if [ -f "$R/mute" ]; then echo "Failed to retrieve unit state" >&2; exit 1; fi
  if /usr/bin/grep -qxF -e "$2" "$T/starting" 2>/dev/null; then echo activating; exit 3; fi
  if /usr/bin/grep -qxF -e "$2" "$T/units"; then echo active; else echo inactive; exit 3; fi ;;
show) [ ! -f "$T/show.fails" ] || exit 1; case " $* " in *" -p RequiredBy -p RequisiteOf -p BoundBy -p ConsistsOf -p PropagatesStopTo "*) ;; *) exit 1 ;; esac
  for u; do :; done; while read -r by on; do [ "$on" != "$u" ] || echo "$by"; done < "$T/requires" ;;
stop)
  [ ! -f "$T/late" ] || . "$T/late"
  while read -r by on; do case " $* " in *" $on "*) set -- "$@" "$by" ;; esac; done < "$T/requires"
  /bin/rm -f "$T/starting"
  for u; do
    ! /usr/bin/grep -qxF -e "$u" "$T/stuck" 2>/dev/null || continue
    /usr/bin/grep -vxF -e "$u" "$T/units" > "$T/units.new"
    /bin/mv "$T/units.new" "$T/units"
  done
  exit 5 ;;
start)
  if [ -f "$T/cut" ]; then /bin/rm "$T/cut"; kill -s KILL "$PPID"; exit 1; fi
  up() { [ ! -e "$R/loaded/$1" ] && echo "$1" >> "$T/units"; }
  for u; do # one after the other, as systemctl does
    case $u in *.socket) ! /usr/bin/grep -qxF -e "${u%.socket}.service" "$T/units" || continue ;; esac
    while read -r by on; do [ "$by" != "$u" ] || up "$on" || continue 2; done < "$T/requires"
    up "$u"
  done ;;
esac`,
		"pgrep": `[ ! -f "$T/pgrep.fails" ] || exit 3; [ "$1 $2 $3" = "-u 0 -x" ] && /usr/bin/grep -qxF -e "$4" "$T/daemons"`,
		"pkill": `[ "$1 $2 $3" = "-u 0 -x" ] && [ ! -f "$T/deaf" ] && : > "$T/daemons"`, "sleep": "",
		"sha256sum": fakeEnv + `=sums exec "$T/self" "$@"`,
		"comm":      fakeEnv + `=comm ` + fakeDirEnv + `="$T" exec ` + shellQuote(self) + ` "$@"`,
	} {
		p.fake(t, name, body)
	}
	for name, body := range map[string]string{"free": "10485760", "inodes": "900000", "times": "var/lib/devvm/vm-id 5000\n", "dump": vm.dump, "units": "", "daemons": "", "requires": ""} {
		p.put(t, "../"+name, body)
	}
	return p
}

// reset makes the machine anew with d as the VM's disk.
func (p *preparer) reset(t *testing.T, d disk) {
	t.Helper()
	for _, q := range []string{p.root, filepath.Join(p.dir, "snaps"), filepath.Join(p.dir, "view.lowers"), filepath.Join(p.dir, "view.nix")} {
		must(t, os.RemoveAll(q))
	}
	must(t, os.MkdirAll(filepath.Join(p.dir, "snaps"), 0o750))
	p.put(t, "../calls", "")
	tree := func(dir string, d disk) { d.write(t, filepath.Join(p.root, dir)) }

	root := prepRoot(p.vm.released).with(p.vm.root)
	tree("dev/vda.tree", d)
	tree("dev/vdb.tree", root)
	for dev, label := range map[string]string{"vda": "ext4\nLABEL=devvm-disk", "vdb": "erofs\nLABEL=devvm-root", "vdc": "erofs\nLABEL=devvm-mods", "vdd": "iso9660\nLABEL=cidata"} {
		p.put(t, "dev/"+dev, "")
		p.put(t, "dev/"+dev+".blkid", "TYPE="+label+"\n")
	}
	lowers, nix := []disk{root}, []disk{}
	for _, l := range slices.Backward(p.vm.layers) {
		files := disk{"meta/key": l.key + "\n", "meta/owned": "/opt/" + l.key + "\x00", "root/opt/" + l.key: "x"}.with(l.files)
		tree(fmt.Sprintf("dev/vde.at%d.tree", l.at<<20), files)
		lowers = slices.Insert(lowers, 0, files.under("root"))
		if n := files.under("meta/nix"); len(n) > 0 {
			nix = slices.Insert(nix, 0, n)
		}
	}
	cmdline := "quiet devvm.base=" + oldBase
	if len(p.vm.layers) > 0 {
		p.put(t, "dev/vde", "")
		p.put(t, "dev/vde.blkid", "TYPE=erofs\nLABEL=devvm-layer\n")
		cmdline += " " + layersParam(p.vm.layers)
	}
	p.put(t, "proc/cmdline", cmdline+"\n")
	overlay(lowers...).write(t, filepath.Join(p.dir, "view.lowers"))
	overlay(nix...).write(t, filepath.Join(p.dir, "view.nix"))

	// What the running VM shows: /nix, the VM's own files over the layers',
	// its Nix, and its identity.
	shown := d.under("nix")
	if len(nix) > 0 {
		shown = overlay(append([]disk{d.under("nix/upper")}, nix...)...)
	}
	shown = shown.in("nix").with(disk{
		"var/lib/devvm/vm-id": prepID + "\n", "etc/machine-id": prepMachine + "\n", "etc/ssh/ssh_host_rsa_key": "secret\n", "etc/ssh/ssh_host_rsa_key.pub": "public\n",
	}).with(p.vm.shown)
	tree("", shown)
	for q := range shown {
		if strings.Contains(q, "/bin/nix") {
			must(t, os.Remove(filepath.Join(p.root, q)))
			must(t, exectest.WriteFile(filepath.Join(p.root, q), fmt.Appendf(nil, prepNixFake, shellQuote(p.dir)), 0o700))
		}
	}
	must(t, os.MkdirAll(filepath.Join(p.root, "run"), 0o750))
	for pid, ns := range map[string]string{"1": "mnt:[1]", "self": "mnt:[2]"} {
		must(t, os.MkdirAll(filepath.Join(p.root, "proc", pid, "ns"), 0o750))
		must(t, os.Symlink(ns, filepath.Join(p.root, "proc", pid, "ns/mnt")))
	}
}

// args is what devvm tells prepare of the VM's move.
func (p *preparer) args() []string {
	return append([]string{
		"base=" + oldBase, strings.TrimPrefix(layersParam(p.vm.layers), "devvm."), "to=" + strings.TrimSpace(stamp(rootKey, p.vm.to)), "seed=" + cmp.Or(p.vm.seed, "0"), "made=" + cmp.Or(p.vm.made, "4000"),
	}, p.vm.args...)
}

// prepare runs prepare, and returns the disk after it.
func (p *preparer) prepare(t *testing.T, bash string, args ...string) (disk, string, int) {
	t.Helper()
	out, code := p.exitOf(t, bash, "guest/prepare.sh", args...)
	return readDisk(t, filepath.Join(p.root, "dev/vda.tree")), out, code
}

// run prepares d, which must succeed, and returns the disk after it and
// each disk that a stop would leave.
func (p *preparer) run(t *testing.T, bash string, d disk) (disk, string, []disk) {
	t.Helper()
	p.reset(t, d)
	after, out, code := p.prepare(t, bash, p.args()...)
	if code != 0 {
		t.Fatalf("exit %d with %s, from the disk\n%s\n%s", code, bash, d, out)
	}
	var stops []disk
	entries, err := os.ReadDir(filepath.Join(p.dir, "snaps"))
	must(t, err)
	for _, e := range entries {
		stops = append(stops, readDisk(t, filepath.Join(p.dir, "snaps", e.Name())))
	}
	return after, out, stops
}

// prepNext is the system.next that prepare writes of the stack that
// prepRoot and layers make, with more of it in extra.
func prepNext(released bool, layers, to []fakeLayer, extra disk) disk {
	move := prepRoot(released).under("var/lib/dpkg").in("dpkg").
		with(prepRoot(released).under("var/lib/ucf").in("ucf")).
		with(disk{
			"extended_states": "Package: git\nAuto-Installed: 1\n",
			"image-packages":  "git amd64 1:2.0 installed\n",
			"stack":           stamp(oldBase, layers),
			"etc-list":        "f 600 0:0 ./git.conf\x00\x00f 600 0:0 ./odd name\n\x00\x00d 750 0:0 ./skel\x00\x00f 600 0:0 ./skel/.bashrc\x00\x00l 777 0:0 ./vtrgb\x00/etc/alternatives/vtrgb\x00",
			"etc-sums": "394924622dfba63003e3b0eb4bdf696c73c71e55c83c12d5a74e87a31c944779  ./git.conf\x00" +
				"2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881  ./odd name\n\x00" +
				"0da5c317b06e27c114cfe2d03f364697eb07cc21e19a9c71b75c9152528bb24f  ./skel/.bashrc\x00",
			"owned/" + oldBase: prepOwned(released),
		})
	for _, l := range layers {
		move["owned/"+l.key] = "/opt/" + l.key + "\x00"
	}
	if released {
		move["first-boot"] = "5000\n"
	}
	return disk{
		"stack": stamp(rootKey, to), "upper/var/lib/devvm/vm-id": prepID + "\n", "upper/etc/machine-id": prepMachine + "\n",
		"upper/etc/ssh/ssh_host_rsa_key": "secret\n", "upper/etc/ssh/ssh_host_rsa_key.pub": "public\n",
	}.with(move.with(extra).in("upper/var/lib/devvm/move")).in("system.next")
}

// prepOwned is what no package has of prepRoot: all but the paths that
// git.list names, /bin as /usr/bin, and the diverted one's new name.
func prepOwned(released bool) string {
	paths := []string{
		"/devvm", "/devvm/base-key", "/etc/odd name\n", "/etc/skel", "/etc/skel/.bashrc", "/etc/vtrgb", "/usr/local", "/usr/local/bin", "/usr/local/bin/ours",
		"/var/lib/apt", "/var/lib/apt/extended_states", "/var/lib/dpkg", "/var/lib/dpkg/alternatives", "/var/lib/dpkg/alternatives/vi",
		"/var/lib/dpkg/diversions", "/var/lib/dpkg/info", "/var/lib/dpkg/info/git.list", "/var/lib/dpkg/status", "/var/lib/ucf", "/var/lib/ucf/hashfile", "/var/lib/ucf/registry",
	}
	if !released {
		paths = append(paths, "/usr/share/devvm", "/usr/share/devvm/image-packages")
	}
	slices.Sort(paths)
	return strings.Join(paths, "\x00") + "\x00"
}

// Nix's store paths in the tests: two layers' Nix, the profiles' own
// contents and lists, and the VM's.
const (
	nixA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-nix-2.36.1"
	nixGlibc  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-glibc-2.44"
	nixExtra  = "cccccccccccccccccccccccccccccccc-extra-1.0"
	envA      = "dddddddddddddddddddddddddddddddd-user-environment"
	listA     = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee-env-manifest.nix"
	envOwn    = "ffffffffffffffffffffffffffffffff-user-environment"
	listOwn   = "gggggggggggggggggggggggggggggggg-env-manifest.nix"
	pathMine  = "hhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhh-mine-1.0"
	pathOther = "iiiiiiiiiiiiiiiiiiiiiiiiiiiiiiii-other-1.0"
	pathHalf  = "jjjjjjjjjjjjjjjjjjjjjjjjjjjjjjjj-half-built"
)

// nixProgram is a program of Nix's on the VM's disk. The VM shows
// prepNixFake in its place, and a copy of that is a nixProgram again.
const nixProgram = "a program of Nix's"

// refs is what each store path refers to, and the dump of a database that
// has them, in the form that nix-store --dump-db gives.
type refs map[string][]string

func (r refs) dump() string {
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(r)) {
		fmt.Fprintf(&b, "/nix/store/%s\n%s\n100\n\n%d\n", p, strings.Repeat("0", 64), len(r[p]))
		for _, to := range r[p] {
			b.WriteString("/nix/store/" + to + "\n")
		}
	}
	return b.String()
}

// prepNixLayer is a layer whose root's profile has Nix alone, and which
// has a library and a path that Nix itself doesn't need.
func prepNixLayer(key string) fakeLayer {
	l := fakeLayer{key: key, at: 0, size: 3, files: map[string]string{}}
	maps.Copy(l.files, prepNixFiles().in("meta/nix"))
	return l
}

// rootLink is root's own profile in /nix, which Nix's installer uses, as
// does a nix command of root's that names none.
const rootLink = "var/nix/profiles/per-user/root/profile"

// prepNixFiles is the /nix that a nix layer's build makes, its profile as
// Nix's installer left it in a VM that 0.2.1 made.
func prepNixFiles() disk {
	return disk{
		"store/" + nixA + "/bin/nix-store": nixProgram, "store/" + nixA + "/bin/nix-instantiate": nixProgram,
		"store/" + nixGlibc + "/lib/libc.so": "libc", "store/" + nixGlibc + "/lib/ld.so": "-> libc.so", "store/" + nixGlibc + "/empty": "/",
		"store/" + nixExtra + "/f":                    "extra",
		"store/" + envA + "/bin/nix-store":            nixProgram,
		"store/" + envA + "/bin/nix-instantiate":      nixProgram,
		"store/" + envA + "/manifest.nix":             "-> /nix/store/" + listA,
		"store/" + listA:                              "nix-2.36.1 /nix/store/" + nixA,
		"var/nix/profiles/default":                    "-> /nix/var/nix/profiles/per-user/root/profile",
		rootLink:                                      "-> profile-1-link",
		rootLink + "-1-link":                          "-> /nix/store/" + envA,
		"var/nix/gcroots/devvm-layer-nix/" + nixExtra: "-> /nix/store/" + nixExtra,
	}
}

// prepNixRefs is what the layer's paths refer to.
func prepNixRefs() refs {
	return refs{nixA: {nixA, nixGlibc}, nixGlibc: nil, nixExtra: {nixGlibc}, envA: {listA, nixA}, listA: {nixA}}
}

// ownProfile is root's profile in a VM whose root installed something over
// the layer's, as a generation of the VM's own, with elements as Nix
// evaluates its list, and what its paths refer to.
func ownProfile(elements string, to ...string) (disk, refs) {
	return disk{
		rootLink: "-> profile-2-link", rootLink + "-2-link": "-> /nix/store/" + envOwn,
		"store/" + envOwn + "/bin/nix-store": nixProgram, "store/" + envOwn + "/bin/nix-instantiate": nixProgram,
		"store/" + envOwn + "/manifest.nix": "-> /nix/store/" + listOwn, "store/" + listOwn: elements,
	}, refs{envOwn: append([]string{listOwn}, to...), listOwn: to}
}

// with is r with more's records.
func (r refs) with(more refs) refs {
	out := maps.Clone(r)
	maps.Copy(out, more)
	return out
}

// scriptPart is the text of the function name in devvm's script at path,
// or of the line that sets the variable name, or "" when it has neither.
func scriptPart(t *testing.T, path, name string) string {
	t.Helper()
	b, err := fs.ReadFile(FS, path)
	must(t, err)
	return regexp.MustCompile(`(?m)^` + name + `(\(\) \{(.* \}$|\n(?s:.*?)^\}$)|=.*$)`).FindString(string(b))
}

// What prepare shares with the shim, its functions and the names of root's
// Nix profile, has the shim's own text, as a VM may be on a root whose shim
// has none of it.
func TestPrepareSharesTheShims(t *testing.T) {
	for _, name := range []string{
		"there", "folder", "probe", "full", "read_keys", "holds", "whiteout", "whiteout_stat", "pinned", "in_use", "has_link",
		"profiles", "root_links", "root_file",
	} {
		shim, ours := scriptPart(t, "slim/overlay-init", name), scriptPart(t, "guest/prepare.sh", name)
		if shim == "" || ours != shim {
			t.Errorf("%s is\n%s\nin prepare.sh, and\n%s\nin the shim", name, ours, shim)
		}
	}
}

// Prepare follows Nix's default profile through the same links as the shim,
// which decides by them whether root's profile stays, so what root
// installed is recorded wherever the shim finds the profile. Each reads the
// links of one /nix here, prepare as the VM shows it and the shim as an
// overlay of the VM's files and the layers' would.
func TestPrepareFollowsAsTheShim(t *testing.T) {
	const p = "var/nix/profiles/"
	store := "-> /nix/store/" + pathMine
	// chain is default leading to the store path through n links.
	chain := func(n int) disk {
		d := disk{p + "default": "-> default-1-link", fmt.Sprintf("%sdefault-%d-link", p, n-1): store}
		for i := 1; i < n-1; i++ {
			d[fmt.Sprintf("%sdefault-%d-link", p, i)] = fmt.Sprintf("-> default-%d-link", i+1)
		}
		return d
	}
	type layout struct {
		nix   disk
		links int    // how many links are read
		leads string // "" when it leads to no profile of root's
		lost  string // "1" when the shim says that it leads nowhere
	}
	views := map[string]layout{
		"none":               {},
		"a generation":       {nix: chain(2), links: 2, leads: pathMine},
		"the installer's":    {nix: disk{p + "default": "-> /nix/" + rootLink, rootLink: "-> profile-3-link", rootLink + "-3-link": store}, links: 3, leads: pathMine},
		"relative":           {nix: disk{p + "default": "-> per-user/root/profile", rootLink: store}, links: 2, leads: pathMine},
		"back to default":    {nix: disk{p + "default": "-> " + "/nix/" + rootLink, rootLink: "-> /nix/" + p + "default-1-link", p + "default-1-link": store}, links: 3, leads: pathMine},
		"a generation gone":  {nix: disk{p + "default": "-> default-7-link"}, links: 1, lost: "1"},
		"root's own gone":    {nix: disk{p + "default": "-> per-user/root/profile"}, links: 1, lost: "1"},
		"round":              {nix: disk{p + "default": "-> default"}, links: 40, lost: "1"},
		"round in two":       {nix: disk{p + "default": "-> per-user/root/profile", rootLink: "-> /nix/" + p + "default"}, links: 40, lost: "1"},
		"40 links":           {nix: chain(40), links: 40, leads: pathMine},
		"41 links":           {nix: chain(41), links: 40, lost: "1"},
		"a file":             {nix: disk{p + "default": "x"}},
		"up and back":        {nix: disk{p + "default": "-> ../profiles/default-1-link", p + "default-1-link": store}, links: 1},
		"another user's":     {nix: disk{p + "default": "-> per-user/me/profile", p + "per-user/me/profile": store}, links: 1},
		"root's channels":    {nix: disk{p + "default": "-> per-user/root/channels", p + "per-user/root/channels": store}, links: 1},
		"another profile":    {nix: disk{p + "default": "-> default-tools-1-link", p + "default-tools-1-link": store}, links: 1},
		"a profile's file":   {nix: disk{p + "default": "-> default-1-link/x", p + "default-1-link": store}, links: 1},
		"outside /nix":       {nix: disk{p + "default": "-> /home/me/default"}, links: 1},
		"outside, but alike": {nix: disk{p + "default": "-> /" + p + "default-1-link", p + "default-1-link": store}, links: 1},
		"through a link":     {nix: disk{p + "default": "-> per-user/root/profile", p + "per-user/root": "-> me", p + "per-user/me/profile": store}, links: 1, lost: "1"},
		"the profiles' link": {nix: disk{"var/nix/profiles": "-> elsewhere", "var/nix/elsewhere/default": store}},
	}
	var script strings.Builder
	script.WriteString("set -euo pipefail\nR=/nowhere\n")
	for _, name := range []string{"there", "folder", "has_link", "profiles", "root_links", "root_file"} {
		script.WriteString(scriptPart(t, "slim/overlay-init", name) + "\n")
	}
	script.WriteString(scriptPart(t, "guest/prepare.sh", "store_name") + "\n" + scriptPart(t, "guest/prepare.sh", "generation_path") + "\n" +
		scriptPart(t, "slim/overlay-init", "follow_default") + `
shows() { by=''; ! has_link "$1" "$2" || by=$1; }
readlink() { echo "${1#"$V/"}" >&3 && command readlink "$1"; }
V=$1
case $2 in
prepare) generation_path "$V" "$profiles/default" 3>&1 && echo "leads $was" ;;
shim) follow_default "$V" 3>&1 && echo "lost $lost" ;;
esac
`)
	for name, v := range views {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			disk{"store/" + pathMine + "/x": "x"}.with(v.nix).write(t, dir)
			for _, bash := range bashes(t) {
				follow := func(who string) (links []string, ends string) {
					out, err := exec.CommandContext(t.Context(), bash, "-c", script.String(), "bash", dir, who).CombinedOutput() //nolint:gosec // G204: devvm's own functions
					if err != nil {
						t.Fatalf("%s: %v\n%s", who, err, out)
					}
					links = strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
					return links[:len(links)-1], links[len(links)-1]
				}
				ours, leads := follow("prepare")
				shims, lost := follow("shim")
				if !slices.Equal(ours, shims) || len(ours) != v.links {
					t.Errorf("with %s, prepare reads %d links, %q, and the shim %d, %q, want %d", bash, len(ours), ours, len(shims), shims, v.links)
				}
				if leads != "leads "+v.leads || lost != "lost "+v.lost {
					t.Errorf("with %s, prepare says %q and the shim %q, want %q and %q", bash, leads, lost, "leads "+v.leads, "lost "+v.lost)
				}
			}
		})
	}
}

// What prepare writes is the start of the new system, with the VM's
// identity and every record of the old stack, read from its own disks, on
// 0.2.1's root and on a stack of today's with layers, and it changes
// nothing else on the disk but the stamp that 0.2.1's VMs lack. The keys
// have the modes that ssh asks for.
func TestPrepareRecords(t *testing.T) {
	to := []fakeLayer{{key: "eeeeeeeeeeee"}}
	for name, vm := range map[string]prepVM{
		"0.2.1's": {released: true, to: to},
		"layers":  {layers: twoLayers(), to: to},
		"base":    {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := prepSystem(vm.released, vm.layers).with(vm.disk)
			p := newPreparer(t, vm, false)
			for _, bash := range bashes(t) {
				after, out, _ := p.run(t, bash, before)
				want := before.with(disk{"system/stack": stamp(oldBase, vm.layers)}).with(prepNext(vm.released, vm.layers, vm.to, nil))
				if after.String() != want.String() {
					t.Errorf("with %s, the disk is\n%s\nwant\n%s\n%s", bash, after, want, out)
				}
				// Each layer is its own part of the disk alone, and nothing that's
				// the old stack's can be written.
				mounts := []string{"mount -t erofs -o ro " + p.root + "/dev/vdb " + p.root + "/run/devvm-prepare/root"}
				for i, l := range vm.layers {
					mounts = append(mounts, fmt.Sprintf("mount -t erofs -o ro,loop,offset=%d,sizelimit=%d %s/dev/vde %[3]s/run/devvm-prepare/layer%d", l.at<<20, l.size<<20, p.root, i+1))
				}
				if len(vm.layers) > 0 {
					mounts = append(mounts, "mount -t overlay overlay -o ro,lowerdir=")
				}
				for _, m := range mounts {
					if !hasCall(p.calls(t), m) {
						t.Errorf("no %q in\n%s", m, strings.Join(p.calls(t), "\n"))
					}
				}
				for f, mode := range map[string]fs.FileMode{"ssh/ssh_host_rsa_key": 0o600, "ssh/ssh_host_rsa_key.pub": 0o644, "machine-id": 0o444} {
					if fi, err := os.Stat(filepath.Join(p.root, "dev/vda.tree/system.next/upper/etc", f)); err != nil || fi.Mode() != mode {
						t.Errorf("%s: %v, %v, want %v", f, fi, err, mode)
					}
				}
				if !strings.Contains(out, "devvm-prepare uuid "+prepUUID+"\n") || !strings.Contains(out, "devvm-prepare room ") {
					t.Errorf("devvm isn't told the disk's UUID and its room:\n%s", out)
				}
			}
		})
	}
}
