package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// limitNote is in messages' answer when GitHub gave less than a pull
// request's every commit.
const limitNote = "GitHub lists 250 of a pull request's commits at most, so the later ones' Removed-tests lines weren't read: name what they removed in a later commit"

// maxCommitsListed is how many of a pull request's commits GitHub lists.
const maxCommitsListed = 250

// maxCalls bounds the calls to GitHub's API for one range, well below the
// 1,000 an hour that a workflow's token has.
const maxCalls = 500

// pull is what messages reads of a pull request.
type pull struct {
	Number int    `json:"number"`
	Body   string `json:"body"`
}

// pullCommit is what messages reads of a pull request's commit.
type pullCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
	} `json:"commit"`
}

// messages prints, for a push on GitHub, the description and the commits'
// messages of every pull request that brought a commit of base..HEAD, as a
// squash merge may have kept neither in its own message. For any other run
// it prints nothing, as the range's own commits hold every line.
func messages(ctx context.Context, e env, base string, out io.Writer) error {
	if !e.GitHub.Actions || e.GitHub.Event != pushEvent {
		return nil
	}
	if e.GitHub.Repository == "" {
		return errors.New("a push's run has no GITHUB_REPOSITORY")
	}
	log, err := e.Git(ctx, "rev-list", base+"..HEAD")
	if err != nil {
		return err
	}
	calls := 0
	get := func(into any, path string, more ...string) error {
		if calls++; calls > maxCalls {
			return fmt.Errorf("the range %s..HEAD needs more than %d calls to GitHub's API: change testdata/range-checks-since to start a shorter one", base, maxCalls)
		}
		text, err := e.GH(ctx, append([]string{"api", "repos/" + e.GitHub.Repository + path}, more...)...)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(text, into); err != nil {
			return fmt.Errorf("reading GitHub's %s: %w", path, err)
		}
		return nil
	}
	seen := map[int]bool{}
	for _, sha := range strings.Fields(log) {
		var pulls []pull
		if err := get(&pulls, "/commits/"+sha+"/pulls"); err != nil {
			return err
		}
		for _, p := range pulls {
			if seen[p.Number] {
				continue
			}
			seen[p.Number] = true
			var pages [][]pullCommit
			if err := get(&pages, fmt.Sprintf("/pulls/%d/commits?per_page=100", p.Number), "--paginate", "--slurp"); err != nil {
				return err
			}
			if err := printPull(out, p, pages); err != nil {
				return err
			}
		}
	}
	return nil
}

// printPull prints a pull request's description and its commits' messages.
func printPull(out io.Writer, p pull, pages [][]pullCommit) error {
	var b strings.Builder
	fmt.Fprintf(&b, "pull request %d\n%s\n", p.Number, p.Body)
	n := 0
	for _, page := range pages {
		for _, c := range page {
			n++
			fmt.Fprintf(&b, "pull request %d, commit %s\n%s\n", p.Number, c.SHA, c.Commit.Message)
		}
	}
	if n >= maxCommitsListed {
		b.WriteString(limitNote + "\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}
