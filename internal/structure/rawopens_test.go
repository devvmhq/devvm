package structure

import (
	"errors"
	"go/ast"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ruleRawOpens is checkRawOpens' name, as its failures start.
const ruleRawOpens = "raw-opens"

// rawOpenNames are the selectors forbidigo's safefile rule names: os's
// Open, OpenFile, ReadFile, OpenRoot, OpenInRoot and DirFS, and an
// os.Root's Open, OpenFile, OpenRoot, ReadFile and FS.
func rawOpenNames() []string {
	return []string{"Open", "OpenFile", "ReadFile", "OpenRoot", "OpenInRoot", "DirFS", "FS"}
}

// rawOpenClasses are the kinds of exempt raw open, each a rawOpens value's
// class (structure.md's checks on owners says what each means).
func rawOpenClasses() []string {
	return []string{"write", "lock", "folder", "own", "system", "named", "probe"}
}

// nolintsForbidigo is whether c is a //nolint: comment that names
// forbidigo or all, which golangci applies to its line, or, on a line of
// its own, to the whole statement or declaration after it.
func nolintsForbidigo(c *ast.Comment) bool {
	list, ok := strings.CutPrefix(c.Text, "//nolint:")
	if !ok {
		return false
	}
	list, _, _ = strings.Cut(list, " ")
	for l := range strings.SplitSeq(list, ",") {
		if l == "forbidigo" || l == "all" {
			return true
		}
	}
	return false
}

// codeBefore are the lines of f that hold code, each with its first
// column, as the nodes that start or end there have it.
func codeBefore(fset *token.FileSet, f *ast.File) map[int]int {
	first := map[int]int{}
	note := func(p token.Pos) {
		pos := fset.Position(p)
		if c, ok := first[pos.Line]; !ok || pos.Column < c {
			first[pos.Line] = pos.Column
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n.(type) {
		case nil, *ast.Comment, *ast.CommentGroup, *ast.File:
			return n != nil
		}
		note(n.Pos())
		note(n.End() - 1)
		return true
	})
	return first
}

// rawOpenSites are f's exempt raw opens, by the function they're in
// (siteName) or the package-level var whose value holds them ("FILE: var
// NAME"): a selector rawOpenNames has, on a line a trailing nolint
// naming forbidigo (or all) exempts, the selector's own line, as
// forbidigo reports a call at its name.
func rawOpenSites(fset *token.FileSet) func(srcFile) map[string]drop {
	return func(f srcFile) map[string]drop {
		exempt, _ := forbidigoNolints(fset, f)
		sites := map[string]drop{}
		if len(exempt) == 0 {
			return sites
		}
		names := rawOpenNames()
		find := func(key string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || !slices.Contains(names, sel.Sel.Name) || !exempt[fset.Position(sel.Sel.Pos()).Line] {
					return true
				}
				if _, seen := sites[key]; !seen {
					sites[key] = drop{sel, "an exempt raw open (" + sel.Sel.Name + ")"}
				}
				return true
			})
		}
		for _, d := range f.ast.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					find(siteName(f, d), d.Body)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					vs, ok := s.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, v := range vs.Values {
						name := vs.Names[min(i, len(vs.Names)-1)].Name
						find(f.name+": var "+name, v)
					}
				}
			}
		}
		return sites
	}
}

// forbidigoNolints are f's //nolint comments that name forbidigo or all:
// the lines of code that each one ends (exempt), and those that end no
// line of code (misplaced), on a line of their own or in a doc comment,
// which golangci applies to the whole statement or declaration after
// them.
func forbidigoNolints(fset *token.FileSet, f srcFile) (exempt map[int]bool, misplaced []*ast.Comment) {
	code := codeBefore(fset, f.ast)
	exempt = map[int]bool{}
	for _, g := range f.ast.Comments {
		for _, c := range g.List {
			if !nolintsForbidigo(c) {
				continue
			}
			pos := fset.Position(c.Slash)
			if col, ok := code[pos.Line]; ok && col < pos.Column {
				exempt[pos.Line] = true
			} else {
				misplaced = append(misplaced, c)
			}
		}
	}
	return exempt, misplaced
}

// rawOpenValue is what's wrong with a rawOpens value, "" for nothing: it
// must be "CLASSES: why", one class of rawOpenClasses or several joined
// by ", ", then a why.
func rawOpenValue(v string) string {
	classes, why, ok := strings.Cut(v, ": ")
	if !ok || strings.TrimSpace(why) == "" {
		return "isn't CLASSES: why"
	}
	all := rawOpenClasses()
	for c := range strings.SplitSeq(classes, ", ") {
		if !slices.Contains(all, c) {
			return "names " + c + ", which isn't a class (" + strings.Join(all, ", ") + ")"
		}
	}
	return ""
}

