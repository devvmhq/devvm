package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// The forms of a removed test's ID beyond FOLDER.Name, a Go test's.
const (
	scriptID   = "script:" // and a CLI test script's name
	titleID    = "e2e:"    // and an end-to-end check's title, as a Go string
	belowID    = "/*"      // ends an ID that names every subtest below it
	removedKey = "Removed-tests:"
)

// pendingFile, in the checkout's git folder, holds the Removed-tests lines
// of the commit that isn't made yet, as the gate runs before it.
const pendingFile = "devvm-removed-tests"

// namedRemoval is a Removed-tests line: the ID it names and where it is.
type namedRemoval struct{ id, where string }

// covers reports whether n names the removal of id.
func (n namedRemoval) covers(id string) bool {
	if above, ok := strings.CutSuffix(n.id, belowID); ok {
		return strings.HasPrefix(id, above+"/")
	}
	return n.id == id
}

// removal is a test that a tree lacks and an older one has: its ID, and how
// it went.
type removal struct{ id, how string }

// listedIDs are the IDs of a tree's tests, scripts and end-to-end checks,
// each with the targets it runs on, none for a script. A title that can't be
// told, which the structure test refuses, isn't listed.
func listedIDs(tree testnames.Tree) (map[string]testnames.Targets, error) {
	funcs, err := testnames.Funcs(tree)
	if err != nil {
		return nil, err
	}
	titles, _, err := testnames.E2ETitles(tree)
	if err != nil {
		return nil, err
	}
	ids := map[string]testnames.Targets{}
	for f, targets := range funcs {
		ids[f.Dir+"."+f.Name] = targets
	}
	for _, s := range testnames.Scripts(tree) {
		ids[scriptID+s] = nil
	}
	for t, targets := range titles {
		ids[titleID+strconv.Quote(t)] = targets
	}
	return ids, nil
}

// removals are the tests, scripts and end-to-end checks that before has and
// after hasn't, or has for fewer targets, as a file's name or a build
// constraint can take a test from an OS that ran it.
func removals(before, after testnames.Tree) ([]removal, error) {
	was, err := listedIDs(before)
	if err != nil {
		return nil, err
	}
	is, err := listedIDs(after)
	if err != nil {
		return nil, err
	}
	var gone []removal
	for _, id := range slices.Sorted(maps.Keys(was)) {
		targets, there := is[id]
		if !there {
			gone = append(gone, removal{id, "is gone"})
		} else if lost := targets.Lost(was[id]); len(lost) > 0 {
			gone = append(gone, removal{id, "no longer builds for " + strings.Join(lost, ", ")})
		}
	}
	return gone, nil
}

// removed fails for each of the removals between base and the checkout, by
// parsing both, but one that a Removed-tests line names.
func removed(ctx context.Context, e env, base string, out io.Writer) error {
	before, err := treeAt(ctx, e, base)
	if err != nil {
		return err
	}
	after, err := workingTree(ctx, e)
	if err != nil {
		return err
	}
	gone, err := removals(before, after)
	if err != nil {
		return err
	}
	return unnamed(ctx, e, base, gone, out, func() (func(id string) bool, error) {
		head, err := treeAt(ctx, e, "HEAD")
		if err != nil {
			return nil, err
		}
		pending, err := removals(head, after)
		return func(id string) bool {
			return slices.ContainsFunc(pending, func(r removal) bool { return r.id == id })
		}, err
	})
}

// unnamed fails for each removal in gone that no Removed-tests line names:
// in a message of the range, in a merged pull request's on GitHub
// (messages), or, for one that isn't committed yet, in the pending file.
// uncommitted makes what tells whether an ID's removal isn't.
func unnamed(ctx context.Context, e env, base string, gone []removal, out io.Writer, uncommitted func() (func(id string) bool, error)) error {
	named, notes, err := namedIn(ctx, e, base)
	if err != nil {
		return err
	}
	pending, err := pendingRemovals(ctx, e, out)
	if err != nil {
		return err
	}
	isPending := func(string) bool { return false }
	if len(pending) > 0 && len(gone) > 0 {
		if isPending, err = uncommitted(); err != nil {
			return err
		}
	}
	var errs []error
	for _, r := range gone {
		covers := func(n namedRemoval) bool { return n.covers(r.id) }
		if slices.ContainsFunc(named, covers) {
			continue
		}
		if isPending(r.id) && slices.ContainsFunc(pending, covers) {
			if _, err := fmt.Fprintf(out, "%s %s, and a pending line names it: put that line in the commit's message\n", r.id, r.how); err != nil {
				return err
			}
			continue
		}
		errs = append(errs, fmt.Errorf("%s %s since %s, and no commit's message says so. If that's right, add the line:\n%s %s WHY", r.id, r.how, base, removedKey, r.id))
	}
	if len(errs) > 0 {
		errs = append(errs, notes, fmt.Errorf("before the commit is made, its lines go in %s", pendingName(ctx, e)))
	}
	return errors.Join(errs...)
}

