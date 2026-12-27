package structure

import (
	"go/ast"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// ruleSkips is checkSkips' name, as its failures start.
const ruleSkips = "test-skips"

// skipTestPkg is the package that skips a test, for a condition.
const skipTestPkg = "internal/skiptest"

// checkSkips: test code skips through skiptest.Skip alone, so every skip
// has a condition that the skip report can hold to testdata/skips.txt. It
// goes by the methods' names, so no other type in test code has one named
// Skip, Skipf or SkipNow.
func checkSkips(m *module) []violation {
	skips := func(name string) bool { return slices.Contains([]string{"Skip", "Skipf", "SkipNow"}, name) }
	const use = "skip with skiptest.Skip or skiptest.NeedTool, for a condition, and list the skip in testdata/skips.txt"
	var vs []violation
	for _, f := range m.files {
		if f.dir == skipTestPkg || !f.test && !testnames.IsTestHelper(f.dir) {
			continue
		}
		own := importName(f, m.path+"/"+skipTestPkg)
		ast.Inspect(f.ast, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Recv != nil && skips(n.Name.Name) {
					vs = append(vs, violation{ruleSkips, m.pos(n), "a method " + n.Name.Name + " in test code, which reads as a test's skip: give it another name"})
				}
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); skips(n.Sel.Name) && (!ok || own == "" || x.Name != own) {
					vs = append(vs, violation{ruleSkips, m.pos(n), "a bare " + n.Sel.Name + ": " + use})
				}
			}
			return true
		})
	}
	return vs
}

// skipsDoc is test-skips' row of the checks on owners (ownerDocs).
func skipsDoc() ownerDoc {
	return ownerDoc{
		check: "the structure test's `test-skips`",
		owner: "`internal/skiptest`, whose `Skip` skips a test for one of a fixed set of conditions, most of which it checks itself, so each skip can be held to `testdata/skips.txt` ([Skips](tests.md#skips)). " +
			"In a test, or in a package for tests, any use of a method named `Skip`, `Skipf` or `SkipNow` fails, and so does a method declared by one of those names, as the check goes by the name",
		elsewhere: "nowhere: a CLI script skips with testscript's own conditions, which `TestScriptSkips` in `internal/cli` holds to the same set",
	}
}

// skipCases break and keep test-skips.
func skipCases() []ruleCase {
	file := func(name, body string) map[string]string {
		return map[string]string{name: "package a\n\nimport (\n\t\"testing\"\n\n\tst \"example.com/m/internal/skiptest\"\n)\n\nvar _ = st.Root\n\n" + body}
	}
	breaks := func(name, path, body, text string) ruleCase {
		return ruleCase{name: name, files: file(path, body), want: &want{ruleSkips, text}}
	}
	return []ruleCase{
		breaks("a test's own skip", "a/a_test.go", "func TestA(t *testing.T) { t.Skip(\"x\") }\n", "a bare Skip: skip with skiptest.Skip"),
		breaks("a benchmark's", "a/a_test.go", "func BenchmarkA(b *testing.B) { b.Skipf(\"x\") }\n", "a bare Skipf"),
		breaks("a field's", "a/a_test.go", "type f struct{ t *testing.T }\n\nfunc (f f) x() { f.t.SkipNow() }\n", "a bare SkipNow"),
		breaks("one passed as a value", "a/a_test.go", "func x(t *testing.T) { f := t.SkipNow; f() }\n", "a bare SkipNow"),
		{
			name:  "one in a package for tests",
			files: map[string]string{"internal/atest/a.go": "package atest\n\nimport \"testing\"\n\nfunc Need(t *testing.T) { t.Skip() }\n"},
			want:  &want{ruleSkips, "a bare Skip"},
		},
		breaks("a method named for one", "a/a_test.go", "type s struct{}\n\nfunc (s) Skip() {}\n", "a method Skip in test code"),
		{name: "skiptest's, its import renamed", files: file("a/a_test.go", "func TestA(t *testing.T) { st.Skip(t, st.Root(), \"x\") }\n")},
		{name: "in skiptest", files: map[string]string{"internal/skiptest/a.go": "package skiptest\n\nimport \"testing\"\n\nfunc Skip(t testing.TB) { t.Skip() }\n"}},
		{name: "outside tests", files: map[string]string{"a/a.go": "package a\n\ntype T struct{}\n\nfunc (T) Skip() {}\n\nfunc f(t T) { t.Skip() }\n"}},
	}
}

// Every end-to-end check's title is known without a run, and is one
// check's, so scripts/test.sh can tell when a check is removed.
func TestE2ETitles(t *testing.T) {
	const dir = "tests/e2e"
	names, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	tree := testnames.Tree{}
	for _, name := range names {
		text, err := os.ReadFile(name) //nolint:gosec // the repo's own file
		if err != nil {
			t.Fatal(err)
		}
		tree[path.Join(dir, filepath.Base(name))] = string(text)
	}
	titles, problems, err := testnames.E2ETitles(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(titles) < 100 {
		t.Errorf("only %d titles found: the checks are read another way than they're written", len(titles))
	}
	for _, p := range problems {
		t.Errorf("e2e-titles: %s: %s", p.Pos, p.Text)
	}
}
