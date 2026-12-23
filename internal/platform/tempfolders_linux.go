package platform

import (
	"os"
	"strconv"
)

// TempFolders returns the folders that programs share for temporary
// files, sockets, locks and crash reports, as a project folder's check
// compares them (project.Unsafe): tmpdir, the one os.TempDir gives
// ($TMPDIR, else /tmp), and rundir, $XDG_RUNTIME_DIR when it's set (""
// otherwise), then /tmp and /var/tmp; /var/crash, where Ubuntu's apport,
// and Debian's when it's installed, keep every program's crash reports,
// which hold its memory, as kdump keeps the kernel's on Fedora, after
// /var/tmp so /var is refused as a folder every system has; /dev/shm,
// where every program's POSIX shared memory is (shm_overview(7));
// /run/lock, the system's lock files, which /var/lock links to; /run/shm,
// shared memory's older name, a folder or a link on some systems and on
// others none, after /run/lock so /run is refused as a folder that's
// there; and this user's runtime folder in /run/user, which systemd makes
// for each user's session (pam_systemd(8)), found by its place as well,
// for a session that didn't set $XDG_RUNTIME_DIR.
func TempFolders(tmpdir, rundir string) []string {
	return []string{
		tmpdir, rundir, "/tmp", "/var/tmp", "/var/crash", "/dev/shm", "/run/lock", "/run/shm",
		"/run/user/" + strconv.Itoa(os.Getuid()),
	}
}
