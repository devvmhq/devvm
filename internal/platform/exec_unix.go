//go:build unix

package platform

import (
	"os/exec"
	"syscall"
)

// ownGroup has cmd run in a process group of its own. One that gets a
// session of its own has that already.
func ownGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = !cmd.SysProcAttr.Setsid
}

// Exec replaces devvm with the program at path, run with argv (argv[0]
// included) and env. It returns only when that fails.
func Exec(path string, argv, env []string) error {
	writeCoverage()
	return syscall.Exec(path, argv, env) //nolint:gosec // the caller chose the program
}