// parseRemovals reads the Removed-tests lines of text, which is where's:
// the ID, then why. An ID ends at the first space, but a title's, which
// ends with its quote.
func parseRemovals(where, text string) ([]namedRemoval, error) {
	var named []namedRemoval
	var errs []error
	for line := range strings.Lines(text) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), removedKey)
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		id, why, _ := strings.Cut(rest, " ")
		if quoted, ok := strings.CutPrefix(rest, titleID); ok {
			q, err := strconv.QuotedPrefix(quoted)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %q: the title isn't a quoted Go string", where, line))
				continue
			}
			title, err := strconv.Unquote(q)
			if err != nil {
				return nil, err // QuotedPrefix's answer unquotes
			}
			id, why = titleID+strconv.Quote(title), quoted[len(q):]
		}
		goTest := strings.Contains(id, ".") || strings.HasPrefix(id, titleID) || len(id) > len(scriptID) && strings.HasPrefix(id, scriptID)
		if !goTest || strings.TrimSpace(why) == "" {
			errs = append(errs, fmt.Errorf("%s: %q: a line is %s ID WHY, the ID FOLDER.Test, %sNAME or %s\"TITLE\"", where, strings.TrimSpace(line), removedKey, scriptID, titleID))
			continue
		}
		named = append(named, namedRemoval{id, where})
	}
	return named, errors.Join(errs...)
}

// namedIn is the Removed-tests lines of the range base..HEAD: its commits',
// and those that messages gathered on GitHub. notes are what may explain a
// removal that no line names: a line that doesn't parse, and a pull request
// whose commits GitHub couldn't list. They fail nothing themselves, as a
// commit that's on main can't be changed.
func namedIn(ctx context.Context, e env, base string) (named []namedRemoval, notes, err error) {
	log, err := e.Git(ctx, "log", "-z", "--format=%H%n%B", base+"..HEAD")
	if err != nil {
		return nil, nil, err
	}
	var bad []error
	for entry := range strings.SplitSeq(log, "\x00") {
		sha, body, _ := strings.Cut(entry, "\n")
		n, err := parseRemovals("commit "+sha, body)
		named, bad = append(named, n...), append(bad, err)
	}
	if e.Messages != "" {
		text, err := os.ReadFile(e.Messages)
		if err != nil {
			return nil, nil, err
		}
		n, err := parseRemovals("a merged pull request", string(text))
		named, bad = append(named, n...), append(bad, err)
		if strings.Contains(string(text), limitNote) {
			bad = append(bad, errors.New(limitNote))
		}
	}
	return named, errors.Join(bad...), nil
}

// pendingName is the pending file's path.
func pendingName(ctx context.Context, e env) string {
	p, err := e.Git(ctx, "rev-parse", "--git-path", pendingFile)
	if err != nil {
		return pendingFile + " in the checkout's git folder"
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Dir, p)
	}
	return p
}

// pendingRemovals is the pending file's lines, which count only for a
// removal that isn't committed yet (unnamed), so a line excuses nothing past
// the commit it was for. The file is deleted once everything is committed.
func pendingRemovals(ctx context.Context, e env, out io.Writer) ([]namedRemoval, error) {
	name := pendingName(ctx, e)
	text, err := os.ReadFile(name) //nolint:gosec // in the checkout's own git folder
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	changed, err := dirty(ctx, e)
	if err != nil {
		return nil, err
	}
	if changed {
		return parseRemovals(name, string(text))
	}
	if _, err := fmt.Fprintf(out, "everything is committed, so %s is deleted; it held:\n%s\n", name, strings.TrimSpace(string(text))); err != nil {
		return nil, err
	}
	return nil, os.Remove(name)
}
