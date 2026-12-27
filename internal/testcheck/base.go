package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// checksSince is the file whose last change sets how far back the checks
// that compare a branch with its base reach: they start at that change's
// parent (startOf).
const checksSince = "testdata/test-checks-since"

// pushEvent is the GitHub Actions event a push starts a run with.
const pushEvent = "push"

// sha is a commit's full name, in SHA-1 or SHA-256.
var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// base is the commit the range of HEAD's checks starts from: the later of
// the start (startOf) and the computed base (computedBase), so a range
// never reaches behind the start, and where the two are on two sides of a
// merge, the start's wider range checks more, never less.
//
// since, unless it's "", is another file whose last change sets a start of
// its own, for the checks that came later than testdata/test-checks-since's:
// the later of the two starts is the start then.
func base(ctx context.Context, e env, since string) (string, error) {
	start, err := startOf(ctx, e, checksSince)
	if err == nil && since != "" {
		start, err = laterStart(ctx, e, start, since)
	}
	if err != nil {
		return "", err
	}
	computed, err := computedBase(ctx, e, start)
	if err != nil {
		return "", err
	}
	if later, err := isAncestor(ctx, e, start, computed); err != nil || !later {
		return start, err
	}
	return computed, nil
}

// laterStart is the later of start and the start that the file since sets.
// While since is new or changed in the checkout, the commit that will move
// its start isn't made yet, so its start is HEAD: only what isn't committed
// is judged. Two starts of which neither is an ancestor of the other fail,
// as either would leave out some of what the other covers.
func laterStart(ctx context.Context, e env, start, since string) (string, error) {
	changed, err := e.Git(ctx, "status", "--porcelain", "--", since)
	if err != nil {
		return "", err
	}
	own := ""
	if changed != "" {
		if _, err := os.Stat(filepath.Join(e.Dir, since)); err != nil { //nolint:gosec // a file of the checkout's, named by the script that runs it
			return "", fmt.Errorf("%s is gone, so the checks' start can't be found: %w", since, err)
		}
		own, err = commitOf(ctx, e, "HEAD")
	} else {
		own, err = startOf(ctx, e, since)
	}
	if err != nil {
		return "", err
	}
	if ok, err := isAncestor(ctx, e, start, own); err != nil || ok {
		return own, err
	}
	if ok, err := isAncestor(ctx, e, own, start); err != nil || ok {
		return start, err
	}
	return "", fmt.Errorf("the last changes to %s and %s are on two sides of a merge, so neither's start covers the other's: change the later one again", checksSince, since)
}

