package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// checkInputs is what TestTestInputs holds a map to, given files, every
// file git tracks: each file matches a line, each section of tests/e2e's
// sections() has a line that names it, so no section runs only for a
// change to tests/e2e or with every section, and each glob matches a file.
func checkInputs(in inputs, files []string) error {
	var errs []error
	for _, f := range files {
		if _, ok := in.jobsOf(f); !ok {
			errs = append(errs, fmt.Errorf("%s matches no line of %s", f, inputsFile))
		}
	}
	named := map[string]bool{}
	for _, l := range in.lines {
		for _, j := range l.jobs {
			named[j] = true
		}
		dead := !strings.HasPrefix(l.pattern, depsPrefix) && !slices.ContainsFunc(files, func(f string) bool { return glob(l.pattern, f) })
		if dead {
			errs = append(errs, fmt.Errorf("%s:%d: %s matches no file", inputsFile, l.n, l.pattern))
		}
	}
	for _, s := range in.e2e.sections {
		if !named[e2ePrefix+s] {
			errs = append(errs, fmt.Errorf("the end-to-end section %s has no line of %s that names e2e:%s", s, inputsFile, s))
		}
	}
	return errors.Join(errs...)
}

// TestTestInputs holds the repository's own map to checkInputs: every file
// git tracks matches a line, every section has a line naming it, every glob
// matches a file and every job is one of the known forms.
func TestTestInputs(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	e := env{Dir: root, Git: gitIn(root), GoList: goListIn(root)}
	in, err := loadInputs(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Git(t.Context(), "ls-files", "-z")
	if err != nil {
		t.Fatal(err)
	}
	files := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(files) < 100 {
		t.Fatalf("git ls-files listed %d files", len(files))
	}
	if err := checkInputs(in, files); err != nil {
		t.Error(err)
	}
	// Controls: the map's lines reach what they're for. devvm's binary
	// embeds assets, so its files run project too.
	for p, want := range map[string][]string{
		"assets/guest/carry.sh":       {jobCarry, "e2e:project", "e2e:slim"},
		"tests/e2e/main_test.go":      in.every([]string{jobE2EAll}),
		"tests/e2e/options_test.go":   in.every([]string{jobE2EAll}),
		"tests/e2e/slots_test.go":     in.every([]string{jobE2EAll}),
		"tests/e2e/clonelfs_test.go":  {"e2e:clone"},
		"tests/e2e/testdata/x":        in.every([]string{jobE2EAll}),
		"internal/msg/msg.go":         {jobCarry, "e2e:project"},
		"go.sum":                      {jobCarry, "e2e:project", "e2e:first-run"},
		"install.sh":                  {"e2e:first-run"},
		"scripts/release.sh":          {"e2e:first-run"},
		"docs/content/docs/_index.md": {jobNone},
		"VERSION":                     in.every([]string{jobAll}),
		"internal/cosign/build.go":    {jobNone},
		".github/workflows/ci.yml":    {jobCarry, "e2e:project"},
		"internal/stubtest/x.go":      {jobCarry, "e2e:project"},
	} {
		js, _ := in.jobsOf(p)
		if got := in.every(js); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", p, got, want)
		}
	}
	// Every input of the carry's stop units runs them: what assets' tests
	// build from, the scripts that run the shards and the container, CI's
	// jobs, and the module's and tools' pins.
	for _, p := range []string{
		"assets/guest/carry.sh", "assets/testdata/carry-units.txt", "assets/carry_test.go", "internal/msg/msg.go",
		"scripts/guest-real.sh", "scripts/carry-shards.sh", "scripts/test.sh", ".github/workflows/ci.yml",
		"go.mod", "go.sum", "mise.toml", "mise.lock",
	} {
		if js, _ := in.jobsOf(p); !slices.Contains(in.every(js), jobCarry) {
			t.Errorf("%s: %v, want carry among them", p, in.every(js))
		}
	}
}

