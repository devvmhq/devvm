package gitrepo

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/safefile"
)

// Identity is what a VM's git identity takes of the repo that the project folder, fenced by
// fence, is in, as devvm reads it itself, so git opens none of its files and devvm looks up no
// path the VM wrote outside the folder: the values of keys in the repo's own config, and with
// extensions.worktreeConfig its worktree's config.worktree's over them, never an included
// file's, by key, those set, and whether devvm read the repo's config; and what your includes'
// conditions look at (hostgit.Where), nil when no folder from the project folder up has a .git.
//
// The repo is the first folder from the project folder up with anything named .git (top),
// whatever it holds. Its git dir is top's .git as git names it, and that resolved when devvm
// can follow it: a folder, a link, or a .git file's gitdir: line, followed only while it stays
// in the project folder (safefile.Fenced), as is a commondir. Every file is read through no
// link, only when it's a regular file of at most configMax. A git dir, a common dir or a config
// devvm doesn't follow or can't read gives no value of the repo's, and leaves what the
// conditions would match unknown (Where's GitDirUnknown and WorktreeUnknown). devvm reads no
// HEAD, ref or remote, and doesn't check that git would take the folder for a repo.
func Identity(ctx context.Context, fence *safefile.Fenced, project string, keys ...string) (values map[string]string, read bool, where *hostgit.Where) {
	values = map[string]string{}
	top := ""
	for at := filepath.Clean(project); ; at = filepath.Dir(at) {
		if _, err := fence.Lstat(filepath.Join(at, ".git")); err == nil {
			top = at
			break
		}
		if at == filepath.Dir(at) {
			return values, false, nil
		}
	}
	g := openGitDir(fence, top)
	defer g.close()
	w := &hostgit.Where{Top: top, GitDirs: []string{g.named}, GitDirUnknown: g.real == "", WorktreeUnknown: true}
	if g.real != "" && g.real != g.named {
		w.GitDirs = append(w.GitDirs, g.real)
	}
	if g.common == nil {
		return values, false, w
	}
	cfg, err := configIn(ctx, g.common, "config")
	if err != nil {
		return values, false, w
	}
	scopes := [][]hostgit.Entry{cfg}
	if on, _, _ := hostgit.BoolOf(cfg, "extensions.worktreeConfig"); on {
		if wt, err := configIn(ctx, g.git, "config.worktree"); err == nil {
			scopes = append(scopes, wt)
		}
	}
	for _, k := range keys {
		for _, s := range scopes {
			if v, ok := hostgit.Last(s, k); ok {
				values[k] = v
			}
		}
	}
	w.Worktree, w.WorktreeUnknown = worktreeOf(top, cfg, g.linked)
	return values, true, w
}

// worktreeOf is the repo's working tree, for a worktree: condition, and whether devvm can't
// tell it, given its config's settings: top for a linked worktree, as git reads no core.bare or
// core.worktree of the common dir's config for one; none for a bare repo; unknown for a
// core.worktree, a path the VM wrote that devvm doesn't follow, or a core.bare that isn't a
// boolean; else top.
func worktreeOf(top string, cfg []hostgit.Entry, linked bool) (string, bool) {
	if linked {
		return top, false
	}
	if _, set := hostgit.Last(cfg, "core.worktree"); set {
		return "", true
	}
	bare, _, ok := hostgit.BoolOf(cfg, "core.bare")
	switch {
	case !ok:
		return "", true
	case bare:
		return "", false
	}
	return top, false
}

// gitDir is the git dir of the repo whose .git is in top, as Identity finds it: named as git
// names it, real resolved, "" when devvm couldn't follow it; git and common its folder and its
// common dir's, opened, nil when devvm couldn't, and linked whether a commondir names the
// common dir.
type gitDir struct {
	named, real string
	git, common *safefile.Root
	linked      bool
}

func (g gitDir) close() {
	if g.common != nil && g.common != g.git {
		_ = g.common.Close()
	}
	if g.git != nil {
		_ = g.git.Close()
	}
}

// openGitDir finds and opens the git dir of the repo whose .git is in top (gitDir). top's .git
// is a folder, opened from its parent's descriptor, through no link (safefile.Fenced.OpenDir);
// a link, followed only within the fenced folder; or a
// .git file, whose gitdir: line, relative to top, is followed only within it. Anything else,
// such as a FIFO, has no git dir devvm opens.
func openGitDir(fence *safefile.Fenced, top string) gitDir {
	named := filepath.Join(top, ".git")
	g := gitDir{named: named}
	fi, err := fence.Lstat(named)
	if err != nil {
		return g
	}
	target := ""
	switch {
	case fi.IsDir():
		g.real = named
		if g.git, err = fence.OpenDir(named); err != nil {
			g.git = nil
		}
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err = fence.Readlink(named)
	case fi.Mode().IsRegular():
		target, err = gitdirLine(fence, named)
	default:
		return g
	}
	if err != nil {
		return g
	}
	if target != "" {
		g.real, g.git = followed(fence, top, target)
		if fi.Mode().IsRegular() && g.real != "" {
			g.named = g.real // git names a .git file's git dir by its real path
		}
	}
	if g.git == nil {
		return g
	}
	g.common, g.linked = commonDir(fence, g.real, g.git)
	return g
}

// pathFileMax is the most of a .git file or a commondir devvm reads: a path the system takes
// (safefile.PathMax), its "gitdir: " and its line ending.
const pathFileMax = safefile.PathMax + 16

// gitdirLine is the git dir a .git file names, as git reads it: the file, its line endings off
// its end, starting with "gitdir: ".
func gitdirLine(fence *safefile.Fenced, file string) (string, error) {
	data, _, err := fence.Read(file, false, pathFileMax)
	if err != nil {
		return "", err
	}
	t, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok || t == "" {
		return "", fs.ErrInvalid
	}
	return t, nil
}

// followed is the folder that target, a path a file or a link in from names, relative to from
// unless it's absolute, resolves to, and that folder opened: only while it stays in the fenced
// folder, from its descriptor, so a target outside it is never looked up ("" and nil). A
// relative target isn't cleaned first, so a .. after a link goes where the system takes it.
func followed(fence *safefile.Fenced, from, target string) (string, *safefile.Root) {
	if !filepath.IsAbs(target) {
		target = from + string(filepath.Separator) + target
	}
	resolved, err := fence.Resolve(target, true)
	if err != nil {
		return "", nil
	}
	root, err := fence.OpenDir(resolved)
	if err != nil {
		return "", nil
	}
	return resolved, root
}

// commonDir is the common dir of the git dir git, at gitDir, opened: the folder its commondir
// names, relative to it, followed as followed follows one, and true; else git itself. nil when
// the commondir isn't a regular file, is empty, or names a folder devvm doesn't follow.
func commonDir(fence *safefile.Fenced, gitDir string, git *safefile.Root) (*safefile.Root, bool) {
	data, err := git.Read("commondir", pathFileMax, safefile.Opts{})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return git, false
	case err != nil:
		return nil, true
	}
	t := strings.TrimRight(string(data), "\r\n")
	if t == "" {
		return nil, true
	}
	_, root := followed(fence, gitDir, t)
	return root, true
}

// configIn is the settings of the config file name in dir, read through no link, only a
// regular file of at most configMax, and parsed by git from its standard input: none when
// there's no file.
func configIn(ctx context.Context, dir *safefile.Root, name string) ([]hostgit.Entry, error) {
	data, err := dir.Read(name, configMax, safefile.Opts{})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return hostgit.ConfigEntries(ctx, data)
}
