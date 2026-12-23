package backend

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/image"
)

// downloadsSpec is a layer's with d as its downloads.
func downloadsSpec(d *Downloads) ImageSpec {
	return ImageSpec{Recipe: image.Recipe{Steps: []image.Step{{Name: "foo.sh"}}}, Downloads: d}
}

// RunSteps readies the build's folders before its first step, waiting for
// the share only when there is one, takes what it gives back after its
// last, and leaves no trace of them.
func TestRunStepsDownloads(t *testing.T) {
	for _, dir := range []string{"", "/d/downloads/x"} {
		var took string
		f := &fakeSteps{out: "files"}
		d := &Downloads{Dir: dir, Take: func(r io.Reader) error { b, err := io.ReadAll(r); took = string(b); return err }}
		if err := RunSteps(t.Context(), f, downloadsSpec(d), Around{}); err != nil {
			t.Fatal(err)
		}
		open := openDownloads
		if dir != "" {
			open += waitDownloads
		}
		if want := []string{"script sudo-exports", "exec sudo sh -c " + open, "step foo.sh " + noExports, "exec out", "exec sudo sh -c " + closeDownloads, "script sudo-exports"}; !slices.Equal(f.calls, want) {
			t.Errorf("share %q: ran\n%s", dir, strings.Join(f.calls, "\n"))
		}
		if took != "files" {
			t.Errorf("took %q", took)
		}
	}
}

// A build with a share of devvm's package cache mounts it read-only at
// PackagesAt, beside its downloads' share, and waits for it once its
// packages are sent; one with none waits for nothing.
func TestRunStepsPackageShare(t *testing.T) {
	for _, dir := range []string{"", "/d/packages/.share-x"} {
		f := &fakeSteps{}
		p := &Packages{Send: func(w io.Writer) error { _, err := io.WriteString(w, "in"); return err }, Dir: dir}
		spec := ImageSpec{Recipe: image.Recipe{Steps: []image.Step{{Name: "build.sh", Root: true}}}, Packages: p, Downloads: &Downloads{Dir: "/d/downloads/x"}}
		if err := RunSteps(t.Context(), f, spec, Around{}); err != nil {
			t.Fatal(err)
		}
		waited := slices.Contains(f.calls, "exec sudo sh -c "+waitPackages)
		if waited != (dir != "") || waited && slices.Index(f.calls, "exec in in") > slices.Index(f.calls, "exec sudo sh -c "+waitPackages) {
			t.Errorf("share %q: ran\n%s", dir, strings.Join(f.calls, "\n"))
		}
		want := []Share{{Dir: "/d/downloads/x", At: DownloadsAt}}
		if dir != "" {
			want = append([]Share{{Dir: dir, At: PackagesAt}}, want...)
		}
		if got := spec.Shares(); !slices.Equal(got, want) {
			t.Errorf("share %q: shares %v", dir, got)
		}
	}
	if out, calls := inGuest(t, t.TempDir(), waitPackages); !strings.Contains(out, PackagesAt+", so the build fetches what it holds") || len(calls) != 30 {
		t.Errorf("a share that never mounts: %q after %d tries", out, len(calls))
	}
}

// A builder that can't mount a share refuses the build before any of it,
// and one with no file to share runs there.
func TestRunStepsNoShares(t *testing.T) {
	f := &fakeSteps{noShares: true}
	err := RunSteps(t.Context(), f, downloadsSpec(&Downloads{Dir: "/d/downloads/x"}), Around{})
	if err == nil || !strings.Contains(err.Error(), DownloadsAt) || len(f.calls) != 0 {
		t.Errorf("got %v after %q", err, f.calls)
	}
	if err := RunSteps(t.Context(), f, downloadsSpec(nil), Around{}); err != nil || !slices.Equal(f.calls, []string{"script sudo-exports", "step foo.sh " + noExports, "script sudo-exports"}) {
		t.Errorf("no downloads: %v, ran %q", err, f.calls)
	}
}

