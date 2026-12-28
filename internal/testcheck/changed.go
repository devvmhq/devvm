package main

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// changed is the jobs the range base..HEAD needs, from the map of inputs:
// the union of every changed path's (git diff --no-renames, so a rename
// gives both its paths). A path that matches no line, such as a file of a
// package the range deleted, which HEAD's go list no longer has, needs
// every job, as the safe answer, and changed names it in notes.
func changed(ctx context.Context, e env, base string, notes io.Writer) ([]string, error) {
	from, err := commitOf(ctx, e, base)
	if err == nil && from == "" {
		err = fmt.Errorf("%s names no commit", base)
	}
	if err != nil {
		return nil, err
	}
	in, err := loadInputs(ctx, e)
	if err != nil {
		return nil, err
	}
	out, err := e.Git(ctx, "diff", "--name-only", "--no-renames", "-z", from, "HEAD", "--")
	if err != nil {
		return nil, err
	}
	var jobs []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		js, matched := in.jobsOf(p)
		if !matched {
			if _, err := fmt.Fprintf(notes, "testcheck: %s matches no line of %s, so every job runs\n", p, inputsFile); err != nil {
				return nil, err
			}
			js = []string{jobAll}
		}
		jobs = append(jobs, js...)
	}
	return in.every(jobs), nil
}