// checkRawOpens: outside tests and the files rawOpenFree matches (the
// paths .golangci.yml's safefile exclusion leaves out), every raw open
// that a nolint naming forbidigo exempts from the safefile rule is in a
// function rawOpens lists, with its classes and why; a listed function
// that has none fails, and so does a value that isn't CLASSES: why, and
// a nolint naming forbidigo that isn't at the end of a line of code.
func checkRawOpens(m *module, r rules) []violation {
	in := func(f srcFile) bool { return !f.test && (r.rawOpenFree == nil || !r.rawOpenFree.MatchString(f.name)) }
	vs := siteRule{ruleRawOpens, "rawOpens", r.rawOpens, rawOpenSites(m.fset), "read through internal/safefile", "no exempt raw open"}.checkIn(m, in)
	for _, f := range m.files {
		if !in(f) {
			continue
		}
		_, misplaced := forbidigoNolints(m.fset, f)
		for _, c := range misplaced {
			vs = append(vs, violation{ruleRawOpens, m.pos(c), "a nolint naming forbidigo that ends no line of code exempts all that follows it: put the nolint at the end of the line it exempts"})
		}
	}
	for _, site := range slices.Sorted(maps.Keys(r.rawOpens)) {
		if what := rawOpenValue(r.rawOpens[site]); what != "" && strings.TrimSpace(r.rawOpens[site]) != "" {
			vs = append(vs, violation{ruleRawOpens, "rawOpens", site + "'s value " + what})
		}
	}
	return vs
}

// safefileExclusion is the regexp of paths that .golangci.yml's safefile
// exclusion leaves out: the path of the one entry under
// linters.exclusions.rules whose text is internal/safefile, which must
// be a path list, so the list of excluded paths is kept once, there.
func safefileExclusion(t *testing.T) *regexp.Regexp {
	t.Helper()
	file := filepath.Join(root, ".golangci.yml")
	data, err := os.ReadFile(file) //nolint:gosec // the repo's own .golangci.yml
	if err != nil {
		t.Fatal(err)
	}
	re, err := exclusionOf(string(data))
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return re
}

// exclusionOf is safefileExclusion's reading of a .golangci.yml's text.
// It reads the file's keys by their indentation, which is all the
// structure test needs of YAML: an entry of a list starts with "- " and
// its first key, and its other keys follow, indented below it.
func exclusionOf(config string) (*regexp.Regexp, error) {
	var path []string     // the keys a line is below, by depth
	var first [2]string   // the current entry's first key and its value
	var found [][2]string // the safefile entries' first keys
	for line := range strings.Lines(config) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		depth := (len(line) - len(strings.TrimLeft(line, " "))) / 2
		if item, ok := strings.CutPrefix(trimmed, "- "); ok {
			k, v, _ := strings.Cut(item, ":")
			first = [2]string{k, strings.TrimSpace(v)}
			path = append(path[:min(depth, len(path))], "-")
			continue
		}
		k, v, _ := strings.Cut(trimmed, ":")
		path = append(path[:min(depth, len(path))], k)
		if strings.Join(path, ".") == "linters.exclusions.rules.-.text" && strings.TrimSpace(v) == "internal/safefile" {
			found = append(found, first)
		}
	}
	switch {
	case len(found) == 0:
		return nil, errors.New("no entry under linters.exclusions.rules has text: internal/safefile")
	case len(found) > 1:
		return nil, errors.New("more than one entry under linters.exclusions.rules has text: internal/safefile")
	case found[0][0] != "path":
		return nil, errors.New("the safefile exclusion is a " + found[0][0] + ", not a path list of the places it leaves out")
	}
	return regexp.Compile(found[0][1])
}

// The safefile exclusion leaves out safefile itself, the co-signer, the
// test stubs, the build tools, the repo's own checks and tests, and
// nothing else.
func TestSafefileExclusion(t *testing.T) {
	re := safefileExclusion(t)
	for name, want := range map[string]bool{
		"internal/safefile/safefile.go":  true,
		"cmd/devvm-cosign/main.go":       true,
		"internal/cosign/vm.go":          true,
		"internal/stubtest/stub/stub.go": true,
		"internal/msg/gen/main.go":       true,
		"internal/cli/docgen/blocks.go":  true,
		"internal/testcheck/tree.go":     true,
		"internal/vm/start_test.go":      true,
		"tests/e2e/harness_test.go":      true,
		"internal/skiptest/cond.go":      false,
		"internal/vm/x.go":               false,
		"internal/tools/x.go":            false,
		"cmd/devvm/main.go":              false,
		"testdata/lint/forbidigo.go":     false,
	} {
		if got := re.MatchString(name); got != want {
			t.Errorf("the exclusion matches %s: %v, want %v", name, got, want)
		}
	}
}

