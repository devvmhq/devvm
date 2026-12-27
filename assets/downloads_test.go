package assets

import (
	"crypto/sha512"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// The folders of a build VM that a build's downloads use
// (backend.DownloadsAt and backend.DownloadsDir).
const (
	vmGiven = "/mnt/devvm-downloads"
	vmBack  = "/var/cache/devvm/downloads"
)

// inVM is script with those folders in the folder vm; as it is for "".
func inVM(script, vm string) string {
	if vm == "" {
		return script
	}
	return strings.NewReplacer(vmGiven, vm+vmGiven, vmBack, vm+vmBack).Replace(script)
}

// buildVM is a folder that stands for a build VM's /, whose share holds
// given, by name, and which takes back.
func buildVM(t *testing.T, given map[string]string) string {
	t.Helper()
	vm := t.TempDir()
	must(t, os.MkdirAll(vm+vmBack+"/out", 0o700))
	must(t, os.WriteFile(vm+vmBack+"/used", nil, 0o600))
	must(t, os.MkdirAll(vm+vmGiven, 0o700))
	for name, data := range given {
		must(t, os.WriteFile(filepath.Join(vm+vmGiven, name), []byte(data), 0o400))
	}
	return vm
}

// gaveBack is what the build VM vm gives back: the names it used, and each
// file it fetched, by name.
func gaveBack(t *testing.T, vm string) (used []string, out map[string]string) {
	t.Helper()
	b, err := os.ReadFile(vm + vmBack + "/used") //nolint:gosec // the test's own folder
	must(t, err)
	out = map[string]string{}
	es, err := os.ReadDir(vm + vmBack + "/out")
	must(t, err)
	for _, e := range es {
		data, err := os.ReadFile(filepath.Join(vm+vmBack+"/out", e.Name())) //nolint:gosec // the test's own folder
		must(t, err)
		out[e.Name()] = string(data)
	}
	return strings.Fields(string(b)), out
}

// devvm-fetch takes a cached file whose checksum is right without the
// network, whatever its length pins it by, and gives none of it back, as
// devvm has it. The file it makes has the mode a download's has.
func TestDevvmFetchCached(t *testing.T) {
	body := "an archive\n"
	s512 := sha512.Sum512([]byte(body))
	for _, f := range fetchers(t) {
		for _, sum := range []string{sum256(body), hex.EncodeToString(s512[:])} {
			f.vm = buildVM(t, map[string]string{sum: body})
			out := filepath.Join(t.TempDir(), "f")
			must(t, os.WriteFile(out, []byte("an older file"), 0o600))
			// A port that nothing listens on.
			msgs, err := f.run(t, "http://127.0.0.1:1/f?sig=secret", sum, out)
			if err != nil || !strings.Contains(msgs, "is from devvm's cache") || strings.Contains(msgs, "secret") {
				t.Errorf("%s: %v: %s", f.sh[0], err, msgs)
			}
			if b, err := os.ReadFile(out); err != nil || string(b) != body { //nolint:gosec // the test's own folder
				t.Errorf("%s: the file: %q, %v", f.sh[0], b, err)
			}
			if fi, err := os.Stat(out); err != nil || fi.Mode().Perm()&0o200 == 0 {
				t.Errorf("%s: its mode: %v, %v", f.sh[0], fi.Mode(), err)
			}
			if used, back := gaveBack(t, f.vm); !slices.Equal(used, []string{sum}) || len(back) != 0 {
				t.Errorf("%s: used %q, gave back %q", f.sh[0], used, back)
			}
		}
	}
}

// A cached file with other bytes is passed over for the network, whose file
// is given back; so is one that's not cached. A failed download gives
// nothing back, and neither does a build that takes none.
func TestDevvmFetchGivesBack(t *testing.T) {
	body := "an archive\n"
	sum := sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	for _, f := range fetchers(t) {
		for name, given := range map[string]map[string]string{"changed": {sum: "evil"}, "empty": {sum: ""}, "not cached": nil} {
			f.vm = buildVM(t, given)
			out := filepath.Join(t.TempDir(), "f")
			// Twice, as two scripts of a build may.
			for range 2 {
				if msgs, err := f.run(t, srv.URL+"/f", sum, out); err != nil {
					t.Errorf("%s, %s: %v: %s", f.sh[0], name, err, msgs)
				}
			}
			if b, err := os.ReadFile(out); err != nil || string(b) != body { //nolint:gosec // the test's own folder
				t.Errorf("%s, %s: the file: %q, %v", f.sh[0], name, b, err)
			}
			if used, back := gaveBack(t, f.vm); !slices.Equal(slices.Compact(used), []string{sum}) || len(back) != 1 || back[sum] != body {
				t.Errorf("%s, %s: used %q, gave back %q", f.sh[0], name, used, back)
			}
		}
		// Another file at the address.
		f.vm = buildVM(t, nil)
		if msgs, err := f.run(t, srv.URL+"/f", sum256("x"), filepath.Join(t.TempDir(), "f")); err == nil {
			t.Errorf("%s: another file: %s", f.sh[0], msgs)
		}
		if used, back := gaveBack(t, f.vm); len(used) != 0 || len(back) != 0 {
			t.Errorf("%s: a failed download: used %q, gave back %q", f.sh[0], used, back)
		}
		// A VM that builds nothing has neither folder.
		f.vm = t.TempDir()
		if msgs, err := f.run(t, srv.URL+"/f", sum, filepath.Join(t.TempDir(), "f")); err != nil || msgs != "" {
			t.Errorf("%s: no folders: %v: %s", f.sh[0], err, msgs)
		}
		if es, err := os.ReadDir(f.vm); err != nil || len(es) != 0 {
			t.Errorf("%s: it left %v, %v", f.sh[0], es, err)
		}
	}
}

// A copy for devvm that can't be written, as on a full disk, is left out
// whole, and the download is still the build's.
func TestDevvmFetchNoRoomToGive(t *testing.T) {
	body := "an archive\n"
	src := filepath.Join(t.TempDir(), "src")
	must(t, os.WriteFile(src, []byte(body), 0o600))
	for _, f := range fetchers(t) {
		if f.sh[0] == "busybox" {
			continue // its cp is its own
		}
		f.vm = buildVM(t, nil)
		must(t, exectest.WriteFile(filepath.Join(f.bin, "cp"), []byte("#!/bin/sh\nprintf an > \"$2\"\necho 'cp: No space left on device' >&2\nexit 1\n"), 0o700))
		out := filepath.Join(t.TempDir(), "f")
		if msgs, err := f.run(t, "file://"+src, sum256(body), out); err != nil || !strings.Contains(msgs, "No space left") {
			t.Errorf("%s: %v: %s", f.sh[0], err, msgs)
		}
		if b, err := os.ReadFile(out); err != nil || string(b) != body { //nolint:gosec // the test's own folder
			t.Errorf("%s: the file: %q, %v", f.sh[0], b, err)
		}
		if _, back := gaveBack(t, f.vm); len(back) != 0 {
			t.Errorf("%s: gave back %q", f.sh[0], back)
		}
	}
}

// An ombRepo is a made-up oh-my-bash, with its installer, and the commit of
// it that the test's omb.sh pins, below its newest.
type ombRepo struct{ dir, commit string }

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := stubtest.Git(t.Context(), append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newOmbRepo(t *testing.T) ombRepo {
	t.Helper()
	skiptest.NeedTool(t, "git")
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "master")
	must(t, os.MkdirAll(filepath.Join(dir, "tools"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "tools", "install.sh"), []byte(`set -e
git clone -q "$OSH_REPOSITORY" ~/.oh-my-bash
mv ~/.bashrc ~/.bashrc.omb-backup-1
echo '# DISABLE_AUTO_UPDATE="true"' > ~/.bashrc
`), 0o600))
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "one")
	r := ombRepo{dir: dir, commit: git(t, dir, "rev-parse", "HEAD")}
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	return r
}

