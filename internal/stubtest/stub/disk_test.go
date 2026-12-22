package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/image"
)

// limactl disk: import copies a file (its mode kept on macOS) and fails
// on a name that's there or with disk-import-fails; list --json lists
// the disks; delete skips one an instance names without --force, and a
// missing one, and fails with disk-delete-fails; unlock does nothing. Not
// parallel: the umask is the process's.
func TestStubDisk(t *testing.T) {
	old := syscall.Umask(0o002) // a copy's mode on Linux, whatever the host's
	t.Cleanup(func() { syscall.Umask(old) })
	s := newSandbox(t)
	src := filepath.Join(s.dir, "src.raw")
	if err := os.WriteFile(src, []byte("disk"), 0o444); err != nil { //nolint:gosec // read-only, as devvm keeps a slim base's files
		t.Fatal(err)
	}
	data := func(n string) string { return filepath.Join(s.dir, "lima", "_disks", n, "datadisk") }
	s.ok("", "limactl", "disk", "import", "--tty=false", "named", src)
	s.ok("", "limactl", "disk", "import", "--tty=false", "loose", src)
	s.fails(1, "limactl", "disk", "import", "--tty=false", "loose", src)
	s.touch("disk-import-fails")
	s.fails(1, "limactl", "disk", "import", "--tty=false", "other", src)
	s.rm("disk-import-fails")
	fi, err := os.Stat(data("named"))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]os.FileMode{true: 0o444, false: 0o664}[runtime.GOOS == "darwin"]; fi.Mode().Perm() != want {
		t.Errorf("mode %v, want %v", fi.Mode().Perm(), want)
	}
	if out := s.ok("", "limactl", "disk", "list", "--json"); strings.Count(out, `"name"`) != 2 || !strings.Contains(out, `"name":"loose","size":4`) {
		t.Errorf("list: %s", out)
	}
	s.ok("", "limactl", "create", "--tty=false", "--name=vm", "--set", `.additionalDisks = [{"name":"named"}]`)
	s.ok("", "limactl", "disk", "unlock", "--tty=false", "named")
	s.touch("disk-delete-fails")
	s.fails(1, "limactl", "disk", "delete", "--tty=false", "--force", "loose")
	s.rm("disk-delete-fails")
	s.ok("", "limactl", "disk", "delete", "--tty=false", "named", "loose", "gone")
	if _, err := os.Stat(data("named")); err != nil {
		t.Errorf("a named disk without --force: %v", err)
	}
	if _, err := os.Stat(data("loose")); err == nil {
		t.Error("loose is still there")
	}
	s.ok("", "limactl", "disk", "delete", "--tty=false", "--force", "named")
	if _, err := os.Stat(data("named")); err == nil {
		t.Error("--force left named")
	}
}

