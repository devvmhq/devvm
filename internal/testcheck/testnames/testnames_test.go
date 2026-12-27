package testnames

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// TestWants checks which files a tree holds.
func TestWants(t *testing.T) {
	for p, want := range map[string]bool{
		"internal/vm/a_test.go":              true,
		"a_test.go":                          true,
		"internal/vm/_a_test.go":             false,
		"_old/a_test.go":                     false,
		".x/a_test.go":                       false,
		"internal/vm/a.go":                   false,
		"internal/x/testdata/m/a_test.go":    false,
		"testdata/script/clone.txtar":        true,
		"testdata/script/clone.txt":          true,
		"testdata/script/README.md":          false,
		"internal/testdata/script/x.txtar":   false,
		"testdata/script/deeper/clone.txtar": false,
	} {
		if got := Wants(p); got != want {
			t.Errorf("Wants(%q) = %v", p, got)
		}
	}
}

// TestFuncs checks that every OS's tests, fuzz targets and examples are
// listed, each with the targets that a file of its builds for, and nothing
// go test wouldn't run.
func TestFuncs(t *testing.T) {
	got, err := Funcs(Tree{
		"b/b_test.go":                 "package b\nfunc TestB(t *testing.T) {}\nfunc Testing() {}\nfunc TestMain(m *testing.M) {}\nfunc FuzzB(f *testing.F) {}\nfunc BenchmarkB(b *testing.B) {}\n",
		"b/x_test.go":                 "package b_test\nfunc Example() {}\nfunc Example_two() {}\nfunc Test1(t *testing.T) {}\n",
		"a/a_darwin_test.go":          "package a\nfunc TestA(t *testing.T) {}\n",
		"a/a_linux_test.go":           "package a\nfunc TestA(t *testing.T) {}\ntype T int\nfunc (T) TestMethod() {}\n",
		"a/old_test.go":               "//go:build ignore\n\npackage a\nfunc TestOld(t *testing.T) {}\n",
		"a/m_arm64_test.go":           "//go:build darwin\n\npackage a\nfunc TestMac(t *testing.T) {}\n",
		"a/cgo_test.go":               "//go:build cgo\n\npackage a\nfunc TestCgo(t *testing.T) {}\n",
		"testdata/script/clone.txtar": "",
	})
	all := allTargets()
	want := map[Func]Targets{
		{"a", "TestA"}: all, {"a", "TestOld"}: {}, {"a", "TestMac"}: {"darwin/arm64"}, {"a", "TestCgo"}: all,
		{"b", "Example"}: all, {"b", "Example_two"}: all, {"b", "FuzzB"}: all, {"b", "Test1"}: all, {"b", "TestB"}: all,
	}
	if err != nil || !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("%v, %v; want %v", got, err, want)
	}
	if lost := (Targets{"linux/amd64"}).Lost(Targets{"darwin/arm64", "linux/amd64"}); !slices.Equal(lost, Targets{"darwin/arm64"}) {
		t.Errorf("lost %v", lost)
	}
	if _, err := Funcs(Tree{"a/a_test.go": "package"}); err == nil {
		t.Error("a file that doesn't parse: no error")
	}
}

// TestScripts checks the scripts' names.
func TestScripts(t *testing.T) {
	got := Scripts(Tree{"testdata/script/b.txt": "", "testdata/script/a.txtar": "", "x/a_test.go": ""})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("%v", got)
	}
}

// harness is the file of the end-to-end tests that has the checks' methods.
const harness = "package e2e\n\nfunc (s *S) Check(title string, fn any) { s.SkipCheck(title, \"\") }\nfunc (s *S) SkipCheck(title, why string) {}\n"

// e2e is a tree of the harness and one end-to-end test file.
func e2e(body string) Tree {
	return Tree{
		"tests/e2e/s_test.go": harness,
		"tests/e2e/a_test.go": "//go:build e2e\n\npackage e2e\n\nimport \"fmt\"\n\ntype S struct{}\n\n" + body,
	}
}

