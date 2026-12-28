package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// The fixture's end-to-end tests: three sections, project, slim and link,
// and a runner. The runner chooses the sections through wants and its
// options, in options_test.go, which link also calls, so a change there
// runs every section, not link alone. slim's run names a type of
// slimvm_test.go, which only it reaches.
const (
	e2eSections = "//go:build e2e\n\npackage e2e\n\ntype section struct {\n\tname string\n\trun  func()\n}\n\n" +
		"func sections() []section {\n\treturn []section{{name: \"project\", run: projectSection}, {name: \"slim\", run: slimSection}, {name: \"link\", run: linkSection}}\n}\n"
	e2eMain = "//go:build e2e\n\npackage e2e\n\nimport \"testing\"\n\nfunc TestE2E(t *testing.T) {\n\to := options{only: \"slim\"}\n" +
		"\tfor _, s := range sections() {\n\t\tif o.wants(s.name) {\n\t\t\ts.run()\n\t\t}\n\t}\n}\n\nfunc TestHarnessOnly(t *testing.T) { harnessHelper() }\n"
	e2eOptions = "//go:build e2e\n\npackage e2e\n\ntype options struct {\n\tonly string\n}\n\n" +
		"func (o options) wants(name string) bool { return o.only == \"\" || o.only == name }\n"
	e2eLink    = "//go:build e2e\n\npackage e2e\n\nfunc linkSection() {\n\tif (options{}).wants(\"from\") {\n\t\treturn\n\t}\n}\n"
	e2eSlimVM  = "//go:build e2e\n\npackage e2e\n\ntype slimVM struct {\n\tdisk int\n}\n"
	e2eHarness = "//go:build e2e\n\npackage e2e\n\nfunc harnessHelper() {}\n"
)

// module is a fixture's module: assets, which embeds a guest script and
// imports internal/msg; devvm's binary, which imports internal/vm, and
// the end-to-end tests (e2eSections); and a map of their inputs.
func module() map[string]string {
	return map[string]string{
		"go.mod":                     "module example.com/fx\n\ngo 1.22\n",
		"go.sum":                     "",
		"VERSION":                    "1.0.0\n",
		"README.md":                  "# fx\n",
		checksSince:                  "one\n",
		"assets/assets.go":           "package assets\n\nimport (\n\t_ \"embed\"\n\n\t_ \"example.com/fx/internal/msg\"\n)\n\n//go:embed guest/carry.sh\nvar Carry string\n",
		"assets/guest/carry.sh":      "#!/bin/bash\n",
		"internal/msg/msg.go":        "package msg\n",
		"internal/vm/vm.go":          "package vm\n",
		"internal/vm/extra.go":       "package vm\n\nfunc Extra() {}\n",
		"internal/vm/sub/a.go":       "package sub\n",
		"cmd/devvm/main.go":          "package main\n\nimport _ \"example.com/fx/internal/vm\"\n\nfunc main() {}\n",
		"tests/e2e/sections_test.go": e2eSections,
		"tests/e2e/main_test.go":     e2eMain,
		"tests/e2e/options_test.go":  e2eOptions,
		"tests/e2e/harness_test.go":  e2eHarness,
		"tests/e2e/project_test.go":  "//go:build e2e\n\npackage e2e\n\nfunc projectSection() { shared() }\n",
		"tests/e2e/slim_test.go":     "//go:build e2e\n\npackage e2e\n\nfunc slimSection() { _ = slimVM{}; shared() }\n\nfunc shared() {}\n",
		"tests/e2e/slimvm_test.go":   e2eSlimVM,
		"tests/e2e/link_test.go":     e2eLink,
		"tests/e2e/testdata/a.txt":   "a\n",
		inputsFile: "# The fixture's map\ndeps:./assets carry\ndeps:./cmd/devvm e2e:project\ngo.sum carry e2e:project\n" +
			"assets/guest/carry.sh e2e:slim\ntests/e2e/** e2e-reach\nVERSION all\ntestdata/** none\ninternal/vm/sub/** none\n*.md none\n",
	}
}

