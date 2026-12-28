package vm

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// What the VM's user made in a repo whose copy was cut short, or makes
// there while the next try runs, stays, or the try fails or names it.

// seedCut runs a try from host into vm that is cut at its very end.
func seedCut(t *testing.T, host, vm string) {
	t.Helper()
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	cut := strings.Replace(seedApply, "echo 'done' > ", "false && echo 'done' > ", 1)
	if out, err := runSeedScript(t, cut, bytes.NewReader(pack), vm, "1"); err == nil {
		t.Fatalf("the try wasn't cut: %q", out)
	}
}

// cutRepo is a host repo, and the folder of its clone in a VM.
func cutRepo(t *testing.T) (host, vm string) {
	t.Helper()
	root := t.TempDir()
	return hostRepo(t, root), filepath.Join(root, "vm")
}

// applyDuring runs the next try from host into vm, with body run in the VM
// at its first sync, once it has read the repo.
func applyDuring(t *testing.T, host, vm, body string) (string, error) {
	t.Helper()
	now := time.Now()
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "2"); err != nil {
		t.Fatal(err)
	}
	once := filepath.Join(t.TempDir(), "once")
	hookSync(t, vm, `[ ! -e "`+once+`" ] || exit 0; : > "`+once+`"; `+body)
	out, err := runSeedScript(t, bootedAt(t, seedApply, now, now), bytes.NewReader(pack), vm, "2")
	if !exists(once) {
		t.Fatal("the try never synced")
	}
	t.Setenv("TEST_SYNC", "")
	return out, err
}

// A branch the user switches to after a try read HEAD, and before it holds
// the index's lock, which stops git checkout, keeps HEAD: the try fails,
// from a branch and from a detached HEAD.
func TestSeedHeadSwitchedMeanwhile(t *testing.T) {
	for _, detached := range []bool{false, true} {
		host, vm := cutRepo(t)
		if detached {
			gitIn(t, host, "checkout", "-q", "--detach")
		}
		seedCut(t, host, vm)
		out, err := applyDuring(t, host, vm, `git -C "$VM" branch mine; git -C "$VM" symbolic-ref HEAD refs/heads/mine`)
		if on := gitIn(t, vm, "symbolic-ref", "HEAD"); err == nil || on != "refs/heads/mine" {
			t.Errorf("detached %v: %q, %v; HEAD is now %s", detached, out, err, on)
		}
		// The next one keeps it.
		if out, err := seedInto(t, host, vm); err != nil || !parseKept(out).head || gitIn(t, vm, "symbolic-ref", "HEAD") != "refs/heads/mine" {
			t.Errorf("detached %v, again: %q, %v", detached, out, err)
		}
	}
}

// A branch that the user has checked out, in the clone or in a worktree of
// it, or is rebasing in one, stays where it is when it moved on the host,
// and is named, so what they have there still matches it.
func TestSeedCheckedOutBranchStays(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"clone", "worktree", "rebase", "clone's rebase"} {
		t.Run(how, func(t *testing.T) {
			host, vm := cutRepo(t)
			gitIn(t, host, "branch", "dev")
			seedCut(t, host, vm)
			at := vm
			if how == "clone" || how == "clone's rebase" {
				gitIn(t, vm, "checkout", "-q", "dev")
			} else {
				at = vm + "-w"
				gitIn(t, vm, "worktree", "add", "-q", at, "dev")
			}
			switch how {
			case "rebase":
				gitIn(t, at, "checkout", "-q", "--detach")
				writeIn(t, vm, ".git/worktrees/"+filepath.Base(at)+"/rebase-merge/head-name", "refs/heads/dev\n")
			case "clone's rebase":
				gitIn(t, at, "checkout", "-q", "--detach")
				writeIn(t, vm, ".git/rebase-merge/head-name", "refs/heads/dev\n")
			}
			dev, before := gitIn(t, vm, "rev-parse", "dev"), gitIn(t, at, "status", "--porcelain")
			gitIn(t, host, "checkout", "-q", "dev")
			writeIn(t, host, "a", "dev two\n")
			gitIn(t, host, "commit", "-q", "-am", "dev two")
			gitIn(t, host, "checkout", "-q", "main")
			out, err := seedInto(t, host, vm)
			if k := parseKept(out); err != nil || !slices.Equal(k.refs, []string{"dev"}) {
				t.Errorf("%q, %v", out, err)
			}
			if now, after := gitIn(t, vm, "rev-parse", "dev"), gitIn(t, at, "status", "--porcelain"); now != dev || after != before {
				t.Errorf("dev is at %s, was %s; status from %q to %q", now, dev, before, after)
			}
		})
	}
}

