package platform

import "golang.org/x/sys/unix"

// Processes returns the pids of every process running, from the kernel
// (kern.proc.all).
func Processes() ([]int, error) {
	ks, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(ks))
	for _, k := range ks {
		pids = append(pids, int(k.Proc.P_pid))
	}
	return pids, nil
}
