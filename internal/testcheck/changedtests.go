package main

import (
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// changedTest is a top-level test that a change touches: its declaration
// changed or is new (own), or it reaches one that did.
type changedTest struct {
	testID
	own bool
}

// changedTests are the tests of each package whose test files' declarations
// differ between two trees, for the OS and architecture in target: those
// whose own declaration changed, and those that reach one that did, by the
// graph of the package's test files (testGraph). A comment's change isn't
// one, and neither is a declaration that moved to another file. A TestMain
// or an init that changed or is gone, or what either reaches, touches every
// test of its package.
func changedTests(before, after testnames.Tree, target [2]string) ([]changedTest, error) {
	was, is := byFolder(before, target), byFolder(after, target)
	var out []changedTest
	for _, dir := range slices.Sorted(maps.Keys(is)) {
		if maps.Equal(was[dir], is[dir]) {
			continue
		}
		old, err := parsePackage(was[dir])
		if err != nil {
			return nil, err
		}
		now, err := parsePackage(is[dir])
		if err != nil {
			return nil, err
		}
		wasTexts, isTexts := old.declTexts(), now.declTexts()
		changed := map[string]bool{}
		for id, text := range isTexts {
			if old, ok := wasTexts[id]; !ok || old != text {
				changed[id] = true
			}
		}
		all := false
		for id := range wasTexts {
			_, there := isTexts[id]
			all = all || !there && runsFirst(id)
		}
		if all || len(changed) > 0 {
			out = append(out, now.touched(dir, changed, all)...)
		}
	}
	return out, nil
}

// runsFirst reports whether the declaration by that declID runs before
// every test of its package.
func runsFirst(id string) bool {
	_, rest, _ := strings.Cut(id, ".")
	return rest == ".TestMain" || strings.HasPrefix(rest, ".init#")
}

// byFolder is tree's test files that build for target, by their folder, so
// one that no longer does is gone.
func byFolder(tree testnames.Tree, target [2]string) map[string]map[string]string {
	dirs := map[string]map[string]string{}
	for p, text := range tree {
		if !strings.HasSuffix(p, ".go") || !testnames.Builds(tree, p, target[0], target[1]) {
			continue
		}
		dir := path.Dir(p)
		if dirs[dir] == nil {
			dirs[dir] = map[string]string{}
		}
		dirs[dir][p] = text
	}
	return dirs
}

// testFiles is one folder's test files, parsed: the package's own and its
// external tests'.
type testFiles struct {
	fset  *token.FileSet
	text  map[string]string
	files map[string]*ast.File
}

// parsePackage parses a folder's test files, by their paths.
func parsePackage(text map[string]string) (testFiles, error) {
	t := testFiles{token.NewFileSet(), text, map[string]*ast.File{}}
	for _, p := range slices.Sorted(maps.Keys(text)) {
		f, err := parser.ParseFile(t.fset, p, text[p], parser.SkipObjectResolution)
		if err != nil {
			return testFiles{}, err
		}
		t.files[p] = f
	}
	return t, nil
}

// declIDs names each top-level declaration of the file f at p, by the
// identifier that declares it: its package, its receiver's type and its
// name, so it keeps its ID in another file, but for an init function or a
// _, which a package may have many of, and which has its file and its
// place there too.
func declIDs(p string, f *ast.File) map[*ast.Ident]string {
	ids := map[*ast.Ident]string{}
	n := 0
	eachDecl(f, func(name *ast.Ident, recv string, _ ast.Node) {
		id := f.Name.Name + "." + recv + "." + name.Name
		if name.Name == "_" || name.Name == "init" && recv == "" {
			n++
			id += "#" + p + "#" + strconv.Itoa(n)
		}
		ids[name] = id
	})
	return ids
}

// eachDecl calls visit with each name that f declares at its top level: the
// name, a method's receiver's type, and the node that a change to the
// declaration changes.
func eachDecl(f *ast.File, visit func(name *ast.Ident, recv string, node ast.Node)) {
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			visit(d.Name, receiver(d), d)
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					var node ast.Node = s
					if d.Tok == token.CONST && len(d.Specs) > 1 {
						node = d // a constant's value can come from its place in the group
					}
					for _, name := range s.Names {
						visit(name, "", node)
					}
				case *ast.TypeSpec:
					visit(s.Name, "", s)
				}
			}
		}
	}
}

// receiver is the name of the type that d is a method of, or "".
func receiver(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	name := ""
	ast.Inspect(d.Recv.List[0].Type, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && name == "" {
			name = id.Name
		}
		return name == ""
	})
	return name
}

// declTexts is each declaration's text by its declID, without its comments
// and spacing. Two files' declarations of one ID, each for its own OS, are
// one text together.
func (t testFiles) declTexts() map[string]string {
	texts := map[string]string{}
	for _, p := range slices.Sorted(maps.Keys(t.files)) {
		ids := declIDs(p, t.files[p])
		eachDecl(t.files[p], func(name *ast.Ident, _ string, node ast.Node) {
			from, to := t.fset.Position(node.Pos()).Offset, t.fset.Position(node.End()).Offset
			texts[ids[name]] += tokens(t.text[p][from:to])
		})
	}
	return texts
}

// tokens is Go source's tokens but its semicolons, one a line.
func tokens(src string) string {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", -1, len(src)), []byte(src), nil, 0)
	var b strings.Builder
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return b.String()
		}
		if tok != token.SEMICOLON { // most are a line's end
			b.WriteString(tok.String() + " " + lit + "\n")
		}
	}
}

// testGraph is the graph of the folder's test files, those of its external
// tests with them.
func (t testFiles) testGraph() graph {
	packages := map[string][]string{}
	for _, p := range slices.Sorted(maps.Keys(t.files)) {
		name := t.files[p].Name.Name
		packages[name] = append(packages[name], p)
	}
	b := newGraphBuilder()
	b.tests = true
	for _, name := range slices.Sorted(maps.Keys(packages)) {
		b.addPackage(t.fset, t.files, packages[name], nil)
	}
	return b.g
}

// touched are the folder's tests that the changed declarations touch
// (changedTests), or every one when all.
func (t testFiles) touched(dir string, changed map[string]bool, all bool) []changedTest {
	g := t.testGraph()
	reaches := func(keys []string) bool {
		found := false
		g.walk(keys, func(d graphDecl) { found = found || changed[d.id] })
		return found
	}
	tests := map[string]string{}
	for id := range g.byID {
		_, rest, _ := strings.Cut(id, ".")
		recv, name, _ := strings.Cut(rest, ".")
		switch {
		case runsFirst(id):
			all = all || reaches(g.byID[id])
		case recv == "" && testnames.IsTest(name):
			tests[name] = id
		}
	}
	var out []changedTest
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		id := tests[name]
		if own := changed[id]; own || all || reaches(g.byID[id]) {
			out = append(out, changedTest{testID{dir, name}, own})
		}
	}
	return out
}