// TestE2ETitles checks the titles of each form, and that a title of no
// form, or one that two checks give, is a problem.
func TestE2ETitles(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		titles     []string
		problem    string // what the one problem's text holds, "" for none
	}{
		{name: "a literal", body: `func f(s *S) { s.Check("a, \"b\"", nil) }`, titles: []string{`a, "b"`}},
		{name: "constants", body: "const pkg = \"p\"\nfunc f(s *S) {\n\tconst title = pkg + \" and \" + `c`\n\ts.Check(title, nil)\n}", titles: []string{"p and c"}},
		{
			name: "a parameter", body: "func f(s *S, what string) { s.Check(\"the \"+what, nil) }\nfunc g(s *S) {\n\tf(s, \"x\")\n\tf(s, \"y\")\n}",
			titles: []string{"the x", "the y"},
		},
		{
			name: "tables", body: "func f(s *S) {\n\tfor _, c := range []struct{ a, b string }{{\"x\", \"1\"}, {b: \"2\", a: \"y\"}} {\n" +
				"\t\tfor _, d := range [...]string{\"p\", \"q\"} {\n\t\t\ts.Check(c.a+c.b+\" \"+d, nil)\n\t\t}\n\t}\n}",
			titles: []string{"x1 p", "x1 q", "y2 p", "y2 q"},
		},
		{name: "a check and its skip", body: "func f(s *S) {\n\tif true {\n\t\ts.SkipCheck(\"a\", \"why\")\n\t\treturn\n\t}\n\ts.Check(\"a\", nil)\n}", titles: []string{"a"}},
		{name: "the harness's test", body: "func TestHarnessX(t int) {\n\tfor range 2 {\n\t\t_ = func(s *S) { s.Check(\"a\", nil) }\n\t}\n}"},
		{name: "another type's Check", body: "type keys struct{}\nfunc (keys) Check(sums []byte) {}\nfunc f(k keys, sums []byte) {\n\tk.Check(sums)\n\tother.Keys().Check(sums)\n}"},
		{name: "a field's", body: "type vm struct{ s *S }\nfunc f(v vm) { v.s.Check(\"a\", nil) }", titles: []string{"a"}},
		{name: "the harness's own", body: "func (s *S) Again(title string) {\n\tcheck := s.Check\n\tcheck(title, nil)\n\ts.Check(title, nil)\n}"},
		{name: "an embedded S's", body: "type vm struct{ *S }\nfunc f(v vm) { v.Check(\"a\", nil) }", titles: []string{"a"}},
		{name: "an alias's", body: "type t = S\nfunc f(s *t) { s.Check(\"a\", nil) }", titles: []string{"a"}},
		{name: "in parentheses", body: "func f(s *S) { (s.Check)(\"a\", nil) }", titles: []string{"a"}},
		{name: "a method value", body: "func f(s *S) {\n\tcheck := s.Check\n\tcheck(\"a\", nil)\n}", problem: "Check is used as a value"},
		{name: "a method expression", body: "var check = (*S).SkipCheck", problem: "SkipCheck is used as a value"},
		{name: "a method expression called", body: "func f(s *S) { (*S).Check(s, \"a\", nil) }", problem: "a Check's title can't be told"},
		{name: "a type of its own Check, with an S in it", body: "type vm struct{ *S }\nfunc (vm) Check(sums []byte) {}\nfunc f(v vm) { v.Check(nil) }"},
		{name: "Sprintf", body: `func f(s *S) { s.Check(fmt.Sprintf("%d", 1), nil) }`, problem: "isn't known without running it"},
		{name: "a variable", body: "func f(s *S) {\n\ttitle := \"a\"\n\ts.Check(title, nil)\n}", problem: "isn't known without running it"},
		{name: "a variable passed on", body: "func f(s *S, title string) { s.Check(title, nil) }\nfunc g(s *S) {\n\tv := \"x\"\n\tf(s, v)\n}", problem: "isn't known without running it"},
		{name: "a parameter passed on twice", body: "func f(s *S, a string) { s.Check(a, nil) }\nfunc g(s *S, b string) { f(s, b) }\nfunc h(s *S) { g(s, \"x\") }", problem: "isn't known without running it"},
		{name: "a function passed as a value", body: "func f(s *S, a string) { s.Check(a, nil) }\nfunc g(s *S) {\n\tf(s, \"x\")\n\th := f\n\t_ = h\n}", problem: "is passed as a value"},
		{name: "a function never called", body: "func f(s *S, a string) { s.Check(a, nil) }", problem: "nothing calls f"},
		{name: "a method's parameter", body: "type v int\nfunc (v) f(s *S, a string) { s.Check(a, nil) }", problem: "isn't known without running it"},
		{name: "a table elsewhere", body: "func f(s *S) {\n\tl := []string{\"a\"}\n\tfor _, a := range l {\n\t\ts.Check(a, nil)\n\t}\n}", problem: "ranges over no slice"},
		{name: "two of one title", body: "func f(s *S) {\n\ts.Check(\"a\", nil)\n\ts.Check(\"a\", nil)\n}", titles: []string{"a"}, problem: "is also given at tests/e2e/a_test.go:10"},
		{name: "a skip elsewhere", body: "func f(s *S) { s.Check(\"a\", nil) }\nfunc g(s *S) { s.SkipCheck(\"a\", \"\") }", titles: []string{"a"}, problem: "is also given"},
		{name: "a check that runs twice", body: "func f(s *S, a string) { s.Check(\"a\", nil) }\nfunc g(s *S) {\n\tf(s, \"x\")\n\tf(s, \"y\")\n}", titles: []string{"a"}, problem: "each of the 2 times f is called"},
		{name: "a method's check that runs twice", body: "type v int\nfunc (v) f(s *S) { s.Check(\"a\", nil) }\nfunc g(s *S) {\n\tv(1).f(s)\n\tv(2).f(s)\n}", titles: []string{"a"}, problem: "each of the 2 times f is called"},
		{name: "a check whose caller runs twice", body: "func f(s *S) { s.Check(\"a\", nil) }\nfunc g(s *S) { f(s) }\nfunc h(s *S) {\n\tg(s)\n\tg(s)\n}", titles: []string{"a"}, problem: "each of the 2 times g is called"},
		{name: "a title passed on by a caller that runs twice", body: "func f(s *S, a string) { s.Check(a, nil) }\nfunc g(s *S) { f(s, \"a\") }\nfunc h(s *S) {\n\tg(s)\n\tg(s)\n}", titles: []string{"a"}, problem: "each of the 2 times g is called"},
		{name: "a constant in a range", body: "func f(s *S) {\n\tfor _, v := range []string{\"x\", \"y\"} {\n\t\t_ = v\n\t\ts.Check(\"a\", nil)\n\t}\n}", titles: []string{"a"}, problem: "in the loop at tests/e2e/a_test.go:10"},
		{name: "a constant in a for", body: "func f(s *S) {\n\tfor i := 0; i < 2; i++ {\n\t\ts.Check(\"a\", nil)\n\t}\n}", titles: []string{"a"}, problem: "in the loop at"},
		{name: "a parameter in a loop", body: "func f(s *S, a string) {\n\tfor range 2 {\n\t\ts.Check(a, nil)\n\t}\n}\nfunc g(s *S) { f(s, \"a\") }", titles: []string{"a"}, problem: "in the loop at"},
		{name: "a function passed as a section", body: "func f(s *S) { s.Check(\"a\", nil) }\nfunc sections() []func(*S) { return []func(*S){f} }\nfunc g() {\n\t_ = sections()\n\t_ = sections()\n}", titles: []string{"a"}},
		{name: "a function passed as two sections", body: "func f(s *S) { s.Check(\"a\", nil) }\nfunc sections() []func(*S) { return []func(*S){f, f} }", titles: []string{"a"}, problem: "each of the 2 times f is called"},
		{name: "a check in a named literal", body: "func g(s *S) {\n\tf := func() { s.Check(\"a\", nil) }\n\tf()\n\tf()\n}", problem: "in a function literal that has a name"},
		{name: "a check in a package's variable", body: "var f = func(s *S) { s.Check(\"a\", nil) }", problem: "in a function literal that has a name"},
		{name: "a check in a literal passed on", body: "func g(s *S) { do(func() { s.Check(\"a\", nil) }) }\nfunc do(f func()) { f() }", titles: []string{"a"}},
		{name: "a skip alone", body: `func f(s *S) { s.SkipCheck("a", "why") }`},
		{name: "two parameters", body: "func f(s *S, a, b string) { s.Check(a+b, nil) }\nfunc g(s *S) {\n\tf(s, \"a\", \"1\")\n\tf(s, \"b\", \"2\")\n}", titles: []string{"a1", "b2"}},
		{name: "two callers of one title", body: "func f(s *S, a string) { s.Check(a, nil) }\nfunc g(s *S) {\n\tf(s, \"x\")\n\tf(s, \"x\")\n}", titles: []string{"x"}, problem: "is also given at tests/e2e/a_test.go:11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, problems, err := E2ETitles(e2e(tc.body))
			if titles := slices.Sorted(maps.Keys(got)); err != nil || !slices.Equal(titles, tc.titles) {
				t.Errorf("titles %q, %v; want %q", titles, err, tc.titles)
			}
			switch {
			case tc.problem == "" && len(problems) > 0:
				t.Errorf("problems %v, want none", problems)
			case tc.problem != "" && (len(problems) != 1 || !strings.Contains(problems[0].Text, tc.problem)):
				t.Errorf("problems %v, want one with %q", problems, tc.problem)
			}
		})
	}
}

