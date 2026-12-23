package vm

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

// On Linux, a project folder that is or holds the crash reports' folder,
// shared memory's, the lock files', or the user's runtime folder,
// $XDG_RUNTIME_DIR's or in /run/user, is refused as a temporary folder;
// one inside them isn't.
func TestUnsafeTempLinux(t *testing.T) {
	rt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	own := "/run/user/" + strconv.Itoa(os.Getuid())
	u := unsafeOf(paths.Dirs{Home: "/nonexistent/home", Data: "/nonexistent/data", Runtime: rt})
	for _, tc := range []struct {
		dir, temp string
	}{
		{"/dev/shm", "/dev/shm"},
		{"/var/crash", "/var/crash"},
		{"/var", "/var/tmp"},
		{"/var/crash/proj", ""},
		{"/run/lock", "/run/lock"},
		{"/var/lock", "/run/lock"},
		{"/run", "/run/lock"},
		{"/dev", "/dev/shm"},
		{own, own},
		{"/run/user", own},
		{rt, rt},
		{filepath.Join(rt, "proj"), ""},
		{"/dev/shm/proj", ""},
		{"/run/lock/proj", ""},
		{filepath.Join(own, "proj"), ""},
	} {
		if got := u.Temp(paths.Physical(tc.dir)); got != tc.temp {
			t.Errorf("Temp(%s) = %q, want %q", tc.dir, got, tc.temp)
		}
	}
}
