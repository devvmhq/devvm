package assets

import (
	"bufio"
	"bytes"
	"cmp"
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
	"testing"
)

// prepNixVM is a VM on a nix layer, with own among its own Nix files, whose
// database says what refs do.
func prepNixVM(own disk, r refs) prepVM {
	return prepVM{layers: []fakeLayer{prepNixLayer("aaaaaaaaaaaa")}, to: []fakeLayer{nixLayer("cccccccccccc")}, disk: own.in("nix/upper").with(disk{"nix/work": "/"}), dump: prepNixRefs().with(r).dump()}
}

// leftovers is what earlier moves can leave on a VM's disk: a system that
// was prepared for another stack, one whose preparation stopped, what a
// finished move set aside, and its Docker data.
func leftovers() disk {
	return disk{
		"system.next/stack": thirdBase + "\n", "system.next/upper/var/lib/devvm/vm-id": prepID + "\n", "system.next/upper/x": "old",
		"system.next.tmp/upper/y": "half", "prepare.tmp/old.system.prev/z": "half", "system.prev/stack": thirdBase + "\n",
		"system.prev/upper/etc/older": "older", "docker.old/image/x": "x", "containerd.old/c": "c", "nix.tmp": "/",
		"seed.copied": "x", "docker.seed.tmp/a": "a", "containerd.seed.tmp/b": "b",
	}
}

// Wherever prepare stops, and however many runs do, one after another, the
// VM's system is whole, the next run ends with the same disk as one that
// never stopped, and the new stack's shim either takes a new system that's
// as whole as that run's or refuses the disk and leaves it as it was. The
// stops aren't picked: they're all the disks there are before each command
// that changes one, and with half of what it copies or deletes done.
func TestPrepareStops(t *testing.T) {
	own, more := ownProfile("mine-1.0 /nix/store/"+pathMine, pathMine)
	nix := prepNixVM(own.with(disk{"store/" + pathMine + "/f": "mine"}), more.with(refs{pathMine: {nixExtra}}))
	to := []fakeLayer{{key: "eeeeeeeeeeee", at: 0, size: 1}}
	for name, vm := range map[string]prepVM{
		"0.2.1's":   {released: true, to: to},
		"leftovers": {to: to, disk: leftovers(), args: []string{"drop-previous"}},
		// A boot on the new stack stopped right after its mark, and the next was
		// on 0.2.1's root, whose shim doesn't know the mark.
		"a move that moved nothing": {released: true, to: to, disk: disk{"system.handover": stamp(rootKey, to), "system/stack": oldBase + "\n"}.with(prepNext(true, nil, to, nil))},
		"Nix":                       nix,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bash := slimBash(t)
			p := newPreparer(t, vm, true)
			shim := newMachine(t, rootKey, vm.to, false)
			before := prepSystem(vm.released, vm.layers).with(vm.disk)
			want, _, _ := newPreparer(t, vm, false).run(t, bash, before)
			system := before.under("system/upper").String()
			// The next run deletes these two whole before it reads anything, and
			// the shim knows neither, so disks that only differ there are one.
			key := func(d disk) string {
				d = maps.Clone(d)
				for _, dir := range []string{"prepare.tmp", "system.next.tmp"} {
					if _, empty := d[dir]; empty || len(d.under(dir)) > 0 {
						d = d.with(disk{dir: ""}).with(disk{dir + "/some": "x"})
					}
				}
				return d.String()
			}
			seen := map[string]bool{key(before): true}
			for todo := []disk{before}; len(todo) > 0; todo = todo[1:] {
				d := todo[0]
				if got := d.under("system/upper").String(); got != system {
					t.Fatalf("a stop left the VM's system as\n%s", got)
				}
				after, out, stops := p.run(t, bash, d)
				if after.String() != want.String() {
					t.Fatalf("from the disk\n%s\nit ended with\n%s\nwant\n%s\n%s", d, after, want, out)
				}
				for _, s := range stops {
					if k := key(s); !seen[k] {
						seen[k] = true
						todo = append(todo, s)
					}
				}
				checkPrepared(t, bash, shim, d, want)
			}
			if len(seen) < 7 {
				t.Errorf("only %d disks, want a stop before each step", len(seen))
			}
			t.Logf("%d disks", len(seen))
		})
	}
}

// checkPrepared boots d on the stack that the VM is prepared for.
func checkPrepared(t *testing.T, bash string, shim *aMachine, d, want disk) {
	t.Helper()
	after, out, booted, _ := shim.boot(t, bash, d)
	whole := d["system.next/stack"] == want["system.next/stack"]
	if booted != whole {
		t.Errorf("booted %v, want %v, from the disk\n%s\n%s", booted, whole, d, out)
	}
	if !booted {
		if got := after.moving().String(); got != d.moving().String() {
			t.Errorf("a refused boot changed the disk\n%s\nto\n%s\n%s", d, got, out)
		}
		return
	}
	if got, next := after.under("system/upper").String(), want.under("system.next/upper").String(); got != next {
		t.Errorf("the VM got the system\n%s\nwant\n%s", got, next)
	}
	// The shim adds root's Nix profile to it.
	if after.under("system.prev/upper").with(disk{"nix": ""}).String() != d.under("system/upper").String() {
		t.Errorf("the VM's old system isn't whole in system.prev:\n%s", after)
	}
}

