package vm

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/gitprotect"
	"github.com/devvmhq/devvm/internal/gitrepo"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/msg"
)

// A repo on this machine that a --clone VM's work comes back into is one
// a VM can write: another VM may mount it, or a parent folder, and a VM
// of another Lima home isn't seen. So git reads it, and adds to it, only
// through its mirror (gitrepo.Mirror): devvm clone fetch, and rm's and
// devvm clone off's fetches of what the VM has, each open the repo
// (openFetch), run git in the mirror (mirrored), and land each step
// (land), devvm writing the objects and refs git added. The repo's
// remotes are devvm's to read and write too (remoteURL, addRemote), and
// what only reads the repo runs host git there, hardened (atRepo).

// repoGit is where host git runs for a repo on this machine: in the repo
// itself, for what only reads it (atRepo), or in its mirror, for what
// fetches into it (mirrored).
type repoGit interface {
	// command is host git with args there, hardened, with a read's limit.
	command(ctx context.Context, args ...string) *exec.Cmd
	// transfer is host git with args there, for one that streams.
	transfer(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress)
	// at is the repo's top folder.
	at() string
}

// atRepo is host git in the repo at a folder: for what only reads it.
type atRepo string

func (d atRepo) command(ctx context.Context, args ...string) *exec.Cmd {
	return hostgit.Command(ctx, append([]string{"-C", string(d)}, args...)...)
}

func (d atRepo) transfer(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
	return hostgit.Transfer(ctx, append([]string{"-C", string(d)}, args...)...)
}

func (d atRepo) at() string { return string(d) }

// The copy into a --clone VM (the seed) reads the repo too, its index and
// working tree included. Its git that reads the index or the working tree,
// where a filter could run, runs in the repo's mirror alone (seedTree's,
// with the folder as its working tree), so a VM that rewrites the repo's
// config meanwhile can't slip a filter or a hook between devvm's look at
// the config and git's own read (hostgit's repoOff), as that git reads no
// config of the repo's at all. What reads the objects it sends, their
// sizes and its LFS pointers runs in the mirror too (seedGit), so a link a
// VM swapped into .git after the copy's checks can't lead git to another
// repo's objects. The rest runs in the repo, with hostgit's hardened
// commands, none of which runs a filter or a hook: the checks before a
// copy, the repo's settings, remotes, branches' upstreams and object
// format, its HEAD and the refs it sends (seedTips), its pseudo-refs, a
// rebase's and bisect's refs, the stash's reflog, whether its untracked
// files are ignored (check-ignore --no-index) and a submodule's gitlinks
// (ls-files -s).

type seedMirrorsKey struct{}

// withSeedMirror is ctx with h the mirror the seed's git runs in for h's
// repo (seedGit).
func withSeedMirror(ctx context.Context, h *mirrored) context.Context {
	was, _ := ctx.Value(seedMirrorsKey{}).(map[string]*mirrored)
	m := make(map[string]*mirrored, len(was)+1)
	maps.Copy(m, was)
	m[h.dir] = h
	return context.WithValue(ctx, seedMirrorsKey{}, m)
}

// seedGit is where the seed's git runs for the repo at dir: the mirror
// ctx has for it (withSeedMirror), with dir as its working tree
// (inTree), else the repo itself (atRepo), for the checks before a copy.
func seedGit(ctx context.Context, dir string) repoGit {
	if m, _ := ctx.Value(seedMirrorsKey{}).(map[string]*mirrored); m[dir] != nil {
		return inTree{m[dir]}
	}
	return atRepo(dir)
}

// inTree is git in a repo's mirror with the repo's folder as its working
// tree, for what reads the index (GIT_INDEX_FILE, the seed's copy) or the
// working tree.
type inTree struct{ h *mirrored }

func (g inTree) command(ctx context.Context, args ...string) *exec.Cmd {
	return g.h.command(ctx, append([]string{"--work-tree=" + g.h.dir}, args...)...)
}

func (g inTree) transfer(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
	return g.h.transfer(ctx, append([]string{"--work-tree=" + g.h.dir}, args...)...)
}

func (g inTree) at() string { return g.h.dir }

// openSeed opens the repo at dir's mirror for its seed (openFetch) and
// returns it and ctx with it (withSeedMirror). Its caller closes it.
func (e seeder) openSeed(ctx context.Context, dir string) (context.Context, *mirrored, error) {
	h, err := e.openFetch(ctx, dir)
	if err != nil {
		return ctx, nil, err
	}
	return withSeedMirror(ctx, h), h, nil
}

// gitPathOf is where git keeps name for the repo whose git dir and common
// dir are gitDir and common (git rev-parse --git-path), found by devvm,
// so git reads none of the repo's files: info/ but its sparse-checkout
// is in the common dir, and the rest the seed reads, an operation's files
// and the index, is each worktree's own, in its git dir.
func gitPathOf(gitDir, common, name string) string {
	if strings.HasPrefix(name, "info/") && name != "info/sparse-checkout" {
		return filepath.Join(common, filepath.FromSlash(name))
	}
	return filepath.Join(gitDir, filepath.FromSlash(name))
}

