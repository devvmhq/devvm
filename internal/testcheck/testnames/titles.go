package testnames

import (
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
)

// e2eDir is the end-to-end tests' package, from the repository's root.
const e2eDir = "tests/e2e"

// The harness's calls that take a check's title first.
const (
	checkCall = "Check"
	skipCall  = "SkipCheck"
)

// Forms says what a title may be, for a Problem's reader.
const Forms = "a title is a constant, a parameter that every caller passes a constant, or a field of a table written in the for that ranges over it"

// Problem is a check whose title can't be known without running it, or
// isn't its own.
type Problem struct {
	Pos  string // file:line
	Text string
}

// E2ETitles are the titles of tree's end-to-end checks, each one the first
// argument of a Check, with the targets it's built for, and
// the problems of those it can't tell or that two checks share, or one
// check that runs twice, as its function is called twice. A title is one
// of:
//   - a constant expression;
//   - a parameter of the function it's in, alone or joined to constants,
//     when that function is only ever called, each time with a constant
//     there;
//   - the value of a for that ranges over a slice or array literal, or a
//     field of it, alone or joined to constants.
//
// Each OS's files are read apart, as two OSes' files may each have a check
// of one title. A SkipCheck and a Check of one title in one function are
// one check, skipped where it can't run.
func E2ETitles(tree Tree) (map[string]Targets, []Problem, error) {
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for p, text := range tree {
		if path.Dir(p) != e2eDir || !strings.HasSuffix(p, ".go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, text, parser.SkipObjectResolution)
		if err != nil {
			return nil, nil, err
		}
		files[p] = f
	}
	titles, problems := map[string]Targets{}, map[Problem]bool{}
	for _, target := range allTargets() {
		goos, goarch, _ := strings.Cut(target, "/")
		var built []*ast.File
		for _, p := range slices.Sorted(maps.Keys(files)) {
			if Builds(tree, p, goos, goarch) {
				built = append(built, files[p])
			}
		}
		r := newTitleReader(fset, built)
		for _, g := range r.given(built) {
			// A skip alone checks nothing, so its title isn't a check's.
			if g.call == checkCall && !slices.Contains(titles[g.title], target) {
				titles[g.title] = append(titles[g.title], target)
			}
		}
		for _, p := range r.problems {
			problems[p] = true
		}
	}
	sorted := slices.SortedFunc(maps.Keys(problems), func(a, b Problem) int {
		return strings.Compare(a.Pos+a.Text, b.Pos+b.Text)
	})
	return titles, sorted, nil
}

// Builds reports whether the file p of tree builds for goos and goarch as
// scripts/test.sh runs its package's tests: with cgo, the race detector but
// for assets, and the e2e tag for tests/e2e alone.
func Builds(tree Tree, p, goos, goarch string) bool {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = goos, goarch, true
	switch path.Dir(p) {
	case "assets":
	case e2eDir:
		ctx.BuildTags = []string{"race", "e2e"}
	default:
		ctx.BuildTags = []string{"race"}
	}
	ctx.JoinPath = path.Join
	ctx.OpenFile = func(name string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(tree[name])), nil
	}
	ok, err := ctx.MatchFile(path.Dir(p), path.Base(p))
	return err != nil || ok
}

// titleReader works out the titles of one OS's files.
type titleReader struct {
	fset *token.FileSet
	info *types.Info
	// calls are each function's and method's calls, and values its uses as
	// anything else.
	calls    map[types.Object][]site
	values   map[types.Object][]*ast.Ident
	problems []Problem
}

// site is a call, with where it is: the function it's in, nil for none, the
// loops around it there, outermost first, and how many function literals
// that are given a name, whose calls can't be counted, it's in.
type site struct {
	call  *ast.CallExpr
	fn    *ast.FuncDecl
	loops []ast.Stmt
	named int
}

// give is one title a call gives.
type give struct {
	title string
	from  site   // the check's call, or the caller's that passes the title
	again string // why it's given more than once, or ""
	fn    *ast.FuncDecl
	call  string // checkCall or skipCall
}

