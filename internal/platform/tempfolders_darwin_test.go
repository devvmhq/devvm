package platform

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// On macOS, the temporary folders hold the ones /tmp and /var/tmp link
// to, and this user's own in /private/var/folders, as getconf names it,
// whatever $TMPDIR says: it's unset over ssh.
func TestTempFoldersDarwin(t *testing.T) {
	got := TempFolders("")
	for _, want := range []string{"/private/tmp", "/private/var/tmp"} {
		if !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want %s in it", got, want)
		}
	}
	out, err := exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	own, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, own) {
		t.Errorf("TempFolders = %q, want this user's %s in it", got, own)
	}
	for _, f := range got[5:] {
		if m, _ := filepath.Match("/private/var/folders/*/*/T", f); !m {
			t.Errorf("TempFolders has %s, not a user's folder in /private/var/folders", f)
		}
	}
}
