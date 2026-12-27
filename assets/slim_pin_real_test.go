package assets

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// pinRealEnv has TestSlimPinReal build with real apt, dpkg and
// mmdebstrap, as root, in copies of this machine's own system that stand
// for build VMs, from Ubuntu's archive and its snapshot service: what a
// throwaway container of Ubuntu is for (contributing/tests.md). Without
// it, the harness's fakes stand for apt.
const pinRealEnv = "DEVVM_PIN_REAL"

// The pin the real builds record at: a snapshot whose -updates versions
// Ubuntu's archive pool has since dropped for newer ones (perl-base
// 5.40.1-7ubuntu0.4 among them), so only the snapshot service, or devvm's
// cache, still has those.
const (
	realPin      = "20261116T000000Z"
	realSnapshot = "https://snapshot.ubuntu.com/ubuntu/" + realPin
	// The snapshot service as a machine that can't reach it finds it.
	goneSnapshot = "http://127.0.0.1:9/ubuntu/" + realPin
	// backend.SlimDir and backend.SlimRoot, the build's folder and its root.
	realBuild = "/var/lib/devvm-build"
	realRoot  = realBuild + "/root"
	// What a build VM's apt calls devvm's cache in the lines it prints.
	shareSource = "copy:/mnt/devvm-packages"
	// A package that the first build installs in a chroot of its root,
	// which packages.txt doesn't give the root, so the second build's
	// chrooted install takes it from the share.
	chrootPkg = "figlet"
)

// A pinned build takes every package devvm's cache has from the cache,
// with real apt: a first build, which reaches the snapshot service,
// records its packages, and they become a second build's share of the
// cache, but half of those of the root that the pool still serves. The
// second build, with the snapshot service out of reach, then installs
// the build's tools at the pin's versions, older than this system's and
// gone from the pool, from the share; makes the root with mmdebstrap,
// from the share first and the pool for the rest; installs in a chroot of
// the root a package from the share and one from the pool, through the
// pin's list; and leaves the root with no mount of the share, giving back
// none of its list.
func TestSlimPinReal(t *testing.T) {
	if os.Getenv(pinRealEnv) == "" {
		skiptest.Skip(t, skiptest.RealTools(pinRealEnv), "it runs real apt, as root in a throwaway container (contributing/tests.md)")
	}
	work := realWork(t)
	arch := strings.TrimSpace(realOut(t, "dpkg", "--print-architecture"))
	pool := map[string]string{"amd64": "http://archive.ubuntu.com/ubuntu", "arm64": "http://ports.ubuntu.com/ubuntu-ports"}[arch]
	if pool == "" {
		t.Fatalf("no pool of Ubuntu's for %s", arch)
	}
	snap := fetchRealPin(t, work, arch)

	first := newRealVM(t, work, "first", snap, "")
	first.must(t, "apt.sh", "begin")
	first.must(t, "build.sh", "sources", realSnapshot)
	first.must(t, "build.sh", "tools")
	first.must(t, "build.sh", "root", realPin)
	first.must(t, "build.sh", "enter")
	first.inRoot(t, chrootPkg)
	first.must(t, "build.sh", "leave")
	first.must(t, "apt.sh", "end", realRoot)
	sh := makeShare(t, work, first, snap, pool)

	second := newRealVM(t, work, "second", snap, sh.dir)
	second.must(t, "apt.sh", "begin")
	if !fileExists(filepath.Join(second.dir, "etc/apt/sources.list.d/00devvm-cache.list")) {
		t.Fatal("apt.sh begin wrote no source of the share")
	}
	checkSources(t, second)
	checkTools(t, second, first, sh, pool)
	checkRoot(t, second, sh)
	checkChroot(t, second, sh, pool)
	checkEnd(t, second, sh)
}

