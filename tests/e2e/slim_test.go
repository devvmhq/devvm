//go:build e2e

package e2e

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// imagesSlim builds a slim base, devvm's own layout, from Ubuntu's real
// snapshot service: its time and
// what it downloaded beside the cloud image, its record, the snapshot it
// pinned, the packages recorded from the snapshot's lists alone, the
// root's seal, and its files' sizes and heads; then, deleted, it builds
// again under the same key from the package cache, with no network for
// its packages. Its image and kernel bundle stay for the next run, as
// base's do (--clean deletes them).
func imagesSlim(s *S) {
	slim := []string{"DEVVM_MESSAGES=names"}
	var built Res
	var took time.Duration
	s.Check("a slim base builds from Ubuntu's snapshot", func() error {
		start := time.Now()
		var err error
		built, err = s.Run(Cmd{Args: []string{s.sb.devvm, "build", "base"}, Env: slim})
		took = time.Since(start)
		return err
	}, Builds(), Tail(20))
	key := CaptureLine(built.Out, `^==> building_image image=base key=([0-9a-f]*)$`)
	if key == "" {
		key = slimKey(s)
	}
	if key != "" && strings.Contains(built.Out, "building_image") {
		// The first run's cost, which the design estimates, as this host saw it.
		s.r.out.line(fmt.Sprintf("slim base: built in %s, the snapshot's packages %s", took.Round(time.Second), slimDownloaded(s, key)))
	}
	images := s.Paths.Images
	s.Check("its record is slim and names its kernel bundle, and the snapshot is pinned", func() error {
		rec, err := os.ReadFile(filepath.Join(images, key, "record.json"))
		switch {
		case key == "" || err != nil:
			return errors.New("no slim base's record")
		case !strings.Contains(string(rec), `"layout": "slim"`):
			return errors.New("the record isn't slim")
		case !regexp.MustCompile(`"kernel": "[0-9a-f]{12}"`).Match(rec):
			return errors.New("the record names no kernel bundle")
		case !Exists(filepath.Join(images, "snapshot.json")):
			return errors.New("no snapshot is pinned")
		}
		return nil
	})
	s.Check("its files are as Lima needs them: sizes in range, and disks with zero heads", func() error {
		return slimFiles(images, key)
	})
	if key != "" {
		_, _ = s.Limactl("delete", "-f", "devvm-img-"+key)
		_ = os.RemoveAll(filepath.Join(images, key))
	}
	var rebuilt Res
	s.Check("the slim base builds again under the same key from the cache, with no network for its packages", func() error {
		if key == "" {
			return errNo
		}
		r, err := s.Run(Cmd{Args: []string{s.sb.devvm, "build", "base"}, Env: slim})
		if err != nil {
			return err
		}
		rebuilt = r
		runlog := CaptureLine(r.Out, `^ *log_details file=(.*)$`)
		b, err := os.ReadFile(runlog)
		switch {
		case !HasLine(r.Out, "==> building_image image=base key="+key):
			return errors.New("the slim base wasn't built under the same key")
		case runlog == "" || err != nil:
			return errors.New("the build named no run log")
		case !strings.Contains(string(b), replayed):
			return errors.New("apt didn't read the build's own folder")
		case Matches(string(b), `^(Get|Hit|Err|Ign):[0-9]+ https?://`):
			return errors.New("apt reached a source")
		}
		return slimFiles(images, key)
	}, Builds(), Tail(20))
	// Only the snapshot's lists came back: devvm refuses any other (build's
	// fromSnapshot), so the build passing says so. The rebuild's log, as
	// the first build's is an earlier run's when base was built then.
	s.Check("the build ran its steps in a chroot of the root, and the seal on it", func() error {
		runlog := CaptureLine(rebuilt.Out, `^ *log_details file=(.*)$`)
		if runlog == "" {
			return errNo
		}
		b, err := os.ReadFile(runlog)
		switch {
		case err != nil:
			return err
		case !Matches(string(b), `^\+ limactl shell .* sudo bash -s -- seal$`):
			return errors.New("the seal didn't run")
		case !Matches(string(b), `^\+ limactl shell .* sudo chroot /var/lib/devvm-build/root .* bash -s$`):
			return errors.New("no step ran in the root")
		}
		return nil
	})
	imagesSlimLayer(s, slim)
}

