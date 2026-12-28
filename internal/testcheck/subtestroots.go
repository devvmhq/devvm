package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// subtestRoots are the top-level tests, at both base and the checkout,
// whose subtests the range can have changed: those whose code changed
// (changedTests), and every test of a package whose testdata changed, that
// reads a folder of the root's testdata that did, or whose subtests a
// changed helper package makes (wholePackages). Not the CLI scripts', which
// removed lists, nor a quarantined test's. Off Linux, only the tests that no
// Linux build has, as a Linux gate compares the others.
func subtestRoots(ctx context.Context, e env, base string) ([]testID, error) {
	before, err := treeAt(ctx, e, base)
	if err != nil {
		return nil, err
	}
	after, err := workingTree(ctx, e)
	if err != nil {
		return nil, err
	}
	was, err := funcSet(before)
	if err != nil {
		return nil, err
	}
	is, err := funcSet(after)
	if err != nil {
		return nil, err
	}
	changed, err := changedTests(before, after, [2]string{e.GOOS, e.GOARCH})
	if err != nil {
		return nil, err
	}
	whole, err := wholePackages(ctx, e, base, after)
	if err != nil {
		return nil, err
	}
	quarantined, err := readQuarantine(e)
	if err != nil {
		return nil, err
	}
	want := map[testID]bool{}
	for _, c := range changed {
		want[c.testID] = true
	}
	for id := range is {
		if whole[id.dir] {
			want[id] = true
		}
	}
	var roots []testID
	for id := range want {
		here := slices.Contains(was[id], e.GOOS+"/"+e.GOARCH) && slices.Contains(is[id], e.GOOS+"/"+e.GOARCH)
		onLinux := slices.ContainsFunc(is[id], func(target string) bool { return strings.HasPrefix(target, linux+"/") })
		if here && runsHere(id) && !quarantined.holds(id) && (e.GOOS == linux || !onLinux) {
			roots = append(roots, id)
		}
	}
	slices.SortFunc(roots, compareIDs)
	return roots, nil
}

// runsHere reports whether the checks run the test id again: not the CLI
// scripts' test, whose each run is every script, and none on real VMs.
func runsHere(id testID) bool {
	return needsNoVM(id) && id != testID{cliDir, scriptTest}
}

// needsNoVM reports whether mise run test runs the test id: in tests/e2e
// only the harness's own, as TestE2E runs on real VMs.
func needsNoVM(id testID) bool {
	return id.dir != e2eDir || strings.HasPrefix(id.name, "TestHarness")
}

// wholePackages are the folders of the packages whose every test's subtests
// the range can have changed, by a change to what the tests read.
func wholePackages(ctx context.Context, e env, base string, after testnames.Tree) (map[string]bool, error) {
	paths, err := changedPaths(ctx, e, base)
	if err != nil {
		return nil, err
	}
	module, err := modulePath(e)
	if err != nil {
		return nil, err
	}
	whole := map[string]bool{}
	// reading adds the packages whose test files hold text.
	reading := func(text string) {
		for p, src := range after {
			if strings.HasSuffix(p, ".go") && strings.Contains(src, text) {
				whole[path.Dir(p)] = true
			}
		}
	}
	for _, p := range paths {
		dir, rest, inTestdata := strings.Cut("/"+p, "/testdata/")
		folder, _, deeper := strings.Cut(rest, "/")
		switch {
		case inTestdata && dir != "":
			whole[strings.TrimPrefix(dir, "/")] = true
		case inTestdata:
			// The CLI scripts are removed's, and the others are lists that
			// checks read, not tests.
			if deeper && !slices.Contains([]string{"script", "coverage", "lint"}, folder) {
				reading(`"` + folder + `"`)
				reading("testdata/" + folder)
			}
		case testnames.IsTestHelper(path.Dir(p)) && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go"):
			makes, err := makesSubtests(filepath.Join(e.Dir, p))
			if err != nil {
				return nil, err
			}
			if makes {
				reading(`"` + module + "/" + path.Dir(p) + `"`)
			}
		}
	}
	return whole, nil
}

// makesSubtests reports whether the file name calls a method Run with two
// arguments, as t.Run is, or is gone.
func makesSubtests(name string) (bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && len(call.Args) == 2 {
			sel, ok := call.Fun.(*ast.SelectorExpr)
			found = found || ok && sel.Sel.Name == "Run"
		}
		return !found
	})
	return found, nil
}
