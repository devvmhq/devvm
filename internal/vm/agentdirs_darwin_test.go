package vm

import (
	"maps"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
)

// A file or a folder of the old store that its owner locked (Finder's
// Locked) is copied without its lock, and goes with the old folders: no
// launch fails for it, and nothing locked is left behind.
func TestMoveLockedFiles(t *testing.T) {
	const locked = 0x2 // UF_IMMUTABLE
	d := moverDirs(t)
	oldStore(t, d)
	skills := filepath.Join(agentStore(d, "claude"), ".claude/skills")
	for _, p := range []string{"s/SKILL.md", "s", "."} {
		at := filepath.Join(skills, p)
		if err := syscall.Chflags(at, locked); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Chflags(at, 0) })
	}
	e, _, said := moverEnv(t, d)
	for range 2 {
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if _, kept, err := (agentFolders{e}).retire(t.Context()); err != nil || len(kept) != 0 {
			t.Errorf("kept %v, %v", kept, err)
		}
	}
	if got := treeFiles(t, agentShare(d, "claude")); !maps.Equal(got, movedShare(d)) {
		t.Errorf("what VMs mount: %v", got)
	}
	if left, _ := filepath.Glob(filepath.Join(agentStore(d, "claude"), ".devvm-*")); len(left) != 0 || isDir(skills) || len(said.Names()) != 0 {
		t.Errorf("left %q, said %q", left, said.Names())
	}
}
