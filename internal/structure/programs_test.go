package structure

import (
	"go/ast"
	"go/token"
	"path"
	"strconv"
	"strings"
)

// rulePrograms is checkPrograms' name, as its failures start.
const rulePrograms = "test-programs"

// execTestPkg is the package that writes the programs a test runs.
const execTestPkg = "internal/exectest"

// forTests is whether f is test code: a test file, or one of a package
// that only tests import, whose name ends in test (exectest, which writes
// the programs, aside). The stubs' binary isn't: each stub is a process of
// its own.
func forTests(f srcFile) bool {
	return f.test || f.dir != execTestPkg && strings.HasSuffix(path.Base(f.dir), "test")
}

// runnable is what a file's mode says of it: that it's a program, as a
// number in it has an execute bit, that the call doesn't say, as no number
// is in it, or "" for neither.
func runnable(mode ast.Expr) string {
	numbers, program := false, false
	ast.Inspect(mode, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.INT {
			v, err := strconv.ParseUint(lit.Value, 0, 32)
			numbers, program = true, program || err != nil || v&0o111 != 0
		}
		return true
	})
	switch {
	case program:
		return "writes a program"
	case !numbers:
		return "writes a file whose mode the call doesn't show"
	}
	return ""
}

// programWrites finds f's functions, by siteName, that write a program, or
// a file that may be one, with os.WriteFile, os.OpenFile or
// state.WriteFileMode, each with its first such write.
func programWrites(m *module) func(srcFile) map[string]drop {
	return func(f srcFile) map[string]drop {
		writers := map[string]string{} // a call as f writes it, then its function
		if pkg := importName(f, "os"); pkg != "" {
			writers[pkg+".WriteFile"], writers[pkg+".OpenFile"] = "os.WriteFile", "os.OpenFile"
		}
		if pkg := importName(f, m.path+"/internal/state"); pkg != "" {
			writers[pkg+".WriteFileMode"] = "state.WriteFileMode"
		}
		return sitesWhere(f, func(n ast.Node) string {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 3 || writers[callName(call)] == "" {
				return ""
			}
			if what := runnable(call.Args[2]); what != "" {
				return what + " with " + writers[callName(call)]
			}
			return ""
		})
	}
}

// checkPrograms: a test writes each program it makes with
// exectest.WriteFile, whose file no process another test starts meanwhile
// holds open, so running it never fails with "text file busy", but in a
// function that programSites lists with why; a listed function that writes
// none fails. The check reads the mode in the call, so a program made
// another way, as by os.Chmod or os.CopyFS, is a review's to find.
func checkPrograms(m *module, r rules) []violation {
	return siteRule{
		rulePrograms, "programSites", r.programSites, programWrites(m),
		"write it with exectest.WriteFile", "no program written another way",
	}.checkIn(m, forTests)
}

// devvmProgramSites are the test functions that write a file whose mode
// the call doesn't show, each with why it's never run.
func devvmProgramSites() map[string]string {
	return map[string]string{
		"assets/slim_build_test.go: initrdInputs":                "a stand-in busybox and modules, which mkinitrd.sh packs",
		"internal/secrets/custom_test.go: TestCustomsUnreadable": "the secrets' store, a JSON file",
	}
}

// programsDoc is test-programs' row of the checks on owners (ownerDocs).
func programsDoc() ownerDoc {
	return ownerDoc{
		check: "the structure test's `test-programs`",
		owner: "`internal/exectest`, whose `WriteFile` writes each program a test runs, a script or a stub included, while no process can start, so none holds it open and running it never fails with \"text file busy\" ([Go test helpers](tests.md#go-test-helpers)). " +
			"In a test, or in a package for tests whose folder's name ends in `test`, a call of `os.WriteFile`, `os.OpenFile` or `state.WriteFileMode` whose mode has an execute bit fails, and so does one whose mode the call doesn't show as a number. The check reads a function's calls alone, so it doesn't see a file that `os.Chmod` makes a program once it's written, as most of the tests' calls of that are on folders, nor a program written by `os.CopyFS`, an `os.Root`'s methods, a writer passed as a value or a package-level var's function",
		elsewhere: "the functions `devvmProgramSites` lists, each with why what it writes is never run",
	}
}

// programWriteCases break and keep test-programs.
func programWriteCases() []ruleCase {
	file := func(name, body string) map[string]string {
		return map[string]string{name: "package p\n\nimport (\n\tsys \"os\"\n\n\tst \"example.com/m/internal/state\"\n)\n\nvar _, _ = sys.Getpid, st.X\n\n" + body}
	}
	breaks := func(name, path, body, text string) ruleCase {
		return ruleCase{name: name, files: file(path, body), want: &want{rulePrograms, text}}
	}
	const bare = "func f(p string) { _ = sys.WriteFile(p, nil, 0o700) }\n"
	const given = "func f(p string, mode sys.FileMode) { _ = sys.WriteFile(p, nil, mode) }\n"
	listed := rules{programSites: map[string]string{"internal/a/a_test.go: f": "a tree it only lists"}}
	return []ruleCase{
		breaks("a program written with os.WriteFile, its import renamed", "internal/a/a_test.go", bare,
			"writes a program with os.WriteFile: write it with exectest.WriteFile, or list internal/a/a_test.go: f in programSites"),
		breaks("a program anyone runs", "internal/a/a_test.go", "func f(p string) { _ = sys.WriteFile(p, nil, 0755) }\n", "writes a program with os.WriteFile"),
		breaks("a set-user-ID program", "internal/a/a_test.go", "func f(p string) { _ = sys.WriteFile(p, nil, 0o755|sys.ModeSetuid) }\n", "writes a program with os.WriteFile"),
		breaks("a program opened to write", "internal/a/a_test.go", "func f(p string) { _, _ = sys.OpenFile(p, sys.O_WRONLY|sys.O_CREATE, 0o700) }\n", "writes a program with os.OpenFile"),
		breaks("a program written with state.WriteFileMode", "internal/a/a_test.go", "func f(p string) { _ = st.WriteFileMode(p, nil, 0o700) }\n", "writes a program with state.WriteFileMode"),
		breaks("a mode the call doesn't show", "internal/a/a_test.go", given, "writes a file whose mode the call doesn't show with os.WriteFile"),
		breaks("a program in a package for tests", "internal/a/atest/a.go", bare, "list internal/a/atest/a.go: f in programSites"),
		{name: "a file that's no program", files: file("internal/a/a_test.go", "func f(p string) { _ = sys.WriteFile(p, nil, 0o644); _, _ = sys.OpenFile(p, sys.O_RDONLY, 0) }\n")},
		{name: "a program outside tests", files: file("internal/a/a.go", bare)},
		{name: "exectest's own", files: map[string]string{"internal/exectest/a.go": "package exectest\n\nimport sys \"os\"\n\n" + given}},
		{name: "a listed write", files: file("internal/a/a_test.go", given), r: listed},
		{
			name: "a listed function with none", files: file("internal/a/a_test.go", "func f() {}\n"), r: listed,
			want: &want{rulePrograms, "internal/a/a_test.go: f has no program written another way: take it out"},
		},
	}
}