// A VM that can't be prepared, or that may hold a system of the user's where
// prepare would delete one, is refused with its disk as it was.
func TestPrepareRefuses(t *testing.T) {
	layers := twoLayers()
	for name, tc := range map[string]struct {
		vm    prepVM
		setup func(t *testing.T, p *preparer)
		args  []string // in the place of devvm's
		code  int      // 1 without it
		says  string
	}{
		"its system is another stack's": {vm: prepVM{disk: disk{"system/stack": thirdBase + "\n"}}, says: "another stack than the one it runs on"},
		"a system set aside":            {vm: prepVM{disk: disk{"system.prev/stack": thirdBase + "\n"}}, says: "set aside is still there"},
		"a move that's halfway": {
			vm:   prepVM{args: []string{"drop-previous"}, disk: disk{"system.handover": rootKey + "\n", "system.prev/upper/etc/mine": "the only one"}},
			says: "may be its own",
		},
		// 0.2.1's shim made an empty system in the place of the VM's.
		"a system in the place of the VM's": {
			vm:   prepVM{released: true, args: []string{"drop-previous"}, disk: disk{"system.prev/upper/etc/mine": "the only one"}},
			says: "may be its own",
		},
		"Nix files halfway":     {vm: prepVM{disk: disk{"nix.tmp/store/x": "x"}}, says: "nix.tmp on the VM's disk is in the way"},
		"a link to Nix files":   {vm: prepVM{disk: disk{"nix.tmp": "-> /home"}}, says: "nix.tmp on the VM's disk is in the way"},
		"a link to nothing":     {vm: prepVM{disk: disk{"nix.tmp": "-> gone"}}, says: "nix.tmp on the VM's disk is in the way"},
		"no ID":                 {vm: prepVM{disk: disk{"system/upper/var/lib/devvm/vm-id": ""}}, says: "has no system"},
		"another VM's ID":       {vm: prepVM{disk: disk{"system/upper/var/lib/devvm/vm-id": strings.Repeat("f", 32) + "\n"}}, says: "isn't the one that runs"},
		"a link for its system": {vm: prepVM{disk: disk{"system/upper/var/lib/devvm/vm-id": "", "system/upper/var/lib/devvm": "-> /srv"}}, says: "has no system"},
		"another base":          {args: []string{"base=" + rootKey, "layers=", "to=" + rootKey, "seed=0", "made=1"}, says: "another stack than the one it would move from"},
		"other layers":          {vm: prepVM{layers: layers}, args: []string{"base=" + oldBase, "layers=", "to=" + rootKey, "seed=0", "made=1"}, says: "another stack than the one it would move from"},
		"the VM's own mounts":   {setup: func(t *testing.T, p *preparer) { t.Helper(); relink(t, p, "proc/self/ns/mnt", "mnt:[1]") }, says: "in the VM's own mounts"},
		"another run":           {setup: func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "../locked", "") }, says: "another run"},
		"no disk":               {setup: func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "dev/vda.blkid", "") }, says: "no disk labelled devvm-disk"},
		"two disks": {setup: func(t *testing.T, p *preparer) {
			t.Helper()
			p.put(t, "dev/vdd.blkid", "TYPE=ext4\nLABEL=devvm-disk\n")
		}, says: "two disks labelled devvm-disk"},
		"another root":            {vm: prepVM{root: disk{"devvm/base-key": thirdBase + "\n"}}, says: "no disk has the root " + oldBase},
		"no layers disk":          {vm: prepVM{layers: layers}, setup: func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "dev/vde.blkid", "") }, says: "no disk has the layers"},
		"another layer":           {vm: prepVM{layers: []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: disk{"meta/key": "bbbbbbbbbbbb\n"}}}}, says: "another layer where aaaaaaaaaaaa should be"},
		"a layer with no list":    {vm: prepVM{layers: []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: disk{"meta/owned": "-> /etc/passwd"}}}}, says: "doesn't say which files are its own"},
		"no packages":             {vm: prepVM{root: disk{"var/lib/dpkg/status": ""}}, says: "no list of its packages"},
		"an empty package list":   {vm: prepVM{released: true, root: disk{"var/lib/dpkg/status": "x"}}, says: "lists no packages"},
		"a dump that isn't one":   {vm: dumping("not a path\n0\n1\n\n0\n"), says: "can't tell which store paths"},
		"a dump cut short":        {vm: dumping("/nix/store/" + pathMine + "\n0\n1\n\n2\n/nix/store/" + nixExtra + "\n"), says: "can't tell which store paths"},
		"an element with no path": {vm: elementsOf("mine-1.0\n"), says: "an element with no store path"},
		"an element elsewhere":    {vm: elementsOf("mine-1.0 /home/u/mine\n"), says: "isn't a store path"},
		"no room":                 {setup: func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "../free", "262143") }, code: 79, says: "the move needs"},
		"a system set aside, on a full disk": {
			vm: prepVM{disk: disk{"system.prev/stack": thirdBase + "\n"}}, setup: fullDisk,
			says: "set aside is still there",
		},
		"a daemon that stays, on a full disk": {vm: prepNixVM(nil, nil), setup: fullAtEnd(map[string]string{"../stuck": "nix-daemon.service\n", "../units": nixUnits}), says: "can't stop Nix's daemon"},
		"a build that stays, on a full disk":  {vm: prepNixVM(nil, nil), setup: fullAtEnd(map[string]string{"../daemons": "nix-daemon\n", "../deaf": ""}), says: "Nix's daemon doesn't stop"},
		"no packages, on a full disk":         {vm: prepVM{root: disk{"var/lib/dpkg/status": ""}}, setup: fullAtEnd(nil), says: "no list of its packages"},
		"a layer with no list, on a full disk": {
			vm:    prepVM{layers: []fakeLayer{{key: "aaaaaaaaaaaa", size: 1, files: disk{"meta/owned": "-> /etc/passwd"}}}},
			setup: fullAtEnd(nil), says: "doesn't say which files are its own",
		},
		"an element with no path, on a full disk": {vm: elementsOf("mine-1.0\n"), setup: fullDisk, says: "an element with no store path"},
		"an element elsewhere, on a full disk":    {vm: elementsOf("mine-1.0 /home/u/mine\n"), setup: fullDisk, says: "isn't a store path"},
		"a list elsewhere, on a full disk": {
			vm:    prepNixVM(disk{"var/nix/profiles/default": "-> /nix/store/" + envOwn, "store/" + envOwn + "/manifest.nix": "-> /home/u/list"}, nil),
			setup: fullDisk, says: "can't read what's in root's Nix profile",
		},
		"no Nix to read a profile, on a full disk": {
			vm:    prepVM{disk: disk{"nix/var/nix/profiles/default": "-> /nix/store/" + envOwn, "nix/store/" + envOwn + "/manifest.nix": "x"}},
			setup: fullDisk, says: "no Nix that can read it",
		},
		"a mark that stays, on a full disk": {vm: prepVM{disk: disk{"system.handover/" + immutableMark: "x"}}, setup: func(t *testing.T, p *preparer) {
			t.Helper()
			p.fake(t, "chattr", "exit 1")
			fullDisk(t, p)
		}, says: "system.handover on the VM's disk"},
		"no files left":          {setup: func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "../inodes", "8192") }, code: 79, says: "more files"},
		"no arguments":           {args: []string{}, says: "no layers="},
		"a key that isn't one":   {args: []string{"base=../x", "layers=", "to=" + rootKey, "seed=0", "made=1"}, says: "no base= key"},
		"a stack that isn't one": {args: []string{"base=" + oldBase, "layers=", "to=" + rootKey + " x", "seed=0", "made=1"}, says: "to= isn't"},
		"layers that aren't":     {args: []string{"base=" + oldBase, "layers=aaaaaaaaaaaa@0", "to=" + rootKey, "seed=0", "made=1"}, says: "layers= isn't"},
		"a seed that isn't":      {args: []string{"base=" + oldBase, "layers=", "to=" + rootKey, "seed=-1", "made=1"}, says: "seed= isn't"},
		"a time that isn't":      {args: []string{"base=" + oldBase, "layers=", "to=" + rootKey, "seed=0", "made=-1"}, says: "made= isn't"},
		"one said twice":         {args: []string{"base=" + oldBase, "base=" + rootKey}, says: "base is given twice"},
		"one it doesn't know":    {args: []string{"force"}, says: "not an argument: force"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPreparer(t, tc.vm, false)
			before := prepSystem(tc.vm.released, tc.vm.layers).with(tc.vm.disk)
			args := tc.args
			if args == nil {
				args = p.args()
			}
			for _, bash := range bashes(t) {
				p.reset(t, before)
				if tc.setup != nil {
					tc.setup(t, p)
				}
				after, out, code := p.prepare(t, bash, args...)
				if code != max(tc.code, 1) || !strings.Contains(out, tc.says) || strings.Contains(out, "devvm-prepare ready") {
					t.Errorf("with %s, exit %d, want %d and %q:\n%s", bash, code, max(tc.code, 1), tc.says, out)
				}
				if after.String() != before.String() && len(after.under("system.next")) > 0 {
					t.Errorf("it prepared the disk\n%s", after)
				}
				if !strings.Contains(out, "devvm-prepare room ") || tc.code != 0 {
					if after.String() != before.String() {
						t.Errorf("the disk was\n%s\nand is\n%s", before, after)
					}
				}
			}
		})
	}
}

// fullDisk has no room from the start, and fullAtEnd puts files, and has the
// disk fill up once prepare has checked its room.
func fullDisk(t *testing.T, p *preparer) { t.Helper(); p.put(t, "../free", "100") }

func fullAtEnd(files map[string]string) func(t *testing.T, p *preparer) {
	return func(t *testing.T, p *preparer) {
		t.Helper()
		for f, body := range files {
			p.put(t, f, body)
		}
		p.fake(t, "df", `[ ! -f "$R/filled" ] || { echo header; echo "/dev/vda 1 1 100 1% /"; exit 0; }
[ "$2" != -i ] || : > "$R/filled"`+"\n"+prepDfFake)
	}
}

// relink makes path a link to another place.
func relink(t *testing.T, p *preparer, path, to string) {
	t.Helper()
	must(t, os.Remove(filepath.Join(p.root, path)))
	must(t, os.Symlink(to, filepath.Join(p.root, path)))
}

// dumping is a VM whose database's dump is dump, and elementsOf one whose
// root's profile has the elements in list.
func dumping(dump string) prepVM {
	vm := prepNixVM(disk{"store/" + pathMine + "/f": "mine"}, nil)
	vm.dump = dump
	return vm
}

func elementsOf(list string) prepVM { return prepNixVM(ownProfile(list)) }

