// Package testnames lists a tree's tests by parsing them, so the checks
// compare two commits' tests without building either: its test, fuzz and
// example functions, whatever OS their files are for, its CLI test scripts,
// and the titles of its end-to-end checks (E2ETitles).
//
// It imports the standard library alone. internal/testcheck and the
// structure test use it.
package testnames

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// scriptDir holds the CLI tests' scripts, from the repository's root.
const scriptDir = "testdata/script"

// Tree is the files of a tree that this package reads (Wants): each one's
// text, by its path from the repository's root.
type Tree map[string]string

// Wants reports whether the file at p, from the repository's root, is one a
// Tree holds: a test file that go reads, so none in testdata or in a folder
// or by a name that starts with _ or a dot, or a CLI test's script.
func Wants(p string) bool {
	if path.Dir(p) == scriptDir {
		return slices.Contains([]string{".txtar", ".txt"}, path.Ext(p))
	}
	return strings.HasSuffix(p, "_test.go") && !slices.ContainsFunc(strings.Split(p, "/"), func(part string) bool {
		return part == "testdata" || part[0] == '_' || part[0] == '.'
	})
}

// Func is a test, fuzz or example function: its package's folder from the
// repository's root, and its name.
type Func struct{ Dir, Name string }

// Targets are the systems that a test runs on, of those devvm is built for,
// as OS/ARCH, sorted.
type Targets []string

// allTargets are the systems that devvm is built for.
func allTargets() Targets {
	return Targets{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"}
}

// Lost are the targets in was that t hasn't.
func (t Targets) Lost(was Targets) Targets {
	var lost Targets
	for _, target := range was {
		if !slices.Contains(t, target) {
			lost = append(lost, target)
		}
	}
	return lost
}

// Funcs are tree's test, fuzz and example functions, and the targets that
// one of its files builds for: none for a test of another OS, or of a file
// that nothing builds.
func Funcs(tree Tree) (map[Func]Targets, error) {
	funcs := map[Func]Targets{}
	fset := token.NewFileSet()
	for p, text := range tree {
		if !strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, text, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		var targets Targets
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !IsTest(fd.Name.Name) {
				continue
			}
			if targets == nil {
				targets = targetsOf(tree, p)
			}
			id := Func{path.Dir(p), fd.Name.Name}
			funcs[id] = slices.Compact(slices.Sorted(slices.Values(slices.Concat(funcs[id], targets))))
		}
	}
	return funcs, nil
}

// targetsOf are the targets that the file p of tree builds for.
func targetsOf(tree Tree, p string) Targets {
	targets := Targets{}
	for _, target := range allTargets() {
		if goos, goarch, _ := strings.Cut(target, "/"); Builds(tree, p, goos, goarch) {
			targets = append(targets, target)
		}
	}
	return targets
}

// IsTest reports whether go test runs a function by that name in a test
// file: Test, Fuzz or Example, or one of them and a character that isn't a
// lower-case letter, but for TestMain.
func IsTest(name string) bool {
	if name == "TestMain" {
		return false
	}
	for _, prefix := range []string{"Test", "Fuzz", "Example"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			r, _ := utf8.DecodeRuneInString(rest)
			return rest == "" || !unicode.IsLower(r)
		}
	}
	return false
}

// IsTestHelper reports whether the package in the folder dir is one that
// only tests import: its folder's name ends in test, as skiptest's and
// backendtest's do, or it's memnet or one of the packages below stubtest.
func IsTestHelper(dir string) bool {
	return strings.HasPrefix(dir, "internal/") &&
		(strings.HasSuffix(path.Base(dir), "test") || dir == "internal/memnet" || strings.HasPrefix(dir, "internal/stubtest/"))
}

// Scripts are the names of tree's CLI test scripts, without their
// extension, sorted.
func Scripts(tree Tree) []string {
	var names []string
	for p := range tree {
		if path.Dir(p) == scriptDir {
			names = append(names, strings.TrimSuffix(path.Base(p), path.Ext(p)))
		}
	}
	slices.Sort(names)
	return names
}
