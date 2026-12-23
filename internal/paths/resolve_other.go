//go:build !darwin

package paths

// dataVolume is macOS's data volume, which other systems don't have: a
// path has no other name there.
const dataVolume = ""

// atRoot returns path as it is: only macOS names the root otherwise.
func atRoot(path string) string { return path }