// The move needs as much room as the old system holds, as the new one gets
// the user's files again, the store paths it keeps, the Docker data it asks
// for and 256 MiB, and what prepare deletes counts as free. devvm hears
// both numbers, and one KiB less than the first is refused.
func TestPrepareRoom(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	to := []fakeLayer{{key: "eeeeeeeeeeee"}}
	for name, tc := range map[string]struct {
		vm          prepVM
		need, freed int // KiB, at least
	}{
		"a small system":        {need: 256 << 10},
		"a large system":        {vm: prepVM{disk: disk{"system/upper/srv/big": big}}, need: 259 << 10},
		"store paths to keep":   {vm: keeping(strings.Repeat("x", 5<<20)), need: 261 << 10},
		"Docker data asked for": {vm: prepVM{to: to, seed: "4194304"}, need: 260 << 10},
		"Docker data not asked for": {
			vm: prepVM{to: to, seed: "4194304", disk: disk{"docker/containers/0123/config.v2.json": "{}"}}, need: 256 << 10,
		},
		"an old system to delete": {vm: prepVM{args: []string{"drop-previous"}, disk: disk{"system.prev/upper/big": big}}, need: 256 << 10, freed: 3 << 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPreparer(t, tc.vm, false)
			before := prepSystem(false, tc.vm.layers).with(tc.vm.disk)
			need, free := 0, 0
			said := regexp.MustCompile(`(?m)^devvm-prepare room (\d+) (\d+)$`)
			try := func(kib int) int {
				p.put(t, "../free", strconv.Itoa(kib))
				p.reset(t, before)
				_, out, code := p.prepare(t, slimBash(t), p.args()...)
				m := said.FindStringSubmatch(out)
				if m == nil {
					t.Fatalf("exit %d, and no room said:\n%s", code, out)
				}
				need, _ = strconv.Atoi(m[1])
				free, _ = strconv.Atoi(m[2])
				return code
			}
			if code := try(10 << 20); code != 0 {
				t.Fatalf("exit %d with 10 GiB free", code)
			}
			freed := free>>10 - 10<<20
			// A file system's own bookkeeping is a little more than the files.
			if got := need >> 10; got < tc.need || got > tc.need+1024 || freed < tc.freed || freed > tc.freed+512 {
				t.Errorf("it needs %d KiB and frees %d, want %d and %d", got, freed, tc.need, tc.freed)
			}
			at := need>>10 - freed
			if code := try(at); code != 0 {
				t.Errorf("exit %d with just enough room", code)
			}
			if code := try(at - 1); code != 79 {
				t.Errorf("exit %d with 1 KiB too little, want 79", code)
			}
		})
	}
}

// keeping is a VM with a store path that needs one of its layer's, whose
// file is body.
func keeping(body string) prepVM {
	vm := prepNixVM(disk{"store/" + pathMine + "/f": "mine"}, refs{pathMine: {nixExtra}})
	vm.layers[0].files["meta/nix/store/"+nixExtra+"/f"] = body
	return vm
}

// A disk that fills up while prepare writes is said to be full, whatever
// failed on it, and keeps none of what was written.
func TestPrepareDiskFills(t *testing.T) {
	for _, cmd := range []string{"cp", "chown", "sort"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			vm := keeping("extra")
			// The room that the old system takes was counted as free, so it goes
			// before anything's copied.
			vm.disk, vm.args = vm.disk.with(disk{"system.prev/upper/big": "big", "docker.old/x": "x"}), []string{"drop-previous"}
			p := newPreparer(t, vm, false)
			p.fake(t, cmd, `echo 100 > "$T/free"; echo "no space left on device" >&2; exit 1`)
			before := prepSystem(false, vm.layers).with(vm.disk)
			p.reset(t, before)
			after, out, code := p.prepare(t, slimBash(t), p.args()...)
			if code != 79 || !strings.Contains(out, "the VM's disk is full") {
				t.Errorf("exit %d, want 79:\n%s", code, out)
			}
			gone := []string{"system.next", "system.next.tmp", "prepare.tmp", "system.prev", "docker.old"}
			if cmd == "sort" { // it fails at the old root's lists, or before
				gone = gone[:3]
			}
			for _, d := range gone {
				if len(after.under(d)) > 0 || after[d] != "" {
					t.Errorf("%s is still there:\n%s", d, after)
				}
			}
			if after.under("system/upper").String() != before.under("system/upper").String() {
				t.Errorf("the VM's system changed:\n%s", after)
			}
		})
	}
}

// Whatever status a command failed with, prepare's is 1, as devvm reads
// 79 alone as a disk without the room.
func TestPrepareExitStatus(t *testing.T) {
	for _, status := range []int{2, 79, 100} {
		p := newPreparer(t, prepVM{released: true}, false)
		p.fake(t, "dpkg-query", fmt.Sprintf("exit %d", status))
		p.reset(t, prepSystem(true, nil))
		want := 1
		if _, out, code := p.prepare(t, slimBash(t), p.args()...); code != want {
			t.Errorf("exit %d after a command's %d, want %d:\n%s", code, status, want, out)
		}
	}
}

// networks is Docker's database of networks, with those names.
func networks(names ...string) string {
	s := "\xed\xda\x0c\xed\x00"
	for _, n := range names {
		s += fmt.Sprintf("docker/network/v1.0/network/0e0b/\x00{\"addrSpace\":\"\",\"id\":\"0e0b\",\"name\":%q,\"networkType\":\"null\"}\x01", n)
	}
	return s
}

// The new layers' Docker data is asked for only when they bring some and the
// VM's holds no image, container, volume or network of the user's, and what
// can't be read counts as the user's.
func TestPrepareAsksForDockersData(t *testing.T) {
	const db = "docker/network/files/local-kv.db"
	ours := networks("bridge", "host", "none")
	for name, tc := range map[string]struct {
		data disk
		asks bool
		seed string
	}{
		"Docker that did nothing":    {data: disk{}, asks: true},
		"no Docker":                  {data: disk{"docker": "", "containerd": ""}, asks: true},
		"Docker that never ran":      {data: disk{"docker/network": ""}, asks: true},
		"no data in the new layers":  {data: disk{}, seed: "0"},
		"no bridge of Docker's own":  {data: disk{db: networks("none", "host")}, asks: true},
		"a network":                  {data: disk{db: networks("bridge", "host", "none", "mine")}},
		"one named after Docker's":   {data: disk{db: networks("bridge", "host", "none", "bridge2")}},
		"a database in another form": {data: disk{db: "bolt"}},
		"an empty one":               {data: disk{db: ""}.with(disk{"docker/network/files": "/"}), asks: true},
		"another file of networks":   {data: disk{"docker/network/files/v2.db": "x"}},
		"none that must be there":    {data: disk{db: networks("bridge", "none")}},
		"a link to the database":     {data: disk{db: "-> ../kept.db", "docker/network/kept.db": ours}},
		"a link to its folder":       {data: disk{"docker/network": ""}.with(disk{"docker/network": "-> /srv/net"})},
		"an image":                   {data: disk{"containerd/io.containerd.content.v1.content/blobs/sha256/0123": "b"}},
		"an image of its own containerd's": {
			data: disk{"docker/containerd/daemon/io.containerd.content.v1.content/blobs/sha256/0123": "b"},
		},
		"a container": {data: disk{"docker/containers/0123/config.v2.json": "{}"}},
		"a volume":    {data: disk{"docker/volumes/data/_data/x": "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seed := fakeLayer{key: "dddddddddddd", at: 0, size: 2, files: disk{"meta/seed/docker/image/db": "new"}}
			vm := prepVM{to: []fakeLayer{seed}, seed: cmp.Or(tc.seed, "4096"), disk: emptyDocker().with(disk{db: ours})}
			for q, body := range tc.data {
				vm.disk = vm.disk.with(disk{q: ""}).with(disk{q: body})
			}
			for _, bash := range bashes(t) {
				after, out, _ := newPreparer(t, vm, false).run(t, bash, prepSystem(false, nil).with(vm.disk))
				_, asks := after["system.next/upper/var/lib/devvm/move/seed"]
				if asks != tc.asks {
					t.Errorf("with %s, it asks %v, want %v:\n%s", bash, asks, tc.asks, out)
				}
				if !asks {
					continue
				}
				got, said, booted, _ := newMachine(t, rootKey, vm.to, false).boot(t, bash, after)
				if !booted || got["docker/image/db"] != "new" {
					t.Errorf("booted %v, and the VM doesn't have the new layers' Docker data:\n%s\n%s", booted, got, said)
				}
			}
		})
	}
}

// The daemons that prepare stops, in the order that it gives them back.
const (
	dockerUnits = "docker.socket\ndocker.service\ncontainerd.service\n"
	nixUnits    = "nix-daemon.socket\nnix-daemon.service\n"
)

// heldUnits is the units that can't start in the VM, and runningUnits the
// ones that run, each in order.
func (p *preparer) heldUnits(t *testing.T) string {
	t.Helper()
	confs, err := filepath.Glob(filepath.Join(p.root, "run/systemd/system/*.d/devvm-prepare.conf"))
	must(t, err)
	out := ""
	for _, c := range confs {
		out += strings.TrimSuffix(filepath.Base(filepath.Dir(c)), ".d") + "\n"
	}
	return sortedLines(out)
}