// startOf is the first parent of the last commit that changed the file
// since, the commit whose rules first apply. A rebase, a squash or a
// fast-forward keeps it right, as the start is wherever the file last
// changed. It fails rather than guessing: when the file isn't in HEAD, when
// the repository is shallow, and when the commit it finds isn't an ancestor
// of HEAD.
func startOf(ctx context.Context, e env, since string) (string, error) {
	if _, err := e.Git(ctx, "cat-file", "-e", "HEAD:"+since); err != nil {
		return "", fmt.Errorf("%s isn't in HEAD, so the checks' start can't be found: %w", since, err)
	}
	shallow, err := e.Git(ctx, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	if shallow != "false" {
		return "", fmt.Errorf("the repository is shallow, so the last change to %s can't be found: fetch its whole history (git fetch --unshallow, or actions/checkout's fetch-depth: 0)", since)
	}
	last, err := e.Git(ctx, "log", "-1", "--format=%H", "HEAD", "--", since)
	if err != nil {
		return "", err
	}
	if !fullSHA.MatchString(last) {
		return "", fmt.Errorf("no commit of HEAD's history changed %s (git log said %q)", since, last)
	}
	if ok, err := isAncestor(ctx, e, last, "HEAD"); err != nil || !ok {
		return "", errors.Join(fmt.Errorf("%s, the last commit that changed %s, isn't an ancestor of HEAD", last, since), err)
	}
	parent, err := commitOf(ctx, e, last+"^1")
	if err == nil && parent == "" {
		err = fmt.Errorf("%s, the last commit that changed %s, has no parent to start from", last, since)
	}
	return parent, err
}

// computedBase is the base this run compares with, before the start bounds
// it:
//   - DEVVM_TEST_BASE when it's set, which must be a commit and an ancestor
//     of HEAD;
//   - on GitHub, for a pull request, its merge base with the branch it's
//     for;
//   - on GitHub, for a push, the newest commit CI passed on main (pushBase);
//   - elsewhere, with a local main: when HEAD is main or one of its
//     ancestors, its merge base with origin/main, which the next push
//     brings, and otherwise its merge base with main;
//   - else it fails, saying to set DEVVM_TEST_BASE.
func computedBase(ctx context.Context, e env, start string) (string, error) {
	gh := e.GitHub
	switch {
	case e.TestBase != "":
		c, err := commitOf(ctx, e, e.TestBase)
		if err != nil || c == "" {
			return "", errors.Join(fmt.Errorf("DEVVM_TEST_BASE=%s names no commit", e.TestBase), err)
		}
		if ok, err := isAncestor(ctx, e, c, "HEAD"); err != nil || !ok {
			return "", errors.Join(fmt.Errorf("DEVVM_TEST_BASE=%s isn't an ancestor of HEAD", e.TestBase), err)
		}
		return c, nil
	case gh.Actions && gh.Event == "pull_request":
		if gh.BaseRef == "" {
			return "", errors.New("a pull request's run has no GITHUB_BASE_REF")
		}
		return e.Git(ctx, "merge-base", "HEAD", "refs/remotes/origin/"+gh.BaseRef)
	case gh.Actions && gh.Event == pushEvent:
		return pushBase(ctx, e, start)
	}
	local, err := commitOf(ctx, e, "refs/heads/main")
	switch {
	case err != nil:
		return "", err
	case local == "":
		return "", errors.New("there's no local main to compare HEAD with: set DEVVM_TEST_BASE to the commit the checks compare with, an ancestor of HEAD")
	}
	onMain, err := isAncestor(ctx, e, "HEAD", local)
	if err != nil || !onMain {
		return mergeBase(ctx, e, "refs/heads/main", err)
	}
	origin, err := commitOf(ctx, e, "refs/remotes/origin/main")
	if err == nil && origin == "" {
		return "", errors.New("HEAD is on main, and there's no origin/main to compare it with: fetch origin, or set DEVVM_TEST_BASE")
	}
	return mergeBase(ctx, e, "refs/remotes/origin/main", err)
}

// mergeBase is HEAD's merge base with ref, unless err is set.
func mergeBase(ctx context.Context, e env, ref string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return e.Git(ctx, "merge-base", "HEAD", ref)
}

// ciRuns is the part of GitHub's list of a workflow's runs that pushBase
// reads.
type ciRuns struct {
	Runs []struct {
		HeadSHA        string `json:"head_sha"`
		HeadRepository struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
	} `json:"workflow_runs"`
}

// pushBase is a push's base: the head of the newest run of ci.yml that
// passed for a push to main in this repository. When that commit is an
// ancestor of HEAD, it; when it's known but isn't (a force-push), the merge
// base of the two; when it's unknown, or there's no such run, the start. So
// a cancelled run, a push whose before is zeros and a force-push fold into
// the next run's range instead of going unchecked.
func pushBase(ctx context.Context, e env, start string) (string, error) {
	repo := e.GitHub.Repository
	if repo == "" {
		return "", errors.New("a push's run has no GITHUB_REPOSITORY")
	}
	out, err := e.GH(ctx, "api", "repos/"+repo+"/actions/workflows/ci.yml/runs", "-X", "GET",
		"-f", "branch=main", "-f", "event=push", "-f", "status=success", "-f", "per_page=20")
	if err != nil {
		return "", err
	}
	var runs ciRuns
	if err := json.Unmarshal(out, &runs); err != nil {
		return "", fmt.Errorf("reading CI's runs on main: %w", err)
	}
	for _, r := range runs.Runs {
		if r.HeadRepository.FullName != repo {
			continue
		}
		if !fullSHA.MatchString(r.HeadSHA) {
			return "", fmt.Errorf("CI's newest run on main names %q, which isn't a commit's name", r.HeadSHA)
		}
		return passed(ctx, e, r.HeadSHA, start)
	}
	return start, nil
}

// passed is a push's base given the commit CI last passed on main.
func passed(ctx context.Context, e env, last, start string) (string, error) {
	known, err := commitOf(ctx, e, last)
	switch {
	case err != nil:
		return "", err
	case known == "":
		return start, nil
	}
	if ok, err := isAncestor(ctx, e, known, "HEAD"); err != nil || ok {
		return known, err
	}
	return e.Git(ctx, "merge-base", "HEAD", known)
}