// TestE2ETitlesByOS checks that each OS's files are read apart, so each
// may have a check of one title, and that a file that doesn't parse fails.
func TestE2ETitlesByOS(t *testing.T) {
	tree := Tree{
		"tests/e2e/s_test.go":        harness + "type S struct{}\n",
		"tests/e2e/a_darwin_test.go": "package e2e\nfunc f(s *S) { s.Check(\"a\", nil) }\n",
		"tests/e2e/a_linux_test.go":  "package e2e\nfunc f(s *S) { s.Check(\"a\", nil)\ns.Check(\"b\", nil) }\n",
		"tests/e2e/more/x_test.go":   "package more\nfunc f(s *S) { s.Check(\"c\", nil) }\n",
	}
	titles, problems, err := E2ETitles(tree)
	want := map[string]Targets{"a": allTargets(), "b": {"linux/amd64", "linux/arm64"}}
	if err != nil || !maps.EqualFunc(titles, want, slices.Equal) || len(problems) > 0 {
		t.Errorf("%q, %v, %v", titles, problems, err)
	}
	if _, _, err := E2ETitles(e2e("func")); err == nil {
		t.Error("a file that doesn't parse: no error")
	}
}

// TestEmptyImporter checks the names of the empty packages: a path's last
// part, past a major version, a dot's suffix and a go- prefix.
func TestEmptyImporter(t *testing.T) {
	for p, want := range map[string]string{
		"os":                 "os",
		"example.com/x/v2":   "x",
		"example.com/go-y.z": "y",
		"gopkg.in/yaml.v3":   "yaml",
		"example.com/v":      "v",
	} {
		pkg, err := EmptyImporter{}.Import(p)
		if err != nil || pkg.Name() != want || !pkg.Complete() || !strings.HasSuffix(pkg.Path(), p) {
			t.Errorf("%s: %v %v, want %s", p, pkg, err, want)
		}
	}
}

