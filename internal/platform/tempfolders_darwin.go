package platform

import "path/filepath"

// TempFolders returns the system's temporary folders, which other programs
// share, as a project folder's check compares them (project.Unsafe):
// tmpdir, the one os.TempDir gives ($TMPDIR, else /tmp), then /tmp and
// /var/tmp and the folders they link to, /private/tmp and
// /private/var/tmp, then each user's own in /private/var/folders, its T,
// which getconf DARWIN_USER_TEMP_DIR names. $TMPDIR names it in a login's
// session but not over ssh, so it's found by its place rather than by
// $TMPDIR. A user's folder that devvm can't search isn't found, and a
// VM can't read it either.
func TempFolders(tmpdir string) []string {
	ts := []string{tmpdir, "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp"}
	// The pattern is a constant, so Glob's only error, ErrBadPattern, can't happen.
	users, _ := filepath.Glob("/private/var/folders/*/*/T")
	return append(ts, users...)
}
