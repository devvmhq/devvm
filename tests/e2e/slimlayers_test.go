//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// What a slim layer's image is: one file of its layers' read-only images,
// which each VM on it boots from its own copy of.

// LayerFile is the file of the slim layer's image with key.
func (p Paths) LayerFile(key string) string {
	return filepath.Join(p.Images, key, "layers.img")
}

// hasImage is whether the layer's image with key is there: its file, with
// no VM kept for it, or for a legacy layer its stopped VM, as its record
// has it.
func hasImage(s *S, key string) bool {
	rec := readState(filepath.Join(s.Paths.Images, key, "record.json"))
	if key == "" || len(rec) == 0 {
		return false
	}
	st := s.Status("devvm-img-" + key)
	if rec["stack.form"] == "" {
		return st == "Stopped"
	}
	return st == "" && Exists(s.Paths.LayerFile(key))
}

// imageHolds fails when the image of layer, with key, holds one of
// secrets. A legacy image is a disk, read where it is (NoLeak). A slim
// one's files are compressed, so a VM made on it mounts its image, the
// one part of its layers disk, and reads every file of it there.
func imageHolds(s *S, layer, key string, secrets ...string) error {
	if !hasImage(s, key) {
		return fmt.Errorf("%s has no image %q", layer, key)
	}
	if !Exists(s.Paths.LayerFile(key)) {
		return NoLeak(secrets, filepath.Join(s.sb.lima, "devvm-img-"+key))
	}
	dir, err := s.NewProject("holds-" + layer)
	if err != nil {
		return err
	}
	vm, res, err := s.Launch(dir, "exit", "--network", "open", "--agents", "none", "--layers", layer)
	if err != nil {
		return fmt.Errorf("a VM on %s: %w\n%s", layer, err, lastLines(res.Out, 20))
	}
	defer func() { _, _ = s.Devvm(dir, "rm", "--force", "--no-export") }()
	// The secrets go on stdin, so they're in no command line or file of the VM's.
	r, err := s.Run(Cmd{
		Args: []string{"limactl", "shell", "--workdir", "/", vm, "sudo", "sh", "-c", `set -e
m=$(mktemp -d)
mount -t erofs -o ro "$(blkid -t LABEL=devvm-layer -o device | grep -v /dev/loop)" "$m"
echo "layer $(cat "$m/meta/key")"
if grep -rlaF -f - "$m/root" "$m/meta"; then echo leaked; else [ $? = 1 ] && echo clean; fi
umount "$m"`},
		Stdin: strings.Join(secrets, "\n") + "\n",
	})
	if err != nil || !HasLine(r.Stdout, "layer "+key) || !HasLine(r.Stdout, "clean") {
		return fmt.Errorf("reading %s's image in %s: %w\n%s", layer, vm, err, NoSecrets(r.Out, secrets))
	}
	return nil
}

// NoSecrets is out with each of secrets taken out.
func NoSecrets(out string, secrets []string) string {
	for _, x := range secrets {
		out = strings.ReplaceAll(out, x, "(a secret)")
	}
	return out
}

// seedLayer is a layer on the docker layer whose script pulls an image,
// which the VMs on it get in their Docker.
const seedLayer = "e2eseed"

// layerRun is the slim section's checks of a layer's read-only image.
type layerRun struct{ *slimVMs }