// realWork is a folder for the builds, on another file system than /, as
// each build VM is a copy of / (cp -x). It's deleted at the end once
// nothing is mounted in it: a mount left there would have the deletion
// reach into what's mounted, this system's /dev among them.
func realWork(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Fatal(pinRealEnv + " needs root on Linux")
	}
	// It copies the whole system and mounts its /dev in the copies, which
	// only a container that's thrown away after can take.
	if !fileExists("/.dockerenv") && !fileExists("/run/.containerenv") {
		t.Fatal(pinRealEnv + " runs only in a Docker or Podman container that you throw away, and this isn't a container")
	}
	for _, c := range []string{"apt-get", "mmdebstrap", "curl", "chroot", "mount", "umount", "cp"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Fatalf("no %s, which the build runs", c)
		}
	}
	dir, err := os.MkdirTemp("", "devvm-pin-real-")
	must(t, err)
	if realOut(t, "stat", "-c", "%d", dir) == realOut(t, "stat", "-c", "%d", "/") {
		t.Fatalf("%s is on /'s file system: TMPDIR must be another's", dir)
	}
	t.Cleanup(func() {
		unmountAll(t, dir)
		if mounted(t, dir) == nil {
			must(t, os.RemoveAll(dir))
		}
	})
	return dir
}

// mounted is every mount point under dir, deepest first.
func mounted(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/mountinfo")
	must(t, err)
	var out []string
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 4 && strings.HasPrefix(f[4], dir+"/") {
			out = append(out, f[4])
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// unmountAll unmounts each mount under dir, deepest first.
func unmountAll(t *testing.T, dir string) {
	t.Helper()
	for _, m := range mounted(t, dir) {
		if out, err := exec.Command("umount", "-l", m).CombinedOutput(); err != nil { //nolint:gosec,noctx // G204: the test's own mount; a cleanup, after the test's context ends
			t.Errorf("umount %s: %v: %s", m, err, out)
		}
	}
}

// realOut is what a command of this machine's prints, failing the test
// when it fails.
func realOut(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput() //nolint:gosec // G204: the test's own command
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, lastLines(string(out), 30))
	}
	return string(out)
}

// lastLines is out's last n lines.
func lastLines(out string, n int) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// fetchRealPin stores the pin's files as devvm sends them to a build, its
// three suites' InRelease and each of their lists, unpacked, in a folder
// laid out as the snapshot service serves them.
func fetchRealPin(t *testing.T, work, arch string) string {
	t.Helper()
	snap := filepath.Join(work, "snapshot")
	for _, s := range []string{"resolute", "resolute-updates", "resolute-security"} {
		fetchTo(t, "dists/"+s+"/InRelease", snap, false)
		for _, c := range []string{"main", "restricted", "universe", "multiverse"} {
			fetchTo(t, "dists/"+s+"/"+c+"/binary-"+arch+"/Packages", snap, true)
		}
	}
	return snap
}

// fetchTo fetches the snapshot's file at name into dir, under name, from
// its .gz when gz is set.
func fetchTo(t *testing.T, name, dir string, gz bool) {
	t.Helper()
	url := realSnapshot + "/" + name
	if gz {
		url += ".gz"
	}
	resp := httpDo(t, http.MethodGet, url)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s", url, resp.Status)
	}
	var r io.Reader = resp.Body
	if gz {
		zr, err := gzip.NewReader(resp.Body)
		must(t, err)
		r = zr
	}
	p := filepath.Join(dir, name)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))                       //nolint:gosec // G301: the pin's folders, which apt reads as its own user
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302,G304: the pin's list in the test's folder, which apt reads as its own user
	must(t, err)
	_, err = io.Copy(f, r)
	must(t, err)
	must(t, f.Close())
}

// httpDo asks url with method, failing the test when nothing answers.
func httpDo(t *testing.T, method, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	must(t, err)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	must(t, err)
	return resp
}

// served reports whether Ubuntu's pool still serves its file at path.
func served(t *testing.T, pool, path string) bool {
	t.Helper()
	resp := httpDo(t, http.MethodHead, pool+"/"+path)
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true
	case http.StatusNotFound:
		return false
	}
	t.Fatalf("%s/%s: %s", pool, path, resp.Status)
	return false
}

// A realVM is a copy of this machine's / that stands for a slim base's
// build VM, which the build's steps run in, chrooted.
type realVM struct {
	dir string
	log map[string]string // what each step printed, by its arguments
}

