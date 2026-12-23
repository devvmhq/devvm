//go:build !darwin

package platform

// TempFolders returns the system's temporary folders, which other programs
// share, as a project folder's check compares them (project.Unsafe):
// tmpdir, the one os.TempDir gives ($TMPDIR, else /tmp), then /tmp and
// /var/tmp.
func TempFolders(tmpdir string) []string {
	return []string{tmpdir, "/tmp", "/var/tmp"}
}