// imagesSlimLayer builds a slim layer on the slim base: its pack runs last
// in its build VM, which goes with its disks once it's built, and its
// image is one read-only file that names its own key. Two VMs made from it
// each get their own ssh host keys, machine ID and file system UUID, and
// the journal of their first boot alone. The layer and its image go at the
// end.
func imagesSlimLayer(s *S, slim []string) {
	var built Res
	layer := "e2eslimid"
	s.Check("a slim layer builds in a slim build VM, its pack last, the VM and its disks gone after it", func() error {
		// A line of its own each run, so it builds and packs every time.
		// It installs a package that base doesn't have, for the check of its package list.
		if _, err := s.Layer(layer+".sh", fmt.Sprintf("#!/bin/bash\n# run %d\nset -e\nsudo apt-get install -y hello\n", time.Now().UnixNano())); err != nil {
			return err
		}
		// Build VMs' disks there before, such as a failed build's kept VM's.
		before, _ := filepath.Glob(filepath.Join(s.sb.lima, "_disks", "devvm-build-*"))
		var err error
		if built, err = s.Run(Cmd{Args: []string{s.sb.devvm, "build", layer}, Env: slim}); err != nil {
			return err
		}
		runlog := CaptureLine(built.Out, `^ *log_details file=(.*)$`)
		b, err := os.ReadFile(runlog)
		if err != nil {
			return err
		}
		pack := regexp.MustCompile(`(?m)^# \[[0-9]+/[0-9]+\] packing_layer image=` + layer + ` vm=devvm-img-[0-9a-f]{12}$`).FindIndex(b)
		switch {
		case pack == nil:
			return errors.New("the pack didn't run")
		case Matches(string(b[pack[1]:]), `^# \[[0-9]+/[0-9]+\] running_script `):
			return errors.New("a script ran after the pack")
		}
		left, _ := filepath.Glob(filepath.Join(s.sb.lima, "_disks", "devvm-build-*"))
		if left = slices.DeleteFunc(left, func(d string) bool { return slices.Contains(before, d) }); len(left) > 0 {
			return fmt.Errorf("its build left %q", left)
		}
		return nil
	}, Builds(), Tail(20))
	key := CaptureLine(built.Out, `^==> building_image image=`+layer+` key=([0-9a-f]*)$`)
	defer func() {
		if key != "" {
			_, _ = s.Devvm(s.sb.work, "images", "rm", "--force", key)
		}
	}()
	s.Check("the layer's image is one read-only file that names its key, with no VM kept for it", func() error {
		if key == "" {
			return errNo
		}
		file := s.Paths.LayerFile(key)
		fi, err := os.Stat(file)
		if err != nil {
			return err
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		head := make([]byte, 1104)
		if _, err := io.ReadFull(f, head); err != nil {
			return err
		}
		// An EROFS superblock's UUID and label, at 1072 and 1088.
		uuid := hex.EncodeToString(head[1072:1088])
		switch {
		case s.Status("devvm-img-"+key) != "":
			return errors.New("its build VM is still there")
		case fi.Mode().Perm() != 0o444:
			return fmt.Errorf("its mode is %v", fi.Mode().Perm())
		case uuid != "646576766d2d80008000"+key || !bytes.HasPrefix(head[1088:], []byte("devvm-layer\x00")):
			return fmt.Errorf("its UUID is %s, its label %q", uuid, head[1088:])
		}
		return nil
	})
	var ids [2]string
	lists := errNo // what the first VM's package lists showed
	s.Check("two VMs from one slim layer each have their own host keys, machine ID and UUID, and one boot's journal", func() error {
		if key == "" {
			return errNo
		}
		for i := range ids {
			dir, err := s.NewProject(fmt.Sprintf("slim-layer-%d", i))
			if err != nil {
				return err
			}
			vm, res, err := s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--agents", "none", "--layers", layer}, Dir: dir, Stdin: "exit\n", Env: slim})
			if err != nil {
				return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
			}
			r, err := s.InVM(vm, `set -e
sudo cat /etc/ssh/ssh_host_ed25519_key.pub | cut -d' ' -f2
cat /etc/machine-id
sudo blkid -s UUID -o value "$(sudo blkid -L devvm-disk)"
echo "boots $(sudo journalctl --list-boots -q --no-pager | wc -l)"`)
			if err != nil {
				return fmt.Errorf("%w: %s", err, r.Out)
			}
			ids[i] = strings.TrimSpace(r.Stdout)
			if !HasLine(ids[i], "boots 1") {
				return fmt.Errorf("%s's journal: %q", vm, ids[i])
			}
			if i == 0 {
				lists = errors.Join(ownPackages(s, vm, "hello "), slimRootPackages(s, vm, "hello "))
			}
			_, _ = s.Devvm(dir, "rm", "--force", "--no-export")
		}
		a, b := strings.Split(ids[0], "\n"), strings.Split(ids[1], "\n")
		if len(a) != 4 || len(b) != 4 {
			return fmt.Errorf("read %q and %q", ids[0], ids[1])
		}
		for i, what := range []string{"host key", "machine ID", "UUID"} {
			if a[i] == "" || a[i] == b[i] {
				return fmt.Errorf("both VMs have the %s %q", what, a[i])
			}
		}
		return nil
	})
	s.Check("the slim layer's image and base's root each have their own package list, the layer's package in the layer's alone", func() error { return lists })
}

// slimKey is the key of the slim base this host has, from its record,
// when this run didn't build it.
func slimKey(s *S) string {
	m, _ := filepath.Glob(filepath.Join(s.Paths.Images, "????????????", "record.json"))
	for _, f := range m {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), `"layout": "slim"`) && strings.Contains(string(b), `"name": "base"`) {
			return filepath.Base(filepath.Dir(f))
		}
	}
	return ""
}

