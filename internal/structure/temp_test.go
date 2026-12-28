package structure

import (
	"go/ast"
	"go/token"
	"strings"
)

// ruleTemp is checkTemp's name, as its failures start.
const ruleTemp = "temp-folders"

// sharedTemp is what n does that puts work in the system's temporary
// folder, which on many Linux hosts is in memory, or "": an os.MkdirTemp
// or os.CreateTemp whose folder is a string constant that's empty, /tmp or
// below it, or any use of os.TempDir.
func sharedTemp(m *module, f srcFile, c consts, n ast.Node) string {
	pkg := importName(f, "os")
	if pkg == "" {
		return ""
	}
	switch n := n.(type) {
	case *ast.SelectorExpr:
		if x, ok := n.X.(*ast.Ident); ok && x.Name == pkg && n.Sel.Name == "TempDir" {
			return "uses os.TempDir"
		}
	case *ast.CallExpr:
		name, ok := strings.CutPrefix(callName(n), pkg+".")
		if !ok || (name != "MkdirTemp" && name != "CreateTemp") || len(n.Args) == 0 {
			return ""
		}
		dir, ok := c.value(m, f, n.Args[0])
		if !ok {
			dir, ok = literal(n.Args[0])
		}
		if ok && (dir == "" || dir == "/tmp" || strings.HasPrefix(dir, "/tmp/")) {
			return "calls os." + name + " in the system's temporary folder"
		}
	}
	return ""
}

// sharedTemps finds a file's functions, by siteName, and its package-level
// vars, by name, that put work in the system's temporary folder
// (sharedTemp), each with the first place; none in a folder free lists.
func sharedTemps(m *module, free map[string]string) func(srcFile) map[string]drop {
	c := stringConsts(m)
	return func(f srcFile) map[string]drop {
		for dir := range free {
			if f.dir == dir || strings.HasPrefix(f.dir, dir+"/") {
				return nil
			}
		}
		what := func(n ast.Node) string { return sharedTemp(m, f, c, n) }
		sites := sitesWhere(f, what)
		for _, d := range f.ast.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, s := range gd.Specs {
				spec := s.(*ast.ValueSpec)
				site := f.name + ": " + spec.Names[0].Name
				ast.Inspect(spec, func(n ast.Node) bool {
					if _, seen := sites[site]; !seen && n != nil {
						if w := what(n); w != "" {
							sites[site] = drop{n, w}
						}
					}
					return true
				})
			}
		}
		return sites
	}
}

// checkTemp: outside tests and the folders tempFree lists, temporary work
// goes in devvm's own folder for it, through state.MkdirTemp and
// state.CreateTemp, never in the system's temporary folder (sharedTemp),
// which a download or a disk would fill, but in a function that tempSites
// lists with why; a listed function that has none fails.
func checkTemp(m *module, r rules) []violation {
	return siteRule{
		ruleTemp, "tempSites", r.tempSites, sharedTemps(m, r.tempFree),
		"make it with state.MkdirTemp or state.CreateTemp", "nothing in the system's temporary folder",
	}.check(m)
}

// devvmTempSites are the functions that keep the system's temporary
// folder, each with why: what they put there is small and goes when they
// return, or they only clean it up.
func devvmTempSites() map[string]string {
	return map[string]string{
		"internal/platform/pinrun_linux.go: Probe":                  "a folder for one 6-byte file, which says whether this kernel keeps pins",
		"internal/platform/clipboard_darwin.go: Clipboard.readClip": "the copied image, on macOS alone, where TMPDIR is always the user's own folder on disk",
		"internal/backend/lima/slimvm.go: slimDisks.importDisk":     "a qcow2 overlay's header, which holds none of the disk's data",
		"internal/vm/clonestate.go: ignoredThen":                    "the .gitignore files of one stash entry",
		"internal/sshagent/keycopies.go: NewKeyCopies":              "makes nothing there: it's where devvm 0.2.1 and older left copies of SSH keys, which it finds to delete",
		"internal/gitrepo/repo.go: EditConfigIn":                    "a copy of one repo's config, which git config edits and devvm renames over it, then deletes",
	}
}