// newTitleReader type-checks files, with every import empty
// (EmptyImporter), as the titles need the package's own names alone.
func newTitleReader(fset *token.FileSet, files []*ast.File) *titleReader {
	r := &titleReader{
		fset: fset,
		info: &types.Info{
			Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
			Types: map[ast.Expr]types.TypeAndValue{},
		},
		calls: map[types.Object][]site{}, values: map[types.Object][]*ast.Ident{},
	}
	conf := types.Config{Importer: EmptyImporter{}, Error: func(error) {}, FakeImportC: true}
	// Its error is dropped: the imports are empty, so it errs, and a title that needs one isn't a constant.
	_, _ = conf.Check(e2eDir, fset, files, r.info)
	called := map[*ast.Ident]bool{}
	for _, f := range files {
		eachCall(f, func(s site) {
			var id *ast.Ident
			switch fun := ast.Unparen(s.call.Fun).(type) {
			case *ast.Ident:
				id = fun
			case *ast.SelectorExpr:
				id = fun.Sel
			}
			if id != nil && r.info.Uses[id] != nil {
				called[id] = true
				r.calls[r.info.Uses[id]] = append(r.calls[r.info.Uses[id]], s)
			}
		})
	}
	for id, obj := range r.info.Uses {
		if !called[id] {
			r.values[obj] = append(r.values[obj], id)
		}
	}
	return r
}

// eachCall calls visit with each call in f.
func eachCall(f *ast.File, visit func(site)) {
	var fn *ast.FuncDecl
	var loops []ast.Stmt
	var nodes []ast.Node
	named := 0
	// givenName is whether the last of nodes, a function literal, is what a
	// variable is given.
	givenName := func() bool {
		if _, ok := nodes[len(nodes)-1].(*ast.FuncLit); !ok || len(nodes) < 2 {
			return false
		}
		switch nodes[len(nodes)-2].(type) {
		case *ast.AssignStmt, *ast.ValueSpec:
			return true
		}
		return false
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			switch nodes[len(nodes)-1].(type) {
			case *ast.RangeStmt, *ast.ForStmt:
				loops = loops[:len(loops)-1]
			case *ast.FuncDecl:
				fn = nil
			}
			if givenName() {
				named--
			}
			nodes = nodes[:len(nodes)-1]
			return true
		}
		nodes = append(nodes, n)
		if givenName() {
			named++
		}
		switch n := n.(type) {
		case *ast.FuncDecl:
			fn = n
		case *ast.RangeStmt:
			loops = append(loops, n)
		case *ast.ForStmt:
			loops = append(loops, n)
		case *ast.CallExpr:
			visit(site{n, fn, slices.Clone(loops), named})
		}
		return true
	})
}

// repeats is why the call s runs more than once, or "": a loop around it
// that titled, its title's own, doesn't hold, or its function, or a caller
// of its function's, that's called more than once. A function passed as a
// value, as a section's is, counts as called once for each.
func (r *titleReader) repeats(s site, titled []ast.Stmt) string {
	seen := map[types.Object]bool{}
	for {
		for _, l := range s.loops {
			if !slices.Contains(titled, l) {
				return "in the loop at " + r.at(l.Pos())
			}
		}
		if s.fn == nil {
			return ""
		}
		obj := r.info.Defs[s.fn.Name]
		calls := r.calls[obj]
		if n := len(calls) + len(r.values[obj]); n > 1 {
			return fmt.Sprintf("each of the %d times %s is called", n, s.fn.Name.Name)
		}
		if len(calls) == 0 || seen[obj] {
			return ""
		}
		seen[obj] = true
		s, titled = calls[0], nil
	}
}

// problem adds a problem at pos.
func (r *titleReader) problem(pos token.Pos, format string, args ...any) {
	r.problems = append(r.problems, Problem{r.at(pos), fmt.Sprintf(format, args...)})
}

// at is pos as file:line.
func (r *titleReader) at(pos token.Pos) string {
	p := r.fset.Position(pos)
	return p.Filename + ":" + strconv.Itoa(p.Line)
}

// given is every title that files' checks give, in order, a problem for
// each that two checks give, and for a check that's used as a value.
func (r *titleReader) given(files []*ast.File) []give {
	r.checkValues(files)
	var all []give
	for _, f := range files {
		eachCall(f, func(s site) {
			if r.isCheck(s.call) && (s.fn == nil || !isHarness(s.fn)) {
				all = append(all, r.givenBy(s)...)
			}
		})
	}
	first := map[string]give{}
	paired := map[string]bool{}
	for _, g := range all {
		a, ok := first[g.title]
		switch {
		case !ok:
			first[g.title] = g
		case a.fn == g.fn && a.call != g.call && !paired[g.title]:
			paired[g.title] = true // the skip of the check, and the check
		default:
			r.problem(g.from.call.Pos(), "the title %q is also given at %s: a title is one check's, so its removal shows", g.title, r.at(a.from.call.Pos()))
		}
	}
	return all
}