// slimFromArchive checks that a build of a slim base, built, that made a
// kernel bundle downloaded the kernel's modules, its largest package, from
// Ubuntu's archive and not from the snapshot service: the snapshot's
// source sorts last, so apt tries it only for a file the archive doesn't
// give. The pin is an hour old, so the archive still lists the kernel it
// names. A run that built no base, as base was cached, has nothing to
// check, nor has a build that made no bundle, such as a legacy base's, or
// one that took its packages from devvm's cache, as base's key had
// recorded them when an earlier run built it.
//
// Each of those skips the check rather than leave it out, because the
// runner counts a section's checks to tell one that ended early.
func slimFromArchive(s *S, built Res) {
	const title = "the kernel's packages came from Ubuntu's archive, the snapshot's lists deciding their versions"
	log := readText(CaptureLine(built.Out, `^ *log_details file=(.*)$`))
	if why := noArchive(built.Out, log); why != "" {
		s.SkipCheck(title, why)
		return
	}
	s.Check(title, func() error { return modulesFromArchive(log) })
}

// replayed is what apt's lines name in the run log of a base's build that
// took its packages from devvm's cache.
const replayed = " file:/var/cache/devvm/packages/in "

// noArchive is why the run whose output is out, and whose build's run log
// is log, asked no archive for a kernel's packages, "" when it did or may
// have: one that built no base, made no bundle, replayed the packages, or
// recorded them taking linux-modules from devvm's package cache, as an
// earlier build of the same snapshot recorded it. A build that names no
// run log is checked, and fails.
func noArchive(out, log string) string {
	switch {
	case !strings.Contains(out, "==> building_image image=base "):
		return "this run built no base"
	case log == "":
		return ""
	case !Matches(log, `^\+ limactl shell .* sudo bash -s -- bundle [0-9TZ]+$`):
		return "this build made no kernel bundle"
	case strings.Contains(log, replayed), Matches(log, `^Get:[0-9]+ copy:/mnt/devvm-packages \./ linux-modules-\S+-generic `):
		return "this build took its packages from devvm's cache"
	}
	return ""
}