// devvmTempFree are the folders whose code may use the system's temporary
// folder, each with why.
func devvmTempFree() map[string]string {
	return map[string]string{
		"internal/basebuild": "devvm-basebuild, a program of its own that CI and the co-signer run, never on a user's machine",
		"internal/cosign":    "devvm-cosign, a program of its own, which can't import internal/state: passt's SELinux policy wants its socket in a temporary folder",
		"internal/stubtest":  "the test stubs, which only tests import",
		"internal/testcheck": "testcheck, the repo's own checks, which scripts/ and CI run: its runs' worktree and files, in the temporary folder that scripts/test.sh is given",
	}
}

// tempCases break and keep temp-folders.
func tempCases() []ruleCase {
	file := func(name, body string) map[string]string {
		return map[string]string{name: "package p\n\nimport sys \"os\"\n\nvar _ = sys.Getpid\n\n" + body}
	}
	breaks := func(name, body, text string) ruleCase {
		return ruleCase{name: name, files: file("internal/a/a.go", body), want: &want{ruleTemp, text}}
	}
	const bare = "func f() { _, _ = sys.MkdirTemp(\"\", \"x.\") }\n"
	return []ruleCase{
		breaks("a temp folder with no folder named, its import renamed", bare,
			"calls os.MkdirTemp in the system's temporary folder: make it with state.MkdirTemp or state.CreateTemp, or list internal/a/a.go: f in tempSites"),
		breaks("a temp file with no folder named", "func f() { _, _ = sys.CreateTemp(\"\", \"x.\") }\n", "calls os.CreateTemp"),
		breaks("a temp folder in /tmp", "func f() { _, _ = sys.MkdirTemp(\"/tmp\", \"x.\") }\n", "calls os.MkdirTemp"),
		breaks("a temp folder below /tmp", "func f() { _, _ = sys.MkdirTemp(\"/tmp/devvm\", \"x.\") }\n", "calls os.MkdirTemp"),
		breaks("a temp folder in a constant's", "const dir = \"/tmp\"\n\nfunc f() { _, _ = sys.MkdirTemp(dir, \"x.\") }\n", "calls os.MkdirTemp"),
		breaks("os.TempDir called", "func f() string { return sys.TempDir() }\n", "uses os.TempDir"),
		breaks("os.TempDir passed on", "type T struct{ dir func() string }\n\nfunc (T) f() T { return T{dir: sys.TempDir} }\n", "list internal/a/a.go: T.f in tempSites"),
		breaks("a temp folder in a package-level var's function", "var _ = func() { _, _ = sys.MkdirTemp(\"\", \"x.\") }\n", "list internal/a/a.go: _ in tempSites"),
		{
			name:  "a temp folder in a folder of its own",
			files: file("internal/a/a.go", "func f(dir string) { _, _ = sys.MkdirTemp(dir, \"x.\"); _, _ = sys.CreateTemp(\"/tmpfoo\", \"x.\") }\n"),
		},
		{
			name:  "a listed temp folder",
			files: file("internal/a/a.go", bare),
			r:     rules{tempSites: map[string]string{"internal/a/a.go: f": "small, and gone when it returns"}},
		},
		{
			name:  "a listed function with none",
			files: file("internal/a/a.go", "func f() {}\n"),
			r:     rules{tempSites: map[string]string{"internal/a/a.go: f": "small, and gone when it returns"}},
			want:  &want{ruleTemp, "internal/a/a.go: f has nothing in the system's temporary folder: take it out"},
		},
		{
			name:  "a temp folder in a package that's free",
			files: file("internal/cosign/a.go", bare),
			r:     rules{tempFree: map[string]string{"internal/cosign": "a program of its own"}},
		},
		{
			name:  "a temp folder in a test",
			files: file("internal/a/a_test.go", bare),
		},
	}
}