// A slim base's instance gets its template's head as its disk, a clone a
// copy of its source's, and qemu-img info says raw for it; stop-fails
// fails a stop without --force alone.
func TestStubSlimDisks(t *testing.T) {
	s := newSandbox(t)
	tpl := filepath.Join(s.dir, "template.raw")
	if err := os.WriteFile(tpl, make([]byte, 128<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	images := `.images = [{"location":"` + tpl + `","kernel":{"location":"/k","cmdline":"quiet devvm.base=0123456789ab"}}]`
	s.ok("", "limactl", "create", "--tty=false", "--name=img", "--set", images, "-")
	s.ok("", "limactl", "clone", "--tty=false", "img", "vm")
	disk := filepath.Join(s.dir, "lima", "vm", "disk")
	if fi, err := os.Stat(disk); err != nil || fi.Size() != 64<<10 {
		t.Fatalf("the clone's disk: %v", err)
	}
	if out := s.ok("", "qemu-img", "info", "-U", "--output=json", disk); out != `{"format":"raw"}`+"\n" {
		t.Errorf("info: %s", out)
	}
	s.ok("", "limactl", "create", "--tty=false", "--name=legacy", "--set", `.images = [{"location":"`+tpl+`"}]`, "-")
	if fi, err := os.Stat(filepath.Join(s.dir, "lima", "legacy", "disk")); err != nil || fi.Size() != 0 {
		t.Errorf("a legacy instance's disk isn't an empty one: %v", err)
	}
	s.touch("stop-fails")
	s.fails(1, "limactl", "stop", "vm")
	s.ok("", "limactl", "stop", "--force", "vm")
}

// Setting a kernel's command line changes that alone, and fails, as Lima
// does, without an image that has a kernel, or on a value that's no
// string.
func TestStubSetsCmdline(t *testing.T) {
	s := newSandbox(t)
	s.ok("", "limactl", "create", "--tty=false", "--name=vm", "--set", `.images = [{"location":"/t","kernel":{"location":"/k","cmdline":"quiet"}}]`, "-")
	s.ok("", "limactl", "edit", "--tty=false", "vm", "--set", cmdlineSet+`"quiet devvm.layers=1+2"`)
	if got, want := s.state().Instances["vm"].Config["images"], `[{"kernel":{"cmdline":"quiet devvm.layers=1+2","location":"/k"},"location":"/t"}]`; got != want {
		t.Errorf("images %s, want %s", got, want)
	}
	s.fails(1, "limactl", "edit", "--tty=false", "vm", "--set", cmdlineSet+"2")
	for name, images := range map[string]string{"empty": "[]", "legacy": `[{"location":"/t"}]`, "broken": "{"} {
		s.ok("", "limactl", "create", "--tty=false", "--name="+name, "--set", ".images = "+images, "-")
		s.fails(1, "limactl", "edit", "--tty=false", name, "--set", cmdlineSet+`"quiet"`)
	}
}

// start-links and stop-links put a link in a folder's place, once.
func TestStubLinks(t *testing.T) {
	s := newSandbox(t)
	s.ok("", "limactl", "create", "--tty=false", "--name=vm", "-")
	for name, verb := range map[string]string{"start-links": "start", "stop-links": "stop"} {
		dir, target := filepath.Join(s.dir, verb+"-dir"), filepath.Join(s.dir, verb+"-target")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		s.write(name, dir+" "+target+"\n")
		s.ok("", "limactl", verb, "vm")
		if to, err := os.Readlink(dir); err != nil || to != target {
			t.Errorf("%s: %q, %v, want a link to %s", name, to, err, target)
		}
		if fi, err := os.Stat(dir + ".real"); err != nil || !fi.IsDir() {
			t.Errorf("%s: the folder wasn't kept: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(s.dir, name)); err == nil {
			t.Errorf("%s is still set", name)
		}
	}
}

// A slim layer's pack writes the line that names the layer by the key its
// script exports, its image's size and its Docker data's (layer-seed),
// then the image, whose bytes differ at each pack; it exits 78 with
// layer-flags, and fails on a script that exports no key.
func TestStubPacksLayer(t *testing.T) {
	s := newSandbox(t)
	pack := []string{"shell", "--workdir", "/", "vm", "sh", "-c", "exec 'sudo' 'bash' '-s' '--' 'pack-layer' 'foo' '20261128T000000Z'"}
	const script = "export DEVVM_LAYER_KEY=0123456789ab\nthe script\n"
	line, first, _ := strings.Cut(s.ok(script, "limactl", pack...), "\n")
	if line != "devvm-layer 0123456789ab 8192 0" || len(first) != 8192 {
		t.Fatalf("wrote %q and %d bytes", line, len(first))
	}
	// An EROFS superblock, with the layer's UUID as devvm makes it and its
	// label, which is what a layer's take reads.
	uuid := image.LayerUUID("0123456789ab")
	if sb := first[1024:]; sb[:4] != "\xe2\xe1\xf5\xe0" || sb[48:64] != string(uuid[:]) || sb[64:75] != "devvm-layer" {
		t.Errorf("the superblock: magic %q, UUID %q, label %q", sb[:4], sb[48:64], sb[64:75])
	}
	s.write("layer-seed", "4096")
	line, second, _ := strings.Cut(s.ok(script, "limactl", pack...), "\n")
	if line != "devvm-layer 0123456789ab 8192 4096" || len(second) != 8192 {
		t.Errorf("with layer-seed, wrote %q and %d bytes", line, len(second))
	}
	if first == second || first[:8184] != second[:8184] {
		t.Error("two packs don't differ in their count alone")
	}
	s.fails(1, "limactl", pack...)
	if code, out, _ := s.run("export DEVVM_LAYER_KEY=not a key at all\n", "limactl", pack...); code != 1 || out != "" {
		t.Errorf("a key that isn't hex: exit %d, %q", code, out)
	}
	s.touch("layer-flags")
	s.fails(78, "limactl", pack...)
}
