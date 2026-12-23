//go:build unix

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// LinkAt makes newname in the open folder dst a hard link to name in the
// open folder src, through their descriptors (linkat), never following a
// symbolic link at name: a link there is linked as itself, so its caller
// checks what it linked. It fails across file systems (EXDEV).
func LinkAt(src *os.File, name string, dst *os.File, newname string) error {
	return unix.Linkat(int(src.Fd()), name, int(dst.Fd()), newname, 0)
}