// HEAD on a new branch with no commit that the user made stays there, its
// index too, one with a host branch's name as well; one that git init, or
// an older devvm's, put it on is the seed's.
func TestSeedOrphan(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"fresh", "dev"} {
		host, vm := cutRepo(t)
		seedCut(t, host, vm)
		gitIn(t, vm, "checkout", "-q", "--orphan", name)
		gitIn(t, host, "branch", "dev")
		before := gitIn(t, vm, "ls-files", "-s")
		out, err := seedInto(t, host, vm)
		k := parseKept(out)
		if on := gitIn(t, vm, "symbolic-ref", "HEAD"); err != nil || !k.head || on != "refs/heads/"+name || slices.Contains(k.refs, "dev") != (name == "dev") {
			t.Errorf("%q, %v; HEAD is %s", out, err, on)
		}
		if after := gitIn(t, vm, "ls-files", "-s"); after != before {
			t.Errorf("the index went from %q to %q", before, after)
		}
	}
	for _, noted := range []string{seedHead, ""} {
		host, vm := cutRepo(t)
		if _, err := initOne(t, initRepos, vm); err != nil {
			t.Fatal(err)
		}
		// Cut with its refs in and HEAD where git init put it.
		first := "refs/heads/first"
		if noted == "" {
			first = "refs/heads/master"
			if err := os.Remove(filepath.Join(vm, ".git", seedHead)); err != nil {
				t.Fatal(err)
			}
		} else {
			writeIn(t, vm, ".git/"+noted, first+"\n")
		}
		gitIn(t, vm, "symbolic-ref", "HEAD", first)
		if out, err := seedInto(t, host, vm); err != nil || parseKept(out).head || gitIn(t, vm, "status", "--porcelain", "--branch") != "## main" {
			t.Errorf("noted %q: %q, %v", noted, out, err)
		}
	}
}

// An orphan branch whose index a kill lost gets an empty one, not a
// commit's.
func TestSeedOrphanNoIndex(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	seedCut(t, host, vm)
	gitIn(t, vm, "checkout", "-q", "--orphan", "fresh")
	if err := os.Remove(filepath.Join(vm, ".git", "index")); err != nil {
		t.Fatal(err)
	}
	if out, err := seedInto(t, host, vm); err != nil || !parseKept(out).head || gitIn(t, vm, "ls-files") != "" {
		t.Errorf("%q, %v", out, err)
	}
}

// With HEAD still git init's, and a branch of the user's own where the
// host's HEAD is, HEAD stays, as the host's index isn't that branch's.
func TestSeedHeadsBranchTheirs(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	seedCut(t, host, vm)
	mine := gitIn(t, vm, "commit-tree", "-p", "main", "-m", "mine", "main^{tree}")
	gitIn(t, vm, "update-ref", "refs/heads/main", mine)
	gitIn(t, vm, "symbolic-ref", "HEAD", "refs/heads/first")
	writeIn(t, vm, ".git/"+seedHead, "refs/heads/first\n")
	out, err := seedInto(t, host, vm)
	k := parseKept(out)
	if on := gitIn(t, vm, "symbolic-ref", "HEAD"); err != nil || !k.head || !slices.Equal(k.refs, []string{"main"}) || on != "refs/heads/first" || gitIn(t, vm, "rev-parse", "main") != mine {
		t.Errorf("%q, %v; HEAD is %s", out, err, on)
	}
}

