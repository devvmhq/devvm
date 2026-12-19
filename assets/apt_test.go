package assets

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The record apt.sh writes in an image, and the world Alpine's has
// beside it.
const (
	imagePackages = "usr/share/devvm/image-packages"
	imageWorld    = "usr/share/devvm/image-world"
)

// slimRoot is where a slim base's build has the root it makes, in its
// build VM.
const slimRoot = "var/lib/devvm-build/root/"

// dpkgFake is dpkg-query -W: each package of the status file in the
// --admindir it's given, or of the system's, in the file's order, in the
// format asked for, which must be the record's. Like the real one, it
// lists nothing and exits 0 where there's no database.
const dpkgFake = `d=$R/var/lib/dpkg f=
while [ $# -gt 0 ]; do
  case $1 in
  --admindir=*) d=${1#*=} ;;
  -W) ;;
  -f) shift; f=$1 ;;
  *) echo "dpkg-query: $1" >&2; exit 2 ;;
  esac
  shift
done
[ "$f" = '${Package} ${Architecture} ${Version} ${db:Status-Status}\n' ] || { echo "dpkg-query: the format $f" >&2; exit 2; }
[ ! -f "$d/status" ] || /bin/cat "$d/status"`

// aptHarness is an image's build VM for apt.sh, of a Debian family
// system whose dpkg has the packages in status, one a line, as the
// record has them.
func aptHarness(t *testing.T, status string) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "mkdir", "chmod", "rm", "mv", "find")
	cSort(t, h)
	h.put(t, "etc/os-release", "ID=devvmos\nID_LIKE=\"ubuntu debian\"\n")
	h.fake(t, "apt-get", "")
	h.fake(t, "apk", "echo a-layers-own-1") // a program of a layer's, which isn't the system's
	h.fake(t, "dpkg-query", dpkgFake)
	h.put(t, "var/lib/dpkg/status", status)
	return h
}

// cSort puts the real sort on the PATH behind a check that it's asked for
// C order, which a sort in another locale may not give, whichever locales
// this machine has.
func cSort(t *testing.T, h *slimHarness) {
	t.Helper()
	path, err := exec.LookPath("sort")
	if err != nil {
		t.Skip("no sort")
	}
	h.fake(t, "sort", `[ "${LC_ALL-}" = C ] || { echo "sort: not in C order" >&2; exit 2; }
exec `+shellQuote(path)+` "$@"`)
}

// wantFile checks a file of the harness's root.
func wantFile(t *testing.T, h *slimHarness, path, want string) {
	t.Helper()
	if got := h.read(t, path); got != want {
		t.Errorf("%s:\n%swant:\n%s", path, got, want)
	}
}

// apt.sh end and close each write the image's own package list, sorted in
// C order whatever dpkg's, a removed package whose settings stay
// included, over the one the image it was built on left, and leave no
// package lists or packages; the image's own sources stay.
func TestAptRecordsPackages(t *testing.T) {
	ubuntu := "zlib1g arm64 1:1.3 installed\ngit arm64 1:2.53.0-1ubuntu1 installed\nlibicu78 arm64 78.2 installed\nlibicu-dev arm64 78.2 config-files\n"
	debian := "tzdata all 2026a-0+deb12u1 installed\nadduser all 3.134 installed\n"
	for name, c := range map[string]struct{ step, status, want string }{
		"Ubuntu's base":       {"end", ubuntu, "git arm64 1:2.53.0-1ubuntu1 installed\nlibicu-dev arm64 78.2 config-files\nlibicu78 arm64 78.2 installed\nzlib1g arm64 1:1.3 installed\n"},
		"a layer on Ubuntu's": {"close", ubuntu, "git arm64 1:2.53.0-1ubuntu1 installed\nlibicu-dev arm64 78.2 config-files\nlibicu78 arm64 78.2 installed\nzlib1g arm64 1:1.3 installed\n"},
		"Debian's base":       {"end", debian, "adduser all 3.134 installed\ntzdata all 2026a-0+deb12u1 installed\n"},
		"a layer on Debian's": {"close", debian, "adduser all 3.134 installed\ntzdata all 2026a-0+deb12u1 installed\n"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, bash := range bashes(t) {
				h := aptHarness(t, c.status)
				h.put(t, imagePackages, "parent all 1 installed\n")
				h.put(t, "var/lib/apt/lists/archive_Packages", "a list\n")
				h.put(t, "etc/apt/sources.list.d/docker.sources", "Types: deb\n")
				if out, code := h.exitOf(t, bash, "layers/apt.sh", c.step); code != 0 {
					t.Fatalf("%s: exit %d: %s", bash, code, out)
				}
				wantFile(t, h, imagePackages, c.want)
				wantFile(t, h, "var/lib/apt/lists/archive_Packages", "")
				wantFile(t, h, "etc/apt/sources.list.d/docker.sources", "Types: deb\n")
				if !hasCall(h.calls(t), "apt-get clean") {
					t.Errorf("%s: apt's cache wasn't emptied: %q", bash, h.calls(t))
				}
				if _, err := os.Stat(filepath.Join(h.root, imageWorld)); err == nil {
					t.Errorf("%s: a world on a system without apk", bash)
				}
				info, err := os.Stat(filepath.Join(h.root, imagePackages))
				must(t, err)
				if info.Mode().Perm() != 0o644 {
					t.Errorf("%s: the list's mode is %o", bash, info.Mode().Perm())
				}
			}
		})
	}
}

