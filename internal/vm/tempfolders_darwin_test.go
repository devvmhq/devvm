package vm

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

const dataVolume = "/System/Volumes/Data"

// On macOS, a project folder that is or holds one of the user's folders
// in /private/var/folders, T, C, 0 or X, is refused as a temporary
// folder, and so is the data volume, /System/Volumes/Data, and what holds
// it, which hold /private/tmp through their firmlinks, in any case; a
// folder inside one isn't.
func TestUnsafeTempDarwin(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	userT, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	user := filepath.Dir(userT)
	u := unsafeOf(paths.Dirs{Home: "/nonexistent/home", Data: "/nonexistent/data"})
	for _, tc := range []struct {
		dir, temp string
	}{
		{filepath.Join(user, "C"), filepath.Join(user, "C")},
		{filepath.Join(user, "0"), filepath.Join(user, "0")},
		{filepath.Join(user, "X"), filepath.Join(user, "X")},
		{user, userT},
		{dataVolume + filepath.Join(user, "C"), filepath.Join(user, "C")},
		{dataVolume + user, userT},
		{dataVolume, "/private/tmp"},
		{"/System/Volumes", "/private/tmp"},
		{"/system/VOLUMES/data", "/private/tmp"},
		{dataVolume + "/private", "/private/tmp"},
		{filepath.Join(user, "C", "proj"), ""},
		{filepath.Join(user, "0", "proj"), ""},
		{dataVolume + "/private/tmp/proj", ""},
		{"/usr/bin", ""},
		{"/cores", "/cores"},
		{dataVolume + "/cores", "/cores"},
		{"/.nofollow", "/private/tmp"},
		{"/.nofollow/private", "/private/tmp"},
	} {
		if got := u.Temp(paths.Physical(tc.dir)); got != tc.temp {
			t.Errorf("Temp(%s) = %q, want %q", tc.dir, got, tc.temp)
		}
	}
}

// On macOS, the data volume, /System/Volumes/Data, holds the home folder
// through its firmlink, /Users, as do its Users and what holds the
// volume, in any case; a folder named through the volume is inside
// devvm's data folder too.
func TestUnsafeFirmlinks(t *testing.T) {
	// A home folder in /Users, the firmlink that holds them, which every
	// Mac has: HOME, which the test runner points at a temporary folder,
	// may be anywhere. It needn't exist: what isn't there is compared by
	// name.
	home := "/Users/devvm-test-home"
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := unsafeOf(paths.Dirs{Home: home, Data: data})
	for _, dir := range []string{dataVolume, dataVolume + "/Users", dataVolume + "/users", "/System", "/SYSTEM/Volumes/Data", dataVolume + home, "/.nofollow", "/.nofollow/Users"} {
		if got := u.Holds(dir); got != home {
			t.Errorf("Holds(%s) = %q, want %s", dir, got, home)
		}
	}
	if got := u.Holds(dataVolume + home + "/proj"); got != "" {
		t.Errorf("Holds(%s) = %q, want none", dataVolume+home+"/proj", got)
	}
	if got := u.Inside(dataVolume + data + "/proj"); got != data {
		t.Errorf("Inside(%s) = %q, want %s", dataVolume+data+"/proj", got, data)
	}
}