// History that the user fetched, shallow or whole, before any try got its
// pack in stays whole.
func TestSeedShallowBeforeFirst(t *testing.T) {
	t.Parallel()
	for _, depth := range []string{"1", "9"} {
		root := t.TempDir()
		full, host, vm := hostRepo(t, root), filepath.Join(root, "shallow"), filepath.Join(root, "vm")
		gitIn(t, full, "commit", "-q", "--allow-empty", "-m", "two")
		gitIn(t, root, "clone", "-q", "--depth", "1", "file://"+full, host)
		gitIn(t, full, "commit", "-q", "--allow-empty", "-m", "three")
		gitIn(t, full, "commit", "-q", "--allow-empty", "-m", "four")
		stagedSeed(t, host, vm)
		gitIn(t, vm, "fetch", "-q", "--depth", depth, "file://"+full, "main:refs/heads/mine")
		before := gitIn(t, vm, "rev-list", "--count", "mine")
		if out, err := seedInto(t, host, vm); err != nil {
			t.Fatalf("%q, %v", out, err)
		}
		if after := gitIn(t, vm, "rev-list", "--count", "mine"); after != before {
			t.Errorf("depth %s: mine had %s commits, now %s", depth, before, after)
		}
		gitIn(t, vm, "fsck", "--connectivity-only")
	}
}

// A submodule's commit that the user staged is theirs, though git is told
// to ignore the submodule.
func TestSeedStagedSubmoduleIgnored(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	one := gitIn(t, host, "rev-parse", "HEAD")
	gitIn(t, host, "update-index", "--add", "--cacheinfo", "160000,"+one+",sub")
	writeIn(t, host, ".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n\tignore = all\n")
	gitIn(t, host, "add", ".gitmodules")
	gitIn(t, host, "commit", "-q", "-m", "sub")
	seedCut(t, host, vm)
	gitIn(t, vm, "update-index", "--cacheinfo", "160000,"+gitIn(t, host, "rev-parse", "HEAD")+",sub")
	before := gitIn(t, vm, "ls-files", "-s")
	out, err := seedInto(t, host, vm)
	if after := gitIn(t, vm, "ls-files", "-s"); after != before || msg.IDOf(seedFailed("devvm-x", out)) != "clone_own_changes" {
		t.Errorf("%q, %v; from\n%s\nto\n%s", out, err, before, after)
	}
}