// newRealVM copies / into work/name, with /proc, /sys and /dev, devvm's
// scripts and files as the files step leaves them, the pin's files at
// snap and in/pinned as basePackages sends them, and, when share isn't
// "", the share of devvm's cache mounted read-only, as the backend
// mounts it. A container's own settings of apt go: a build VM, of
// Ubuntu's cloud image, has none of them, and they delete what apt
// downloads and keep its lists packed.
func newRealVM(t *testing.T, work, name, snap, share string) *realVM {
	t.Helper()
	v := &realVM{dir: filepath.Join(work, name), log: map[string]string{}}
	realOut(t, "cp", "-ax", "/", v.dir)
	for _, d := range []string{"proc", "sys", "dev"} {
		must(t, os.MkdirAll(filepath.Join(v.dir, d), 0o750))
	}
	realOut(t, "mount", "-t", "proc", "proc", v.dir+"/proc")
	realOut(t, "mount", "-t", "sysfs", "sysfs", v.dir+"/sys")
	realOut(t, "mount", "--rbind", "/dev", v.dir+"/dev")
	// So an unmount below the copy's /dev never reaches this system's.
	realOut(t, "mount", "--make-rslave", v.dir+"/dev")
	for _, f := range []string{"etc/resolv.conf", "etc/hosts"} {
		b, err := os.ReadFile("/" + f) //nolint:gosec // G304: this machine's own
		must(t, err)
		must(t, os.RemoveAll(filepath.Join(v.dir, f)))
		must(t, os.WriteFile(filepath.Join(v.dir, f), b, 0o644)) //nolint:gosec // G306: read by every user, as on any system
	}
	docker, err := filepath.Glob(filepath.Join(v.dir, "etc/apt/apt.conf.d/docker-*"))
	must(t, err)
	for _, f := range docker {
		must(t, os.Remove(f))
	}
	v.files(t)
	pk := filepath.Join(v.dir, "var/cache/devvm/packages")
	must(t, os.MkdirAll(filepath.Join(pk, "in"), 0o755))                               //nolint:gosec // G301: apt reads the pin's list and lists there as its own user
	must(t, os.WriteFile(filepath.Join(pk, "in/pinned"), []byte("snapshot\n"), 0o644)) //nolint:gosec // G306: as devvm sends it
	realOut(t, "cp", "-al", snap, filepath.Join(pk, "snapshot"))
	if share != "" {
		m := filepath.Join(v.dir, "mnt/devvm-packages")
		must(t, os.MkdirAll(m, 0o750))
		realOut(t, "mount", "--bind", "-o", "ro", share, m)
	}
	return v
}

// files puts build.sh and apt.sh in the build's folder, and devvm's files
// for its steps in files/, as the files step unpacks them.
func (v *realVM) files(t *testing.T) {
	t.Helper()
	b := filepath.Join(v.dir, realBuild)
	must(t, os.MkdirAll(filepath.Join(b, "files"), 0o755)) //nolint:gosec // G301: as the files step leaves it, apt reading the archive's key there as its own user
	for name, src := range map[string]string{"build.sh": "slim/build.sh", "apt.sh": "layers/apt.sh"} {
		data, err := fs.ReadFile(FS, src)
		must(t, err)
		must(t, exectest.WriteFile(filepath.Join(b, name), data, 0o755))
	}
	entries, err := fs.ReadDir(FS, "slim")
	must(t, err)
	names := map[string]string{"ubuntu-archive.gpg": "layers/ubuntu-archive.gpg"}
	for _, e := range entries {
		if e.Type().IsRegular() && e.Name() != "files.sh" {
			names[e.Name()] = "slim/" + e.Name()
		}
	}
	for name, src := range names {
		data, err := fs.ReadFile(FS, src)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(b, "files", name), data, 0o644)) //nolint:gosec // G306: as the files step leaves them
	}
}

// in runs args in the build VM, with a build step's environment: the
// build's own variables (backend.Exports), Ubuntu's hosts allowed and no
// mirrors, and devvm-fetch's text, which comes before each script.
func (v *realVM) in(t *testing.T, args ...string) (string, error) {
	t.Helper()
	env := []string{
		"/usr/bin/env", "-i", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "DEBIAN_FRONTEND=noninteractive",
		"DEVVM_UBUNTU_HOSTS=yes", "DEVVM_MIRRORS=", "devvm_fetch_sh=" + fetchText(t),
	}
	out, err := exec.CommandContext(t.Context(), "chroot", slices.Concat([]string{v.dir}, env, args)...).CombinedOutput() //nolint:gosec // G204: the test's own build VM and step
	return string(out), err
}