func (p *preparer) runningUnits(t *testing.T) string {
	t.Helper()
	return sortedLines(p.read(t, "../units"))
}

// sortedLines is s's lines in order, each once.
func sortedLines(s string) string {
	lines := strings.SplitAfter(s, "\n")
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), "")
}

// However prepare is stopped once it holds the VM's daemons, by a failure,
// a signal or a kill that nothing can catch, the VM gets them all back as
// they ran: at once, or by the next run, which may fail too, and before it
// does anything else. Nothing that's prepared is left.
func TestPrepareGivesDaemonsBack(t *testing.T) {
	vm := prepNixVM(nil, nil)
	vm.seed = "4096"
	for name, tc := range map[string]struct {
		kill  string // what the run gets as it writes the new system
		again string // a file of the harness's that fails the next run
	}{
		"a failure":                 {},
		"a lost connection":         {kill: "HUP"},
		"a broken pipe":             {kill: "PIPE"},
		"a stop":                    {kill: "TERM"},
		"a kill, then a failure":    {kill: "KILL", again: "cp.fails"},
		"a kill, then a refusal":    {kill: "KILL", again: "locals"},
		"a kill, then too few room": {kill: "KILL", again: "full"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPreparer(t, vm, false)
			p.fake(t, "cp", `[ ! -f "$T/cp.kill" ] || { s=$(/bin/cat "$T/cp.kill"); /bin/rm "$T/cp.kill"; kill -s "$s" "$PPID"; exit 0; }
[ ! -f "$T/cp.fails" ] && exec /bin/cp "$@"`)
			for _, bash := range bashes(t) {
				p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
				p.put(t, "../units", dockerUnits+nixUnits)
				p.put(t, "../free", "10485760")
				for _, f := range []string{"cp.fails", "cp.kill"} {
					must(t, os.RemoveAll(filepath.Join(p.dir, f)))
				}
				if tc.kill == "" {
					p.put(t, "../cp.fails", "")
				} else {
					p.put(t, "../cp.kill", tc.kill)
				}
				after, out, code := p.prepare(t, bash, p.args()...)
				if tc.again != "" {
					if held := p.heldUnits(t); held != sortedLines(dockerUnits+nixUnits) {
						t.Fatalf("with %s, the killed run held\n%s\n%s", bash, held, out)
					}
					must(t, os.RemoveAll(filepath.Join(p.root, "run/devvm-prepare"))) // its mounts went with it
					switch tc.again {
					case "cp.fails":
						p.put(t, "../cp.fails", "")
					case "locals":
						p.put(t, "dev/vda.tree/nix.tmp/x", "in the way")
					case "full":
						p.put(t, "../free", "1024")
					}
					after, out, code = p.prepare(t, bash, p.args()...)
				}
				if code == 0 || len(after.under("system.next")) > 0 {
					t.Errorf("with %s, exit %d, and the disk\n%s\n%s", bash, code, after, out)
				}
				if held, runs := p.heldUnits(t), p.runningUnits(t); held != "" || runs != sortedLines(dockerUnits+nixUnits) {
					t.Errorf("with %s, these can't start:\n%s\nand these run:\n%s\n%s", bash, held, runs, out)
				}
			}
		})
	}
}

// When devvm can't hear that the VM is ready, as the connection broke after
// the last line that got through, the VM isn't: nothing prepared is left, and
// it gets its daemons back.
func TestPrepareNotHeard(t *testing.T) {
	vm := prepNixVM(nil, nil)
	vm.seed = "4096"
	for _, bash := range bashes(t) {
		p := newPreparer(t, vm, false)
		p.fake(t, "sync", `while [ -e "$R/dev/vda.tree/system.next" ] && [ ! -e "$T/closed" ]; do /bin/sleep 0.01; done`)
		before := prepSystem(false, vm.layers).with(vm.disk)
		p.reset(t, before)
		p.put(t, "../units", dockerUnits+nixUnits)
		b, err := fs.ReadFile(FS, "guest/prepare.sh")
		must(t, err)
		cmd := exec.CommandContext(t.Context(), bash, append([]string{"-s", "--"}, p.args()...)...) //nolint:gosec // G204: devvm's own embedded script, with the test's arguments
		cmd.Env = []string{"DEVVM_SLIM_TEST=" + p.dir, "PATH=" + p.bin, "HOME=" + p.dir}
		cmd.Stdin = bytes.NewReader(b)
		out, in, err := os.Pipe()
		must(t, err)
		cmd.Stdout = in
		must(t, cmd.Start())
		must(t, in.Close())
		heard := bufio.NewScanner(out)
		for heard.Scan() {
			if strings.HasPrefix(heard.Text(), "devvm-prepare room ") {
				break
			}
		}
		must(t, out.Close())
		p.put(t, "../closed", "")
		err = cmd.Wait()
		after := readDisk(t, filepath.Join(p.root, "dev/vda.tree"))
		if held, runs := p.heldUnits(t), p.runningUnits(t); err == nil || len(after.under("system.next")) > 0 || held != "" || runs != sortedLines(dockerUnits+nixUnits) {
			t.Errorf("with %s, it ended with %v, these can't start:\n%s\nthese run:\n%s\nand the disk is\n%s", bash, err, held, runs, after)
		}
	}
}

// Once it says that the VM is ready, no signal makes that wrong: signals
// that come as it says so, before the line is out, leave the run to end
// well, with the VM prepared.
func TestPrepareReadyStays(t *testing.T) {
	for _, bash := range bashes(t) {
		p := newPreparer(t, prepVM{}, false)
		p.put(t, "../signal", `set -T; trap '[[ $BASH_COMMAND != echo*devvm-prepare*ready* ]] || { : > "$DEVVM_SLIM_TEST/sent"; for s in HUP INT TERM PIPE; do kill -s $s $$; done; }' DEBUG`)
		p.env = append(p.env, "BASH_ENV="+filepath.Join(p.dir, "signal"))
		p.reset(t, prepSystem(false, nil))
		after, out, code := p.prepare(t, bash, p.args()...)
		if _, err := os.Stat(filepath.Join(p.dir, "sent")); err != nil || code != 0 || !strings.HasSuffix(out, "devvm-prepare ready\n") || len(after.under("system.next")) == 0 {
			t.Errorf("with %s, the signal: %v, exit %d, and the disk\n%s\n%s", bash, err, code, after, out)
		}
	}
}

// A run that's killed as it gives the daemons back leaves the list of them
// to the next one, which does.
func TestPrepareKilledGivingBack(t *testing.T) {
	vm := prepNixVM(nil, nil)
	for _, bash := range bashes(t) {
		p := newPreparer(t, vm, false)
		p.fake(t, "sort", "exit 1")
		p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
		p.put(t, "../units", dockerUnits+nixUnits)
		p.put(t, "../cut", "")
		if _, out, code := p.prepare(t, bash, p.args()...); code != -1 || p.runningUnits(t) != sortedLines(dockerUnits) {
			t.Fatalf("with %s, exit %d, and these run:\n%s\n%s", bash, code, p.runningUnits(t), out)
		}
		if _, out, _ := p.prepare(t, bash, p.args()...); p.runningUnits(t) != sortedLines(dockerUnits+nixUnits) {
			t.Errorf("with %s, after the next run these run:\n%s\n%s", bash, p.runningUnits(t), out)
		}
	}
}

// A signal ends bash while its last rename goes on, and whether that comes
// before the cleanup's own or after it, no system.next is left, half
// deleted least of all.
func TestPrepareRenamesAfterItsEnd(t *testing.T) {
	const late = `D=$R/` + prepDisk + `
orphan() { [ ! -f "$T/orphan" ] || { /bin/rm "$T/orphan"; /bin/mv "$D/system.next.tmp" "$D/system.next" 2>/dev/null; }; }
`
	for name, fakes := range map[string]struct{ mv, rm string }{
		"before": {mv: `case $* in *"/prepare.tmp/"*) orphan ;; esac`},
		"after":  {rm: `case $* in *"/system.next.tmp"*) orphan ;; esac`},
		"last":   {rm: "orphan"},
		// And then the VM is cut off.
		"half deleted": {rm: `case $* in *"/system.next.tmp"*) [ ! -f "$T/orphan" ] || { /bin/rm -r "$D/system.next.tmp/stack"; orphan; kill -s KILL "$PPID"; } ;; esac`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, bash := range bashes(t) {
				p := newPreparer(t, prepVM{}, false)
				before := prepSystem(false, nil)
				p.reset(t, before)
				p.fake(t, "mv", late+`case $3 in */system.next) : > "$T/orphan"; kill -s TERM "$PPID"; exit 0 ;; esac`+"\n"+fakes.mv+"\n"+prepMvFake)
				p.fake(t, "rm", late+fakes.rm+"\n"+prepRmFake)
				after, out, code := p.prepare(t, bash, p.args()...)
				if code == 0 || after.String() != before.String() {
					t.Errorf("with %s, exit %d, and the disk\n%s\n%s", bash, code, after, out)
				}
			}
		})
	}
}

