//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/shell"
)

// fullRun is the slim section's checks of a VM whose disk is full.
type fullRun struct{ *slimVMs }

// freeze takes every block (what is blocks) or every file (files) of vm's
// disk, root's share and what ext4 frees as it syncs included, and stops
// the VM with the kernel's sysrq keys, its disk read-only first, so
// nothing of the stop frees any before the next boot.
func (fr fullRun) freeze(vm, what string) error {
	s := fr.s
	fill := map[string]string{
		"blocks": `fallocate -l "$(df -B1 --output=avail /home | tail -1)" $d/most
for i in 1 2 3 4 5; do dd if=/dev/zero of=$d/rest$i bs=4k status=none; sync; done
[ "$(df -P -k /home | awk 'END { print $4 }')" = 0 ] || exit 3`,
		"files": `i=0; while mkdir $d/d$i && (cd $d/d$i && seq 1 8000 | xargs touch); do i=$((i + 1)); done
for j in 1 2 3; do i=0; while : > $d/x$j-$i; do i=$((i + 1)); done; sync; done
[ "$(df -P -i /home | awk 'END { print $4 }')" = 0 ] || exit 3`,
	}[what]
	script := "d=/home/.fill; mkdir -p $d; exec 2>/dev/null\n" + fill
	if r, err := s.InVM(vm, "sudo bash -c "+shell.Quote(script)); err != nil {
		return fmt.Errorf("filling its disk's %s: %w: %s", what, err, r.Out)
	}
	// The connection goes with the VM, so only its status tells.
	_, _ = s.InVM(vm, "sudo sh -c 'echo u > /proc/sysrq-trigger; sleep 1; echo o > /proc/sysrq-trigger'")
	return s.Until(2*time.Minute, func() error {
		if st := s.Status(vm); st != "Stopped" {
			return errors.New("frozen, it's " + st)
		}
		return nil
	})
}

// fullDisk: a 4 GiB VM filled to the last block, or to the last file it
// can hold, and stopped so that nothing frees any still boots, and its
// launch fails naming the full disk and the size to grow it to. Files
// deleted in its shell get it out of that, and so does devvm size --disk,
// and it launches again with what it held.
func (fr fullRun) fullDisk() {
	s := fr.s
	s.Check("a full disk still boots and is named, and files deleted in it or devvm size --disk get the VM out of it", func() error {
		dir, err := s.NewProject("slim-full")
		if err != nil {
			return err
		}
		defer func() { _, _ = s.Devvm(dir, "rm", "--force", "--no-export") }()
		vm, res, err := s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--disk", "4"}, Dir: dir, Stdin: "exit\n", Env: fr.env})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if r, err := s.InVM(vm, "echo kept > ~/kept"); err != nil {
			return errors.New(r.Out)
		}
		for _, c := range []struct{ what, says string }{{"blocks", "vm_disk_full"}, {"files", "vm_disk_files_full"}} {
			if err := fr.freeze(vm, c.what); err != nil {
				return err
			}
			res, err := fr.relaunch(dir)
			switch {
			case err == nil:
				return fmt.Errorf("it launched on a disk with no %s left", c.what)
			case !res.Has("devvm: " + c.says + " disk=4 grow=8 vm=" + vm):
				return fmt.Errorf("with no %s left, the launch said:\n%s", c.what, lastLines(res.Out, 10))
			}
			if c.what == "files" {
				break
			}
			if r, err := s.InVM(vm, "sudo rm -rf /home/.fill"); err != nil {
				return fmt.Errorf("deleting files in its shell: %w: %s", err, r.Out)
			}
			if res, err := fr.relaunch(dir); err != nil {
				return fmt.Errorf("its files deleted, it didn't launch: %w\n%s", err, lastLines(res.Out, 10))
			}
		}
		if res, err := fr.devvm(dir, "size", "--disk", "8"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
		}
		if res, err := fr.devvm(dir, "restart"); err != nil {
			return fmt.Errorf("grown, it didn't launch: %w\n%s", err, lastLines(res.Out, 10))
		}
		r, err := s.InVM(vm, `cat ~/kept && df -P -k /home | tail -1`)
		if err != nil || !strings.HasPrefix(r.Stdout, "kept\n") {
			return fmt.Errorf("after growing: %q: %w", r.Out, err)
		}
		// Its file system's size in KiB, past 7 GiB's once it's 8 GiB.
		if f := strings.Fields(strings.TrimPrefix(r.Stdout, "kept\n")); len(f) < 2 {
			return fmt.Errorf("its df: %q", r.Stdout)
		} else if kib, err := strconv.Atoi(f[1]); err != nil || kib < 7<<20 {
			return fmt.Errorf("its file system didn't grow: %q", r.Stdout)
		}
		return nil
	})
}