// isCheck reports whether call is a Check or a SkipCheck of the harness's
// type, S: on a type that embeds S too, and not another type's own Check.
func (r *titleReader) isCheck(call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	return ok && len(call.Args) > 0 && isCheckMethod(r.info.Uses[sel.Sel])
}

// isCheckMethod reports whether obj is the harness's S.Check or
// S.SkipCheck.
func isCheckMethod(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Name() != checkCall && fn.Name() != skipCall {
		return false
	}
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	typ := recv.Type()
	if p, ok := typ.(*types.Pointer); ok {
		typ = p.Elem()
	}
	named, ok := typ.(*types.Named)
	return ok && named.Obj().Name() == "S"
}

// checkValues adds a problem for each use of S.Check or S.SkipCheck in
// files that isn't a call of it, as the calls of a value can't be told.
func (r *titleReader) checkValues(files []*ast.File) {
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && isHarness(fd) {
				continue
			}
			ast.Inspect(d, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if obj := r.info.Uses[id]; isCheckMethod(obj) && slices.Contains(r.values[obj], id) {
					r.problem(id.Pos(), "%s is used as a value, so its calls' titles can't be told: call it", id.Name)
				}
				return true
			})
		}
	}
}

// isHarness reports whether fd is one of the harness's own methods, whose
// calls pass on a check's title, or one of its tests, whose checks are what
// they test it with.
func isHarness(fd *ast.FuncDecl) bool {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return strings.HasPrefix(fd.Name.Name, "TestHarness")
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == "S"
}

// givenBy is the titles that the check at s gives.
func (r *titleReader) givenBy(s site) []give {
	name := ast.Unparen(s.call.Fun).(*ast.SelectorExpr).Sel.Name //nolint:forcetypeassert // as isCheck found
	if s.fn == nil || s.named > 0 {
		r.problem(s.call.Pos(), "a %s in a function literal that has a name, whose calls can't be counted: make it a function", name)
		return nil
	}
	gives, err := r.titlesOf(s)
	if err != nil {
		r.problem(s.call.Pos(), "a %s's title can't be told: %v: %s", name, err, Forms)
	}
	for i := range gives {
		g := &gives[i]
		g.fn, g.call = s.fn, name
		if g.again != "" && g.call == checkCall {
			r.problem(g.from.call.Pos(), "the title %q is given more than once, %s: a title is one check's, so its removal shows", g.title, g.again)
		}
	}
	return gives
}

// bound is what a title's variables stand for: the expression each is, in
// one round of a range or one call.
type bound map[types.Object]ast.Expr

// titlesOf is the titles that the check at s gives.
func (r *titleReader) titlesOf(s site) ([]give, error) {
	expr := s.call.Args[0]
	uses := map[types.Object]bool{}
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			uses[r.info.Uses[id]] = true
		}
		return true
	})
	rounds := []bound{{}}
	var titled []ast.Stmt // the loops whose rounds each give a title of their own
	for _, l := range s.loops {
		rs, ok := l.(*ast.RangeStmt)
		if !ok {
			continue
		}
		id, ok := rs.Value.(*ast.Ident)
		if !ok || !uses[r.info.Defs[id]] {
			continue
		}
		lit, ok := ast.Unparen(rs.X).(*ast.CompositeLit)
		if _, isMap := r.info.TypeOf(rs.X).(*types.Map); !ok || isMap {
			return nil, fmt.Errorf("%s ranges over no slice or array written there", id.Name)
		}
		titled = append(titled, rs)
		var next []bound
		for _, b := range rounds {
			for _, v := range elements(lit) {
				b := maps.Clone(b)
				b[r.info.Defs[id]] = v
				next = append(next, b)
			}
		}
		rounds = next
	}
	callers, err := r.callers(s.fn, uses)
	if err != nil {
		return nil, err
	}
	again := r.repeats(s, titled)
	if len(callers) > 0 {
		// Each call gives titles of its own, so only the loops here repeat one.
		again = r.repeats(site{call: s.call, loops: s.loops}, titled)
	} else {
		callers = []caller{{from: s}}
	}
	var gives []give
	for _, c := range callers {
		for _, b := range rounds {
			b := maps.Clone(b)
			maps.Copy(b, c.args)
			title, err := r.eval(expr, b)
			if err != nil {
				return nil, err
			}
			g := give{title: title, from: c.from, again: again}
			if again == "" && c.args != nil {
				g.again = r.repeats(c.from, nil)
			}
			gives = append(gives, g)
		}
	}
	return gives, nil
}