// The slim base's end, given the root the build made, writes the root's
// packages into the root, never the build VM's, which has others.
func TestAptRecordsTheSlimRoot(t *testing.T) {
	h := aptHarness(t, "cloud-init all 26.1 installed\n")
	h.put(t, slimRoot+"var/lib/dpkg/status", "git arm64 1:2.53.0-1ubuntu1 installed\n")
	if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", "end", "/"+strings.TrimSuffix(slimRoot, "/")); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	wantFile(t, h, slimRoot+imagePackages, "git arm64 1:2.53.0-1ubuntu1 installed\n")
	wantFile(t, h, imagePackages, "")
}

// Alpine's end and close write apk's list, sorted, with a copy of the
// world beside it; begin and lists do nothing there.
func TestAptRecordsAlpine(t *testing.T) {
	for _, step := range []string{"end", "close"} {
		t.Run(step, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "mkdir", "chmod", "cp", "rm")
			cSort(t, h)
			h.fake(t, "apk", `[ "$*" = "info -v" ] && printf 'musl-1.2.6-r2\nbash-5.3.9-r1\n'`)
			h.put(t, "etc/apk/world", "bash\nopenssh\n")
			h.put(t, "etc/os-release", "NAME=\"Alpine Linux\"\nID=alpine\n")
			// A layer may install Alpine's own apt and dpkg, whose database isn't the system's.
			h.fake(t, "apt-get", "exit 1")
			h.fake(t, "dpkg-query", "echo 'foo all 1 installed'")
			for _, s := range []string{"begin", "lists"} {
				if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", s); code != 0 {
					t.Fatalf("%s: exit %d: %s", s, code, out)
				}
				wantFile(t, h, imagePackages, "")
			}
			if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", step); code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			wantFile(t, h, imagePackages, "bash-5.3.9-r1\nmusl-1.2.6-r2\n")
			wantFile(t, h, imageWorld, "bash\nopenssh\n")
		})
	}
}

// A list that can't be read, or that comes back empty, fails the build
// rather than leave the image with none or a wrong one.
func TestAptRefusesNoPackages(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		fake string // dpkg-query's, "" for dpkgFake
		says string
	}{
		"dpkg-query fails":    {[]string{"close"}, "echo 'git arm64 1 installed'; exit 2", "devvm: couldn't list the image's packages (above)"},
		"no packages":         {[]string{"close"}, "exit 0", "devvm: the image's package manager lists no packages"},
		"a root with no dpkg": {[]string{"end", "/nowhere"}, "", "devvm: the image's package manager lists no packages"},
	} {
		t.Run(name, func(t *testing.T) {
			h := aptHarness(t, "git arm64 1 installed\n")
			if c.fake != "" {
				h.fake(t, "dpkg-query", c.fake)
			}
			if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", c.args...); code != 1 || !strings.Contains(out, c.says) {
				t.Errorf("exit %d: %s", code, out)
			}
		})
	}
}

// The real dpkg-query, where this machine has it, reads a root's own
// database in the record's format, a package that was removed but for its
// settings included, and one that was purged left out.
func TestAptRecordsWithDpkg(t *testing.T) {
	h := aptHarness(t, "")
	must(t, os.Remove(filepath.Join(h.bin, "dpkg-query")))
	h.lend(t, "dpkg-query")
	entry := func(name, arch, status string) string {
		return "Package: " + name + "\nStatus: " + status + "\nMaintainer: x <x@example.com>\nArchitecture: " + arch + "\nVersion: 1:2.0-1\nDescription: x\n\n"
	}
	h.put(t, slimRoot+"var/lib/dpkg/status", entry("zsh", "amd64", "install ok installed")+
		entry("gone", "amd64", "purge ok not-installed")+entry("cron", "all", "deinstall ok config-files"))
	must(t, os.MkdirAll(filepath.Join(h.root, slimRoot, "var/lib/dpkg/updates"), 0o750))
	must(t, os.MkdirAll(filepath.Join(h.root, slimRoot, "var/lib/dpkg/info"), 0o750))
	if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", "end", "/"+strings.TrimSuffix(slimRoot, "/")); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	wantFile(t, h, slimRoot+imagePackages, "cron all 1:2.0-1 config-files\nzsh amd64 1:2.0-1 installed\n")
}
