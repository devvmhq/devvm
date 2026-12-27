package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// e2eFiles writes files into a folder of tests/e2e's in a root of the
// test's own, and returns the root.
func e2eFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, e2eDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("//go:build e2e\n\npackage e2e\n\n"+text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestReachOf checks what reachOf follows: each system's files apart, a
// reference the type-check can't resolve by its name, a method of an
// interface to every method by that name, a field to the type that
// declares it, a type to its exported methods, and the runner from its
// roots, an init function and a var's value among them, but never a
// TestHarness* test.
func TestReachOf(t *testing.T) {
	root := e2eFiles(t, map[string]string{
		"sections_test.go": "type section struct {\n\tname string\n\trun  func()\n\ttools []string\n}\n\n" +
			"func sections() []section {\n\treturn []section{{name: \"a\", run: aSection, tools: aTools()}, {name: \"b\", run: bSection}, {name: \"c\", run: cSection}}\n}\n",
		// a's run calls a function each system declares in a file of its own.
		"a_test.go":         "func aSection() { perOS() }\n",
		"a_tools_test.go":   "func aTools() []string { return nil }\n",
		"os_darwin_test.go": "func perOS() {}\n",
		"os_linux_test.go":  "func perOS() {}\n",
		// b's run calls a method through an interface, and through a value
		// of another package, which the check can't resolve.
		"b_test.go": "import (\n\t\"example.com/x/v2\"\n\t\"example.com/go-y.z\"\n)\n\ntype shaper interface{ shape() }\n\n" +
			"func bSection() {\n\tvar s shaper\n\ts.shape()\n\tx.New().Grow()\n\t_ = y.Z\n}\n",
		"square_test.go": "type square struct{}\n\nfunc (square) shape() {}\n",
		"grow_test.go":   "type plant struct{}\n\nfunc (plant) Grow() {}\n",
		// c's run reads a field, so reaches the type that declares it, and
		// that type's exported method, which fmt may call, but not its
		// unexported one, which nothing names; and it names an alias.
		"c_test.go":      "func cSection() {\n\ttype local struct{ n int }\n\t_ = local{}.n\n\tvar v vmInfo\n\t_ = v.disk\n\tvar _ size\n}\n",
		"vminfo_test.go": "type vmInfo struct{ disk int }\n",
		"string_test.go": "func (vmInfo) String() string { return \"\" }\n",
		"hidden_test.go": "func (vmInfo) hidden() {}\n",
		"alias_test.go":  "type size = int\n",
		// The runner: TestE2E, an init function and a var's value.
		"main_test.go":     "import \"testing\"\n\nfunc TestE2E(t *testing.T) { for range sections() {} }\n\nfunc TestHarnessX(t *testing.T) { harnessOnly() }\n",
		"init_test.go":     "func init() { fromInit() }\n",
		"frominit_test.go": "func fromInit() {}\n",
		"var_test.go":      "var made = fromVar()\n",
		"fromvar_test.go":  "func fromVar() int { return 0 }\n",
		"harness_test.go":  "func harnessOnly() {}\n",
		// A file no system builds.
		"other_windows_test.go": "func perOS() {}\n",
	})
	r, err := reachOf(root)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.sections, []string{"a", "b", "c"}) {
		t.Errorf("sections %v", r.sections)
	}
	for name, want := range map[string][]string{
		"a_tools_test.go":       {"e2e:a"},
		"os_darwin_test.go":     {"e2e:a"},
		"os_linux_test.go":      {"e2e:a"},
		"square_test.go":        {"e2e:b"},
		"grow_test.go":          {"e2e:b"},
		"vminfo_test.go":        {"e2e:c"},
		"string_test.go":        {"e2e:c"},
		"alias_test.go":         {"e2e:c"},
		"hidden_test.go":        {jobE2EAll},
		"sections_test.go":      {jobE2EAll},
		"main_test.go":          {jobE2EAll},
		"init_test.go":          {jobE2EAll},
		"frominit_test.go":      {jobE2EAll},
		"var_test.go":           {jobE2EAll},
		"fromvar_test.go":       {jobE2EAll},
		"harness_test.go":       {jobE2EAll},
		"other_windows_test.go": {jobE2EAll},
	} {
		p := e2eDir + "/" + name
		if got := r.jobsOf(p); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	for _, name := range []string{"harness_test.go", "hidden_test.go", "a_tools_test.go", "other_windows_test.go"} {
		if r.runner[e2eDir+"/"+name] {
			t.Errorf("the runner reaches %s", name)
		}
	}
}

// TestReachOfFails checks that reachOf fails on a package with no
// sections(), on a file that doesn't parse, and on a root its glob can't
// take.
func TestReachOfFails(t *testing.T) {
	if _, err := reachOf(filepath.Join(t.TempDir(), "[")); err == nil {
		t.Error("a bad glob: no error")
	}
	for name, files := range map[string]map[string]string{
		"no sections":     {"a_test.go": "func a() {}\n"},
		"a file unparsed": {"a_test.go": "func (\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := reachOf(e2eFiles(t, files)); err == nil {
				t.Error("no error")
			}
		})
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
		pkg, err := emptyImporter{}.Import(p)
		if err != nil || pkg.Name() != want || !pkg.Complete() || !strings.HasSuffix(pkg.Path(), p) {
			t.Errorf("%s: %v %v, want %s", p, pkg, err, want)
		}
	}
}
