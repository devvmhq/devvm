package assets

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
)

// carriedRun runs guest/carried.sh as devvm does, bin's commands before
// the machine's, and returns what it printed, its errors and its exit
// code.
func carriedRun(t *testing.T, bin string, in io.Reader, args ...string) (stdout []byte, stderr string, code int) {
	t.Helper()
	script, err := fs.ReadFile(FS, "guest/carried.sh")
	must(t, err)
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"-c", string(script), "devvm-carried"}, args...)...) //nolint:gosec // devvm's own embedded script
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	var out, errs bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &out, &errs
	var e *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &e) {
		t.Fatal(err)
	}
	return out.Bytes(), errs.String(), cmd.ProcessState.ExitCode()
}

// carriedBin is a folder of commands that stand in for the machine's: id
// says that the user is root, sudo and more's as given.
func carriedBin(t *testing.T, more map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	fakes := map[string]string{"id": "echo 0", "sudo": "echo 'sudo ran' >&2; exit 1"}
	for name, body := range more {
		fakes[name] = body
	}
	for name, body := range fakes {
		must(t, exectest.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o700))
	}
	return bin
}

// gnuTar says that it's GNU's, then does what body does.
func gnuTar(body string) string {
	return "[ \"$1\" != --version ] || { echo 'tar (GNU tar) 1.35'; exit 0; }\n" + body
}

// carried.sh asks for root only when there may be something to copy, so a
// VM from before carried files, whatever its tar and with no sudo, counts
// none, and it runs itself again as root with what it was given.
func TestCarriedRoot(t *testing.T) {
	dir := t.TempDir()
	user := carriedBin(t, map[string]string{"id": "echo 501", "tar": "exit 1"})
	for _, missing := range []string{"none", "none/of/these"} {
		if out, errs, code := carriedRun(t, user, nil, "measure", filepath.Join(dir, missing)); string(out) != "0\n" || errs != "" || code != 0 {
			t.Errorf("%s: %q, %q, exit %d", missing, out, errs, code)
		}
	}
	if _, errs, code := carriedRun(t, user, nil, "measure", dir); errs != "sudo ran\n" || code != 1 {
		t.Errorf("a folder, as a user: %q, exit %d", errs, code)
	}
	rooted := carriedBin(t, map[string]string{
		"id":   `[ -n "${ROOTED-}" ] && echo 0 || echo 501`,
		"sudo": `[ "$1" = -n ] || exit 9; shift; export ROOTED=1; exec "$@"`,
	})
	if out, errs, code := carriedRun(t, rooted, nil, "measure", dir); string(out) != "0\n" || errs != "" || code != 0 {
		t.Errorf("an empty folder, through sudo: %q, %q, exit %d", out, errs, code)
	}
}

// carried.sh fails rather than copy what isn't the folder, or copy it in
// part: a link, a file, a tar that isn't GNU's, one that fails, and one
// that exits 0 with a line that says what it left out, wherever it is.
func TestCarriedRefuses(t *testing.T) {
	root := t.TempDir()
	dir, link, file := filepath.Join(root, "dir"), filepath.Join(root, "link"), filepath.Join(root, "file")
	must(t, os.Mkdir(dir, 0o700))
	fill := func() { must(t, os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o600)) }
	must(t, os.Symlink(dir, link))
	must(t, os.WriteFile(file, nil, 0o600))
	fine := gnuTar("cat > /dev/null; printf 12345")
	for _, c := range []struct {
		name, tar, path string
		cmds            []string
		want            string // on stderr
	}{
		{"a link", fine, link, []string{"measure", "save", "restore"}, "is a link"},
		{"a file", fine, file, []string{"measure", "save"}, "isn't a folder"},
		{"another tar", "echo 'tar (busybox) 1.37'", dir, []string{"measure", "save", "restore"}, "needs GNU tar"},
		{"no tar", "exit 127", dir, []string{"measure", "save", "restore"}, "needs GNU tar"},
		{"tar fails", gnuTar("cat > /dev/null; exit 2"), dir, []string{"measure", "save", "restore"}, ""},
		{"tar leaves something out", gnuTar("cat > /dev/null; printf 12345; echo 'tar: a: lost' >&2"), dir, []string{"measure", "save", "restore"}, "tar: a: lost"},
		{"and says more", gnuTar("cat > /dev/null; printf 'one\\ntar: a: lost\\ntwo\\n' >&2"), dir, []string{"measure", "save", "restore"}, "tar: a: lost"},
		{"no such command", fine, dir, []string{"delete"}, "no command delete"},
	} {
		bin := carriedBin(t, map[string]string{"tar": c.tar, "sync": ":"})
		for _, cmd := range c.cmds {
			fill() // restore empties it first
			if _, errs, code := carriedRun(t, bin, strings.NewReader("x"), cmd, c.path); code == 0 || !strings.Contains(errs, c.want) {
				t.Errorf("%s, %s: exit %d, %q", c.name, cmd, code, errs)
			}
		}
	}
	fill()
	// A find that can't say what's in the folder doesn't make it empty.
	for name, find := range map[string]string{"fails": "exit 1", "is missing": "exit 127", "fails and prints": "echo ./a; exit 1"} {
		bin := carriedBin(t, map[string]string{"tar": fine, "find": find})
		if out, _, code := carriedRun(t, bin, nil, "measure", dir); code == 0 || len(out) > 0 {
			t.Errorf("find %s: %q, exit %d", name, out, code)
		}
	}
	bin := carriedBin(t, map[string]string{"tar": fine})
	if out, errs, code := carriedRun(t, bin, nil, "measure", dir); string(out) != "5\n" || code != 0 {
		t.Errorf("measure: %q, %q, exit %d", out, errs, code)
	}
	if out, errs, code := carriedRun(t, bin, nil, "save", dir); string(out) != "12345" || code != 0 {
		t.Errorf("save: %q, %q, exit %d", out, errs, code)
	}
}