// The reading of the exclusion refuses a config whose safefile entry is
// missing, doubled, a path-except, or not a regexp.
func TestExclusionOf(t *testing.T) {
	entry := func(key, re string) string {
		return "      - " + key + ": " + re + "\n        linters: [forbidigo]\n        text: internal/safefile\n"
	}
	head := "linters:\n  exclusions:\n    rules:\n"
	for name, tc := range map[string]struct {
		config string
		ok     bool
	}{
		"a path":        {head + entry("path", `^internal/safefile/|_test\.go$`), true},
		"none":          {head + "      - path: x\n        linters: [forbidigo]\n        text: other\n", false},
		"two":           {head + entry("path", "a") + entry("path", "b"), false},
		"a path-except": {head + entry("path-except", "^internal/vm/"), false},
		"a bad regexp":  {head + entry("path", "(unclosed"), false},
		"another section's text": {"linters:\n  settings:\n    x:\n      - path: a\n        text: internal/safefile\n" + head +
			entry("path", "a"), true},
	} {
		_, err := exclusionOf(tc.config)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
	}
}

// rawOpenCases break and keep raw-opens.
func rawOpenCases() []ruleCase {
	file := func(body string) map[string]string {
		return map[string]string{"a/a.go": "package a\n\nimport \"os\"\n\n" + body}
	}
	listed := func(v string) rules { return rules{rawOpens: map[string]string{"a/a.go: read": v}} }
	const read = "func read() ([]byte, error) { return os.ReadFile(\"f\") } //nolint:forbidigo // devvm's own\n"
	return []ruleCase{
		{
			name:  "an unlisted exempt raw open",
			files: file(read),
			want:  &want{ruleRawOpens, "list a/a.go: read in rawOpens"},
		},
		{
			name:  "an unlisted raw open exempt by nolint:all",
			files: file("func read() ([]byte, error) { return os.ReadFile(\"f\") } //nolint:all // devvm's own\n"),
			want:  &want{ruleRawOpens, "list a/a.go: read in rawOpens"},
		},
		{
			name:  "an os.Root's method on a root from elsewhere",
			files: file("func read(r *os.Root) ([]byte, error) {\n\tx := r\n\treturn x.ReadFile(\"f\") //nolint:forbidigo // devvm's own\n}\n"),
			want:  &want{ruleRawOpens, "list a/a.go: read in rawOpens"},
		},
		{
			name:  "a function value in a package-level var",
			files: file("var open = os.Open //nolint:forbidigo // devvm's own\n"),
			r:     rules{allowedVars: map[string]string{"a.open": "a fixture's var, for this rule alone"}},
			want:  &want{ruleRawOpens, "list a/a.go: var open in rawOpens"},
		},
		{
			name:  "a listed raw open",
			files: file(read),
			r:     listed("own: devvm's own file"),
		},
		{
			name:  "a listed raw open of two classes",
			files: file(read),
			r:     listed("own, write: devvm's own file; and the new file it's copied to"),
		},
		{
			name:  "a listed function with none",
			files: file("func read() ([]byte, error) { return nil, nil }\n"),
			r:     listed("own: devvm's own file"),
			want:  &want{ruleRawOpens, "a/a.go: read has no exempt raw open: take it out"},
		},
		{
			name:  "a raw open with no nolint is forbidigo's, not this rule's",
			files: file("func read() ([]byte, error) { return os.ReadFile(\"f\") }\n"),
		},
		{
			name:  "a class that isn't one",
			files: file(read),
			r:     listed("mine: devvm's own file"),
			want:  &want{ruleRawOpens, "names mine, which isn't a class"},
		},
		{
			name:  "a value with no why",
			files: file(read),
			r:     listed("own"),
			want:  &want{ruleRawOpens, "isn't CLASSES: why"},
		},
		{
			name:  "a nolint on a line of its own",
			files: file("func read() ([]byte, error) {\n\t//nolint:forbidigo // devvm's own\n\treturn os.ReadFile(\"f\")\n}\n"),
			want:  &want{ruleRawOpens, "put the nolint at the end of the line it exempts"},
		},
		{
			name:  "a nolint in a function's doc comment",
			files: file("//nolint:forbidigo // devvm's own\nfunc read() ([]byte, error) { return os.ReadFile(\"f\") }\n"),
			want:  &want{ruleRawOpens, "put the nolint at the end of the line it exempts"},
		},
		{
			name:  "a nolint for another linter",
			files: file("func read() ([]byte, error) { return os.ReadFile(\"f\") } //nolint:gosec // devvm's own\n"),
		},
		{
			name:  "a file the exclusion leaves out",
			files: map[string]string{"b/b.go": "package b\n\nimport \"os\"\n\n" + strings.ReplaceAll(read, "read", "rd")},
			r:     rules{rawOpenFree: regexp.MustCompile(`^b/`)},
		},
		{
			name:  "a test file",
			files: map[string]string{"a/a_test.go": "package a\n\nimport \"os\"\n\n" + read},
		},
	}
}
