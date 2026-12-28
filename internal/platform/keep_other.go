//go:build !darwin && !linux

package platform

import "os"

// KeepChecked makes to, which mustn't exist, the file src is, src open and
// checked by its caller: from, the name src was opened at, linked as to,
// which never replaces what's there, then unlinked. What's at to must then
// be src's own file, else it's removed (ErrNotKept). to keeps src's mode,
// as it's the same file.
func KeepChecked(src *os.File, from, to string) error {
	fi, err := keepable(src)
	if err != nil {
		return err
	}
	if err := linkAway(from, to); err != nil {
		return err
	}
	return moved(to, fi)
}