// layers checks a layer from its build to its deletion. chattr in a
// layer's script is refused, naming it. A layer with Docker data
// stacks on the docker layer in one file; a VM on it needs a disk of 4 GiB
// and the data's size, which a smaller --disk is refused with before the
// VM is made; at that size it boots, with the image pulled in the build
// and none of the build's identity. Root in it overwrites its layers disk:
// the host's file stays as it was, another VM on the layer reads it as it
// was, and its own next start gives it the layer's bytes again. The layer
// can't be deleted while a VM is on it.
func (sv layerRun) layers() {
	s := sv.s
	sv.layerFlags()
	var key string
	var gib int
	s.Check("slim: a layer that pulls a Docker image stacks on the docker layer in one read-only file", func() error {
		if _, err := s.Layer(seedLayer+".sh", buildScript("e2e-seeded", "sudo docker pull -q "+curlImage)); err != nil {
			return err
		}
		start := time.Now()
		res, err := sv.devvm(s.sb.work, "build", "docker+"+seedLayer)
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		s.Own("docker+" + seedLayer)
		key = first(s.Paths.KeysOf("docker+" + seedLayer))
		f := s.Paths.LayerFile(key)
		fi, err := os.Stat(f)
		if err != nil {
			return err
		}
		rec := readState(filepath.Join(s.Paths.Images, key, "record.json"))
		seed, _ := strconv.ParseInt(rec["stack.layers.1.seed"], 10, 64)
		switch {
		case fi.Mode().Perm() != 0o444:
			return fmt.Errorf("%s has mode %v", f, fi.Mode().Perm())
		case s.Status("devvm-img-"+key) != "":
			return errors.New("its build VM is still there")
		case rec["stack.layers.1.key"] != key || rec["stack.layers.2.key"] != "":
			return fmt.Errorf("its record's stack: %q, %q, %q", rec["stack.layers.0.key"], rec["stack.layers.1.key"], rec["stack.layers.2.key"])
		case seed == 0:
			return errors.New("its record has no Docker data")
		case rec["stack.form"] != stackForm(s):
			return fmt.Errorf("its file is a %s, where this file system gives a %s", rec["stack.form"], stackForm(s))
		}
		gib = 4 + int((seed+1<<30-1)>>30)
		s.Note(fmt.Sprintf("slim: a layer with a Docker image built in %s; its file is a %s of %d MB, its Docker data %d MB",
			time.Since(start).Round(time.Second), rec["stack.form"], fi.Size()>>20, seed>>20))
		return nil
	}, Builds(), Tail(20))
	dir, err := s.NewProject("slim-seed")
	if err != nil {
		return
	}
	args := func(disk int) []string {
		return []string{s.sb.devvm, "--network", "open", "--agents", "none", "--layers", "docker," + seedLayer, "--disk", strconv.Itoa(disk)}
	}
	var vm string
	s.Check("slim: its VM's disk is at least 4 GiB and the Docker data, and the VM has the pulled image at that size", func() error {
		if gib == 0 {
			return errNo
		}
		low, err := s.Run(Cmd{Args: args(gib - 1), Dir: dir, Stdin: "exit\n", Env: sv.env})
		if err == nil || !Matches(low.Out, fmt.Sprintf(`^devvm: disk_below_image min=%d want=%d$`, gib, gib-1)) || s.Paths.VMOf(dir) != "" {
			return fmt.Errorf("--disk %d: %w\n%s", gib-1, err, lastLines(low.Out, 10))
		}
		var res Res
		if vm, res, err = s.launch(Cmd{Args: args(gib), Dir: dir, Stdin: "exit\n", Env: sv.env}); err != nil {
			return fmt.Errorf("--disk %d: %w\n%s", gib, err, lastLines(res.Out, 20))
		}
		r, err := s.InVM(vm, "sudo docker run --rm --pull never --network none "+curlImage+" --version && sudo journalctl --list-boots -q --no-pager | wc -l && df -h /home | tail -n 1")
		if err != nil || !Matches(r.Stdout, `^curl 8\.`) || !Matches(r.Stdout, `^ *1$`) {
			return fmt.Errorf("%w: %s", err, lastLines(r.Out, 10))
		}
		return nil
	}, Tail(20))
	sv.layerCopies(dir, vm, key)
	for _, d := range []string{dir, filepath.Join(filepath.Dir(dir), "slim-seed-b")} {
		if Exists(d) {
			_, _ = s.Devvm(d, "rm", "--force", "--no-export")
		}
	}
}

// stackForm is the form a layer on another layer has in the images' folder:
// a clone where the file system makes one, which it's asked to here.
func stackForm(s *S) string {
	src, dst := filepath.Join(s.Paths.Images, ".e2e-clone"), filepath.Join(s.Paths.Images, ".e2e-cloned")
	defer func() { _, _ = os.Remove(src), os.Remove(dst) }()
	_ = os.Remove(dst)
	switch err := os.WriteFile(src, []byte("x"), 0o600); {
	case err == nil && cloneTree(s.r.window().ctx, src, dst) == nil:
		return "clone"
	case runtime.GOOS == "darwin":
		return "copy"
	}
	return "overlay"
}

