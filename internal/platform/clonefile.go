package platform

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// CloneFile makes dst, which mustn't exist, a copy of src, a regular file,
// with mode perm: a clone that shares src's blocks where the file system
// makes one (clonefile on macOS, FICLONE on Linux), otherwise a copy.
// Neither src nor dst is followed through a link.
func CloneFile(src, dst string, perm os.FileMode) error {
	// clonefile with CLONE_NOFOLLOW clones a link as a link.
	if err := regular(src); err != nil {
		return err
	}
	if err := cloneFile(src, dst); err == nil {
		return os.Chmod(dst, perm)
	}
	return copyFile(src, dst, perm)
}

// CloneFileIn is CloneFile for src, an open regular file, and name, a path
// in root that mustn't exist, reached only through root, so no link leads
// the write out of root's folder. A copy, which shares no blocks with src,
// is on the disk when it returns, so src can go.
func CloneFileIn(root *os.Root, name string, src *os.File, perm os.FileMode) error {
	if fi, err := src.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return errors.New(src.Name() + " isn't a regular file")
	}
	dir, err := root.Open(filepath.Dir(name)) //nolint:forbidigo // a folder, for its descriptor
	if err != nil {
		return err
	}
	err = cloneFileAt(src, dir, filepath.Base(name))
	_ = dir.Close() // only read
	if err == nil {
		return root.Chmod(name, perm)
	}
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:forbidigo // a new file, O_EXCL
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	if err == nil {
		err = out.Chmod(perm)
	}
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// Reflink makes dst, which mustn't exist, a clone of src, a regular file,
// with mode perm, sharing its blocks (clonefile on macOS, FICLONE on
// Linux). It never copies: where the file system makes no clone it fails,
// leaving no dst, and its caller chooses what to do instead.
func Reflink(src, dst string, perm os.FileMode) error {
	if err := regular(src); err != nil {
		return err
	}
	if err := cloneFile(src, dst); err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}

// regular refuses path unless it's a regular file itself, not a link to
// one.
func regular(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(path + " isn't a regular file")
	}
	return nil
}

// copyFile copies src, a regular file that isn't a link, into dst, a new
// file of mode perm.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.OpenFile(src, os.O_RDONLY|noFollow, 0) //nolint:forbidigo,gosec // its callers' files, devvm's images, opened through no link
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(src + " isn't a regular file")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, perm) //nolint:forbidigo,gosec // a new file, its caller's
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(perm); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