// Nothing is stopped before the list of what ran is there to give it back
// by, and a daemon whose start can't be held isn't taken for stopped.
func TestPrepareCantHold(t *testing.T) {
	vm := prepNixVM(nil, nil)
	for name, put := range map[string]string{
		"no list":           "run/devvm-prepare.nix.new/x",
		"no folder":         "run/systemd/system/nix-daemon.service.d",
		"no setting":        "run/systemd/system/nix-daemon.service.d/devvm-prepare.conf/x",
		"no reload":         "../reload.fails",
		"no answer of what": "../show.fails",
		"no state":          "mute",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, bash := range bashes(t) {
				p := newPreparer(t, vm, false)
				p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
				p.put(t, "../units", dockerUnits+nixUnits)
				p.put(t, put, "in the way")
				after, out, code := p.prepare(t, bash, p.args()...)
				if code != 1 || !strings.Contains(out, "can't stop Nix's daemon") || len(after.under("system.next")) > 0 {
					t.Errorf("with %s, exit %d, and the disk\n%s\n%s", bash, code, after, out)
				}
				if hasCall(p.calls(t), "systemctl stop") || p.runningUnits(t) != sortedLines(dockerUnits+nixUnits) {
					t.Errorf("with %s, it stopped units that it can't hold, and these run:\n%s\n%s", bash, p.runningUnits(t), out)
				}
			}
		})
	}
}

// A unit that was on its way up, and the user's own that require a daemon,
// one through the other or both daemons, run again too.
func TestPrepareGivesDependentsBack(t *testing.T) {
	vm := prepNixVM(nil, nil)
	vm.seed = "4096"
	for _, bash := range bashes(t) {
		p := newPreparer(t, vm, false)
		p.fake(t, "cp", "exit 1")
		p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
		p.put(t, "../units", "docker.socket\ndocker.service\napp.service\nweb.service\nboth.service\n"+nixUnits)
		p.put(t, "../starting", "containerd.service\n")
		p.put(t, "../requires", "app.service docker.service\nweb.service app.service\nidle.service docker.service\nboth.service docker.service\nboth.service nix-daemon.service\n")
		_, out, code := p.prepare(t, bash, p.args()...)
		if runs, want := p.runningUnits(t), sortedLines(dockerUnits+nixUnits+"app.service\nweb.service\nboth.service\n"); code != 1 || runs != want {
			t.Errorf("with %s, exit %d, and these run:\n%s\nwant\n%s\n%s", bash, code, runs, want, out)
		}
	}
}

// While what a run prepared is there, the daemons that it stopped for it
// stay stopped, since a boot on the new stack would take it: whatever ends
// the next run before it deletes that, they run again only once it's gone.
func TestPrepareHoldsWhilePrepared(t *testing.T) {
	vm := prepNixVM(nil, nil)
	vm.seed = "4096"
	for name, stop := range map[string]string{
		"a kill": `kill -s KILL "$PPID"; exit 1`, "a stop": `kill -s TERM "$PPID"; exit 1`, "a disk that won't mount": "exit 1",
		"a stack that won't mount": `case "$*" in *erofs*) exit 1 ;; esac`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, bash := range bashes(t) {
				p := newPreparer(t, vm, false)
				p.fake(t, "mount", `if [ -f "$T/stop.now" ]; then `+stop+"; fi\n"+prepMountFake)
				p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
				p.put(t, "../units", dockerUnits+nixUnits)
				if _, out, code := p.prepare(t, bash, p.args()...); code != 0 {
					t.Fatalf("exit %d:\n%s", code, out)
				}
				must(t, os.RemoveAll(filepath.Join(p.root, "run/devvm-prepare"))) // its mounts went with it
				p.put(t, "../stop.now", "")
				after, out, _ := p.prepare(t, bash, p.args()...)
				if held := p.heldUnits(t); held != sortedLines(dockerUnits+nixUnits) || p.runningUnits(t) != "" || after["system.next/stack"] == "" {
					t.Errorf("with %s, what's prepared is there (%q), and these can't start:\n%s\n%s", bash, after["system.next/stack"], held, out)
				}
				must(t, os.Remove(filepath.Join(p.dir, "stop.now")))
				must(t, os.RemoveAll(filepath.Join(p.root, "run/devvm-prepare")))
				p.put(t, "../free", "1024")
				after, out, code := p.prepare(t, bash, p.args()...)
				if held, runs := p.heldUnits(t), p.runningUnits(t); code != 79 || held != "" || runs != sortedLines(dockerUnits+nixUnits) || len(after.under("system.next")) > 0 {
					t.Errorf("with %s, exit %d, these can't start:\n%s\nand these run:\n%s\n%s", bash, code, held, runs, out)
				}
			}
		})
	}
}

