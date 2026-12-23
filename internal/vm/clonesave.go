package vm

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/gitrepo"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/msg"
)

// Saving what only a --clone VM has into local branches of the repo on
// this machine, saved/<remote>/<name>, for rm, clone off and devvm clone
// fetch alike. A VM's stash entry is saved without its untracked files:
// git stash apply writes them, ignored ones too, such as a virtualenv's
// sitecustomize.py that Python runs on its own, and git stash show
// doesn't list them, so the VM could plant files on this machine that no
// one looked at. The entry is made again here from its tree and its first
// two parents (stashWithout), and its untracked files go to a branch of
// their own, named, to look at before using (sayUntracked). git does all
// of it in the repo's mirror, and each step lands in the repo (mirrored).

// errStashShape is stashWithout's error for a stash entry that isn't
// what git stash makes.
var errStashShape = errors.New("the VM's stash entry isn't one git stash makes")

// hasCommit is whether the repo g reads has the commit sha.
func hasCommit(ctx context.Context, g repoGit, sha string) bool {
	_, err := gitOut(ctx, g, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// fetchSaved fetches refs, which savedNames named, from the clone of h's
// repo in t's VM into local branches under prefix, as step, failing with
// fail: its branches and detached HEAD at once, by refspec, then each
// stash entry alone, by its commit, saved by saveStash. One that fails is
// named (clone_stash_fetch_failed) and left in the VM, or, strict, as for
// a VM about to go, fails the fetch with fail. It returns the branches it
// saved.
func (e clones) fetchSaved(ctx context.Context, t *target, h *mirrored, prefix string, refs []fetchRef, strict bool, step, fail msg.M) ([]string, error) {
	var saved, refspecs []string
	for _, r := range refs {
		if !r.stash {
			saved = append(saved, prefix+"/"+r.name)
			refspecs = append(refspecs, r.src+":refs/heads/"+prefix+"/"+r.name)
		}
	}
	if len(refspecs) > 0 {
		if err := e.fetchInto(ctx, t, h, strict, step, fail, refspecs...); err != nil {
			return nil, err
		}
	}
	for _, r := range refs {
		if !r.stash {
			continue
		}
		branch := prefix + "/" + r.name
		err := e.fetchInto(ctx, t, h, strict, step, fail, r.src)
		if err == nil {
			err = e.saveStash(ctx, h, r.src, branch)
		}
		if ctx.Err() != nil {
			return saved, ctx.Err()
		}
		if err != nil {
			e.Warn(msg.CloneStashFetchFailed(r.name))
			if strict {
				return saved, fail
			}
			continue
		}
		saved = append(saved, branch)
	}
	return saved, nil
}

// saveStash saves the stash entry sha, fetched, as the new local branch
// branch of h's repo: as it is when it has no untracked files, else made
// again without them (stashWithout), which go to branch-untracked, named
// (sayUntracked). The commits land in the repo first, then devvm makes the
// branches there, never over one that exists (gitrepo.Repo.UpdateRefs).
func (e clones) saveStash(ctx context.Context, h *mirrored, sha, branch string) error {
	untracked, err := gitOut(ctx, h, "rev-parse", "-q", "--verify", sha+"^3")
	if err != nil || !objectName.MatchString(untracked) {
		if err := h.land(ctx); err != nil {
			return err
		}
		return h.repo.UpdateRefs([]gitrepo.RefUpdate{{Name: "refs/heads/" + branch, New: sha}})
	}
	without, err := stashWithout(ctx, h, sha)
	if err != nil {
		return err
	}
	if err := h.land(ctx); err != nil {
		return err
	}
	err = h.repo.UpdateRefs([]gitrepo.RefUpdate{
		{Name: "refs/heads/" + branch, New: without},
		{Name: "refs/heads/" + branch + "-untracked", New: untracked},
	})
	if err != nil {
		return err
	}
	e.sayUntracked(ctx, h, branch, branch+"-untracked", untracked)
	return nil
}

// stashWithout is the stash entry sha made again without its untracked
// files: a commit of its tree, its first parent (the commit it was made
// on) and its second (the index), with its own message, author and
// committer, so the same entry is always the same commit.
func stashWithout(ctx context.Context, g repoGit, sha string) (string, error) {
	// sha is an object name (objectName), never an option.
	parents, err := gitOut(ctx, g, "rev-parse", sha+"^1", sha+"^2")
	if err != nil {
		return "", err
	}
	p := strings.Fields(parents)
	who, err := gitOut(ctx, g, "log", "-1", "--format=%an%x00%ae%x00%ad%x00%cn%x00%ce%x00%cd", "--date=raw", sha)
	if err != nil {
		return "", err
	}
	id := strings.Split(who, "\x00")
	message, err := g.command(ctx, "log", "-1", "--format=%B", sha).Output()
	if err != nil || len(p) != 2 || len(id) != 6 {
		return "", errStashShape
	}
	cmd := g.command(ctx, "commit-tree", sha+"^{tree}", "-p", p[0], "-p", p[1])
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+id[0], "GIT_AUTHOR_EMAIL="+id[1], "GIT_AUTHOR_DATE="+id[2],
		"GIT_COMMITTER_NAME="+id[3], "GIT_COMMITTER_EMAIL="+id[4], "GIT_COMMITTER_DATE="+id[5])
	cmd.Stdin = bytes.NewReader(message)
	out, err := cmd.Output()
	c := strings.TrimSpace(string(out))
	if err != nil || !objectName.MatchString(c) {
		return "", errStashShape
	}
	return c, nil
}

// sayUntracked names the untracked files of the stash entry saved as
// branch, kept apart in the branch untracked, at the commit sha, and
// those of them git on this machine ignores: as the repo's working tree,
// its info/exclude (the mirror's copy) and the excludes file you set
// (excludesFile) say, read in h's mirror.
func (e clones) sayUntracked(ctx context.Context, h *mirrored, branch, untracked, sha string) {
	out, _ := h.command(ctx, "ls-tree", "-r", "-z", "--name-only", sha).Output()
	paths := nulPaths(out)
	e.Warn(msg.CloneStashUntracked(branch, len(paths), shown(paths), untracked))
	if len(out) == 0 {
		return
	}
	args := []string{"--work-tree=" + h.dir}
	if f := excludesFile(ctx, e.Dirs.Home, e.Getenv, h); f != "" {
		args = append(args, "-c", "core.excludesFile="+f)
	}
	cmd := h.command(ctx, append(args, "check-ignore", "--no-index", "--stdin", "-z")...)
	cmd.Stdin = bytes.NewReader(out)
	ignoredOut, _ := cmd.Output() // exits 1 when it ignores none
	if ignored := nulPaths(ignoredOut); len(ignored) > 0 {
		e.Warn(msg.CloneStashUntrackedIgnored(len(ignored), shown(ignored), untracked))
	}
}

// excludesFile is the excludes file git reads for h's repo, ~/ as home,
// your home folder: the repo's own core.excludesFile, else your global or
// system one (hostgit.UserConfig), else git's own,
// $XDG_CONFIG_HOME/git/ignore (~/.config/git/ignore without it, getenv
// giving the environment), which host git, whose HOME holds nothing,
// wouldn't find itself.
func excludesFile(ctx context.Context, home string, getenv func(string) string, h *mirrored) string {
	v := ""
	if cfg, err := h.repo.Config(); err == nil {
		out, _ := hostgit.ConfigOf(ctx, cfg, "--get", "core.excludesFile")
		v = strings.TrimSpace(string(out))
	}
	if v == "" {
		v, _ = hostgit.UserConfig(ctx, "core.excludesFile")
	}
	if v == "" {
		xdg := getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(xdg) {
			xdg = filepath.Join(home, ".config")
		}
		return filepath.Join(xdg, "git", "ignore")
	}
	if v == "~" || strings.HasPrefix(v, "~/") {
		return home + v[1:]
	}
	return v
}

// nulPaths are the paths in b, each ending in a NUL.
func nulPaths(b []byte) []string {
	var out []string
	for p := range strings.SplitSeq(string(b), "\x00") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