// install runs omb.sh in vm, a build VM's folder, pinned to r's commit, from
// r at from in place of GitHub's repository, and returns its new home.
func (r ombRepo) install(t *testing.T, vm, from string) (home, out string, err error) {
	t.Helper()
	b, err := FS.ReadFile("features/omb.sh")
	must(t, err)
	s := inVM(string(b), vm)
	_, rest, ok := strings.Cut(s, "\nomb_commit=")
	if !ok {
		t.Fatal("omb.sh pins no commit")
	}
	s = strings.Replace(s, "\nomb_commit="+rest[:40], "\nomb_commit="+r.commit, 1)
	if !strings.Contains(s, "\nomb_repo=https://github.com/ohmybash/oh-my-bash\n") {
		t.Fatal("omb.sh names no repository")
	}
	s = strings.Replace(s, "\nomb_repo=https://github.com/ohmybash/oh-my-bash\n", "\nomb_repo="+shellQuote(from)+"\n", 1)
	// Its tries wait on no real clock.
	s = strings.Replace(s, "sleep ", ": ", 1)
	home = t.TempDir()
	must(t, os.WriteFile(filepath.Join(home, ".bashrc"), []byte("# devvm: settings\n"), 0o600))
	cmd := exec.CommandContext(t.Context(), slimBash(t), "-c", s) //nolint:gosec // devvm's own script, on the test's repository
	cmd.Env = []string{"PATH=" + gnuSedIn(t) + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	o, err := cmd.CombinedOutput()
	return home, string(o), err
}

// gnuSedIn is a folder to put first on PATH, ending in the separator, whose
// sed takes GNU's -i, which edits in place with no suffix, as the VM's sed
// does: macOS's own takes the next argument as one, so an empty one goes
// there. It's "" where sed is GNU's.
func gnuSedIn(t *testing.T) string {
	t.Helper()
	if exec.CommandContext(t.Context(), "sed", "--version").Run() == nil {
		return ""
	}
	dir := t.TempDir()
	must(t, exectest.WriteFile(filepath.Join(dir, "sed"), []byte(`#!/bin/sh
for a; do
  shift
  if [ "$a" = -i ]; then set -- "$@" -i ''; else set -- "$@" "$a"; fi
done
exec /usr/bin/sed "$@"
`), 0o700))
	return dir + string(os.PathListSeparator)
}

// omb.sh clones oh-my-bash at its pinned commit from GitHub's repository
// when devvm gives it no bundle, and gives nothing back, as devvm makes
// the bundles it keeps on the host. Given the bundle devvm makes, of the
// pinned commit as refs/heads/pinned, it makes the same clone from it
// without GitHub, and notes that it used it. A bundle that's damaged, or
// that lacks the commit, is passed over for GitHub's repository, and fails
// the build when that can't be had.
func TestOmbBundle(t *testing.T) {
	r := newOmbRepo(t)
	name, gone := r.commit+".bundle", filepath.Join(t.TempDir(), "gone")
	vm := buildVM(t, nil)
	home, out, err := r.install(t, vm, r.dir)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	refs := git(t, filepath.Join(home, ".oh-my-bash"), "for-each-ref")
	if used, back := gaveBack(t, vm); len(used) != 0 || len(back) != 0 {
		t.Fatalf("from GitHub: used %q, gave back %d files", used, len(back))
	}

	git(t, r.dir, "branch", "-f", "pinned", r.commit)
	made := filepath.Join(t.TempDir(), "made")
	git(t, r.dir, "bundle", "create", "-q", made, "refs/heads/pinned")
	b, err := os.ReadFile(made) //nolint:gosec // the test's own folder
	must(t, err)
	bundle := string(b)
	vm = buildVM(t, map[string]string{name: bundle})
	if home, out, err = r.install(t, vm, gone); err != nil || !strings.Contains(out, "is from devvm's cache") {
		t.Fatalf("from its bundle: %v: %s", err, out)
	}
	if got := git(t, filepath.Join(home, ".oh-my-bash"), "for-each-ref"); got != refs {
		t.Errorf("from its bundle, the clone's references:\n%s\nwant:\n%s", got, refs)
	}
	if used, back := gaveBack(t, vm); !slices.Equal(used, []string{name}) || len(back) != 0 {
		t.Errorf("from its bundle: used %q, gave back %d files", used, len(back))
	}

	git(t, r.dir, "branch", "-f", "pinned", "master")
	another := filepath.Join(t.TempDir(), "b")
	git(t, r.dir, "bundle", "create", "-q", another, "pinned")
	newest, err := os.ReadFile(another) //nolint:gosec // the test's own folder
	must(t, err)
	for what, bad := range map[string]string{
		"damaged": bundle[:len(bundle)-30] + strings.Repeat("x", 30), "cut": bundle[:len(bundle)/2],
		"another commit's": string(newest), "not a bundle": "x",
	} {
		vm = buildVM(t, map[string]string{name: bad})
		if _, out, err := r.install(t, vm, r.dir); err != nil {
			t.Errorf("%s: %v: %s", what, err, out)
		}
		if used, back := gaveBack(t, vm); len(used) != 0 || len(back) != 0 {
			t.Errorf("%s: used %q, gave back %d files", what, used, len(back))
		}
		if _, out, err := r.install(t, buildVM(t, map[string]string{name: bad}), gone); err == nil {
			t.Errorf("%s, without GitHub: no error: %s", what, out)
		}
	}
	// A builder that takes nothing back.
	if _, out, err := r.install(t, t.TempDir(), r.dir); err != nil {
		t.Errorf("no folders: %v: %s", err, out)
	}
}

// vmPackages is the build VM's share of devvm's package cache
// (backend.PackagesAt).
const vmPackages = "/mnt/devvm-packages"

// The steps in a slim base's root have the build's shares of devvm's
// caches, its downloads and its packages, read-only while they run, each
// that the build has, and leave builds as a builder with neither does:
// neither a mount nor its folder of either.
func TestSlimEnterShares(t *testing.T) {
	for name, shares := range map[string][]string{
		"neither": nil, "downloads": {vmGiven}, "packages": {vmPackages}, "both": {vmGiven, vmPackages},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "rm", "mkdir", "rmdir", "chmod", "ln", "find", "sed", "touch")
			h.fake(t, "mount", "")
			h.fake(t, "umount", "")
			h.fake(t, "cp", "")
			h.fake(t, "dpkg", "echo arm64")
			pinSource(t, h)
			h.fake(t, "mountpoint", `case " `+strings.Join(shares, " ")+` " in *" $2 "*) exit 0 ;; esac; exit 1`)
			for _, d := range []string{"etc/apt/apt.conf.d", "etc/apt/preferences.d", "usr/sbin", "dev", "mnt"} {
				must(t, os.MkdirAll(filepath.Join(h.root, d), 0o750))
			}
			if out, code := h.exit(t, slimBash(t), "build.sh", "enter"); code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			for _, at := range []string{vmGiven, vmPackages} {
				shared := slices.Contains(shares, at)
				if got := hasCall(h.calls(t), "mount --bind -o ro "+at+" "+h.root+at); got != shared {
					t.Errorf("%s: mounted %v: %q", at, got, h.calls(t))
				}
				if got := fileExists(h.root + at); got != shared {
					t.Errorf("%s: its folder in the root %v", at, got)
				}
			}

			must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
			must(t, os.WriteFile(filepath.Join(h.dir, "files", "ubuntu-arm64.sources"), nil, 0o600))
			must(t, os.MkdirAll(filepath.Join(h.dir, "vm/var/lib/apt/lists"), 0o750))
			// Each mounted in the root until umount is asked for it.
			h.fake(t, "mountpoint", `case $2 in "$R"`+vmGiven+` | "$R"`+vmPackages+`) [ -d "$2" ] && ! [ -f "$T/gone-${2##*/}" ] ;; *) exit 1 ;; esac`)
			h.fake(t, "umount", `touch "$T/gone-${1##*/}"`)
			if out, code := h.exit(t, slimBash(t), "build.sh", "leave"); code != 0 {
				t.Fatalf("leave: exit %d: %s", code, out)
			}
			for _, at := range []string{vmGiven, vmPackages} {
				if got := hasCall(h.calls(t), "umount "+h.root+at); got != slices.Contains(shares, at) {
					t.Errorf("%s: unmounted %v", at, got)
				}
			}
			if es, err := os.ReadDir(filepath.Join(h.root, "mnt")); err != nil || len(es) != 0 {
				t.Errorf("the root's /mnt: %v, %v", es, err)
			}
		})
	}
}
