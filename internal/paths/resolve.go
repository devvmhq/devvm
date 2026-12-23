package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// A path the host checks against a folder is resolved one of three ways,
// each for its own question:
//
//   - Physical: every symlink in it, as far as the path exists. For where a
//     folder or a file really is, made yet or not: a project folder against
//     devvm's own, a key against the folders VMs mount.
//   - PhysicalParent: its folder's symlinks, the last element as named. For
//     a path that may itself be a symlink devvm mustn't follow, or that the
//     VM could make: a path under .git to lock, a key's recorded path, a
//     Seatbelt rule.
//   - filepath.EvalSymlinks itself, which fails when the path doesn't
//     exist. For a path that must: the folder devvm runs in, a link's
//     TARGET, mise's folder.
//
// Then Within and Below compare it with a folder that is resolved the
// same way, by name; In and Under by identity too, for a check that keeps
// a VM away from a folder.

// Physical returns path with its symlinks resolved, as far as it exists:
// the part that doesn't is joined, as named, onto the deepest folder that
// does, so a folder devvm hasn't made yet is where it will be.
func Physical(path string) string {
	rest := ""
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		if filepath.Dir(p) == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// PhysicalParent returns path with its folder's symlinks resolved and its
// last element as named, or path cleaned when the folder doesn't exist
// (yet: a VM could make it).
func PhysicalParent(path string) string {
	if d, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(d, filepath.Base(path))
	}
	return filepath.Clean(path)
}

// Within reports whether path is dir or inside it: by name, so both are
// clean and resolved the same way. Every path is within /.
func Within(path, dir string) bool {
	return path == dir || Below(path, dir)
}

// Below reports whether path is inside dir, and isn't dir itself: by
// name, so both are clean and resolved the same way.
func Below(path, dir string) bool {
	return path != dir && strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// In reports whether path is dir or inside it: by name, as Within, or by
// identity, path or a folder above it being the same folder as dir, so a
// name that differs only in case on a volume that ignores it, such as
// ~/.Config on macOS, is still dir. On macOS, path is also found by its
// name on the data volume (dataVolume), so /System/Volumes/Data holds
// /Users and /private/tmp, and /.nofollow is / (atRoot). A check that
// keeps a VM away from a folder uses In, never Within alone. An empty dir
// holds nothing.
func In(path, dir string) bool {
	d := DirOf(dir)
	if d.name == "" {
		return false
	}
	// A match by the name given needs no stat of path or its folders.
	if Within(atRoot(filepath.Clean(path)), d.name) {
		return true
	}
	return FolderOf(path).In(d)
}

// Folder is a folder as In compares it with a folder that may hold it: its
// names, the one it was given and its name on macOS's data volume, and the
// identity of each folder those name, it and those above it, read once,
// so a check against many folders, such as a project folder's against
// every temporary folder (project.Unsafe), stats each of them once.
type Folder struct {
	// Path is the folder's path, cleaned, as it was given.
	Path  string
	names []string
	ids   []os.FileInfo
}

// FolderOf reads the folder path names, which need not exist: the part
// that doesn't has no identity, and is compared by name.
func FolderOf(path string) Folder {
	return folderOf(path, dataVolume)
}

// folderOf is FolderOf, with path also named on the data volume mounted
// at data (dataVolume on macOS, none when "").
func folderOf(path, data string) Folder {
	f := Folder{Path: filepath.Clean(path)}
	f.names = []string{atRoot(f.Path)}
	if n := dataName(f.names[0], data); n != "" {
		f.names = append(f.names, n)
	}
	for _, n := range f.names {
		for p := n; ; p = filepath.Dir(p) {
			if fi, err := os.Stat(p); err == nil {
				f.ids = append(f.ids, fi)
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return f
}

// Dir is a folder that may hold others, as In compares it: its name and
// its identity, read once.
type Dir struct {
	name string
	id   os.FileInfo
}

// DirOf reads the folder dir names; an empty dir holds nothing, and one
// that doesn't exist holds what's in it by name alone.
func DirOf(dir string) Dir {
	if dir == "" {
		return Dir{}
	}
	d := Dir{name: atRoot(filepath.Clean(dir))}
	if fi, err := os.Stat(d.name); err == nil {
		d.id = fi
	}
	return d
}

// In reports whether f is dir or inside it, as In finds it: by one of f's
// names, or by the identity of f or a folder above it.
func (f Folder) In(dir Dir) bool {
	if dir.name == "" {
		return false
	}
	for _, n := range f.names {
		if Within(n, dir.name) {
			return true
		}
	}
	if dir.id == nil {
		return false
	}
	for _, fi := range f.ids {
		if os.SameFile(fi, dir.id) {
			return true
		}
	}
	return false
}

// rootNamed returns path with any leading /.nofollow or /.resolve/N taken
// off, which on macOS name the root and resolve what follows them in their
// own way: the root by another name, whose identity isn't /'s, so neither
// names nor identities see that it holds every folder.
func rootNamed(path string) string {
	for {
		rest, ok := strings.CutPrefix(path, "/.nofollow")
		if !ok {
			r, ok2 := strings.CutPrefix(path, "/.resolve/")
			if !ok2 {
				return path
			}
			n, after, _ := strings.Cut(r, "/")
			if n == "" || strings.Trim(n, "0123456789") != "" {
				return path
			}
			rest = "/" + after
		}
		if rest != "" && rest[0] != '/' {
			return path
		}
		path = filepath.Clean("/" + rest)
	}
}

// dataName returns path, a clean absolute path, as the data volume
// mounted at data names it, or "" when it has no other name there: data
// is "", or path is already on it, or the volume's folder of that name,
// for the deepest part of path that exists, isn't the same folder.
func dataName(path, data string) string {
	if data == "" || !filepath.IsAbs(path) || path == "/" || Within(path, data) {
		return ""
	}
	for p := path; filepath.Dir(p) != p; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if di, err := os.Stat(filepath.Join(data, p)); err == nil && os.SameFile(fi, di) {
			return filepath.Join(data, path)
		}
		return ""
	}
	return ""
}

// Under reports whether path is inside dir, and isn't dir itself, as In
// finds it: its folder is In dir.
func Under(path, dir string) bool {
	path = filepath.Clean(path)
	return filepath.Dir(path) != path && In(filepath.Dir(path), dir)
}
