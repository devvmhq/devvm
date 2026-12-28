package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// subtests fails for each subtest that base has and the checkout hasn't,
// but one that a Removed-tests line names. A subtest's name is known only by
// running its test, so it runs again at base, in a worktree of its own, the
// tests whose subtests the range can have changed (subtestRoots), and
// compares their names with the main run's, in files.
func subtests(ctx context.Context, e env, base string, files []string, out io.Writer) (err error) {
	roots, err := subtestRoots(ctx, e, base)
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		_, err := fmt.Fprintf(out, "no test's subtests can have changed since %s\n", base)
		return err
	}
	counts := map[string]int{}
	for _, id := range roots {
		counts[id.dir]++
	}
	said := fmt.Sprintf("the subtests of %d tests can have changed, so they run at %s too:\n", len(roots), base)
	for _, dir := range slices.Sorted(maps.Keys(counts)) {
		said += fmt.Sprintf("  ./%s: %d\n", dir, counts[dir])
	}
	if _, err := io.WriteString(out, said); err != nil {
		return err
	}
	head, err := e.readRun(files)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "devvm-subtests.")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	tree := filepath.Join(tmp, "base")
	if _, err := e.Git(ctx, "worktree", "add", "--quiet", "--detach", tree, base); err != nil {
		return err
	}
	// A run that's interrupted leaves no worktree either.
	defer func() {
		_, rmErr := e.Git(context.WithoutCancel(ctx), "worktree", "remove", "--force", tree)
		err = errors.Join(err, rmErr)
	}()
	r := runner{e: e, tmp: tmp, out: out}
	before, err := r.run(ctx, tree, roots)
	if err != nil {
		return err
	}
	if err := r.sayUnfinished(before, roots); err != nil {
		return err
	}
	gone, unstable, err := r.compare(ctx, tree, roots, before, head)
	if err != nil {
		return err
	}
	return errors.Join(unstable, unnamed(ctx, e, base, gone, out, func() (func(id string) bool, error) {
		// A subtest's removal isn't committed when what isn't can have
		// changed its test's.
		changed, err := subtestRoots(ctx, e, "HEAD")
		return func(id string) bool {
			return slices.ContainsFunc(changed, func(root testID) bool { return strings.HasPrefix(id, root.String()+"/") })
		}, err
	}))
}

// runner runs tests again for subtests, each run's JSON in a file of its
// own.
type runner struct {
	e    env
	tmp  string
	out  io.Writer
	runs int
}

// run runs roots in dir, each package with its main run's flags. A failure
// isn't an error, as base's tests may hold the one that the range fixes:
// only the subtests' names count.
func (r *runner) run(ctx context.Context, dir string, roots []testID) (testRun, error) {
	groups := map[string][]testID{}
	for _, id := range roots {
		flags := strings.Join(packageFlags(id.dir), " ")
		groups[flags] = append(groups[flags], id)
	}
	var files []string
	for _, flags := range slices.Sorted(maps.Keys(groups)) {
		var dirs, names []string
		for _, id := range groups[flags] {
			dirs, names = append(dirs, "./"+id.dir), append(names, id.name)
		}
		slices.Sort(dirs)
		slices.Sort(names)
		args := append([]string{"-json", "-count=1", "-timeout", "15m", "-skip", exactly([]string{scriptTest}), "-run", exactly(slices.Compact(names))},
			strings.Fields(flags)...)
		r.runs++
		name := filepath.Join(r.tmp, fmt.Sprintf("run-%d.json", r.runs))
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // in the check's own temporary folder
		if err != nil {
			return testRun{}, err
		}
		runErr := r.e.GoTest(ctx, dir, nil, f, append(args, slices.Compact(dirs)...)...)
		if err := errors.Join(f.Close(), ctx.Err()); err != nil {
			return testRun{}, err
		}
		if runErr != nil {
			if _, err := fmt.Fprintf(r.out, "go test in %s: %v, which this check doesn't judge\n", dir, runErr); err != nil {
				return testRun{}, err
			}
		}
		files = append(files, name)
	}
	return r.e.readRun(files)
}

// sayUnfinished prints the tests of roots that failed or didn't end at the
// base, as a subtest that one of them didn't get to isn't compared.
func (r *runner) sayUnfinished(before testRun, roots []testID) error {
	for _, id := range roots {
		how := before.tests[id].action
		if how == testPassed || how == testSkipped {
			continue
		}
		if how == "" {
			how = "it didn't end, or its package didn't build"
		}
		if _, err := fmt.Fprintf(r.out, "at the base, %s: %s\n", id, how); err != nil {
			return err
		}
	}
	return nil
}

// compared are the subtests of run a that run b hasn't, of the tests that
// both ran: those whose parent passed or failed in each, so a subtest below
// one that skipped, or that a run didn't get to, isn't one.
func compared(a, b testRun) []testID {
	ran := func(r testRun, id testID) bool {
		o := r.tests[id].action
		return o == testPassed || o == testFailed
	}
	var ids []testID
	for _, id := range a.sorted() {
		if _, there := b.tests[id]; there || !strings.Contains(id.name, "/") {
			continue
		}
		// A subtest's name may hold a slash of its own, so its parent is
		// the nearest name above it that ran.
		parent := id
		for known := false; !known && strings.Contains(parent.name, "/"); {
			parent.name = parent.name[:strings.LastIndex(parent.name, "/")]
			_, known = a.tests[parent]
		}
		if ran(a, parent) && ran(b, parent) {
			ids = append(ids, id)
		}
	}
	return ids
}

// compare is the subtests of the tests in judged that before has and head
// hasn't: a run takes in a test of another package by the same name too. The
// tests that lack any run once more at each commit, as a name that isn't in
// both runs of one commit doesn't come from the code: at the head that's an
// error, unstable, and at the base it isn't counted.
func (r *runner) compare(ctx context.Context, tree string, judged []testID, before, head testRun) (gone []removal, unstable, err error) {
	missing := slices.DeleteFunc(compared(before, head), func(id testID) bool { return !slices.Contains(judged, id.root()) })
	if len(missing) == 0 {
		return nil, nil, nil
	}
	var roots []testID
	for _, id := range missing {
		if root := id.root(); !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	before2, err := r.run(ctx, tree, roots)
	if err != nil {
		return nil, nil, err
	}
	head2, err := r.run(ctx, r.e.Dir, roots)
	if err != nil {
		return nil, nil, err
	}
	var errs []error
	for _, id := range slices.Concat(compared(head, head2), compared(head2, head)) {
		if slices.Contains(roots, id.root()) {
			errs = append(errs, fmt.Errorf("%s ran in only one of two runs of the same code: a subtest's name comes from the code, never a temporary path, a port or a time", id))
		}
	}
	for _, id := range missing {
		_, again := before2.tests[id]
		_, there := head2.tests[id]
		switch {
		case there:
		case again:
			gone = append(gone, removal{id.String(), "is gone"})
		default:
			if _, err := fmt.Fprintf(r.out, "%s ran in only one of the base's two runs, so it isn't compared\n", id); err != nil {
				return nil, nil, err
			}
		}
	}
	return gone, errors.Join(errs...), nil
}
