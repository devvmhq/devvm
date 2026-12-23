package platform

import (
	"os"
	"slices"
	"strconv"
	"testing"
)

// On Linux, the shared temporary folders hold the crash reports', shared
// memory's, under both its names, the lock files', and this user's
// runtime folder in /run/user, whatever $XDG_RUNTIME_DIR says: a session
// may not set it.
func TestTempFoldersLinux(t *testing.T) {
	got := TempFolders("", "")
	own := "/run/user/" + strconv.Itoa(os.Getuid())
	for _, want := range []string{"/var/crash", "/dev/shm", "/run/shm", "/run/lock", own} {
		if !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want %s in it", got, want)
		}
	}
}