// must runs the build's script with args, as the backend runs a step,
// failing the test when it fails, and keeps what it printed.
func (v *realVM) must(t *testing.T, script string, args ...string) string {
	t.Helper()
	out, err := v.in(t, slices.Concat([]string{"bash", realBuild + "/" + script}, args)...)
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", script, strings.Join(args, " "), err, lastLines(out, 60))
	}
	v.log[strings.Join(slices.Concat([]string{script}, args), " ")] = out
	return out
}

// inRoot installs pkgs in a chroot of the root, after enter, as base.sh
// and the features install, and returns what apt printed.
func (v *realVM) inRoot(t *testing.T, pkgs ...string) string {
	t.Helper()
	out, err := v.in(t, slices.Concat([]string{"chroot", realRoot, "apt-get", "install", "-y", "--no-install-recommends"}, pkgs)...)
	if err != nil {
		t.Fatalf("apt-get install %s in the root: %v\n%s", strings.Join(pkgs, " "), err, lastLines(out, 60))
	}
	return out
}

// read is a file of the build VM's.
func (v *realVM) read(t *testing.T, path string) string {
	t.Helper()
	return readFile(t, filepath.Join(v.dir, path))
}

// version is the version of pkg that dpkg has installed in the build VM,
// or with root set in its root; "" for none.
func (v *realVM) version(t *testing.T, pkg string, root bool) string {
	t.Helper()
	args := []string{"dpkg-query", "-W", "-f", "${db:Status-Status} ${Version}", pkg}
	if root {
		args = slices.Insert(args, 1, "--admindir="+realRoot+"/var/lib/dpkg")
	}
	out, err := v.in(t, args...)
	if ver, ok := strings.CutPrefix(out, "installed "); ok && err == nil {
		return ver
	}
	return ""
}

// A pinEntry is a package's entry in the pin's lists.
type pinEntry struct{ pkg, ver, file, text string }

// key is how apt's lines name the entry's package: its name and version.
func (e pinEntry) key() string { return e.pkg + " " + e.ver }

// pinEntries is each entry of the pin's lists in snap whose SHA-256 want
// has, by its SHA-256.
func pinEntries(t *testing.T, snap string, want map[string]bool) map[string]pinEntry {
	t.Helper()
	lists, err := filepath.Glob(filepath.Join(snap, "dists/*/*/binary-*/Packages"))
	must(t, err)
	out := map[string]pinEntry{}
	for _, l := range lists {
		f, err := os.Open(l) //nolint:gosec // G304: the test's own copy of the pin
		must(t, err)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
		var text strings.Builder
		fields := map[string]string{}
		flush := func() {
			if s := fields["SHA256"]; want[s] && text.Len() > 0 {
				out[s] = pinEntry{pkg: fields["Package"], ver: fields["Version"], file: fields["Filename"], text: text.String()}
			}
			text.Reset()
			clear(fields)
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				flush()
				continue
			}
			text.WriteString(line + "\n")
			if k, val, ok := strings.Cut(line, ": "); ok && !strings.HasPrefix(line, " ") {
				fields[k] = val
			}
		}
		flush()
		must(t, sc.Err())
		must(t, f.Close())
	}
	return out
}

// A share is the second build's share of devvm's cache.
type share struct {
	dir     string
	index   string              // its Packages
	has     map[string]pinEntry // what it holds, by apt's name of each (key)
	sums    map[string]bool     // what it holds, by SHA-256
	lacking map[string]bool     // what it holds that the pool no longer serves
	left    []string            // what it leaves to the pool, of what the first build recorded
}

