package paths

// dataVolume is where macOS mounts its data volume, which holds the
// user's files. Its firmlinks, listed in /usr/share/firmlinks, give
// folders on it a second name at the root: /System/Volumes/Data/Users is
// /Users, /System/Volumes/Data/private is /private. No name or identity
// above /Users or /private leads to /System/Volumes/Data, as their
// parent is /, so a folder there is found by its name on the volume too
// (dataName).
const dataVolume = "/System/Volumes/Data"

// atRoot returns path, clean, as the root names it: macOS's /.nofollow
// and /.resolve/N are the root by other names (rootNamed).
func atRoot(path string) string { return rootNamed(path) }
