package gitprotect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/stubtest"
)

// The scan never looks up a git dir that a VM wrote out of the project
// folder: a submodule's .git file naming a path outside, or one in the
// folder that a link the VM made there leads out of, a commondir of a git
// dir under .git/modules or of a linked worktree naming one outside, and a
// nested repo's .git file naming one. It names each as outside by the
// path the VM wrote, counts the commondirs as leading elsewhere, and
// looks nothing up outside the folder (tree.trace).
func TestScanFenced(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	out := filepath.Join(f.root, "out")
	mkdirs(t, filepath.Join(out, "x"), filepath.Join(out, "c"))
	f.git(f.dir, "init", "-q")
	f.git(f.dir, "commit", "-q", "--allow-empty", "-m", "one")
	head := f.git(f.dir, "rev-parse", "HEAD")
	mkdirs(t, f.path("a"), f.path("b"), f.path("n"))
	write(t, f.path("a/.git"), "gitdir: "+filepath.Join(out, "x")+"\n")
	symlink(t, out, f.path("l"))
	write(t, f.path("b/.git"), "gitdir: ../l/x\n")
	write(t, f.path("n/.git"), "gitdir: "+filepath.Join(out, "x")+"\n")
	// A submodule's folder that's a link the VM made out of the folder,
	// to a folder with a .git, which the scan never looks at.
	mkdirs(t, filepath.Join(out, "s", ".git"))
	symlink(t, filepath.Join(out, "s"), f.path("s"))
	// And ones to a folder with no .git, and to one whose .git is a link,
	// which a look through the link would skip.
	mkdirs(t, filepath.Join(out, "s1"), filepath.Join(out, "s3"))
	symlink(t, filepath.Join(out, "s"), filepath.Join(out, "s3", ".git"))
	symlink(t, filepath.Join(out, "s1"), f.path("s1"))
	symlink(t, filepath.Join(out, "s3"), f.path("s3"))
	for _, sub := range []string{"a", "b", "s", "s1", "s3"} {
		f.git(f.dir, "update-index", "--add", "--cacheinfo", "160000,"+head+","+sub)
	}
	m := f.path(".git/modules/m")
	mkdirs(t, filepath.Join(m, "objects"), filepath.Join(m, "refs"), f.path(".git/worktrees/w"))
	write(t, filepath.Join(m, "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(m, "commondir"), filepath.Join(out, "c")+"\n")
	write(t, f.path(".git/worktrees/w/commondir"), "../../../../out/c\n")

	var traced []string
	f.p.trace = func(_, p string) { traced = append(traced, p) }
	tr := f.p.tree
	s := tr.scan(t.Context())
	for _, want := range [][2]string{
		{f.path("a"), filepath.Join(out, "x")},
		{f.path("b"), f.path("l/x")},
		{f.path("s"), f.path("s/.git")},
		{f.path("s1"), f.path("s1/.git")},
		{f.path("s3"), f.path("s3/.git")},
	} {
		if !slices.Contains(s.emb.outside, want) {
			t.Errorf("not named outside: %q, in %q", want, s.emb.outside)
		}
	}
	if !slices.Contains(s.strays, f.path(".git/worktrees/w")) || slices.Contains(s.covered, m) {
		t.Errorf("strays %q, covered %q", s.strays, s.covered)
	}
	if _, outside := tr.uncovered([]snapshot{s}, []string{"n"}); !slices.Equal(outside, [][2]string{{"n", filepath.Join(out, "x")}}) {
		t.Errorf("the nested repo: outside %q", outside)
	}
	for _, p := range traced {
		if p == out || strings.HasPrefix(p, out+"/") {
			t.Errorf("looked up %s", p)
		}
	}
}

// A VM's index of many gitlinks under a deep folder costs the scan a
// bounded number of lookups: its fenced lookups share one budget, each
// walks a path once, and once it's spent the scan stops, bounded, well
// within its time limit, rather than walking each path again and again.
func TestScanManyDeepGitlinks(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	f.git(f.dir, "init", "-q")
	f.git(f.dir, "commit", "-q", "--allow-empty", "-m", "one")
	head := f.git(f.dir, "rev-parse", "HEAD")
	deep := strings.TrimPrefix(strings.Repeat("/d", 250), "/")
	mkdirs(t, f.path(deep))
	var index strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&index, "160000 %s 0\t%s/s%d\n", head, deep, i)
	}
	cmd := stubtest.Git(t.Context(), "update-index", "--index-info")
	cmd.Dir, cmd.Stdin = f.dir, strings.NewReader(index.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	e := f.p.embedded(ctx)
	if ctx.Err() != nil || !e.bounded {
		t.Errorf("after %d gitlinks: bounded %v, %v", 2000, e.bounded, ctx.Err())
	}
}

// A cancelled check's scan stops at once, its submodules unfollowed and
// the scan bounded.
func TestScanCancelled(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	embeddedRepo(f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if e := f.p.embedded(ctx); !e.bounded || len(e.inside) > 0 {
		t.Errorf("cancelled: bounded %v, inside %q", e.bounded, e.inside)
	}
	if e := f.p.embedded(t.Context()); e.bounded || len(e.inside) != 2 {
		t.Errorf("not cancelled: bounded %v, inside %q", e.bounded, e.inside)
	}
}

// A submodule's git dir is read by the folder its fenced lookup resolved
// to, never by the path as the index names it: a running VM that swaps a
// link on that path for one out of the folder, once the scan has looked,
// gets nothing read outside, as the git dir outside, with gitlinks of its
// own in its index, shows.
func TestScanSwappedGitDir(t *testing.T) {
	needGit(t)
	f := newFixture(t, "p")
	out := filepath.Join(f.root, "out")
	f.git(f.dir, "init", "-q")
	f.git(f.dir, "commit", "-q", "--allow-empty", "-m", "one")
	head := f.git(f.dir, "rev-parse", "HEAD")
	mkdirs(t, f.path("real/sub"), filepath.Join(out, "sub"))
	f.git(f.path("real/sub"), "init", "-q")
	f.git(filepath.Join(out, "sub"), "init", "-q")
	f.git(filepath.Join(out, "sub"), "update-index", "--add", "--cacheinfo", "160000,"+head+",evil")
	symlink(t, "real", f.path("l"))
	f.git(f.dir, "update-index", "--add", "--cacheinfo", "160000,"+head+",l/sub")
	f.p.looked = func() {
		if err := os.Remove(f.path("l")); err != nil {
			t.Fatal(err)
		}
		symlink(t, out, f.path("l"))
	}
	e := f.p.embedded(t.Context())
	if !slices.Equal(e.inside, []string{f.path("l/sub/.git")}) || len(e.outside) > 0 || len(e.notGit) > 0 {
		t.Errorf("inside %q, outside %q, not git %q", e.inside, e.outside, e.notGit)
	}
}