// makeShare is a share of what the first build recorded, made as
// packageShare makes one: each file whose SHA-256 is an entry's in the
// pin's lists, linked, and a Packages of those entries, with only
// Filename: naming the linked file; but every other package of the root
// that the pool still serves is left out, so the second build's root
// takes some from the pool.
func makeShare(t *testing.T, work string, first *realVM, snap, pool string) share {
	t.Helper()
	recorded := filepath.Join(first.dir, "var/cache/devvm/packages/out")
	debs, err := filepath.Glob(filepath.Join(recorded, "*.deb"))
	must(t, err)
	sums := map[string]bool{}
	for _, d := range debs {
		sums[strings.TrimSuffix(filepath.Base(d), ".deb")] = true
	}
	entries := pinEntries(t, snap, sums)
	ofRoot := gets(first.read(t, realBuild+"/mm/mmdebstrap.log"))
	sh := share{dir: filepath.Join(work, "share"), has: map[string]pinEntry{}, sums: map[string]bool{}, lacking: map[string]bool{}}
	must(t, os.MkdirAll(sh.dir, 0o755)) //nolint:gosec // G301: the share, which apt reads in the build VM as its own user
	var index strings.Builder
	n, lacking := 0, 0
	for _, sum := range slices.Sorted(maps.Keys(sums)) {
		e, ok := entries[sum]
		if !ok {
			t.Errorf("the first build recorded %s.deb, which no entry of the pin's lists names", sum)
			continue
		}
		lacks := !served(t, pool, e.file)
		if _, root := ofRoot[e.key()]; root && !lacks {
			if n++; n%2 == 1 {
				sh.left = append(sh.left, e.key())
				continue
			}
		}
		src := filepath.Join(recorded, sum+".deb")
		checkSum(t, src, sum)
		must(t, os.Link(src, filepath.Join(sh.dir, sum+".deb")))
		must(t, os.Chmod(filepath.Join(sh.dir, sum+".deb"), 0o644)) //nolint:gosec // G302: the share's package, which apt reads in the build VM as its own user
		sh.has[e.key()] = e
		sh.sums[sum] = true
		if lacks {
			sh.lacking[e.key()] = true
			lacking++
		}
		for line := range strings.Lines(e.text) {
			if !strings.HasPrefix(line, "Filename:") {
				index.WriteString(line)
			}
		}
		index.WriteString("Filename: ./" + sum + ".deb\n\n")
	}
	sh.index = index.String()
	must(t, os.WriteFile(filepath.Join(sh.dir, "Packages"), []byte(sh.index), 0o644)) //nolint:gosec // G306: read in the build VM by apt's own user
	if len(sh.left) == 0 || lacking == 0 {
		t.Fatalf("the share leaves %d packages to the pool and holds %d it lacks: with none of either, the pin proves nothing", len(sh.left), lacking)
	}
	return sh
}

// checkSum fails the test unless the file at path has SHA-256 sum.
func checkSum(t *testing.T, path, sum string) {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // G304: the first build's own record
	must(t, err)
	defer func() { _ = f.Close() }()
	h := sha256.New()
	_, err = io.Copy(h, f)
	must(t, err)
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		t.Fatalf("%s has SHA-256 %s", path, got)
	}
}

// gets is each package that apt's Get: lines in log fetched, by its name
// and version, and the place it came from: "copy:/mnt/devvm-packages"
// for the share, else the place's address. Any other Get: line but a
// list's, of another shape or place, is there under unknown and the line,
// so a check fails on it rather than miss it.
func gets(log string) map[string]string {
	out := map[string]string{}
	for line := range strings.Lines(log) {
		f := strings.Fields(line)
		switch {
		case len(f) < 3 || !strings.HasPrefix(f[0], "Get:") || isListGet(f):
		// The share's: copy:/mnt/devvm-packages ./ NAME VERSION [SIZE].
		case f[1] == shareSource && len(f) >= 5 && f[2] == "./" && startsWithDigit(f[4]):
			out[f[3]+" "+f[4]] = f[1]
		// A place's: URL SUITE/COMPONENT ARCH NAME ARCH-or-all VERSION [SIZE].
		case len(f) >= 7 && (strings.HasPrefix(f[1], "http://") || strings.HasPrefix(f[1], "https://")) &&
			(f[5] == f[3] || f[5] == "all") && startsWithDigit(f[6]):
			out[f[4]+" "+f[6]] = f[1]
		default:
			out[unknown+strings.TrimSpace(line)] = f[1]
		}
	}
	return out
}

