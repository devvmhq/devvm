package platform

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// ProcessParent returns the pid of the running process pid's parent, from
// the kernel (kern.proc.pid).
func ProcessParent(pid int) (int, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	if int(k.Proc.P_pid) != pid {
		return 0, fmt.Errorf("no process %d", pid)
	}
	return int(k.Eproc.Ppid), nil
}