// TestTestInputsFails checks that checkInputs fails a map with a file no
// line matches, a section no line names and a glob that matches no file,
// naming the path, the section or the line.
func TestTestInputsFails(t *testing.T) {
	sections := reach{sections: []string{"project", "slim", "link"}, files: map[string][]string{}}
	pkgs := map[string]bool{"cmd/devvm": true, "internal/a": true, "internal/b": true}
	deps := map[string]map[string]bool{"./cmd/devvm": {"cmd/devvm": true, "internal/a": true}}
	files := []string{"cmd/devvm/main.go", "internal/a/a.go", "internal/b/b.go", "README.md"}
	for name, tc := range map[string]struct {
		text string
		want string
	}{
		"an unlisted package": {
			text: "deps:./cmd/devvm e2e:project e2e:link\ninternal/a/** e2e:slim\n*.md none\n",
			want: "internal/b/b.go matches no line",
		},
		"a section no line names": {
			text: "deps:./cmd/devvm e2e:project e2e:link\ninternal/** none\n*.md none\n",
			want: "section slim has no line",
		},
		"a dead glob": {
			text: "deps:./cmd/devvm e2e:project e2e:link\ninternal/** e2e:slim\n*.md none\ninternal/c/** e2e:slim\n",
			want: inputsFile + ":4: internal/c/** matches no file",
		},
	} {
		t.Run(name, func(t *testing.T) {
			lines, err := parseInputs(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			err = checkInputs(inputs{lines: lines, deps: deps, packages: pkgs, e2e: sections}, files)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v, want an error with %q", err, tc.want)
			}
			if err != nil && strings.Count(err.Error(), "\n") != 0 {
				t.Errorf("%v, want one error", err)
			}
		})
	}
}

// TestBadJobs checks that a job of no known form fails, naming its line.
func TestBadJobs(t *testing.T) {
	in := inputs{e2e: reach{sections: []string{"slim"}}}
	for job, ok := range map[string]bool{
		"carry": true, "all": true, "none": true, "e2e:*": true, "e2e-reach": true, "e2e:slim": true,
		"e2e:gone": false, "guests": false, "e2e": false, "": false,
	} {
		err := in.badJobs(inputLine{n: 7, pattern: "x", jobs: []string{job}})
		if (err == nil) != ok || (err != nil && !strings.Contains(err.Error(), ":7: "+job+" isn't a job")) {
			t.Errorf("%q: %v, want ok %v", job, err, ok)
		}
	}
}

// TestParseInputs checks the map's form: comments and blank lines skipped,
// a pattern with no job refused with its line.
func TestParseInputs(t *testing.T) {
	lines, err := parseInputs("# a comment\n\n  a/**   carry e2e:slim\nb none\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []inputLine{{3, "a/**", []string{"carry", "e2e:slim"}}, {4, "b", []string{"none"}}}
	if fmt.Sprint(lines) != fmt.Sprint(want) {
		t.Errorf("%v, want %v", lines, want)
	}
	if _, err := parseInputs("a carry\nb\n"); err == nil || !strings.Contains(err.Error(), inputsFile+":2: b names no job") {
		t.Errorf("%v, want line 2 named", err)
	}
}

// TestGlob checks the map's globs: path.Match within a part, ** for any
// number of parts, none included.
func TestGlob(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"VERSION", "VERSION", true},
		{"VERSION", "x/VERSION", false},
		{"*.md", "README.md", true},
		{"*.md", "docs/a.md", false},
		{".*", ".gitignore", true},
		{".*", ".github/workflows/ci.yml", false},
		{"docs/**", "docs/a/b/c.md", true},
		{"docs/**", "docs", true},
		{"docs/**", "docsx/a", false},
		{"assets/**/*.policy", "assets/a.policy", true},
		{"assets/**/*.policy", "assets/layers/x/a.policy", true},
		{"assets/**/*.policy", "assets/layers/a.policyx", false},
		{"internal/**/*test/**", "internal/backend/backendtest/a.go", true},
		{"internal/**/*test/**", "internal/a/b.go", false},
		{"internal/vm/clone*.go", "internal/vm/cloneseed.go", true},
		{"internal/vm/clone*.go", "internal/vm/x/clone.go", false},
		{"[", "[", false},
	} {
		if got := glob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("glob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

// TestDepsMatch checks deps:PKG: a path under one of PKG's packages'
// folders matches, a deleted or embedded file included, a nested package
// that isn't one of PKG's doesn't, and a folder of none of the module's
// packages doesn't.
func TestDepsMatch(t *testing.T) {
	in := inputs{
		deps:     map[string]map[string]bool{"./assets": {"assets": true, "internal/msg": true}},
		packages: map[string]bool{"assets": true, "assets/sub": true, "internal/msg": true},
	}
	for p, want := range map[string]bool{
		"assets/guest/carry.sh":    true,
		"assets/testdata/x/y.txt":  true,
		"assets/gone.go":           true,
		"internal/msg/msg_test.go": true,
		"assets/sub/a.go":          false,
		"assets/sub/data/a":        false,
		"internal/other/a.go":      false,
		"README.md":                false,
	} {
		if got := in.matches("deps:./assets", p); got != want {
			t.Errorf("%s: %v, want %v", p, got, want)
		}
	}
}