// modulesFromArchive checks that log, a build's run log, has linux-modules
// downloaded, and never from the snapshot service.
func modulesFromArchive(log string) error {
	if log == "" {
		return errors.New("the build named no run log")
	}
	// apt tries a download that timed out again, each try a Get line.
	got := regexp.MustCompile(`(?m)^Get:[0-9]+ (\S+) \S+ \S+ linux-modules-\S+-generic `).FindAllStringSubmatch(log, -1)
	if len(got) == 0 {
		return errors.New("apt didn't download linux-modules")
	}
	for _, g := range got {
		if strings.Contains(g[1], "snapshot.ubuntu.com") {
			return fmt.Errorf("linux-modules came from %s", g[1])
		}
	}
	return nil
}

// slimDownloaded is the size of the packages the slim base with key
// recorded, which a first run downloads beside the cloud image.
func slimDownloaded(s *S, key string) string {
	b, err := os.ReadFile(filepath.Join(s.Paths.Devvm, "packages", "sets", key+".json"))
	if err != nil {
		return "unknown"
	}
	var total int64
	for _, m := range regexp.MustCompile(`(?m)^ *"size": ([0-9]+),?$`).FindAllSubmatch(b, -1) {
		var n int64
		_, _ = fmt.Sscan(string(m[1]), &n)
		total += n
	}
	return fmt.Sprintf("%d MB", total>>20)
}

// slimFiles checks a slim base's files: each read-only, the root between
// 100 MB and 1 GB, the template 4 GiB with under 64 MB of it allocated,
// the modules between 10 and 200 MB, the kernel and the initrd in range,
// and the root's, the modules' and the template's first 1024 bytes zero.
func slimFiles(images, key string) error {
	if key == "" {
		return errNo
	}
	rec, err := os.ReadFile(filepath.Join(images, key, "record.json"))
	if err != nil {
		return err
	}
	bundle := regexp.MustCompile(`"kernel": "([0-9a-f]{12})"`).FindSubmatch(rec)
	if bundle == nil {
		return errors.New("the record names no kernel bundle")
	}
	kd := filepath.Join(images, "kernels", string(bundle[1]))
	for _, c := range []struct {
		path     string
		min, max int64
		zeroHead bool
	}{
		{filepath.Join(images, key, "root.erofs"), 100 << 20, 1 << 30, true},
		{filepath.Join(images, key, "template.raw"), 4 << 30, 4 << 30, true},
		{filepath.Join(kd, "modules.erofs"), 10 << 20, 200 << 20, true},
		{filepath.Join(kd, "kernel"), 8 << 20, 128 << 20, false},
		{filepath.Join(kd, "initrd"), 256 << 10, 8 << 20, false},
	} {
		fi, err := os.Lstat(c.path)
		switch {
		case err != nil:
			return err
		case !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o444:
			return fmt.Errorf("%s isn't a read-only file: %v", c.path, fi.Mode())
		case fi.Size() < c.min || fi.Size() > c.max:
			return fmt.Errorf("%s is %d bytes, not %d to %d", c.path, fi.Size(), c.min, c.max)
		}
		if !c.zeroHead {
			continue
		}
		f, err := os.Open(c.path)
		if err != nil {
			return err
		}
		head := make([]byte, 1024)
		_, err = io.ReadFull(f, head)
		_ = f.Close()
		if err != nil || !bytes.Equal(head, make([]byte, 1024)) {
			return fmt.Errorf("%s's first 1024 bytes aren't zero", c.path)
		}
	}
	if used, err := allocated(filepath.Join(images, key, "template.raw")); err != nil || used > 64<<20 {
		return fmt.Errorf("the template takes %d bytes of the disk: %w", used, err)
	}
	return nil
}

// allocated is how much of the disk a file takes, its holes left out.
func allocated(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no stat of " + path)
	}
	return st.Blocks * 512, nil
}