// gitOut runs git with args in g and returns its output, trimmed.
func gitOut(ctx context.Context, g repoGit, args ...string) (string, error) {
	out, err := g.command(ctx, args...).Output()
	return strings.TrimSpace(string(out)), err
}

// mirrored is a repo on this machine opened for a fetch: by devvm
// (gitrepo.Repo) and its mirror, where its git runs.
type mirrored struct {
	dir    string
	repo   *gitrepo.Repo
	mirror *gitrepo.Mirror
	done   func()
}

func (h *mirrored) command(ctx context.Context, args ...string) *exec.Cmd {
	return h.mirror.Command(ctx, args...)
}

func (h *mirrored) transfer(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
	return h.mirror.Transfer(ctx, args...)
}

func (h *mirrored) at() string { return h.dir }

// land brings what git added to the mirror into the repo
// (gitrepo.Mirror.Apply).
func (h *mirrored) land(ctx context.Context) error { return h.mirror.Apply(ctx) }

// close deletes the mirror and closes the repo.
func (h *mirrored) close() {
	_ = h.mirror.Close()
	_ = h.repo.Close()
	h.done()
}

// openFetch opens the repo at dir, its top folder, for a fetch: its own
// git dir and common dir (gitprotect.OwnRepo), opened through no link
// (gitrepo.OpenRepo), and its mirror, in devvm's data folder
// (paths.Dirs.GitMirrors), which a cleanup deletes if the command ends
// first. Its caller closes it.
func (e clones) openFetch(ctx context.Context, dir string) (*mirrored, error) {
	repo, err := openRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	m, err := gitrepo.NewMirror(ctx, repo, e.Dirs.GitMirrors())
	if err != nil {
		_ = repo.Close()
		return nil, repoErr(err)
	}
	done := e.AddCleanup(func(context.Context) { _ = m.Close() })
	return &mirrored{dir: dir, repo: repo, mirror: m, done: done}, nil
}

// openRepo opens the repo at dir, its top folder, by its own git dir and
// common dir (gitprotect.OwnRepo), for devvm's own reads and writes
// (gitrepo.OpenRepo). Its caller closes it.
func openRepo(ctx context.Context, dir string) (*gitrepo.Repo, error) {
	gitDir, common, err := gitprotect.OwnRepo(dir)
	if err != nil {
		return nil, err
	}
	r, err := gitrepo.OpenRepo(ctx, gitDir, common)
	return r, repoErr(err)
}

// repoErr is err, a gitrepo.Repo's, as the message naming the file devvm
// can't read or write as the repo's own: a reftable (clone_reftable),
// alternates (clone_alternates), or a file that isn't a regular one of
// the repo's (clone_git_not_file).
func repoErr(err error) error {
	fe, ok := errors.AsType[*gitrepo.FileError](err)
	switch {
	case !ok:
		return err
	case errors.Is(err, gitrepo.ErrReftable):
		return msg.CloneReftable(fe.Path)
	case errors.Is(err, gitrepo.ErrAlternates):
		return msg.CloneAlternates(fe.Path)
	}
	return msg.CloneGitNotFile(fe.Path)
}

// remoteURL returns the URL of the remote name of the repo at dir, its
// first, as the repo's own config has it, resolved as git resolves it
// (hostgit.ResolvedURLs: url.*.insteadOf applied, as git remote get-url
// does), if it has one.
func remoteURL(ctx context.Context, dir, name string) (string, bool) {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return "", false
	}
	defer func() { _ = r.Close() }()
	urls, err := r.RemoteURLs(ctx, name)
	if err != nil || len(urls) == 0 {
		return "", false
	}
	cfg, err := r.Config()
	if err != nil {
		return "", false
	}
	return hostgit.ResolvedURLs(ctx, cfg, urls[:1])[0], true
}

// addRemote adds the remote name with url to the repo at dir's config,
// devvm writing it (gitrepo.Repo.AddRemote).
func addRemote(ctx context.Context, dir, name, url string) error {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	return r.AddRemote(ctx, name, url)
}

// configFileMax is the most of a git config file a VM can write that
// devvm reads itself.
const configFileMax = 16 << 20

// repoRefs are the repo at dir's refs, as devvm reads them
// (gitrepo.Repo.Refs).
func repoRefs(ctx context.Context, dir string) (gitrepo.Refs, error) {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return gitrepo.Refs{}, err
	}
	defer func() { _ = r.Close() }()
	return r.Refs()
}

// repoConfig is the repo at dir's own config file, as devvm reads it
// (gitrepo.Repo.Config), to read with hostgit.ConfigOf.
func repoConfig(ctx context.Context, dir string) ([]byte, error) {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return r.Config()
}