// What can't be taken back is a line in the run log and never fails the
// build, but an interrupt does.
func TestTakeDownloadsFails(t *testing.T) {
	f := &fakeSteps{out: "files"}
	d := &Downloads{Take: func(io.Reader) error { return errors.New("not a tar") }}
	if err := RunSteps(t.Context(), f, downloadsSpec(d), Around{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.log.String(), "not a tar") || f.calls[len(f.calls)-2] != "exec sudo sh -c "+closeDownloads {
		t.Errorf("the run log %q, ran %q", f.log.String(), f.calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	d.Take = func(io.Reader) error { cancel(); return ctx.Err() }
	if err := TakeDownloads(ctx, f, d); err == nil {
		t.Error("an interrupt: no error")
	}
}

// inGuest runs one of the scripts that a build VM runs for its downloads,
// with this machine's sh, its folders and fstab in dir, and its mounts
// fakes that log their calls; $dir/mounted is there while the share is.
func inGuest(t *testing.T, dir, script string) (out string, calls []string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	for name, body := range map[string]string{
		"mountpoint": `[ -f "$D/mounted" ]`,
		"mount":      `echo "mount $*" >> "$D/calls"; [ -f "$D/late" ] && rm "$D/late" && touch "$D/mounted" && exit 0; echo "no such device" >&2; exit 32`,
		"umount":     `echo "umount $*" >> "$D/calls"; [ "$1" = -l ] || [ ! -f "$D/busy" ] || exit 32; rm "$D/mounted"`,
		"sleep":      `exit 0`,
	} {
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte("D='"+dir+"'\n"+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The fakes are functions, so no program that the test writes is run.
	var fns strings.Builder
	for _, name := range []string{"mountpoint", "mount", "umount", "sleep"} {
		fns.WriteString(name + "() { ( . '" + filepath.Join(bin, name) + "' ); }\n")
	}
	script = strings.NewReplacer("/var/cache/", dir+"/var/cache/", "/mnt/", dir+"/mnt/", "/etc/fstab", dir+"/etc/fstab").Replace(script)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", fns.String()+script) //nolint:gosec // devvm's own script, in the test's folder
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "calls")) //nolint:gosec // the test's own folder
	return string(b), strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
}

// The guest's own scripts: a folder that root and the VM's user both write
// in, a share that comes late or never, and none of it left, not even a
// share a process still uses, with the rest of fstab as it was.
func TestDownloadsScripts(t *testing.T) {
	at := func(dir, p string) string { return filepath.Join(dir, p) }
	touch := func(t *testing.T, p, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("open", func(t *testing.T) {
		dir := t.TempDir()
		touch(t, at(dir, "var/cache/devvm/downloads/out/left"), "x")
		touch(t, at(dir, "late"), "")
		if out, calls := inGuest(t, dir, openDownloads+waitDownloads); out != "" || len(calls) != 1 {
			t.Errorf("a late share: %q, %q", out, calls)
		}
		if es, err := os.ReadDir(at(dir, "var/cache/devvm/downloads/out")); err != nil || len(es) != 0 {
			t.Errorf("out/ holds %v, %v", es, err)
		}
		for p, want := range map[string]os.FileMode{"out": 0o777, "used": 0o666} {
			if fi, err := os.Stat(at(dir, "var/cache/devvm/downloads/"+p)); err != nil || fi.Mode()&(os.ModePerm|os.ModeSticky) != want {
				t.Errorf("%s: %v, %v", p, fi.Mode(), err)
			}
		}
	})
	t.Run("no share", func(t *testing.T) {
		if out, calls := inGuest(t, t.TempDir(), openDownloads+waitDownloads); !strings.Contains(out, "no such device") || len(calls) != 30 {
			t.Errorf("a share that never mounts: %q after %d tries", out, len(calls))
		}
	})
	for _, busy := range []bool{false, true} {
		t.Run("close", func(t *testing.T) {
			dir := t.TempDir()
			mnt := at(dir, "mnt/devvm-downloads")
			touch(t, at(dir, "var/cache/devvm/downloads/out/f"), "x")
			touch(t, at(dir, "mounted"), "")
			if busy {
				touch(t, at(dir, "busy"), "")
			}
			if err := os.MkdirAll(mnt, 0o700); err != nil {
				t.Fatal(err)
			}
			touch(t, at(dir, "etc/fstab"), "# mine\nmount0 /home virtiofs ro 0 0\nmount1\t"+mnt+"\tvirtiofs\tro\t0\t0\n")
			_, calls := inGuest(t, dir, closeDownloads)
			if len(calls) != map[bool]int{false: 1, true: 2}[busy] {
				t.Errorf("busy %v: %q", busy, calls)
			}
			for _, p := range []string{"mounted", "mnt/devvm-downloads", "var/cache/devvm"} {
				if _, err := os.Stat(at(dir, p)); err == nil {
					t.Errorf("%s is left", p)
				}
			}
			if b, err := os.ReadFile(at(dir, "etc/fstab")); err != nil || string(b) != "# mine\nmount0 /home virtiofs ro 0 0\n" {
				t.Errorf("fstab: %q, %v", b, err)
			}
			// A second time, nothing's there: a build with no share.
			inGuest(t, dir, closeDownloads)
		})
	}
}