// unknown starts the name gets gives a package from a place it doesn't
// know.
const unknown = "?"

// startsWithDigit reports whether s starts as a Debian version does.
func startsWithDigit(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// isListGet reports whether a Get: line's fields are of a list apt
// fetched, not a package: an InRelease, a Packages or the pin's list.
func isListGet(f []string) bool {
	return slices.ContainsFunc(f[2:], func(s string) bool {
		return s == "InRelease" || s == "Release" || s == "Packages" || s == "Mirrorlist"
	})
}

// checkFrom checks where what a step's log fetched came from: each
// package the share holds from the share, whatever else has it, and the
// rest from elsewhere. It returns how many came from the share and how
// many from elsewhere.
func checkFrom(t *testing.T, step, log string, sh share) (int, int) {
	t.Helper()
	fromShare, elsewhere := 0, 0
	for k, place := range gets(log) {
		_, has := sh.has[k]
		switch {
		case strings.HasPrefix(k, unknown):
			t.Errorf("%s: a package from a place the test doesn't know, %s: %s", step, place, strings.TrimPrefix(k, unknown))
		case place == shareSource && has:
			fromShare++
		case place == shareSource:
			t.Errorf("%s: %s came from the share, which hasn't it", step, k)
		case has:
			t.Errorf("%s: %s came from %s, though the share has it", step, k, place)
		default:
			elsewhere++
		}
	}
	return fromShare, elsewhere
}

// checkSources: the pin's source, with the snapshot service out of reach,
// lists the pool alone and leaves the snapshot service out, naming it;
// its update logs no warning, and no failure but the share's tries of
// the packed names of its Packages, which a flat folder hasn't.
func checkSources(t *testing.T, v *realVM) {
	t.Helper()
	out := v.must(t, "build.sh", "sources", goneSnapshot)
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if strings.HasPrefix(line, "W:") || (len(f) > 1 && strings.HasPrefix(f[0], "Err:") && f[1] != shareSource) {
			t.Errorf("sources: %s", strings.TrimSpace(line))
		}
	}
	if left := v.read(t, "var/cache/devvm/packages/pin/left-out"); left != goneSnapshot+"/\n" {
		t.Errorf("left out %q", left)
	}
	if list := v.read(t, "var/cache/devvm/packages/pin.mirrors"); strings.Contains(list, "127.0.0.1") {
		t.Errorf("the list names the snapshot service:\n%s", list)
	}
}

// checkTools: with this system's packages newer than the pin's, the
// build's tools go down to the pin's versions, each the share has from
// the share, those the pool no longer serves among them.
func checkTools(t *testing.T, v, first *realVM, sh share, pool string) {
	t.Helper()
	var older []pinEntry
	for k := range gets(first.read(t, realBuild+"/tools.log")) {
		if e, ok := sh.has[k]; ok && sh.lacking[k] {
			if have := v.version(t, e.pkg, false); have != "" && have != e.ver {
				older = append(older, e)
			}
		}
	}
	if len(older) == 0 {
		t.Fatal("no tool of this system's is at another version than the pin's that only the share has: the pin proves nothing")
	}
	v.must(t, "build.sh", "tools")
	if fromShare, _ := checkFrom(t, "tools", v.read(t, realBuild+"/tools.log"), sh); fromShare == 0 {
		t.Error("tools: nothing came from the share")
	}
	for _, e := range older {
		if have := v.version(t, e.pkg, false); have != e.ver {
			t.Errorf("tools: %s is at %s, not the pin's %s, which the pool lacks (%s/%s)", e.pkg, have, e.ver, pool, e.file)
		}
	}
}