// layerFlags: a layer whose script leaves an immutable file is refused,
// and keeps nothing a later build takes for it.
func (sv layerRun) layerFlags() {
	s := sv.s
	s.Check("slim: a layer whose script leaves an immutable file is refused, naming chattr and the file", func() error {
		if _, err := s.Layer("e2eflags.sh", buildScript("e2e-flagged", "echo x | sudo tee /etc/e2e-immutable", "sudo chattr +i /etc/e2e-immutable")); err != nil {
			return err
		}
		res, err := sv.devvm(s.sb.work, "build", "e2eflags")
		key := CaptureLine(res.Out, `^==> building_image image=e2eflags key=([0-9a-f]*)$`)
		if key != "" {
			defer func() { _, _ = s.Devvm(s.sb.work, "images", "rm", "--force", key) }()
		}
		switch {
		case err == nil || key == "" || !Matches(res.Out, `^devvm: layer_file_flags vm=devvm-img-`+key+`$`):
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		case Exists(filepath.Join(s.Paths.Images, key)):
			return errors.New("it left an image")
		case !strings.Contains(readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`)), "/etc/e2e-immutable"):
			return errors.New("the run log doesn't name the file")
		}
		return nil
	}, Builds(), Tail(10))
}

// layerCopies: what root in vm, in dir, writes over its layers disk stays
// its own, until its next start.
func (sv layerRun) layerCopies(dir, vm, key string) {
	s := sv.s
	s.Check("slim: root in a VM overwrites its layers disk: the host's file and another VM's layers stay as they were, and its own next start has them again", func() error {
		if vm == "" {
			return errNo
		}
		f := s.Paths.LayerFile(key)
		before, err := fileSum(f, -1)
		if err != nil {
			return err
		}
		const disk = `d=$(sudo blkid -t LABEL=devvm-layer -o device | grep -v /dev/loop)`
		// The whole disk, past the VM's cache, which goes first: QEMU's disk
		// refuses a direct read (EINVAL). A read that fails, or reads
		// nothing, fails the check rather than match another that did.
		const read = `set -euo pipefail; ` + disk + `; [ "$(sudo blockdev --getsize64 "$d")" -gt 16777216 ]; sudo blockdev --flushbufs "$d"; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null; ` +
			`sum=$(sudo sha256sum "$d"); echo "${sum%% *}"`
		other, err := s.NewProject("slim-seed-b")
		if err != nil {
			return err
		}
		o, res, err := s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--agents", "none", "--layers", "docker," + seedLayer}, Dir: other, Stdin: "exit\n", Env: sv.env})
		if err != nil {
			return fmt.Errorf("another VM: %w\n%s", err, lastLines(res.Out, 20))
		}
		want, err := s.InVM(o, read)
		if err != nil {
			return fmt.Errorf("%w: %s", err, want.Out)
		}
		if r, err := s.InVM(vm, disk+` && sudo dd if=/dev/urandom of="$d" bs=1M count=8 seek=1 conv=notrunc oflag=direct status=none && sync`); err != nil {
			return fmt.Errorf("overwriting it: %w: %s", err, r.Out)
		}
		if r, err := s.InVM(vm, read); err != nil || r.Stdout == want.Stdout {
			return fmt.Errorf("it reads its layers disk as it was, so nothing was overwritten: %w: %s", err, r.Out)
		}
		if after, err := fileSum(f, -1); err != nil || after != before {
			return fmt.Errorf("the host's file changed: %w", err)
		}
		if r, err := s.InVM(o, read); err != nil || r.Stdout != want.Stdout {
			return fmt.Errorf("the other VM's layers changed: %w", err)
		}
		if r, err := sv.devvm(dir, "restart"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
		}
		if r, err := s.InVM(vm, read); err != nil || r.Stdout != want.Stdout {
			return fmt.Errorf("its next start didn't give it the layers again: %w: %s", err, r.Out)
		}
		return nil
	}, Tail(20))
	s.Check("slim: a layer with VMs on it isn't deleted by images rm or gc, each VM named", func() error {
		if vm == "" {
			return errNo
		}
		r, err := sv.devvm(s.sb.work, "images", "rm", "--force", key)
		if err == nil || !strings.Contains(r.Out, "layer_in_use ") || !strings.Contains(r.Out, vm) {
			return fmt.Errorf("images rm: %w\n%s", err, lastLines(r.Out, 10))
		}
		// gc deletes only what's stale, so the layer is made so first.
		if err := AppendFile(filepath.Join(s.Paths.Layers, seedLayer+".sh"), "# edited\n"); err != nil {
			return err
		}
		if r, err := sv.devvm(s.sb.work, "images"); err != nil || !Matches(r.Stdout, `^docker\+`+seedLayer+` .* `+key+` +stale `) {
			return fmt.Errorf("it isn't stale: %w\n%s", err, lastLines(r.Out, 10))
		}
		if r, err := sv.devvm(s.sb.work, "gc", "--force"); err != nil || !Exists(s.Paths.LayerFile(key)) {
			return fmt.Errorf("gc: %w\n%s", err, lastLines(r.Out, 10))
		}
		return nil
	})
}