// TestBuilds checks the tags that each package's tests are built with, as
// scripts/test.sh runs them.
func TestBuilds(t *testing.T) {
	for _, tc := range []struct {
		p, constraint string
		want          bool
	}{
		{"internal/vm/a_test.go", "race", true},
		{"internal/vm/a_test.go", "cgo", true},
		{"internal/vm/a_test.go", "e2e", false},
		{"assets/a_test.go", "race", false},
		{"assets/a_test.go", "!race && cgo", true},
		{"tests/e2e/a_test.go", "e2e && race", true},
	} {
		if got := Builds(Tree{tc.p: "//go:build " + tc.constraint + "\n\npackage p\n"}, tc.p, "linux", "amd64"); got != tc.want {
			t.Errorf("%s for %s: %v", tc.p, tc.constraint, got)
		}
	}
}

// TestIsTestHelper checks which packages are only for tests.
func TestIsTestHelper(t *testing.T) {
	for dir, want := range map[string]bool{
		"internal/skiptest": true, "internal/backend/backendtest": true, "internal/memnet": true,
		"internal/stubtest": true, "internal/stubtest/stub": true,
		"internal/vm": false, "internal/testcheck": false, "tests/e2e": false, "cmd/devvmtest": false,
	} {
		if got := IsTestHelper(dir); got != want {
			t.Errorf("IsTestHelper(%q) = %v", dir, got)
		}
	}
}