// What an earlier try staged, or an operation it copied, that the user
// unstaged or ended comes back with the next try, which says so; a killed
// try's says nothing.
func TestSeedNamesPutBack(t *testing.T) {
	t.Parallel()
	for how, undone := range map[string]bool{"unstaged": true, "aborted": true, "quit": true, "bisect": true, "killed": false} {
		t.Run(how, func(t *testing.T) {
			host, vm := cutRepo(t)
			gitIn(t, host, "checkout", "-q", "-b", "side")
			writeIn(t, host, "a", "side\n")
			gitIn(t, host, "commit", "-q", "-am", "side")
			gitIn(t, host, "checkout", "-q", "main")
			switch how {
			case "unstaged":
				writeIn(t, host, "a", "staged\n")
				gitIn(t, host, "add", "a")
			case "bisect": // With nothing staged.
				gitIn(t, host, "bisect", "start")
			default:
				gitIn(t, host, "merge", "-q", "--no-ff", "--no-commit", "side")
			}
			seedCut(t, host, vm)
			switch how {
			case "unstaged":
				gitIn(t, vm, "reset", "-q")
			case "aborted":
				gitIn(t, vm, "merge", "--abort")
			case "bisect":
				gitIn(t, vm, "bisect", "reset")
			case "quit":
				gitIn(t, vm, "merge", "--quit")
			case "killed":
				for _, f := range []string{"index", "MERGE_HEAD"} {
					if err := os.Remove(filepath.Join(vm, ".git", f)); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, err := seedInto(t, host, vm)
			if err != nil || parseKept(out).undone != undone || gitIn(t, vm, "ls-files", "-s") != gitIn(t, host, "ls-files", "-s") {
				t.Errorf("%q, %v", out, err)
			}
		})
	}
}

// With the try's lock on the index deleted by hand and something staged
// meanwhile, the try fails, and what's staged stays.
func TestSeedLockDeletedByHand(t *testing.T) {
	host, vm := cutRepo(t)
	seedCut(t, host, vm)
	out, err := applyDuring(t, host, vm, `rm "$VM/.git/index.lock"; echo mine > "$VM/a"; git -C "$VM" add a; echo later > "$VM/a"`)
	if got := gitIn(t, vm, "show", ":a"); err == nil || got != "mine" {
		t.Errorf("%q, %v; staged a is %q", out, err, got)
	}
}

// A branch of the VM's that git can't have beside one of the host's fails
// the try, naming both, with nothing changed, and renaming it is enough.
func TestSeedRefClash(t *testing.T) {
	t.Parallel()
	for theirs, ours := range map[string]string{"dev/x": "dev", "dev": "dev/x"} {
		host, vm := cutRepo(t)
		seedCut(t, host, vm)
		gitIn(t, vm, "branch", theirs)
		gitIn(t, host, "branch", ours)
		out, err := seedInto(t, host, vm)
		if err == nil || out != "clash refs/heads/"+ours+" refs/heads/"+theirs+"\n" || msg.IDOf(seedFailed("devvm-x", out)) != "clone_ref_clash" {
			t.Errorf("%q, %v", out, err)
		}
		gitIn(t, vm, "branch", "-m", theirs, "mine")
		if out, err := seedInto(t, host, vm); err != nil || gitIn(t, vm, "rev-parse", "mine") != gitIn(t, vm, "rev-parse", ours) {
			t.Errorf("renamed: %q, %v", out, err)
		}
	}
}

// seedCutAt runs a try from host into vm that is cut just before the first
// line that starts with at.
func seedCutAt(t *testing.T, host, vm, at string) {
	t.Helper()
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	if strings.Count(seedApply, "\n"+at) != 1 {
		t.Fatalf("%q isn't there once", at)
	}
	cut := strings.Replace(seedApply, "\n"+at, "\nexit 1\n"+at, 1)
	if out, err := runSeedScript(t, cut, bytes.NewReader(pack), vm, "1"); err == nil {
		t.Fatalf("the try wasn't cut: %q", out)
	}
}

// A try cut around HEAD and the refs, with nothing touched in the VM, puts
// HEAD where the host has it the next time, though the host has a branch
// with the name of git init's, and has switched branches since. So does one
// that an older devvm cut with the refs in and HEAD still git init's.
func TestSeedCutAroundHead(t *testing.T) {
	t.Parallel()
	refsIn := `if [ -f "$s/symrefs" ]; then`
	for how, at := range map[string]string{
		"noted":                       "sync || exit 1\nat_head",
		"moving, switched":            `  printf '%s\n' "$to" > "$s/head"`,
		"HEAD set":                    `git -C "$d" update-ref --stdin < "$s/update"`,
		"HEAD set, switched":          `git -C "$d" update-ref --stdin < "$s/update"`,
		"refs in":                     refsIn,
		"detached":                    refsIn,
		"detached, attached":          refsIn,
		"detached, attached, no note": refsIn,
		"older":                       refsIn,
		"older, detached":             refsIn,
	} {
		t.Run(how, func(t *testing.T) {
			host, vm := cutRepo(t)
			gitIn(t, host, "branch", "master")
			if strings.Contains(how, "detached") {
				gitIn(t, host, "checkout", "-q", "--detach")
			}
			writeIn(t, host, "a", "uncommitted\n")
			seedCutAt(t, host, vm, at)
			switch {
			case strings.Contains(how, "older"):
				gitIn(t, vm, "symbolic-ref", "HEAD", "refs/heads/master")
				if err := os.Remove(filepath.Join(vm, ".git", seedHead)); err != nil {
					t.Fatal(err)
				}
			case strings.Contains(how, "attached"):
				if strings.Contains(how, "no note") {
					if err := os.Remove(filepath.Join(vm, ".git", seedHead)); err != nil {
						t.Fatal(err)
					}
				}
				gitIn(t, host, "checkout", "-q", "main")
			case strings.Contains(how, "switched"):
				gitIn(t, host, "checkout", "-q", "-b", "later")
			}
			out, err := seedInto(t, host, vm)
			on, _ := plainGit(t, vm, "symbolic-ref", "HEAD")
			want, _ := plainGit(t, host, "symbolic-ref", "HEAD")
			if a, sent := gitIn(t, vm, "hash-object", "a"), gitIn(t, host, "hash-object", "a"); err != nil || parseKept(out).head || on != want || a != sent {
				t.Errorf("%q, %v; HEAD is %q, not %q; a is %s, not %s", out, err, on, want, a, sent)
			}
		})
	}
}

// With HEAD still git init's, what the user staged there, and a branch of
// theirs where the host's HEAD is, git init's branch gets no commit of the
// host's under what's staged.
func TestSeedUnbornStaysUnborn(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, host, "clone", "-q", host, other)
	gitIn(t, other, "commit", "-q", "--allow-empty", "-m", "upstream")
	stagedSeed(t, host, vm)
	gitIn(t, host, "branch", strings.TrimPrefix(gitIn(t, vm, "symbolic-ref", "HEAD"), "refs/heads/"))
	gitIn(t, vm, "fetch", "-q", other, "main:main")
	writeIn(t, vm, "mine", "mine\n")
	gitIn(t, vm, "add", "mine")
	before := gitIn(t, vm, "status", "--porcelain", "--branch")
	out, err := seedInto(t, host, vm)
	if after := gitIn(t, vm, "status", "--porcelain", "--branch"); err != nil || after != before || len(parseKept(out).refs) != 2 {
		t.Errorf("%q, %v; from\n%s\nto\n%s", out, err, before, after)
	}
}

// A commit that the user makes on git init's branch while a try runs fails
// it, and HEAD stays there.
func TestSeedCommitMeanwhile(t *testing.T) {
	host, vm := cutRepo(t)
	stagedSeed(t, host, vm)
	on := gitIn(t, vm, "symbolic-ref", "HEAD")
	out, err := applyDuring(t, host, vm, `git -C "$VM" update-ref HEAD "$(git -C "$VM" commit-tree -m mine "$(git -C "$VM" hash-object -t tree -w --stdin < /dev/null)")"`)
	if now := gitIn(t, vm, "symbolic-ref", "HEAD"); err == nil || now != on || gitIn(t, vm, "log", "--format=%s") != "mine" {
		t.Errorf("%q, %v; HEAD is %s", out, err, now)
	}
}

// Nobody took back what a cut try never put there, so the next one says
// nothing; what the user did take back is said by the try that finishes,
// though the one that put it back was cut.
func TestSeedPutBackSaidOnce(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	gitIn(t, host, "checkout", "-q", "-b", "side")
	writeIn(t, host, "a", "side\n")
	gitIn(t, host, "commit", "-q", "-am", "side")
	gitIn(t, host, "checkout", "-q", "main")
	gitIn(t, host, "merge", "-q", "--no-ff", "--no-commit", "side")
	// The first cut before the operation's files, the third once it deleted
	// the second's.
	between := `  if [ -f "$s/tree.rec" ]`
	seedCutAt(t, host, vm, between)
	seedCut(t, host, vm)
	seedCutAt(t, host, vm, between)
	if out, err := seedInto(t, host, vm); err != nil || parseKept(out).undone {
		t.Errorf("%q, %v", out, err)
	}
	host, vm = cutRepo(t)
	writeIn(t, host, "a", "staged\n")
	gitIn(t, host, "add", "a")
	seedCutAt(t, host, vm, `if [ -f "$s/symrefs" ]; then`)
	gitIn(t, vm, "reset", "-q")
	if out, err := seedInto(t, host, vm); err != nil || parseKept(out).undone {
		t.Errorf("never staged: %q, %v", out, err)
	}

	host, vm = cutRepo(t)
	writeIn(t, host, "a", "staged\n")
	gitIn(t, host, "add", "a")
	seedCut(t, host, vm)
	gitIn(t, vm, "reset", "-q")
	seedCut(t, host, vm)
	if out, err := seedInto(t, host, vm); err != nil || !parseKept(out).undone {
		t.Errorf("cut again: %q, %v", out, err)
	}
}

// A try says nothing of what the user unstaged when the host committed it
// since, as nothing is put back.
func TestSeedNothingPutBack(t *testing.T) {
	t.Parallel()
	for _, again := range []bool{false, true} {
		host, vm := cutRepo(t)
		writeIn(t, host, "a", "staged\n")
		gitIn(t, host, "add", "a")
		seedCut(t, host, vm)
		gitIn(t, vm, "reset", "-q")
		if again {
			seedCut(t, host, vm)
		}
		gitIn(t, host, "commit", "-q", "-m", "staged")
		if again {
			// Nor does a later try, when the host has something else staged.
			seedCut(t, host, vm)
			writeIn(t, host, "b", "another\n")
			gitIn(t, host, "add", "b")
		}
		if out, err := seedInto(t, host, vm); err != nil || parseKept(out).undone {
			t.Errorf("cut again %v: %q, %v", again, out, err)
		}
	}
}

// Every file's removal, staged, is the user's too, though it leaves an
// index with no entries.
func TestSeedKeepsRemovedAll(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"rm", "-q", "-r", "."}, {"rm", "-q", "-r", "--cached", "."}} {
		host, vm := cutRepo(t)
		seedCut(t, host, vm)
		gitIn(t, vm, args...)
		before := gitIn(t, vm, "status", "--porcelain")
		out, err := seedInto(t, host, vm)
		if after := gitIn(t, vm, "status", "--porcelain"); after != before || msg.IDOf(seedFailed("devvm-x", out)) != "clone_own_changes" {
			t.Errorf("%v: %q, %v; from %q to %q", args, out, err, before, after)
		}
	}
}