// caller is a call of the function that a check is in, and what it passes
// for the parameters that the check's title uses.
type caller struct {
	from site
	args bound
}

// callers are the calls of fd, when a title that uses the objects in uses
// uses one of fd's parameters, and none otherwise. It's an error when fd is
// a method, or is used as anything but a call's function, as not every call
// can be seen then, or is never called.
func (r *titleReader) callers(fd *ast.FuncDecl, uses map[types.Object]bool) ([]caller, error) {
	params := map[int]types.Object{}
	i := 0
	for _, field := range fd.Type.Params.List {
		for _, id := range field.Names {
			if obj := r.info.Defs[id]; obj != nil && uses[obj] && fd.Recv == nil {
				params[i] = obj
			}
			i++
		}
	}
	if len(params) == 0 {
		return nil, nil
	}
	fn := r.info.Defs[fd.Name]
	switch {
	case len(r.values[fn]) > 0:
		return nil, fmt.Errorf("%s is passed as a value at %s, so its calls can't all be seen", fd.Name.Name, r.at(r.values[fn][0].Pos()))
	case len(r.calls[fn]) == 0:
		return nil, fmt.Errorf("nothing calls %s", fd.Name.Name)
	}
	var out []caller
	for _, s := range r.calls[fn] {
		c := caller{s, bound{}}
		for i, obj := range params {
			if i >= len(s.call.Args) {
				return nil, fmt.Errorf("the call at %s passes no title", r.at(s.call.Pos()))
			}
			c.args[obj] = s.call.Args[i]
		}
		out = append(out, c)
	}
	return out, nil
}

// elements is a slice or array literal's values.
func elements(lit *ast.CompositeLit) []ast.Expr {
	values := make([]ast.Expr, len(lit.Elts))
	for i, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			e = kv.Value
		}
		values[i] = e
	}
	return values
}

// errNotConstant is a title that only a run knows.
var errNotConstant = errors.New("isn't known without running it")

// eval is expr's text, with b's variables.
func (r *titleReader) eval(expr ast.Expr, b bound) (string, error) {
	if v := r.info.Types[expr].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v), nil
	}
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return r.eval(x.X, b)
	case *ast.BinaryExpr:
		left, err := r.eval(x.X, b)
		if err != nil {
			return "", err
		}
		right, err := r.eval(x.Y, b)
		if err == nil && x.Op != token.ADD {
			err = errNotConstant
		}
		return left + right, err
	case *ast.Ident:
		if v, ok := b[r.info.Uses[x]]; ok {
			return r.eval(v, nil)
		}
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		if !ok {
			break
		}
		if v, ok := b[r.info.Uses[id]].(*ast.CompositeLit); ok {
			if f := r.field(v, x.Sel.Name); f != nil {
				return r.eval(f, nil)
			}
		}
	}
	return "", fmt.Errorf("%s %w", types.ExprString(expr), errNotConstant)
}

// field is the value a struct literal gives its field name, or nil.
func (r *titleReader) field(lit *ast.CompositeLit, name string) ast.Expr {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == name {
				return kv.Value
			}
		}
	}
	typ := r.info.TypeOf(lit)
	if typ == nil {
		return nil
	}
	st, ok := typ.Underlying().(*types.Struct)
	if !ok || st.NumFields() != len(lit.Elts) {
		return nil
	}
	for i := range st.NumFields() {
		if _, keyed := lit.Elts[i].(*ast.KeyValueExpr); st.Field(i).Name() == name && !keyed {
			return lit.Elts[i]
		}
	}
	return nil
}

// EmptyImporter imports every package as an empty one, named by the last
// part of its path that isn't a major version, for a type-check that needs
// one package's own names alone.
type EmptyImporter struct{}

// Import is an empty package for p.
func (EmptyImporter) Import(p string) (*types.Package, error) {
	name := path.Base(p)
	if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		name = path.Base(path.Dir(p))
	}
	name, _, _ = strings.Cut(name, ".")
	pkg := types.NewPackage(p, strings.TrimPrefix(name, "go-"))
	pkg.MarkComplete()
	return pkg, nil
}