// fullInBoot: a VM whose disk fills up in its boot, once its root is
// mounted and before Lima's boot scripts, which then can't write
// /etc/environment and so never say that the VM takes logins. devvm-init
// says it, so the launch names the full disk rather than waiting for
// Lima's start to time out, and files deleted in its shell get it out.
func (fr fullRun) fullInBoot() {
	s := fr.s
	s.Check("a disk that fills up before Lima's boot scripts is named at once, not when Lima's start times out", func() error {
		dir, err := s.NewProject("slim-fills")
		if err != nil {
			return err
		}
		defer func() { _, _ = s.Devvm(dir, "rm", "--force", "--no-export") }()
		vm, res, err := s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--disk", "4"}, Dir: dir, Stdin: "exit\n", Env: fr.env})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		const unit = "/etc/systemd/system/devvm-lima-boot.service.d"
		fill := `#!/bin/bash
mkdir -p /home/.fill
fallocate -l "$(df -B1 --output=avail /home | tail -1)" /home/.fill/most
for i in 1 2 3 4 5; do dd if=/dev/zero of=/home/.fill/rest$i bs=4k status=none; sync; done
exit 0
`
		setup := "sudo mkdir -p " + unit + " && printf %s " + shell.Quote(fill) + " | sudo tee /usr/local/sbin/e2e-fill >/dev/null && sudo chmod 755 /usr/local/sbin/e2e-fill && " +
			`printf '[Service]\nExecStartPre=/usr/local/sbin/e2e-fill\n' | sudo tee ` + unit + "/fill.conf >/dev/null && sync"
		if r, err := s.InVM(vm, setup); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		if _, err := s.Limactl("stop", vm); err != nil {
			return err
		}
		t := time.Now()
		res, err = fr.relaunch(dir)
		took := time.Since(t)
		switch {
		case err == nil:
			return errors.New("it launched on a disk with no blocks left")
		case !res.Has("devvm: vm_disk_full disk=4 grow=8 vm=" + vm):
			return fmt.Errorf("the launch said, after %s:\n%s", took.Round(time.Second), lastLines(res.Out, 10))
		case took > 3*time.Minute:
			return fmt.Errorf("it took %s", took.Round(time.Second))
		}
		// Without this, the disk filled too late, or a script changed, and
		// the check proves nothing.
		if r, err := s.InVM(vm, `sudo journalctl -b -u devvm-lima-boot -o cat | grep -F "didn't say that the VM takes logins"`); err != nil {
			return fmt.Errorf("Lima's boot scripts wrote /etc/environment after all: %w: %s", err, r.Out)
		}
		s.Note(fmt.Sprintf("slim: a disk that filled up in the boot was named in %s", took.Round(time.Second)))
		if r, err := s.InVM(vm, "sudo rm -rf /home/.fill "+unit); err != nil {
			return fmt.Errorf("deleting files in its shell: %w: %s", err, r.Out)
		}
		if _, err := s.Limactl("stop", vm); err != nil {
			return err
		}
		if res, err := fr.relaunch(dir); err != nil {
			return fmt.Errorf("its files deleted, it didn't launch: %w\n%s", err, lastLines(res.Out, 10))
		}
		if r, err := s.InVM(vm, "grep -q '#LIMA-START' /etc/environment"); err != nil {
			return fmt.Errorf("its boot didn't write /etc/environment: %w: %s", err, r.Out)
		}
		return nil
	})
}