// checkRoot: mmdebstrap's apt takes each package the share has from the
// share, and the rest from the pool, and the root holds each at the
// pin's version.
func checkRoot(t *testing.T, v *realVM, sh share) {
	t.Helper()
	v.must(t, "build.sh", "root", realPin)
	log := v.read(t, realBuild+"/mm/mmdebstrap.log")
	fromShare, elsewhere := checkFrom(t, "root", log, sh)
	if fromShare == 0 || elsewhere == 0 {
		t.Errorf("root: %d packages came from the share and %d from elsewhere: it didn't take from both", fromShare, elsewhere)
	}
	for k, place := range gets(log) {
		if pkg, ver, _ := strings.Cut(k, " "); place == shareSource && v.version(t, pkg, true) != ver {
			t.Errorf("root: %s isn't installed at the share's %s", pkg, ver)
		}
	}
}

// checkChroot: in a chroot of the root, after enter, apt takes one
// package from the share and another from the pool through the pin's
// list, and leave leaves no mount and no mount point of the shares.
func checkChroot(t *testing.T, v *realVM, sh share, pool string) {
	t.Helper()
	v.must(t, "build.sh", "enter")
	shared := ""
	for k := range sh.has {
		if strings.HasPrefix(k, chrootPkg+" ") {
			shared = k
		}
	}
	if shared == "" {
		t.Fatal("the share has no " + chrootPkg + ", which the first build installed")
	}
	other := poolOnly(t, v, sh, pool)
	out := v.inRoot(t, chrootPkg, other)
	got := gets(out)
	if got[shared] != shareSource {
		t.Errorf("in the root, %s came from %q, not the share:\n%s", shared, got[shared], lastLines(out, 40))
	}
	if _, elsewhere := checkFrom(t, "in the root", out, sh); elsewhere == 0 {
		t.Errorf("in the root, nothing came from the pool:\n%s", lastLines(out, 40))
	}
	for _, p := range []string{chrootPkg, other} {
		if v.version(t, p, true) == "" {
			t.Errorf("in the root, %s isn't installed", p)
		}
	}
	v.must(t, "build.sh", "leave")
	if m := mounted(t, filepath.Join(v.dir, realRoot)); len(m) > 0 {
		t.Errorf("leave left mounts in the root: %q", m)
	}
	for _, d := range []string{"mnt/devvm-packages", "mnt/devvm-downloads"} {
		if fileExists(filepath.Join(v.dir, realRoot, d)) {
			t.Errorf("leave left the root's /%s", d)
		}
	}
}

// poolOnly is a package the root hasn't, all of whose files the pin's
// list would fetch from the pool: the share has none of them, and the
// pool serves each.
func poolOnly(t *testing.T, v *realVM, sh share, pool string) string {
	t.Helper()
	const list = "mirror+file:/var/cache/devvm/packages/pin.mirrors/"
	// None of them in packages.txt.
	for _, p := range []string{"zip", "pv", "ncdu", "units", "cowsay", "sl"} {
		if v.version(t, p, true) != "" {
			continue
		}
		out, err := v.in(t, "chroot", realRoot, "apt-get", "install", "--print-uris", "-qq", "--no-install-recommends", p)
		if err != nil {
			continue
		}
		ok, n := true, 0
		for line := range strings.Lines(out) {
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			n++
			path, isList := strings.CutPrefix(strings.Trim(f[0], "'"), list)
			ok = ok && isList && !sh.sums[strings.TrimPrefix(f[3], "SHA256:")] && served(t, pool, path)
		}
		if ok && n > 0 {
			return p
		}
	}
	t.Fatal("no package the root hasn't comes from the pool alone")
	return ""
}

// checkEnd: apt.sh end gives back the pin's lists, but never the share's.
func checkEnd(t *testing.T, v *realVM, sh share) {
	t.Helper()
	v.must(t, "apt.sh", "end", realRoot)
	out := filepath.Join(v.dir, "var/cache/devvm/packages/out")
	lists, err := filepath.Glob(filepath.Join(out, "*.Packages"))
	must(t, err)
	releases, err := filepath.Glob(filepath.Join(out, "*.InRelease"))
	must(t, err)
	if len(lists) != 12 || len(releases) != 3 {
		t.Errorf("end gave back %d lists and %d InRelease files, not the pin's 12 and 3", len(lists), len(releases))
	}
	for _, l := range lists {
		if readFile(t, l) == sh.index {
			t.Errorf("end gave back the share's list, as %s", filepath.Base(l))
		}
	}
}
