package pinned

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/capped"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/gitrepo"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// Repo is a git repository at a commit that a script of devvm's own pins,
// such as omb.sh's oh-my-bash: the cache keeps it as COMMIT.bundle, the
// bundle of that commit and its history, which devvm makes on this
// machine (Cache.Bundle) and never takes from a build, as a pack is
// what host git would have to parse to check one.
type Repo struct {
	// URL is the repository's https address.
	URL string
	// Commit is the pinned commit's ID.
	Commit string
}

// Name is r's file in the cache.
func (r Repo) Name() string { return r.Commit + bundleExt }

// repoLine is a script's line that names a repository, NAME_repo=URL,
// with NAME and URL; RepoOf looks for NAME_commit=COMMIT beside it.
var repoLine = regexp.MustCompile(`(?m)^([a-z][a-z0-9_]*)_repo=(https://[!-~]+)$`)

// RepoOf is the repository that script pins, a script of devvm's own: a
// line NAME_repo=URL, an https address, and a line NAME_commit=COMMIT,
// COMMIT a commit's ID. ok is false for a script without both.
func RepoOf(script []byte) (r Repo, ok bool) {
	m := repoLine.FindSubmatch(script)
	if m == nil {
		return Repo{}, false
	}
	commit := regexp.MustCompile(`(?m)^` + string(m[1]) + `_commit=([0-9a-f]{40})$`).FindSubmatch(script)
	if commit == nil {
		return Repo{}, false
	}
	return Repo{URL: string(m[2]), Commit: string(commit[1])}, true
}

// bundleTime is the most that making a bundle may take, all told: git's
// own stall limit (hostgit's Public) ends a fetch that goes quiet, and
// this one that's slow, or a server that sends messages and no pack.
const bundleTime = 10 * time.Minute

// maxGitLog is how much of git's own output on a bundle the run log gets.
const maxGitLog = 16 << 10

// Bundle has the cache hold r's bundle, for a build that pins it. One the
// cache has stays, once it passes its check (check). Otherwise git on
// this machine fetches r's branches from r's server, or from n's mirror
// of its host, into a bare repo of devvm's own beside the cache, through
// hostgit's Public, which bounds its time and memory and checks every
// object it gets; the repo's HEAD must then be r's commit, and devvm
// makes the bundle there, of that commit alone as refs/heads/pinned. So
// the cache only ever holds a bundle devvm made of what host git
// fetched and checked, and never a build's bytes. When there's none to be
// had, as without git, a network or room on the disk, the run log says
// why, and the build clones the repository itself, as before the cache.
// It returns ctx's error alone.
func (c Cache) Bundle(ctx context.Context, n fetch.Net, r Repo) error {
	if fi, err := os.Lstat(paths.PinnedDownload(c.Dirs, r.Name())); err == nil && fi.Mode().IsRegular() &&
		check(ctx, paths.PinnedDownload(c.Dirs, r.Name()), r.Name()) == nil {
		return nil
	}
	limited, cancel := context.WithTimeoutCause(ctx, bundleTime, errors.New("making it ran past its time limit"))
	defer cancel()
	err := c.makeBundle(limited, n, r)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		c.logf("devvm's cache of downloads has no bundle of %s at %s, so the build clones it: %v", r.URL, r.Commit, err)
	}
	return nil
}

// makeBundle makes r's bundle in the cache (Bundle).
func (c Cache) makeBundle(ctx context.Context, n fetch.Net, r Repo) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("this machine has no git")
	}
	at, err := n.Route(r.URL)
	if err != nil {
		return err
	}
	root := paths.PinnedDownloads(c.Dirs)
	if err := state.PrivateDir(root); err != nil {
		return err
	}
	// gc deletes one that a killed devvm left (isTaken).
	dir, err := os.MkdirTemp(root, takenPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// A server's messages can't fill the run log.
	gitLog := capped.NewWriter(c.LogWriter(), maxGitLog)
	run := func(cmd *exec.Cmd) error {
		cmd.Stdout, cmd.Stderr = gitLog, gitLog
		return cmd.Run()
	}
	if err := run(hostgit.Command(ctx, "init", "--bare", "-q", "--initial-branch=pinned", dir)); err != nil {
		return fmt.Errorf("git can't make a repo for it: %w", err)
	}
	fetchGit := c.Fetch
	if fetchGit == nil {
		fetchGit = hostgit.Public
	}
	fetchCmd, p := fetchGit(ctx, "-C", dir, "fetch", "--no-tags", "--progress", "--", at, "+refs/heads/*:refs/remotes/up/*")
	fetchCmd.Stdout, fetchCmd.Stderr = gitLog, p.Quiet(gitLog)
	if err := fetchCmd.Run(); err != nil {
		return fmt.Errorf("git can't fetch it from %s: %w", fetch.Shown(at), errors.Join(err, context.Cause(ctx)))
	}
	if err := pin(ctx, dir, r.Commit); err != nil {
		return err
	}
	made := filepath.Join(dir, r.Name())
	if err := run(hostgit.Command(ctx, "-C", dir, "bundle", "create", "-q", made, "refs/heads/pinned")); err != nil {
		return fmt.Errorf("git can't make its bundle: %w", err)
	}
	return c.keepBundle(ctx, made, r)
}

// pin points refs/heads/pinned, which the bare repo at dir's HEAD names,
// at commit, and checks that HEAD is then that commit, a commit git has.
func pin(ctx context.Context, dir, commit string) error {
	r, err := gitrepo.OpenRepo(ctx, dir, dir)
	if err != nil {
		return err
	}
	err = r.UpdateRefs([]gitrepo.RefUpdate{{Name: "refs/heads/pinned", New: commit}})
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	out, err := hostgit.Output(ctx, "-C", dir, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(string(out)) != commit {
		return errors.New("its branches don't hold the pinned commit")
	}
	return nil
}

// keepBundle puts the bundle at made, which git made, in the cache as r's,
// once it's what checkBundle takes and the disk has room for it.
func (c Cache) keepBundle(ctx context.Context, made string, r Repo) error {
	if err := check(ctx, made, r.Name()); err != nil {
		return err
	}
	fi, err := os.Stat(made)
	if err != nil {
		return err
	}
	if c.Spare != nil {
		spare, err := c.Spare(filepath.Dir(made))
		if err != nil {
			return err
		}
		if spare < math.MaxInt64 && fi.Size() > int64(spare) {
			return errors.New("the disk hasn't room for it: " + backend.GiB(uint64(fi.Size())) + " GiB") //nolint:gosec // G115: a file's size is never negative
		}
	}
	// Read-only, as every file of the cache, which builds' shares link.
	if err := os.Chmod(made, 0o444); err != nil { //nolint:gosec // G302: readable by anyone in the build VM, as copyFile's are; the cache's folder is the user's alone
		return err
	}
	return os.Rename(made, paths.PinnedDownload(c.Dirs, r.Name()))
}