// devvm sends the script on standard input, and bash runs what it has of
// one that's cut short, half a line included. So wherever the script ends
// early from main on, it runs no command at all, and it never says that it's
// ready, as its exit status may be 0. Before main are only settings and
// functions, where a cut can leave no more than half a word.
func TestPrepareCutShort(t *testing.T) {
	b, err := fs.ReadFile(FS, "guest/prepare.sh")
	must(t, err)
	bash, vm := slimBash(t), prepVM{}
	run := func(t *testing.T, p *preparer, script []byte) (string, error) {
		t.Helper()
		p.put(t, "../calls", "")
		cmd := exec.CommandContext(t.Context(), bash, append([]string{"-s", "--"}, p.args()...)...) //nolint:gosec // G204: devvm's own embedded script, with the test's arguments
		cmd.Env = []string{"DEVVM_SLIM_TEST=" + p.dir, "PATH=" + p.bin, "HOME=" + p.dir}
		cmd.Stdin = bytes.NewReader(script)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	from := bytes.Index(b, []byte("\nmain() {"))
	if from < 0 {
		t.Fatal("the script has no main")
	}
	const parts = 8
	for part := range parts {
		t.Run(strconv.Itoa(part), func(t *testing.T) {
			t.Parallel()
			p := newPreparer(t, vm, false)
			p.reset(t, prepSystem(false, nil))
			// Without its last byte, a newline, it's whole.
			for end := from + part; end < len(b)-1; end += parts {
				if out, err := run(t, p, b[:end]); p.calls(t)[0] != "" || strings.Contains(out, "devvm-prepare ready") {
					t.Fatalf("cut after %q, it ran %v (%v):\n%s", b[max(0, end-40):end], p.calls(t), err, out)
				}
			}
			if out, err := run(t, p, b); err != nil || !strings.HasSuffix(out, "devvm-prepare ready\n") {
				t.Errorf("the whole script fails: %v\n%s", err, out)
			}
		})
	}
}

// Nix's daemon makes no path between prepare's last look at the store and
// the VM's next boot, for a VM on Nix layers, and neither do its builds,
// which outlive the unit. A VM with no such layer keeps its daemon.
func TestPrepareStopsNix(t *testing.T) {
	for name, tc := range map[string]struct {
		plain bool
		put   map[string]string
		code  int
		held  string
		says  string
	}{
		"its daemon":          {held: nixUnits},
		"with a build":        {put: map[string]string{"daemons": "nix-daemon\n"}, held: nixUnits},
		"a build that stays":  {put: map[string]string{"daemons": "nix-daemon\n", "deaf": ""}, code: 1, says: "Nix's daemon doesn't stop"},
		"a unit that stays":   {put: map[string]string{"stuck": "nix-daemon.socket\n"}, code: 1, says: "can't stop Nix's daemon"},
		"no state after it":   {put: map[string]string{"late": `: > "$R/mute"`}, code: 1, says: "can't stop Nix's daemon"},
		"no layer with Nix":   {plain: true},
		"Nix without a layer": {plain: true, put: map[string]string{"daemons": "nix-daemon\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := prepNixVM(nil, nil)
			if tc.plain {
				vm = prepVM{disk: prepNixFiles().in("nix")}
			}
			p := newPreparer(t, vm, false)
			for _, bash := range bashes(t) {
				p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
				p.put(t, "../units", dockerUnits+nixUnits)
				for f, body := range tc.put {
					p.put(t, "../"+f, body)
				}
				_, out, code := p.prepare(t, bash, p.args()...)
				running := dockerUnits + nixUnits
				if tc.held != "" {
					running = dockerUnits
				}
				if held, runs := p.heldUnits(t), p.runningUnits(t); code != tc.code || !strings.Contains(out, tc.says) || held != sortedLines(tc.held) || runs != sortedLines(running) {
					t.Errorf("with %s, exit %d, these can't start:\n%s\nand these run:\n%s\n%s", bash, code, held, runs, out)
				}
			}
		})
	}
}

// A path that a command of root's adds while the store's files are copied
// is seen at the next look, and what it needs of the layers comes too.
func TestPrepareLooksAgain(t *testing.T) {
	vm := prepNixVM(disk{"store/" + pathMine + "/f": "mine"}, refs{pathMine: {nixGlibc}})
	for _, bash := range bashes(t) {
		p := newPreparer(t, vm, false)
		p.fake(t, "chown", `if [ -f "$T/late.dump" ]; then
  /bin/mv "$T/late.dump" "$T/dump"
  for d in "$R/dev/vda.tree/nix/upper" "$R/nix"; do /bin/mkdir "$d/store/`+pathOther+`"; echo other > "$d/store/`+pathOther+`/f"; done
fi
`+prepChownFake)
		p.put(t, "../late.dump", prepNixRefs().with(refs{pathMine: {nixGlibc}, pathOther: {nixExtra}}).dump())
		after, out, _ := p.run(t, bash, prepSystem(false, vm.layers).with(vm.disk))
		for _, f := range []string{nixGlibc + "/lib/libc.so", nixExtra + "/f", pathOther + "/f"} {
			if after["nix/upper/store/"+f] == "" {
				t.Errorf("with %s, the VM hasn't its own %s:\n%s", bash, f, out)
			}
		}
	}
}

// What an earlier run prepared says what the VM was then, so a run that
// can't go on takes it away, and one that fails after it gave its own a
// name takes that away.
func TestPrepareLeavesNothingPrepared(t *testing.T) {
	stale := prepNext(false, nil, nil, disk{"seed": "x"})
	for name, setup := range map[string]func(t *testing.T, p *preparer){
		"too little room": func(t *testing.T, p *preparer) { t.Helper(); p.put(t, "../free", "1024") },
		"a sync at the end": func(t *testing.T, p *preparer) {
			t.Helper()
			p.fake(t, "sync", `[ ! -e "$R/dev/vda.tree/system.next" ]`)
		},
		"a name it can't give": func(t *testing.T, p *preparer) {
			t.Helper()
			p.fake(t, "mv", `case $3 in */disk/system.next) exit 1 ;; esac`+"\n"+prepMvFake)
		},
	} {
		for _, bash := range bashes(t) {
			p := newPreparer(t, prepVM{}, false)
			setup(t, p)
			before := prepSystem(false, nil)
			p.reset(t, before.with(stale))
			after, out, code := p.prepare(t, bash, p.args()...)
			if code == 0 || after.String() != before.String() {
				t.Errorf("%s, with %s: exit %d, and the disk\n%s\n%s", name, bash, code, after, out)
			}
		}
	}
}

// Docker makes nothing between prepare's last look and the VM's next boot,
// as the shim can't see a network made then: it's stopped before that
// look, can't start, and stays so only when the VM gets the new layers'
// data. Any other end gives the VM back the Docker it ran, and a VM whose
// data isn't asked for never loses it.
func TestPrepareStopsDocker(t *testing.T) {
	const late = "docker/network/files/local-kv.db"
	ours := networks("bridge", "host", "none")
	for name, tc := range map[string]struct {
		data  disk
		seed  string
		put   map[string]string // files of the harness's
		asks  bool
		stops bool
	}{
		"it holds nothing":          {seed: "4096", asks: true, stops: true},
		"no data in the new layers": {},
		"it holds a container":      {seed: "4096", data: disk{"docker/containers/0123/config.v2.json": "{}"}},
		"a network made meanwhile":  {seed: "4096", put: map[string]string{"late": `printf '%s' '` + strings.ReplaceAll(networks("host", "mine"), "\x00", "") + `' > "$R/dev/vda.tree/` + late + `"`}, stops: true},
		"a daemon of root's own":    {seed: "4096", put: map[string]string{"daemons": "dockerd\n"}, stops: true},
		"a containerd of root's":    {seed: "4096", put: map[string]string{"daemons": "containerd\n"}, stops: true},
		"a unit that doesn't stop":  {seed: "4096", put: map[string]string{"stuck": "containerd.service\n"}, stops: true},
		"no answer from pgrep":      {seed: "4096", put: map[string]string{"pgrep.fails": ""}, stops: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := prepVM{seed: tc.seed, disk: emptyDocker().with(disk{late: ours}).with(tc.data)}
			p := newPreparer(t, vm, false)
			for _, bash := range bashes(t) {
				p.reset(t, prepSystem(false, nil).with(vm.disk))
				p.put(t, "../units", dockerUnits+nixUnits)
				for f, body := range tc.put {
					p.put(t, "../"+f, body)
				}
				after, out, code := p.prepare(t, bash, p.args()...)
				_, asks := after["system.next/upper/var/lib/devvm/move/seed"]
				stopped := hasCall(p.calls(t), "systemctl stop docker.socket docker.service containerd.service")
				if code != 0 || asks != tc.asks || stopped != tc.stops {
					t.Errorf("with %s, exit %d, it asks %v, want %v, and Docker was stopped: %v, want %v\n%s", bash, code, asks, tc.asks, stopped, tc.stops, out)
				}
				held, running := "", dockerUnits+nixUnits
				if tc.asks {
					held, running = dockerUnits, nixUnits
				}
				if h, r := p.heldUnits(t), p.runningUnits(t); h != sortedLines(held) || r != sortedLines(running) {
					t.Errorf("with %s, these can't start:\n%s\nand these run:\n%s\n%s", bash, h, r, out)
				}
			}
		})
	}
}