// TestChanged runs changed over a fixture repository: each range's jobs,
// and the paths no line matches named.
func TestChanged(t *testing.T) {
	f := newFixture(t)
	base := f.commit("the module", module())
	e2eAll := []string{"e2e:project", "e2e:slim", "e2e:link"}
	every := append([]string{"carry"}, e2eAll...)
	changedIn := func(text, old, with string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("%q isn't in the fixture's %q", old, text)
		}
		return strings.Replace(text, old, with, 1)
	}
	for _, tc := range []struct {
		name    string
		files   map[string]string
		removed []string
		want    []string
		note    string // a path the notes name
	}{
		{name: "no change", want: []string{"none"}},
		{name: "a doc", files: map[string]string{"README.md": "# fx, changed\n"}, want: []string{"none"}},
		{name: "a nested package that isn't a dependency", files: map[string]string{"internal/vm/sub/a.go": "package sub\n\n// changed\n"}, want: []string{"none"}},
		{name: "no carry input", files: map[string]string{"internal/vm/vm.go": "package vm\n\n// changed\n"}, want: []string{"e2e:project"}},
		{name: "carry.sh", files: map[string]string{"assets/guest/carry.sh": "#!/bin/bash\n# changed\n"}, want: []string{"carry", "e2e:slim"}},
		{name: "a package assets imports", files: map[string]string{"internal/msg/msg.go": "package msg\n\n// changed\n"}, want: []string{"carry"}},
		{name: "a deleted file of a deps: package", removed: []string{"internal/vm/extra.go"}, want: []string{"e2e:project"}},
		{name: "go.sum", files: map[string]string{"go.sum": "x\n"}, want: []string{"carry", "e2e:project"}},
		{name: "VERSION", files: map[string]string{"VERSION": "1.0.1\n"}, want: every},
		{name: "an end-to-end section's file", files: map[string]string{"tests/e2e/project_test.go": "//go:build e2e\n\npackage e2e\n\nfunc projectSection() { shared() } // changed\n"}, want: []string{"e2e:project"}},
		{name: "a file two sections reach", files: map[string]string{"tests/e2e/slim_test.go": "//go:build e2e\n\npackage e2e\n\nfunc slimSection() { _ = slimVM{}; shared() }\n\nfunc shared() {} // changed\n"}, want: []string{"e2e:project", "e2e:slim"}},
		{name: "one section's file", files: map[string]string{"tests/e2e/link_test.go": e2eLink + "// changed\n"}, want: []string{"e2e:link"}},
		{name: "a type only one section names", files: map[string]string{"tests/e2e/slimvm_test.go": changedIn(e2eSlimVM, "disk int", "disk, size int")}, want: []string{"e2e:slim"}},
		{name: "the list of the sections", files: map[string]string{"tests/e2e/sections_test.go": e2eSections + "// changed\n"}, want: e2eAll},
		{name: "the runner", files: map[string]string{"tests/e2e/main_test.go": changedIn(e2eMain, "only: \"slim\"", "only: \"\"")}, want: e2eAll},
		{
			name:  "the runner's choice of sections, which one section calls too",
			files: map[string]string{"tests/e2e/options_test.go": changedIn(e2eOptions, "o.only == \"\" || o.only == name", "o.only == name")},
			want:  e2eAll,
		},
		{name: "a type the runner names", files: map[string]string{"tests/e2e/options_test.go": changedIn(e2eOptions, "only string", "only, skip string")}, want: e2eAll},
		{name: "a helper only the harness's tests call", files: map[string]string{"tests/e2e/harness_test.go": e2eHarness + "// changed\n"}, want: e2eAll},
		{name: "an end-to-end test's data", files: map[string]string{"tests/e2e/testdata/a.txt": "b\n"}, want: e2eAll},
		{name: "a path no line matches", files: map[string]string{"other/x.txt": "x\n"}, want: every, note: "other/x.txt"},
		{
			name:    "a rename into a path no line matches",
			files:   map[string]string{"other/README.md": "# fx\n"},
			removed: []string{"README.md"},
			want:    every, note: "other/README.md",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.git("checkout", "-q", "--detach", base)
			f.git("checkout", "-q", "-B", "case")
			f.commit(tc.name, tc.files, tc.removed...)
			var notes bytes.Buffer
			got, err := changed(t.Context(), f.env(), base, &notes)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%v, want %v", got, tc.want)
			}
			switch {
			case tc.note == "" && notes.Len() != 0:
				t.Errorf("notes %q, want none", notes.String())
			case tc.note != "" && !strings.Contains(notes.String(), tc.note+" matches no line of "+inputsFile):
				t.Errorf("notes %q, want %s named", notes.String(), tc.note)
			}
		})
	}
}

// TestChangedFails checks that changed fails on a base that names no
// commit and on a map with a job of no known form.
func TestChangedFails(t *testing.T) {
	f := newFixture(t)
	base := f.commit("the module", module())
	if _, err := changed(t.Context(), f.env(), "nope", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "nope names no commit") {
		t.Errorf("%v, want the base named", err)
	}
	f.commit("a bad map", map[string]string{inputsFile: "VERSION guests\n"})
	if _, err := changed(t.Context(), f.env(), base, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "guests isn't a job") {
		t.Errorf("%v, want the job named", err)
	}
}

// TestMain checks the commands' exit codes and what each prints, on the
// repository the tests run in: a command line testcheck doesn't take exits
// 2, and changed prints one job a line.
func TestMainCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"nope"}, 2},
		{[]string{"base", "extra"}, 2},
		{[]string{"changed"}, 2},
		{[]string{"changed", "HEAD"}, 0},
		{[]string{"changed", "nope"}, 1},
	} {
		var stdout, stderr bytes.Buffer
		code := Main(t.Context(), tc.args, &stdout, &stderr)
		if code != tc.code {
			t.Errorf("%v: exit %d, want %d (%s)", tc.args, code, tc.code, stderr.String())
		}
		if code == 0 && stdout.String() != "none\n" {
			t.Errorf("%v: printed %q, want none", tc.args, stdout.String())
		}
	}
}