// What the user staged is theirs, though a try before the last had the same
// staged.
func TestSeedStagedAsBefore(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"add", "a"}, {"rm", "-q", "-r", "--cached", "."}} {
		host, vm := cutRepo(t)
		writeIn(t, host, "a", "staged\n")
		gitIn(t, host, args...)
		seedCut(t, host, vm)
		gitIn(t, host, "reset", "-q", "--hard")
		seedCut(t, host, vm)
		writeIn(t, vm, "a", "staged\n")
		gitIn(t, vm, args...)
		before := gitIn(t, vm, "status", "--porcelain")
		out, err := seedInto(t, host, vm)
		if after := gitIn(t, vm, "status", "--porcelain"); after != before || msg.IDOf(seedFailed("devvm-x", out)) != "clone_own_changes" {
			t.Errorf("%v: %q, %v; from %q to %q", args, out, err, before, after)
		}
	}
}

// An operation that the user started is theirs, though a try before the
// last had copied one just like it. One that the host starts again is only
// put there, never back.
func TestSeedOperationAsBefore(t *testing.T) {
	t.Parallel()
	merge := []string{"merge", "-q", "-s", "ours", "--no-ff", "--no-commit", "side"}
	for _, op := range []struct {
		start, end []string
		file       string
	}{
		{[]string{"bisect", "start"}, []string{"bisect", "reset"}, "BISECT_START"},
		{merge, []string{"merge", "--abort"}, "MERGE_HEAD"},
	} {
		for _, again := range []bool{false, true} {
			host, vm := cutRepo(t)
			gitIn(t, host, "checkout", "-q", "-b", "side")
			gitIn(t, host, "commit", "-q", "--allow-empty", "-m", "side")
			gitIn(t, host, "checkout", "-q", "main")
			gitIn(t, host, op.start...)
			seedCut(t, host, vm)
			gitIn(t, host, op.end...)
			seedCut(t, host, vm)
			if again {
				gitIn(t, host, op.start...)
				if out, err := seedInto(t, host, vm); err != nil || parseKept(out).undone {
					t.Errorf("%v on the host again: %q, %v", op.start, out, err)
				}
				continue
			}
			gitIn(t, vm, op.start...)
			out, err := seedInto(t, host, vm)
			if !exists(filepath.Join(vm, ".git", op.file)) || msg.IDOf(seedFailed("devvm-x", out)) != "clone_own_changes" {
				t.Errorf("%v: %q, %v", op.start, out, err)
			}
		}
	}
}

