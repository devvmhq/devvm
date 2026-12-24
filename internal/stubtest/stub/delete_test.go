package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A delete that can't remove a VM's folder whole, as one with a file that
// can't go, forgets the VM, removes the rest and fails, as Lima does.
func TestLimactlDeleteLeft(t *testing.T) {
	s := newSandbox(t)
	s.ok("template: x\n", "limactl", "create", "--name=a", "--tty=false", "-")
	stays := filepath.Join(s.dir, "lima", "a", "stays")
	if err := os.MkdirAll(stays, 0o700); err != nil {
		t.Fatal(err)
	}
	s.write("lima/a/stays/x", "")
	if err := os.Chmod(stays, 0o500); err != nil { //nolint:gosec // the test's own folder, made unwritable so the delete can't empty it
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stays, 0o700) }) //nolint:gosec // the test's own folder, writable again so it can go
	if code, _, _ := s.run("", "limactl", "delete", "-f", "a"); code == 0 {
		t.Error("the delete didn't fail")
	}
	if ls := s.list(); len(ls) != 0 {
		t.Errorf("still listed: %+v", ls)
	}
}
