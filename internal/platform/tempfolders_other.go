//go:build !darwin && !linux

package platform

// TempFolders returns the folders that programs share for temporary
// files, as a project folder's check compares them (project.Unsafe):
// tmpdir, the one os.TempDir gives ($TMPDIR, else /tmp), and rundir,
// $XDG_RUNTIME_DIR when it's set ("" otherwise), then /tmp and /var/tmp.
func TempFolders(tmpdir, rundir string) []string {
	return []string{tmpdir, rundir, "/tmp", "/var/tmp"}
}