// A try that can't note its index, on a full disk, fails before it puts the
// index in, which the next one would take for the user's.
func TestSeedNoteUnwritten(t *testing.T) {
	if !exists("/dev/full") {
		skiptest.Skip(t, skiptest.HostLacks("dev-full"), "it writes to /dev/full, as on a full disk")
	}
	host, vm := cutRepo(t)
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	note := `"$(index_hash "$s/index")"`
	full := strings.Replace(seedApply, note, note+" > /dev/full", 1)
	if out, err := runSeedScript(t, full, bytes.NewReader(pack), vm, "1"); full == seedApply || err == nil || exists(filepath.Join(vm, ".git", "index")) {
		t.Errorf("%q, %v", out, err)
	}
}

// The index in the VM stays devvm's though the next try, which noted its
// own, was cut before that went in.
func TestSeedIndexNotedNotIn(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	stage := func(body string) {
		writeIn(t, host, "a", body)
		gitIn(t, host, "add", "a")
	}
	stage("one staged\n")
	seedCut(t, host, vm)
	stage("two staged\n")
	seedCutAt(t, host, vm, `if [ -f "$s/symrefs" ]; then`)
	stage("three staged\n")
	if out, err := seedInto(t, host, vm); err != nil || gitIn(t, vm, "ls-files", "-s") != gitIn(t, host, "ls-files", "-s") {
		t.Errorf("%q, %v", out, err)
	}
}

