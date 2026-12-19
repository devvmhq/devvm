package cli

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
)

// remakeFiles makes each file below dir, a script's folder, again as a new
// one, with exectest. testscript writes the files of a script's archive
// while other scripts start processes, which may still hold one open when
// the script runs it, and it would be busy; nothing holds the new ones.
func remakeFiles(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // the script's own file
		if err != nil {
			return err
		}
		if err := os.Remove(p); err != nil { //nolint:gosec // G122: the script's own folder, before the script runs
			return err
		}
		return exectest.WriteFile(p, data, fi.Mode().Perm())
	})
}

// A file made again has its text and its mode, and is another file.
func TestRemakeFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bin", "tool")
	if err := os.Mkdir(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o640); err != nil { //nolint:gosec // a mode of its own, which stays
		t.Fatal(err)
	}
	held, err := os.Open(p) //nolint:gosec // the test's own file, held so the new one can't have its inode
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	if err := remakeFiles(dir); err != nil {
		t.Fatal(err)
	}
	was, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}
	is, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "#!/bin/sh\n" || is.Mode() != was.Mode() || os.SameFile(was, is) { //nolint:gosec // the test's own file
		t.Errorf("made again: %q, %v, %s was %s, the same file: %v", b, err, is.Mode(), was.Mode(), os.SameFile(was, is))
	}
}

// runMode is a chmod that makes a file a program.
var runMode = regexp.MustCompile(`^[0-7]*[1357][0-7]{0,2}$`)

// barePrograms are the lines of a script, as "NAME:LINE", whose cp makes a
// program: a copy that a later chmod lets run, or, as testscript's cp keeps
// a file's mode, a copy of one that an earlier chmod or cp_exe made, of
// devvm's or of one of the repo's own programs. Only the script's own lines
// count, up to its archive's first file: a cp that a shell runs is a
// process of its own, whose files no other script's processes hold. Paths
// are compared as the script writes them, but for $WORK, the folder it
// starts in, so a file reached through cd or another variable is missed.
func barePrograms(name, text string, program func(path string) bool) []string {
	var bare []string
	copies := map[string]string{} // a copy's path, then its line
	made := map[string]bool{}     // the paths a chmod or cp_exe lets run
	clean := func(p string) string { return path.Clean(strings.TrimPrefix(p, "$WORK/")) }
	n := 0
	for line := range strings.Lines(text) {
		n++
		if strings.HasPrefix(line, "-- ") && strings.HasSuffix(strings.TrimSpace(line), " --") {
			break
		}
		f := strings.Fields(line)
		for len(f) > 0 && strings.HasPrefix(f[0], "[") {
			f = f[1:]
		}
		at := name + ":" + strconv.Itoa(n)
		switch {
		case len(f) >= 3 && f[0] == "cp":
			dst := clean(f[len(f)-1])
			for _, src := range f[1 : len(f)-1] {
				rel, own := strings.CutPrefix(src, "$DEVVM_REPO/")
				if own && program(rel) || strings.HasPrefix(src, "$DEVVM_BIN/") || made[clean(src)] {
					bare = append(bare, at)
					continue
				}
				// The destination is the copy, or the folder it's in.
				copies[dst], copies[path.Join(dst, path.Base(src))] = at, at
			}
		case len(f) == 3 && f[0] == "cp_exe":
			made[clean(f[2])] = true
		case len(f) >= 3 && f[0] == "chmod" && runMode.MatchString(f[1]):
			for _, p := range f[2:] {
				made[clean(p)] = true
				if at, ok := copies[clean(p)]; ok {
					bare = append(bare, at)
				}
			}
		}
	}
	return bare
}

// A script copies a program with cp_exe, never cp, whose copy can be busy.
func TestScriptsCopyPrograms(t *testing.T) {
	repo := filepath.Join("..", "..")
	program := func(path string) bool {
		fi, err := os.Stat(filepath.Join(repo, path))
		return err == nil && fi.Mode()&0o111 != 0
	}
	for text, want := range map[string]string{
		"cp a b\nchmod 755 b\n":                         "s:1",
		"[linux] cp a b\n[linux] chmod 0700 b\n":        "s:1",
		"cp $DEVVM_REPO/scripts/test.sh b\n":            "s:1",
		"cp $DEVVM_BIN/devvm pfx/devvm\n":               "s:1",
		"chmod 755 bin/a\ncp bin/a bin/b\n":             "s:2",
		"cp tool bin/\nchmod 755 bin/tool\n":            "s:1",
		"cp tool bin\nchmod 755 bin/tool\n":             "s:1",
		"cp_exe $DEVVM_BIN/devvm b\ncp b c\n":           "s:2",
		"cp a b\nchmod 755 $WORK/b\n":                   "s:1",
		"cp_exe a b\nchmod 755 b\n":                     "",
		"cp a b\nchmod 644 b\n":                         "",
		"cp $DEVVM_REPO/mise.toml b\n":                  "",
		"exec sh r.sh\n-- r.sh --\ncp a b\nchmod 755 b": "",
	} {
		if got := strings.Join(barePrograms("s", text, program), " "); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
	scripts, err := filepath.Glob(filepath.Join(scriptsDir(), "*.txtar"))
	if err != nil || len(scripts) == 0 {
		t.Fatal("no scripts", err)
	}
	for _, s := range scripts {
		b, err := os.ReadFile(s) //nolint:gosec // the repo's own scripts
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range barePrograms(filepath.Base(s), string(b), program) {
			t.Errorf("%s copies a program with cp: use cp_exe", at)
		}
	}
}
