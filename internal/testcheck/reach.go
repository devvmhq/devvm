package main

import (
	"errors"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// e2eDir is the end-to-end tests' package, from the repository's root.
const e2eDir = "tests/e2e"

// reach is what each section of the end-to-end tests reaches of their
// files, and what their runner reaches.
type reach struct {
	// sections are the sections' names, in sections()'s order.
	sections []string
	// files are each Go file's sections, by its path from the repository's
	// root: those whose run reaches one of its declarations. A file no
	// section reaches has none.
	files map[string][]string
	// runner are the files the runner reaches from its roots (runnerRoot),
	// past sections()'s sections' own values: what chooses, sets up and
	// runs the sections, so a change to one can change every section's run.
	runner map[string]bool
}

// reachOf parses every Go file of tests/e2e and, for each system the
// tests build for, macOS and Linux on arm64 and amd64, type-checks the
// files that system builds with the e2e tag apart, as two systems' files
// declare the same names, and follows
// the package's top-level declarations by what each refers to, from each
// section's values in sections() (its run and the tools it needs) and from
// the runner's roots, with sections()'s sections' values left out, as each
// is its section's own. A file's sections and whether the runner reaches
// it are the union over the systems.
//
// The type-check imports no package: every import is an empty package, so
// what refers to another package's names doesn't resolve. Whatever the
// check can't resolve is followed by its name to every declaration it
// could be, which errs toward more sections, never fewer (declGraph).
func reachOf(root string) (reach, error) {
	paths, err := filepath.Glob(filepath.Join(root, e2eDir, "*.go"))
	if err != nil {
		return reach{}, err
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	r := reach{files: map[string][]string{}, runner: map[string]bool{}}
	var values map[string][]ast.Expr
	for _, p := range paths {
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return reach{}, err
		}
		rel := path.Join(e2eDir, filepath.Base(p))
		files[rel] = f
		r.files[rel] = nil
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && isSections(fd) {
				r.sections, values = sectionsIn(fd)
			}
		}
	}
	if len(r.sections) == 0 {
		return reach{}, errors.New(e2eDir + " has no sections() whose sections each have a name and a run")
	}
	for _, target := range [][2]string{{"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "amd64"}, {"linux", "arm64"}} {
		var built []string
		for rel := range files {
			if buildsFor(filepath.Join(root, e2eDir), path.Base(rel), target) {
				built = append(built, rel)
			}
		}
		slices.Sort(built)
		g := declGraph(fset, files, built, values)
		for _, s := range r.sections {
			for file := range g.reached(g.valueKeys[s]) {
				if !slices.Contains(r.files[file], s) {
					r.files[file] = append(r.files[file], s)
				}
			}
		}
		for file := range g.reached(g.roots) {
			r.runner[file] = true
		}
	}
	for file, secs := range r.files {
		slices.SortFunc(secs, func(a, b string) int { return slices.Index(r.sections, a) - slices.Index(r.sections, b) })
		r.files[file] = secs
	}
	return r, nil
}

// buildsFor reports whether the file name in dir builds for target, a
// system and an architecture, with the e2e tag: its name's suffixes and
// its build constraints.
func buildsFor(dir, name string, target [2]string) bool {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = target[0], target[1]
	ctx.BuildTags = []string{"e2e"}
	ctx.CgoEnabled = false
	ok, err := ctx.MatchFile(dir, name)
	return err != nil || ok
}

// isSections reports whether fd is sections(), the list of the sections.
func isSections(fd *ast.FuncDecl) bool {
	return fd.Recv == nil && fd.Name.Name == "sections"
}

// graph is one system's top-level declarations of tests/e2e and what each
// reaches, by keys: "#N" for the declaration N, a name for every function,
// var, const or type of the package by that name, and "." and a name for
// every method by that name, of any type.
type graph struct {
	byKey map[string][]graphDecl
	// valueKeys are what each section's values in sections() reach, by the
	// section's name.
	valueKeys map[string][]string
	// roots are the runner's roots (runnerRoot), as keys.
	roots []string
	// byID are the keys of each declaration, by its declID.
	byID map[string][]string
}

// graphDecl is a declaration: its file, its declID, and the keys it
// reaches.
type graphDecl struct {
	file string
	id   string
	keys []string
}

// declGraph type-checks the files named built and builds their graph.
//
// A declaration reaches what it refers to: a function's receiver,
// signature and body, but in sections() not its sections' values; a var's
// or const's type and value; a type's definition, and its exported
// methods, which another package's interface may call without naming them,
// as fmt calls String. A reference the check resolves reaches its
// declaration: a field, the type that declares it, and a method of an
// interface, every method by that name. One it doesn't reaches every
// declaration by that name: a selector's, every method; any other, every
// function, var, const or type.
func declGraph(fset *token.FileSet, files map[string]*ast.File, built []string, values map[string][]ast.Expr) graph {
	b := newGraphBuilder()
	var own []ast.Expr
	for _, vs := range values {
		own = append(own, vs...)
	}
	b.addPackage(fset, files, built, own)
	for s, vs := range values {
		for _, v := range vs {
			b.g.valueKeys[s] = append(b.g.valueKeys[s], b.refs(v, nil)...)
		}
	}
	return b.g
}

// newGraphBuilder is a builder of an empty graph.
func newGraphBuilder() *graphBuilder {
	return &graphBuilder{
		g:      graph{byKey: map[string][]graphDecl{}, valueKeys: map[string][]string{}, byID: map[string][]string{}},
		objKey: map[types.Object]string{}, fieldKey: map[types.Object]string{},
	}
}

// addPackage type-checks the files named built, one package's, and adds
// their declarations to the graph (declGraph). A function sections()
// doesn't reach the expressions in own.
func (b *graphBuilder) addPackage(fset *token.FileSet, files map[string]*ast.File, built []string, own []ast.Expr) {
	var asts []*ast.File
	for _, rel := range built {
		asts = append(asts, files[rel])
	}
	b.info = &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: testnames.EmptyImporter{}, Error: func(error) {}, FakeImportC: true}
	// Its error is dropped: the imports are empty, so it errs, and what doesn't resolve is followed by name.
	b.pkg, _ = conf.Check("checked", fset, asts, b.info)
	// First every declaration's key, then what each reaches, as a reference
	// may come before what it names.
	type pending struct {
		file string
		skip []ast.Expr
		declared
	}
	var all []pending
	for _, rel := range built {
		ids := declIDs(rel, files[rel])
		for _, d := range files[rel].Decls {
			for _, pd := range b.declare(d) {
				pd.id = ids[pd.name]
				p := pending{file: rel, declared: pd}
				if fd, ok := d.(*ast.FuncDecl); ok && isSections(fd) {
					p.skip = own
				}
				all = append(all, p)
			}
		}
	}
	for _, p := range all {
		var keys []string
		for _, n := range p.nodes {
			keys = append(keys, b.refs(n, p.skip)...)
		}
		keys = append(keys, b.exportedMethods(p.obj)...)
		b.g.byKey[p.key] = append(b.g.byKey[p.key], graphDecl{p.file, p.id, keys})
		b.g.byID[p.id] = append(b.g.byID[p.id], p.key)
	}
}

