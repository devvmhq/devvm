package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// fetchedHere runs devvm clone fetch on e's folder and checks that the
// clone's branch came back as devvm/branch at want.
func fetchedHere(t *testing.T, e *Env, dir, branch, want string) {
	t.Helper()
	if _, err := (Clone{e}).Fetch(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got := gitIn(t, dir, "rev-parse", "refs/remotes/devvm/"+branch); got != want {
		t.Errorf("devvm/%s %s, want %s", branch, got, want)
	}
	if out := gitIn(t, dir, "fsck", "--no-dangling", "--no-progress"); out != "" {
		t.Errorf("fsck: %s", out)
	}
}

// Real projects fetch as they did when git fetched into the repo itself:
// one whose refs are all packed, a remote-tracking branch among them, and
// one whose config is the user's own link to a file in the repo's folder,
// which devvm reads and writes through, as git does.
func TestFetchRealProjects(t *testing.T) {
	t.Parallel()
	t.Run("packed refs", func(t *testing.T) {
		e, _, vmfs := cloneEnv(t)
		existingVM(t, e, Options{Network: "open", Clone: true})
		clone := vmfs + e.Dir
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "one in the VM")
		fetchedHere(t, e, e.Dir, "main", gitIn(t, clone, "rev-parse", "HEAD"))
		gitIn(t, e.Dir, "pack-refs", "--all")
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "two in the VM")
		fetchedHere(t, e, e.Dir, "main", gitIn(t, clone, "rev-parse", "HEAD"))
	})
	t.Run("a linked worktree", func(t *testing.T) {
		e, _, vmfs := cloneEnv(t)
		repo := filepath.Join(filepath.Dir(e.Dir), "repo")
		if err := os.Rename(e.Dir, repo); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", e.Dir)
		existingVM(t, e, Options{Network: "open", Clone: true})
		clone := vmfs + e.Dir
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "in the VM")
		fetchedHere(t, e, repo, "feature", gitIn(t, clone, "rev-parse", "HEAD"))
		if got := gitIn(t, e.Dir, "symbolic-ref", "HEAD"); got != "refs/heads/feature" {
			t.Errorf("the worktree's HEAD %s", got)
		}
	})
	t.Run("a config linked in the repo", func(t *testing.T) {
		e, _, vmfs := cloneEnv(t)
		cfg := filepath.Join(e.Dir, ".git", "config")
		if err := os.Rename(cfg, filepath.Join(e.Dir, "gitconfig")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../gitconfig", cfg); err != nil {
			t.Fatal(err)
		}
		existingVM(t, e, Options{Network: "open", Clone: true})
		clone := vmfs + e.Dir
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "in the VM")
		fetchedHere(t, e, e.Dir, "main", gitIn(t, clone, "rev-parse", "HEAD"))
		if fi, err := os.Lstat(cfg); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link: %v, %v", fi, err)
		}
		if b, _ := os.ReadFile(filepath.Join(e.Dir, "gitconfig")); !strings.Contains(string(b), `[remote "devvm"]`) {
			t.Errorf("the linked config:\n%s", b)
		}
	})
}

// A repo devvm can't read or write itself is refused before a --clone VM
// is made for it, naming the file and what to do: one whose refs are a
// reftable, and one whose config is a link out of the repo's folder.
func TestCloneRefusesRepo(t *testing.T) {
	t.Run("a reftable", func(t *testing.T) {
		e, _, _ := cloneEnv(t)
		if out, err := stubtest.Git(t.Context(), "-C", e.Dir, "refs", "migrate", "--ref-format=reftable").CombinedOutput(); err != nil {
			skiptest.Skip(t, skiptest.ToolLacks("git", "reftable"), "it moves a repo's refs to a reftable: "+strings.Join(strings.Fields(string(out)), " "))
		}
		err := (Launch{e}).Up(t.Context(), Options{Network: "open", Clone: true})
		if msg.IDOf(err) != msg.CloneReftable("").ID() {
			t.Errorf("a reftable: %v", msg.NamesOf(err))
		}
	})
	t.Run("a config linked out", func(t *testing.T) {
		e, _, _ := cloneEnv(t)
		cfg := filepath.Join(e.Dir, ".git", "config")
		outside := filepath.Join(t.TempDir(), "config")
		if err := os.Rename(cfg, outside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, cfg); err != nil {
			t.Fatal(err)
		}
		err := (Launch{e}).Up(t.Context(), Options{Network: "open", Clone: true})
		if msg.IDOf(err) != msg.CloneGitNotFile("").ID() {
			t.Errorf("a config linked out: %v", msg.NamesOf(err))
		}
	})
}