// HEAD that the user detached stays, with no index yet, as git switch
// writes none, at a commit where an earlier try had it detached.
func TestSeedDetachedByUser(t *testing.T) {
	t.Parallel()
	refsIn := `if [ -f "$s/symrefs" ]; then`
	host, vm := cutRepo(t)
	gitIn(t, host, "checkout", "-q", "--detach")
	seedCutAt(t, host, vm, refsIn)
	gitIn(t, host, "checkout", "-q", "main")
	seedCutAt(t, host, vm, refsIn)
	if on := gitIn(t, vm, "symbolic-ref", "HEAD"); on != "refs/heads/main" {
		t.Fatalf("HEAD is on %s", on)
	}
	gitIn(t, vm, "switch", "-q", "--detach")
	out, err := seedInto(t, host, vm)
	if on, _ := plainGit(t, vm, "symbolic-ref", "-q", "HEAD"); err != nil || !parseKept(out).head || on != "" {
		t.Errorf("%q, %v; HEAD is on %q", out, err, on)
	}
}

// HEAD never goes on a branch that a worktree of the user's has checked
// out.
func TestSeedHeadsBranchInWorktree(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	gitIn(t, host, "branch", "dev")
	seedCutAt(t, host, vm, `if [ -f "$s/symrefs" ]; then`)
	gitIn(t, vm, "worktree", "add", "-q", vm+"-w", "dev")
	gitIn(t, host, "checkout", "-q", "dev")
	out, err := seedInto(t, host, vm)
	if on := gitIn(t, vm, "symbolic-ref", "HEAD"); err != nil || !parseKept(out).head || on != "refs/heads/main" || gitIn(t, vm, "status", "--porcelain") != "" {
		t.Errorf("%q, %v; HEAD is %s", out, err, on)
	}
}