// graphBuilder builds a graph, a package at a time.
type graphBuilder struct {
	// tests is whether the graph is of a package's tests, its external ones
	// among them (testGraph), whose pkg.X the check can't resolve: an
	// exported selector it can't resolve then reaches every declaration by
	// its name, as well as every method.
	tests bool
	info  *types.Info
	pkg   *types.Package
	g     graph
	// objKey is each top-level object's and method's key.
	objKey map[types.Object]string
	// fieldKey is the key of the type that declares each field.
	fieldKey map[types.Object]string
	n        int
}

// declared is one declaration of a top-level declaration: its name, its
// declID, its key, the nodes what it reaches is in, and its object.
type declared struct {
	name  *ast.Ident
	id    string
	key   string
	nodes []ast.Node
	obj   types.Object
}

// declare gives each declaration of d its key, under its name too, and
// returns them.
func (b *graphBuilder) declare(d ast.Decl) []declared {
	var out []declared
	add := func(id *ast.Ident, byName string, nodes ...ast.Node) types.Object {
		key := "#" + strconv.Itoa(b.n)
		b.n++
		obj := b.info.Defs[id]
		if obj != nil {
			b.objKey[obj] = key
		}
		b.g.byKey[byName] = append(b.g.byKey[byName], graphDecl{keys: []string{key}})
		out = append(out, declared{name: id, key: key, nodes: nodes, obj: obj})
		return obj
	}
	switch d := d.(type) {
	case *ast.FuncDecl:
		nodes := []ast.Node{d.Type}
		if d.Recv != nil {
			nodes = append(nodes, d.Recv)
		}
		if d.Body != nil {
			nodes = append(nodes, d.Body)
		}
		byName := d.Name.Name
		if d.Recv != nil {
			byName = "." + byName
		}
		add(d.Name, byName, nodes...)
		if d.Recv == nil && runnerRoot(d.Name.Name) {
			b.g.roots = append(b.g.roots, out[len(out)-1].key)
		}
	case *ast.GenDecl:
		for _, s := range d.Specs {
			switch s := s.(type) {
			case *ast.ValueSpec:
				for _, id := range s.Names {
					add(id, id.Name, s)
					// A var's value is worked out in every run.
					if d.Tok == token.VAR && len(s.Values) > 0 {
						b.g.roots = append(b.g.roots, out[len(out)-1].key)
					}
				}
			case *ast.TypeSpec:
				add(s.Name, s.Name.Name, s)
				key := out[len(out)-1].key
				ast.Inspect(s.Type, func(n ast.Node) bool {
					if f, ok := n.(*ast.Field); ok {
						for _, id := range f.Names {
							if obj := b.info.Defs[id]; obj != nil {
								b.fieldKey[obj] = key
							}
						}
					}
					return true
				})
			}
		}
	}
	return out
}

