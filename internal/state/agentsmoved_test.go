package state

import (
	"errors"
	"io/fs"
	"os"
	"reflect"
	"testing"
)

// Each agent's hashes read back as written, beside the other agents', and
// go with none; no file, or one that isn't JSON, is none, never an error,
// and is written again whole.
func TestAgentsMoved(t *testing.T) {
	d := testDirs(t)
	check := func(want AgentsMoved) {
		t.Helper()
		if got, err := ReadAgentsMoved(d); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, %v; want %v", got, err, want)
		}
	}
	set := func(agent string, moved AgentMoved) {
		t.Helper()
		if err := SetAgentMoved(d, agent, moved); err != nil {
			t.Fatal(err)
		}
	}
	check(nil)
	set("codex", AgentMoved{Dirs: "1:2:3"})
	if _, err := os.Lstat(d.AgentsMoved()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file for nothing: %v", err)
	}
	claude := AgentMoved{Dirs: "1:2:3", Hashes: map[string]string{".claude/skills": "aa"}}
	codex := AgentMoved{Dirs: "1:4:3", Hashes: map[string]string{".codex/prompts": "bb"}}
	set("claude", claude)
	set("codex", codex)
	check(AgentsMoved{"claude": claude, "codex": codex})
	// The same folders, copied into another.
	claude.Dirs = "1:5:3"
	set("claude", claude)
	check(AgentsMoved{"claude": claude, "codex": codex})
	set("claude", AgentMoved{})
	check(AgentsMoved{"codex": codex})
	write(t, d.AgentsMoved(), "not JSON")
	check(nil)
	set("claude", claude)
	check(AgentsMoved{"claude": claude})
}
