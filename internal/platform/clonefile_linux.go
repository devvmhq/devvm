package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// noFollow refuses a link in a file's place.
const noFollow = unix.O_NOFOLLOW

// cloneFile clones src to dst with FICLONE, a reflink that shares src's
// blocks on a file system that has them (Btrfs, XFS), a link at src not
// followed: elsewhere it fails, leaving no dst.
func cloneFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|noFollow, 0) //nolint:forbidigo,gosec // its callers' files, devvm's images, opened through no link
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0o600) //nolint:forbidigo,gosec // a new file, its caller's
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		_ = out.Close()
		return errors.Join(err, os.Remove(dst))
	}
	return out.Close()
}

// cloneFileAt clones the open file src to name, a new file in the open
// folder dir, with FICLONE, as cloneFile does, leaving no name when it
// fails.
func cloneFileAt(src, dir *os.File, name string) error {
	at := int(dir.Fd())
	fd, err := unix.Openat(at, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	err = unix.IoctlFileClone(fd, int(src.Fd()))
	if cerr := unix.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return errors.Join(err, unix.Unlinkat(at, name, 0))
	}
	return nil
}