// What root installed in Nix's default profile is recorded by name and
// store paths: what it has and the profile that the VM's layer gave it
// doesn't. Among 0.2.1's files, that one is the newest from before the VM's
// first boot, and on any other VM the layers' own.
func TestPrepareRootsInstalls(t *testing.T) {
	const layers = "nix-2.36.1 /nix/store/"
	mine, other := "/nix/store/"+pathMine, "/nix/store/"+pathOther
	own := func(list string, more disk) disk {
		d, _ := ownProfile(list)
		return d.with(more)
	}
	json := disk{"store/" + envOwn + "/manifest.nix": ""}
	plain := func(d disk) disk { return prepNixFiles().with(d) }
	for name, tc := range map[string]struct {
		nix      disk
		form     string // "over" a layer's Nix, "plain" as 0.2.1 has it, or "alone", a VM of today's with none
		times    string
		want     string
		recorded string // a line it logs
		shown    disk   // more of the VM's files
		made     string // when devvm made the VM
	}{
		"nothing":                          {form: "over"},
		"one more":                         {form: "over", nix: own(layers+nixA+"\nmine-1.0 "+mine+"\n", nil), want: "mine-1.0 " + mine + "\n"},
		"two outputs":                      {form: "over", nix: own("mine-1.0 "+mine+" "+other, nil), want: "mine-1.0 " + mine + " " + other + "\n"},
		"a newer Nix":                      {form: "over", nix: own("nix-2.37.0 "+mine, nil), want: "nix-2.37.0 " + mine + "\n"},
		"nix profile's":                    {form: "over", nix: own("", json.with(disk{"store/" + envOwn + "/manifest.json": "mine " + mine + "\nnix /nix/store/" + nixA})), want: "mine " + mine + "\n"},
		"the layer's with one more output": {form: "over", nix: own(layers+nixA+" "+mine, nil), want: layers + nixA + " " + mine + "\n"},
		"no name":                          {form: "over", nix: own("- "+mine, nil), want: "mine-1.0 " + mine + "\n"},
		"a name that's a path": {
			form: "over", nix: own("../../etc "+mine+"\n.. "+other, nil), want: "mine-1.0 " + mine + "\nother-1.0 " + other + "\n",
		},
		"set to one package": {
			form: "over", want: "mine-1.0 " + mine + "\n",
			nix: disk{rootLink: "-> profile-2-link", rootLink + "-2-link": "-> " + mine, "store/" + pathMine + "/bin/mine": "x"},
		},
		"back on the layer's":  {form: "over", nix: disk{rootLink: "-> profile-1-link"}},
		"by its whole path":    {form: "over", nix: own("mine-1.0 "+mine, disk{rootLink: "-> /nix/" + rootLink + "-2-link"}), want: "mine-1.0 " + mine + "\n"},
		"by a relative link":   {form: "over", nix: own("mine-1.0 "+mine, disk{"var/nix/profiles/default": "-> per-user/root/profile"}), want: "mine-1.0 " + mine + "\n"},
		"leads nowhere":        {form: "over", nix: disk{"var/nix/profiles/default": "-> default-7-link"}, recorded: "leads to no profile"},
		"root's own is broken": {form: "over", nix: disk{rootLink: "-> profile-7-link"}, recorded: "leads to no profile"},
		"broken, and Nix gone": {form: "over", nix: disk{rootLink: "-> profile-7-link", "store/" + envA: whiteoutMark}, recorded: "leads to no profile"},
		// nix-env -p default, whose generations are beside default.
		"in default itself": {
			form: "over", want: "other-1.0 " + other + "\n",
			nix: disk{"var/nix/profiles/default": "-> default-1-link", "var/nix/profiles/default-1-link": "-> " + other, "store/" + pathOther + "/bin/other": "x"},
		},
		"in both places": {
			form: "over", want: "other-1.0 " + other + "\nmine-1.0 " + mine + "\n",
			nix: own(layers+nixA+"\nmine-1.0 "+mine+"\nagain "+other, disk{
				"var/nix/profiles/default": "-> default-1-link", "var/nix/profiles/default-1-link": "-> " + other, "store/" + pathOther + "/bin/other": "x",
			}),
		},
		"read by a Nix in no profile": {
			form: "alone", want: "mine-1.0 " + mine + "\n", shown: disk{"usr/bin/nix-store": nixProgram, "usr/bin/nix-instantiate": nixProgram},
			nix: own("mine-1.0 "+mine, disk{"store/" + envOwn + "/bin": ""}),
		},
		"leads out of /nix": {form: "over", nix: disk{"var/nix/profiles/default": "-> ../../../../home/u/p"}, recorded: "leads to no profile"},
		"goes round":        {form: "over", nix: disk{"var/nix/profiles/default": "-> default"}, recorded: "leads to no profile"},
		"leads to another user's": {
			form: "over", recorded: "leads to no profile",
			nix: disk{"var/nix/profiles/default": "-> /nix/var/nix/profiles/per-user/me/profile", "var/nix/profiles/per-user/me/profile": "-> " + mine, "store/" + pathMine + "/bin/mine": "x"},
		},
		"its path is gone": {form: "over", nix: disk{"var/nix/profiles/default": "-> /nix/store/" + pathOther}, recorded: "leads to no profile"},

		"0.2.1's alone":    {form: "plain", nix: plain(nil)},
		"0.2.1's and more": {form: "plain", nix: plain(own(layers+nixA+"\nmine-1.0 "+mine, nil)), times: "profile-2-link 9000\n", want: "mine-1.0 " + mine + "\n"},
		// The clock was months behind at the first boot, as a Mac's can be.
		"0.2.1's on a clock that was behind": {
			form: "plain", nix: plain(own(layers+nixA+"\nmine-1.0 "+mine, nil)), made: "6000",
			times: "vm-id 1000\n" + rootLink + "-1-link 3000\nprofile-2-link 9000\n", want: "mine-1.0 " + mine + "\n",
		},
		"0.2.1's with two generations": {
			form: "plain", times: "profile-11-link 9000\n", want: "mine-1.0 " + mine + "\n",
			nix: plain(own(layers+nixA+"\nmine-1.0 "+mine, disk{
				rootLink: "-> profile-11-link", rootLink + "-11-link": "-> /nix/store/" + envOwn, rootLink + "-10-link": "-> /nix/store/" + envA,
				rootLink + "-1-link": "-> /nix/store/" + nixGlibc, rootLink + "-2-link": "", rootLink + "-9-link": "-> /nix/store/" + nixGlibc,
				rootLink + "-tools-12-link": "-> /nix/store/" + nixGlibc, rootLink + "-99999999999999999999-link": "-> /nix/store/" + nixGlibc,
			})),
		},
		"0.2.1's and more in default itself": {
			form: "plain", times: "default-1-link 9000\nprofiles/default 9000\n", want: "other-1.0 " + other + "\n",
			nix: plain(disk{"var/nix/profiles/default": "-> default-1-link", "var/nix/profiles/default-1-link": "-> " + other, "store/" + pathOther + "/bin/other": "x"}),
		},
		"0.2.1's without its layer's generation": {
			form: "plain", nix: plain(own(layers+nixA+"\nmine-1.0 "+mine, nil)).with(disk{rootLink + "-1-link": ""}), times: "profile-2-link 9000\n",
			want: layers + nixA + "\nmine-1.0 " + mine + "\n",
		},
		// A move writes the VM's ID again, so its time says nothing of them.
		"a VM that lost its nix layer": {
			form: "alone", nix: plain(own(layers+nixA+"\nmine-1.0 "+mine, nil)), want: layers + nixA + "\nmine-1.0 " + mine + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := prepNixVM(tc.nix, nil)
			if tc.form != "over" {
				vm = prepVM{released: tc.form == "plain", disk: tc.nix.in("nix")}
			}
			vm.shown, vm.made = tc.shown, tc.made
			p := newPreparer(t, vm, false)
			p.put(t, "../times", "var/lib/devvm/vm-id 5000\n"+tc.times)
			for _, bash := range bashes(t) {
				after, out, _ := p.run(t, bash, prepSystem(vm.released, vm.layers).with(vm.disk))
				if got := after["system.next/upper/var/lib/devvm/move/nix-root"]; got != tc.want || !strings.Contains(out, tc.recorded) {
					t.Errorf("with %s, it recorded\n%s\nwant\n%s\n%s", bash, got, tc.want, out)
				}
			}
		})
	}
}

