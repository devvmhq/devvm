package paths

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// On macOS, /System/Volumes/Data and the folders above it hold the
// folders its firmlinks name at the root, /Users and /private among them,
// by name and in another case; a folder on the system volume alone, such
// as /usr/bin, isn't in it. A folder named on the data volume is still
// inside its folders as the root names them. /.nofollow and /.resolve/N
// are the root by other names.
func TestInFirmlinks(t *testing.T) {
	// /Users, the firmlink that holds the home folders, which every Mac
	// has: HOME, which the test runner points at a temporary folder, may
	// be anywhere.
	home := "/Users"
	// The user's own temporary folder, as getconf names it, whatever
	// $TMPDIR says: it's unset over ssh.
	out, err := exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, dir string
		in        bool
	}{
		{home, dataVolume, true},
		{home, "/System/Volumes", true},
		{home, "/System", true},
		{home, "/system/volumes/data", true},
		{home, dataVolume + "/Users", true},
		{home, dataVolume + "/users", true},
		{"/private/tmp", dataVolume, true},
		{"/private/tmp", dataVolume + "/private", true},
		{tmp, dataVolume + "/private/var/folders", true},
		{filepath.Join(home, "none", "deeper"), dataVolume, true},
		{"/usr/bin", dataVolume, false},
		{"/usr/bin", "/System/Volumes", false},
		{home, dataVolume + "/private", false},
		{dataVolume + home, home, true},
		{dataVolume + home + "/x", home, true},
		// /.nofollow and /.resolve/N name the root, so they hold every
		// folder, and what's below them is the folder of that name.
		{home, "/.nofollow", true},
		{"/private/tmp", "/.nofollow", true},
		{"/private/tmp", "/.resolve/1", true},
		{home, "/.nofollow" + dataVolume, true},
		{"/.nofollow" + home, home, true},
		{"/usr/bin", "/.nofollow/Users", false},
	} {
		if got := In(tc.path, tc.dir); got != tc.in {
			t.Errorf("In(%s, %s) = %v", tc.path, tc.dir, got)
		}
	}
	if !Under(dataVolume+home+"/x", home) {
		t.Errorf("Under(%s, %s) = false", dataVolume+home+"/x", home)
	}
}