// refs is the keys of what n refers to, outside the nodes in skip.
func (b *graphBuilder) refs(n ast.Node, skip []ast.Expr) []string {
	var keys []string
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok && slices.Contains(skip, e) {
			return false
		}
		switch n := n.(type) {
		case *ast.SelectorExpr:
			ast.Inspect(n.X, visit)
			keys = append(keys, b.ref(n.Sel, true)...)
			return false
		case *ast.Ident:
			keys = append(keys, b.ref(n, false)...)
		}
		return true
	}
	ast.Inspect(n, visit)
	return keys
}

// ref is the keys of what id refers to; sel is whether it's a selector's
// name.
func (b *graphBuilder) ref(id *ast.Ident, sel bool) []string {
	obj := b.info.Uses[id]
	if obj == nil {
		if b.info.Defs[id] != nil {
			return nil // it declares a name: a parameter, a local, a field
		}
		if sel && b.tests && id.IsExported() {
			return []string{"." + id.Name, id.Name}
		}
		if sel {
			return []string{"." + id.Name}
		}
		return []string{id.Name}
	}
	if obj.Pkg() != b.pkg {
		return nil // another package's, or the language's own
	}
	switch o := obj.(type) {
	case *types.Func:
		o = o.Origin()
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil && types.IsInterface(sig.Recv().Type()) {
			return []string{"." + o.Name()}
		}
		obj = o
	case *types.Var:
		o = o.Origin()
		if o.IsField() {
			if k, ok := b.fieldKey[o]; ok {
				return []string{k}
			}
			return nil // a field of a type declared in a function
		}
		obj = o
	}
	if k, ok := b.objKey[obj]; ok {
		return []string{k}
	}
	return nil // a name declared in a function
}

// exportedMethods is the keys of obj's exported methods, when it's a
// type's name.
func (b *graphBuilder) exportedMethods(obj types.Object) []string {
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return nil
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return nil
	}
	var keys []string
	for m := range named.Methods() {
		if k, ok := b.objKey[m]; ok && m.Exported() {
			keys = append(keys, k)
		}
	}
	return keys
}

// runnerRoot reports whether a function by that name is where a run of the
// package starts: TestMain, a test, benchmark, fuzz test or example that
// isn't a TestHarness* test of the harness alone, which a run of the
// sections never runs, or an init function.
func runnerRoot(name string) bool {
	if name == "init" {
		return true
	}
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if strings.HasPrefix(name, prefix) {
			return !strings.HasPrefix(name, "TestHarness")
		}
	}
	return false
}

// sectionsIn reads sections()'s list: each composite literal with a name
// that's a string and a run, in order, with its values but the name, so
// its run and the tools it needs.
func sectionsIn(fd *ast.FuncDecl) ([]string, map[string][]ast.Expr) {
	var names []string
	values := map[string][]ast.Expr{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		var name string
		var run ast.Expr
		var vals []ast.Expr
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			switch {
			case ok && key.Name == "name":
				if b, ok := kv.Value.(*ast.BasicLit); ok && b.Kind == token.STRING {
					if s, err := strconv.Unquote(b.Value); err == nil {
						name = s
					}
				}
			case ok && key.Name == "run":
				run = kv.Value
				vals = append(vals, kv.Value)
			default:
				vals = append(vals, kv.Value)
			}
		}
		if name != "" && run != nil && !slices.Contains(names, name) {
			names = append(names, name)
			values[name] = vals
		}
		return true
	})
	return names, values
}

// reached is the files of every declaration that keys reach.
func (g graph) reached(keys []string) map[string]bool {
	files := map[string]bool{}
	g.walk(keys, func(d graphDecl) {
		if d.file != "" {
			files[d.file] = true
		}
	})
	return files
}

// walk calls f with every declaration that keys reach, through the keys
// each declaration they reach reaches in turn.
func (g graph) walk(keys []string, f func(graphDecl)) {
	seen := map[string]bool{}
	for len(keys) > 0 {
		k := keys[len(keys)-1]
		keys = keys[:len(keys)-1]
		if seen[k] {
			continue
		}
		seen[k] = true
		for _, d := range g.byKey[k] {
			f(d)
			keys = append(keys, d.keys...)
		}
	}
}

// jobsOf is the end-to-end jobs a change to p, a file of tests/e2e, needs:
// e2e:* for every section when the runner reaches it, as a change there
// can change every section's run, or when no section reaches it, as for
// helpers only the harness's tests call, or when it isn't a Go file of the
// package's own folder, such as testdata's, or is one HEAD doesn't have;
// else e2e:S for each section S that reaches it.
func (r reach) jobsOf(p string) []string {
	sections := r.files[p]
	if r.runner[p] || len(sections) == 0 || !strings.HasSuffix(p, ".go") {
		return []string{jobE2EAll}
	}
	jobs := make([]string, len(sections))
	for i, s := range sections {
		jobs[i] = e2ePrefix + s
	}
	return jobs
}
