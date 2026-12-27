//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/devvmhq/devvm/assets"
)

// sshAutoOff is what the kernel's command line of every slim VM has, so
// systemd makes no ssh sockets of its own in it, whose sshd would refuse
// Lima's key.
const sshAutoOff = "systemd.ssh_auto=no"

// sshRun is the slim section's checks of how Lima's ssh gets into a VM.
type sshRun struct{ *slimVMs }

// sockets checks that systemd makes no ssh socket of its own in vm, on
// vsock or a unix socket, even once its generators run again with every
// driver loaded, that a VM whose config lacks the setting, as 0.2.1 made
// it, gets it at its next start with its config as it was, and on macOS
// that Lima reaches a VM whose vsock is there before systemd, as it is on
// an Intel Mac.
func (sv sshRun) sockets(dir, vm string) {
	s := sv.s
	s.Check("systemd makes no ssh socket of its own in a slim VM", func() error {
		if vm == "" {
			return errNo
		}
		return sv.none(vm)
	})
	s.Check("a slim VM whose config lacks the setting starts without the sockets too", func() error {
		if vm == "" {
			return errNo
		}
		if _, err := s.Devvm(dir, "stop"); err != nil {
			return err
		}
		conf, line := filepath.Join(s.sb.lima, vm, "lima.yaml"), filepath.Join(s.sb.lima, vm, "kernel.cmdline")
		if n := strings.Count(readText(line), sshAutoOff); n != 1 {
			return fmt.Errorf("%s has %s %d times", line, sshAutoOff, n)
		}
		// The config lacks it already when a base this host keeps from an
		// older devvm is the VM's image.
		for _, f := range []string{conf, line} {
			made := strings.Replace(readText(f), " "+sshAutoOff, "", 1)
			if strings.Contains(made, sshAutoOff) {
				return fmt.Errorf("%s still has %s", f, sshAutoOff)
			}
			if err := os.WriteFile(f, []byte(made), 0o600); err != nil {
				return err
			}
		}
		if _, err := sv.relaunch(dir); err != nil {
			return err
		}
		if strings.Contains(readText(conf), sshAutoOff) {
			return errors.New("the start edited the VM's config")
		}
		return sv.none(vm)
	})
	const early = "Lima reaches a slim VM whose vsock is there before systemd"
	if runtime.GOOS != "darwin" {
		s.SkipCheck(early, "Lima sends ssh over vsock only on vz")
		return
	}
	s.Check(early, func() error {
		if vm == "" {
			return errNo
		}
		err := sv.earlyVsock(dir, vm)
		// Its next start puts its own initrd back.
		if _, serr := s.Devvm(dir, "stop"); err == nil {
			err = serr
		}
		if _, serr := sv.relaunch(dir); err == nil {
			err = serr
		}
		return err
	})
}

// none checks that vm booted with sshAutoOff once and has none of the
// sockets that systemd-ssh-generator makes, though the generator is there
// and has just run.
func (sv sshRun) none(vm string) error {
	r, err := sv.s.InVM(vm, `test -x /usr/lib/systemd/system-generators/systemd-ssh-generator && sudo systemctl daemon-reload || exit 1
grep -o 'systemd\.ssh_auto=[^ ]*' /proc/cmdline
systemctl list-units --all --plain --no-legend 'sshd-*.socket'
find /run/systemd/generator* -name 'sshd-*'
true`)
	if err != nil || strings.TrimSpace(r.Stdout) != sshAutoOff {
		return fmt.Errorf("got %q, want %s and no socket: %w", r.Stdout, sshAutoOff, err)
	}
	return nil
}

// earlyVsock boots vm with an initrd that loads its vsock drivers before
// it hands over to systemd, and has limactl start it, which succeeds only
// once Lima's ssh gets in. systemd loads them itself before its generators
// where the device is on the PCI bus it looks at, as on an Intel Mac, but on
// Apple silicon they come later, so this is the one boot here that has them
// in time. The initrd is the VM's own with a second archive after it, which
// the kernel unpacks over the first.
func (sv sshRun) earlyVsock(dir, vm string) error {
	s := sv.s
	// It runs already, but for a check before this one that failed.
	if _, err := sv.relaunch(dir); err != nil {
		return err
	}
	script := "#!/bin/sh\n"
	files := map[string][]byte{}
	// Each driver after what it needs.
	for _, m := range []string{"vsock", "vmw_vsock_virtio_transport_common", "vmw_vsock_virtio_transport"} {
		r, err := s.InVM(vm, "modinfo -n "+m)
		if err != nil {
			return err
		}
		ko := filepath.Join(s.sb.work, m+".ko")
		if _, err := s.Limactl("copy", vm+":"+strings.TrimSpace(r.Stdout), ko); err != nil {
			return err
		}
		if files["lib/modules/e2e-"+m+".ko"], err = os.ReadFile(ko); err != nil {
			return err
		}
		script += "/bin/insmod /lib/modules/e2e-" + m + ".ko || /bin/poweroff -f\n"
	}
	own, err := fs.ReadFile(assets.FS, "slim/initrd-init")
	if err != nil {
		return err
	}
	files["devvm-init"], files["init"] = own, []byte(script+"exec /bin/sh /devvm-init\n")
	if _, err := s.Devvm(dir, "stop"); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.sb.lima, vm, "initrd"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(writeInitrd(f, files), f.Close()); err != nil {
		return err
	}
	if _, err := s.Limactl("start", "--tty=false", "--timeout=90s", vm); err != nil {
		return fmt.Errorf("limactl start: %w", err)
	}
	r, err := s.InVM(vm, `sudo dmesg | grep -oE 'Registered PF_VSOCK|systemd\[1\]: systemd .* running in system mode' | cut -c1-19`)
	if err != nil || !strings.HasPrefix(r.Stdout, "Registered PF_VSOCK\nsystemd[1]: systemd") {
		return fmt.Errorf("vsock wasn't there before systemd: %q: %w", r.Stdout, err)
	}
	return nil
}

// writeInitrd writes files, by their paths, to w as an initrd the kernel
// unpacks: a gzipped cpio archive in the newc format, each file root's and
// executable.
func writeInitrd(w io.Writer, files map[string][]byte) error {
	var b bytes.Buffer
	add := func(ino, mode int, name string, data []byte) {
		pad := func() { b.Write(make([]byte, -b.Len()&3)) }
		fmt.Fprintf(&b, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%s\x00",
			ino, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0, name)
		pad()
		b.Write(data)
		pad()
	}
	ino := 1
	for name, data := range files {
		add(ino, 0o100755, name, data)
		ino++
	}
	add(0, 0, "TRAILER!!!", nil)
	z := gzip.NewWriter(w)
	_, err := z.Write(b.Bytes())
	return errors.Join(err, z.Close())
}
