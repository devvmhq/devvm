//go:build darwin || linux

package platform

import (
	"os"
	"os/exec"
	"slices"
	"testing"
)

// Every running process is listed: this one, and one it just started.
func TestProcesses(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pids, err := Processes()
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{os.Getpid(), cmd.Process.Pid} {
		if !slices.Contains(pids, pid) {
			t.Errorf("%d isn't among the %d processes", pid, len(pids))
		}
	}
	if ppid, err := ProcessParent(cmd.Process.Pid); err != nil || ppid != os.Getpid() {
		t.Errorf("the child's parent: %d, %v, want %d", ppid, err, os.Getpid())
	}
	if _, err := ProcessParent(1 << 30); err == nil {
		t.Error("a parent for no process")
	}
}