// The user's flags on files in the index fail the try with a message of
// their own, and what it says to run is enough.
func TestSeedKeepsFlags(t *testing.T) {
	t.Parallel()
	for _, how := range [][2][]string{
		{{"update-index", "--assume-unchanged", "a"}, {"update-index", "--no-assume-unchanged", "a"}},
		{{"update-index", "--skip-worktree", "a"}, {"update-index", "--no-skip-worktree", "a"}},
		{{"sparse-checkout", "set", "e"}, {"sparse-checkout", "disable"}},
	} {
		host, vm := cutRepo(t)
		writeIn(t, host, "d/f", "f\n")
		gitIn(t, host, "add", ".")
		gitIn(t, host, "commit", "-q", "-m", "d")
		seedCut(t, host, vm)
		gitIn(t, vm, how[0]...)
		before := gitIn(t, vm, "ls-files", "-v")
		out, err := seedInto(t, host, vm)
		if err == nil || msg.IDOf(seedFailed("devvm-x", out)) != "clone_own_flags" || gitIn(t, vm, "ls-files", "-v") != before {
			t.Errorf("%v: %q, %v", how[0], out, err)
		}
		gitIn(t, vm, how[1]...)
		if out, err := seedInto(t, host, vm); err != nil || gitIn(t, vm, "status", "--porcelain") != "" {
			t.Errorf("%v: %q, %v", how[1], out, err)
		}
	}
}

// A branch that a rebase --update-refs of the user's will set stays.
func TestSeedUpdateRefsStay(t *testing.T) {
	host, vm := cutRepo(t)
	gitIn(t, host, "checkout", "-q", "-b", "dev")
	writeIn(t, host, "c", "c\n")
	gitIn(t, host, "add", "c")
	gitIn(t, host, "commit", "-q", "-m", "dev one")
	gitIn(t, host, "checkout", "-q", "main")
	seedCut(t, host, vm)
	gitIn(t, vm, "checkout", "-q", "-b", "base")
	gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", "base")
	for _, at := range []string{vm, vm + "-w"} {
		feature := "feature" + filepath.Base(at)
		if at == vm {
			gitIn(t, vm, "checkout", "-q", "-b", feature, "dev")
		} else {
			gitIn(t, vm, "worktree", "add", "-q", "-b", feature, at, "dev")
		}
		writeIn(t, at, "e", "e\n")
		gitIn(t, at, "add", "e")
		gitIn(t, at, "commit", "-q", "-m", "feature")
		t.Setenv("GIT_SEQUENCE_EDITOR", "echo break >>")
		gitIn(t, at, "rebase", "-q", "-i", "--update-refs", "base")
		gitIn(t, host, "checkout", "-q", "dev")
		gitIn(t, host, "commit", "-q", "--allow-empty", "-m", "dev more")
		gitIn(t, host, "checkout", "-q", "main")
		was := gitIn(t, vm, "rev-parse", "dev")
		seedCut(t, host, vm)
		if now := gitIn(t, vm, "rev-parse", "dev"); now != was {
			t.Errorf("%s: dev went from %s to %s", at, was, now)
		}
		gitIn(t, at, "rebase", "--abort")
	}
}

// The user's own word on what pushes the repo takes stays.
func TestInitReposKeepsReceive(t *testing.T) {
	t.Parallel()
	host, vm := cutRepo(t)
	seedCut(t, host, vm)
	gitIn(t, vm, "config", "receive.denyCurrentBranch", "refuse")
	gitIn(t, vm, "config", "--unset", "receive.shallowUpdate")
	out, err := seedInto(t, host, vm)
	if deny, shallow := gitIn(t, vm, "config", "receive.denyCurrentBranch"), gitIn(t, vm, "config", "receive.shallowUpdate"); err != nil || deny != "refuse" || shallow != "true" {
		t.Errorf("%q, %v: now %s and %s", out, err, deny, shallow)
	}
}
