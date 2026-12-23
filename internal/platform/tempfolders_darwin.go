package platform

import "path/filepath"

// TempFolders returns the folders that programs share for temporary
// files, sockets, caches and core dumps, as a project folder's check
// compares them (project.Unsafe): tmpdir, the one os.TempDir gives
// ($TMPDIR, else /tmp), and rundir, $XDG_RUNTIME_DIR when it's set (""
// otherwise), then /tmp and /var/tmp and the folders they link to,
// /private/tmp and /private/var/tmp, and /cores, where the system writes
// a crashed program's memory when core dumps are on (core(5)), then each
// user's own in /private/var/folders. There, confstr(3) names a user's
// T, for temporary files (getconf DARWIN_USER_TEMP_DIR), C, for caches
// (DARWIN_USER_CACHE_DIR), and 0, the user's folder that the system's
// services keep their files in (DARWIN_USER_DIR), and macOS keeps
// the copies it makes of running apps for their code signatures in X
// beside them. $TMPDIR names T in a login's session but not over ssh, so
// they're found by their place rather than by $TMPDIR, T first. A user's
// folder that devvm can't search isn't found, and a VM can't read it
// either.
func TempFolders(tmpdir, rundir string) []string {
	ts := []string{tmpdir, rundir, "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp", "/cores"}
	for _, name := range []string{"T", "C", "0", "X"} {
		// The pattern is a constant, so Glob's only error, ErrBadPattern, can't happen.
		users, _ := filepath.Glob("/private/var/folders/*/*/" + name)
		ts = append(ts, users...)
	}
	return ts
}