// The VM's own files get every store path of the old layers that one it
// keeps refers to, whole, as Nix's daemon never starts on a database whose
// paths refer to one that's gone. The VM keeps what's in its own files,
// what its roots lead to and all of its default profile, and nothing else
// is copied, such as a path that only its layer kept.
func TestPrepareKeepsStorePaths(t *testing.T) {
	mine := disk{"store/" + pathMine + "/f": "mine"}
	onExtra := refs{pathMine: {pathMine, nixExtra}}
	profile, profileRefs := ownProfile("nix-2.36.1 /nix/store/"+nixA, nixA)
	extra := []string{nixExtra, nixGlibc}
	for name, tc := range map[string]struct {
		nix   disk
		refs  refs
		shown disk // more of the VM's files
		keeps []string
	}{
		"nothing of its own":         {},
		"a path on the layer's":      {nix: mine, refs: onExtra, keeps: extra},
		"a path on its own":          {nix: mine, refs: refs{pathMine: nil}},
		"two that refer in a circle": {nix: mine.with(disk{"store/" + pathOther + "/f": "x"}), refs: refs{pathMine: {pathOther}, pathOther: {pathMine, nixGlibc}}, keeps: []string{nixGlibc}},
		"one that Nix doesn't know":  {nix: disk{"store/" + pathHalf + "/f": "x"}},
		"one that's deleted":         {nix: disk{"store/" + nixExtra: whiteoutMark}},
		"its default profile":        {nix: profile, refs: profileRefs, keeps: []string{nixA, nixGlibc}},
		"back on the layer's":        {nix: disk{rootLink: "-> profile-1-link"}, keeps: []string{envA, listA, nixA, nixGlibc}},
		"a root of its own":          {nix: disk{"var/nix/gcroots/mine": "-> /nix/store/" + nixExtra}, keeps: extra},
		"a root below a path":        {nix: disk{"var/nix/gcroots/mine": "-> /nix/store/" + nixExtra + "/f"}, keeps: extra},
		"a root that's a file":       {nix: disk{"var/nix/gcroots/" + nixExtra: "x"}, keeps: extra},
		"a root through the home":    {nix: disk{"var/nix/gcroots/auto/0123": "-> /home/u/result"}, shown: disk{"home/u/result": "-> /nix/store/" + nixExtra}, keeps: extra},
		"a root to a file there":     {nix: disk{"var/nix/gcroots/auto/0123": "-> /home/u/result"}, shown: disk{"home/u/result": "/nix/store/" + nixExtra}},
		"a root that's gone":         {nix: disk{"var/nix/gcroots/auto/0123": "-> /home/u/result"}},
		"a user's profile":           {nix: disk{"var/nix/profiles/per-user/u/p": "-> p-1-link", "var/nix/profiles/per-user/u/p-1-link": "-> /nix/store/" + nixExtra}, keeps: extra},
		"a root out of the store":    {nix: disk{"var/nix/gcroots/x": "-> /nix/store/../../etc", "var/nix/gcroots/y\n/nix/store/" + nixExtra: "-> /etc/passwd"}},
		"one that's partly its own":  {nix: mine.with(disk{"store/" + nixGlibc + "/lib/libc.so": "libc"}), refs: onExtra, keeps: extra},
		"a profile with no more Nix": {nix: mine.with(disk{"var/nix/profiles/default": whiteoutMark}), refs: onExtra, keeps: extra},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vm := prepNixVM(tc.nix, tc.refs)
			vm.shown = tc.shown
			before := prepSystem(false, vm.layers).with(vm.disk)
			want := maps.Clone(vm.disk)
			for _, p := range tc.keeps {
				want = want.with(prepNixFiles().under("store/" + p).in("nix/upper/store/" + p))
				if body, file := prepNixFiles()["store/"+p]; file {
					want["nix/upper/store/"+p] = body
				}
			}
			for _, bash := range bashes(t) {
				p := newPreparer(t, vm, false)
				after, out, _ := p.run(t, bash, before)
				got := after.under("nix").in("nix")
				for f := range got {
					if strings.Contains(f, "/bin/nix") {
						got[f] = nixProgram // a copy of the harness's
					}
				}
				if got.String() != want.under("nix").in("nix").String() {
					t.Errorf("with %s, the VM's Nix files are\n%s\nwant\n%s\n%s", bash, got, want, out)
				}
			}
		})
	}
}

// Where no Nix can say what refers to what, the VM keeps every store path
// that it shows.
func TestPrepareKeepsAllWithoutNix(t *testing.T) {
	layer := fakeLayer{key: "aaaaaaaaaaaa", at: 0, size: 1, files: disk{
		"store/" + nixGlibc + "/lib/libc.so": "libc", "store/" + nixExtra + "/f": "extra",
	}.in("meta/nix")}
	vm := prepVM{layers: []fakeLayer{layer}, disk: disk{"nix/upper/store/" + nixExtra: whiteoutMark}}
	for _, bash := range bashes(t) {
		after, out, _ := newPreparer(t, vm, false).run(t, bash, prepSystem(false, vm.layers).with(vm.disk))
		want := disk{"store/" + nixExtra: whiteoutMark, "store/" + nixGlibc + "/lib/libc.so": "libc"}
		if got := after.under("nix/upper").String(); got != want.String() {
			t.Errorf("with %s, the VM's Nix files are\n%s\nwant\n%s\n%s", bash, got, want, out)
		}
	}
}

// A store path that wasn't copied, or not whole, stops prepare before the
// VM has anything to move to.
func TestPrepareCopyUpFails(t *testing.T) {
	for _, how := range []string{"chown.fails", "chown.skips"} {
		vm := keeping("extra")
		p := newPreparer(t, vm, false)
		p.put(t, "../"+how, "")
		p.reset(t, prepSystem(false, vm.layers).with(vm.disk))
		after, out, code := p.prepare(t, slimBash(t), p.args()...)
		if code != 1 || !strings.Contains(out, "kept") && !strings.Contains(out, "can't keep") || len(after.under("system.next")) > 0 {
			t.Errorf("%s: exit %d, want 1 and nothing prepared:\n%s", how, code, out)
		}
	}
}

// The VM keeps its identity whatever its user made of the files: a host key
// that's a link is a file in the new system, a link that leads nowhere and
// a machine ID that isn't one are left out, for the boot to make, and a
// certificate is as public as a key's public half.
func TestPrepareIdentity(t *testing.T) {
	vm := prepVM{shown: disk{
		"srv/key": "elsewhere\n", "etc/ssh/ssh_host_ed25519_key": "-> ../../srv/key", "etc/ssh/ssh_host_gone_key": "-> /nowhere",
		"etc/ssh/ssh_host_rsa_key-cert.pub": "cert\n", "etc/ssh/ssh_host_dir/x": "x", "etc/machine-id": "uninitialized\n",
	}}
	want := disk{
		"ssh/ssh_host_rsa_key": "secret\n", "ssh/ssh_host_rsa_key.pub": "public\n", "ssh/ssh_host_ed25519_key": "elsewhere\n", "ssh/ssh_host_rsa_key-cert.pub": "cert\n",
	}
	for _, bash := range bashes(t) {
		p := newPreparer(t, vm, false)
		after, out, _ := p.run(t, bash, prepSystem(false, nil))
		if got := after.under("system.next/upper/etc").String(); got != want.String() {
			t.Errorf("with %s, the new system has\n%s\nwant\n%s\n%s", bash, got, want, out)
		}
		for f, mode := range map[string]os.FileMode{"ssh_host_ed25519_key": 0o600, "ssh_host_rsa_key-cert.pub": 0o644} {
			if fi, err := os.Lstat(filepath.Join(p.root, "dev/vda.tree/system.next/upper/etc/ssh", f)); err != nil || fi.Mode() != mode {
				t.Errorf("%s: %v, %v, want %v", f, fi, err, mode)
			}
		}
	}
}

// What an earlier move left goes even where the user made it immutable, and
// what can't be deleted stops prepare with the VM's system as it was.
func TestPrepareImmutableLeftovers(t *testing.T) {
	vm := prepVM{args: []string{"drop-previous"}, disk: leftovers().with(disk{
		"system.prev/" + immutableMark: "x", "system.prev/upper/etc/" + immutableMark: "x", "docker.old/" + immutableMark: "x",
	})}
	before := prepSystem(false, nil).with(vm.disk)
	p := newPreparer(t, vm, false)
	after, out, _ := p.run(t, slimBash(t), before)
	if want := prepSystem(false, nil).with(prepNext(false, nil, nil, nil)); after.String() != want.String() {
		t.Errorf("the disk is\n%s\nwant\n%s\n%s", after, want, out)
	}
	p.put(t, "../chattr.fails", "")
	p.reset(t, before)
	after, out, code := p.prepare(t, slimBash(t), p.args()...)
	if code != 1 || !strings.Contains(out, "can't delete") || len(after.under("system.next")) > 0 || after["system/upper/etc/mine"] == "" {
		t.Errorf("exit %d, want 1 and nothing prepared:\n%s", code, out)
	}
}

// What prepare wrote is on the disk before system.next has its name, and
// the name before devvm hears that the VM is ready. The stamp's bytes are
// there before its name too, and a begun move's mark goes before the system
// it names.
func TestPrepareSyncs(t *testing.T) {
	vm := prepVM{released: true, disk: disk{"system.handover": rootKey + "\n"}.with(prepNext(true, nil, nil, nil))}
	p := newPreparer(t, vm, false)
	p.run(t, slimBash(t), prepSystem(true, nil).with(vm.disk))
	var got []string
	for _, c := range p.calls(t) {
		c = strings.ReplaceAll(c, filepath.Join(p.root, prepDisk)+"/", "")
		if strings.HasPrefix(c, "sync") || strings.HasPrefix(c, "mv ") {
			got = append(got, strings.TrimSpace(c))
		}
	}
	want := []string{
		"mv -T system.handover prepare.tmp/old.system.handover", "sync", "mv -T system.next prepare.tmp/old.system.next", "sync",
		"sync system/stack.new", "mv system/stack.new system/stack", "sync", "mv -T system.next.tmp system.next", "sync",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the steps\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
