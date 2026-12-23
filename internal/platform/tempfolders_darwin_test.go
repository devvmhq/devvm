package platform

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// On macOS, the shared temporary folders hold the ones /tmp and /var/tmp
// link to, the core dumps' /cores, and this user's own in
// /private/var/folders, T, C, 0 and X, as getconf names T, C and 0, whatever
// $TMPDIR says: it's unset over ssh. They list every user's T before any
// C, 0 or X, so a user's folder there is refused as T's.
func TestTempFoldersDarwin(t *testing.T) {
	got := TempFolders("", "")
	for _, want := range []string{"/private/tmp", "/private/var/tmp", "/cores"} {
		if !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want %s in it", got, want)
		}
	}
	ownT := getconfDir(t, exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_TEMP_DIR"))
	ownC := getconfDir(t, exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_CACHE_DIR"))
	own0 := getconfDir(t, exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_DIR"))
	user := filepath.Dir(ownT)
	if filepath.Dir(ownC) != user || filepath.Dir(own0) != user {
		t.Fatalf("getconf's T, C and 0, %s, %s and %s, aren't in one user's folder", ownT, ownC, own0)
	}
	for _, name := range []string{"T", "C", "0", "X"} {
		if want := filepath.Join(user, name); !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want this user's %s in it", got, want)
		}
	}
	lastT := -1
	for i, f := range got[7:] {
		m, _ := filepath.Match("/private/var/folders/*/*/[TC0X]", f)
		if !m {
			t.Errorf("TempFolders has %s, not a user's folder in /private/var/folders", f)
		}
		if filepath.Base(f) == "T" {
			if lastT != i-1 {
				t.Errorf("TempFolders has %s after a folder that isn't a T", f)
			}
			lastT = i
		}
	}
}

// getconfDir runs c, a getconf that prints a folder, and returns the
// folder with its links resolved.
func getconfDir(t *testing.T, c *exec.Cmd) string {
	t.Helper()
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
