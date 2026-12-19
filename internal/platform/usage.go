package platform

import (
	"io/fs"
	"path/filepath"
)

// DiskUsage is the disk space a file, or a folder and everything in it,
// takes, as du counts it: each file's blocks, a file with several links
// once. Links aren't followed. Blocks a copy-on-write clone shares with
// its original count for both. It fails on what it can't read.
func DiskUsage(path string) (int64, error) {
	return diskUsage(path, func(err error) error { return err })
}

// Du is DiskUsage for a count that shows or sums what's there: what it
// can't read counts nothing and the rest counts, so one folder a VM left
// unreadable hides only what's in it. A path that's gone counts 0.
func Du(path string) int64 {
	n, _ := diskUsage(path, func(error) error { return nil })
	return n
}

// diskUsage is DiskUsage, with unread told each error of what it can't
// read: nil from it goes on past that, and an error ends the count.
func diskUsage(path string, unread func(error) error) (int64, error) {
	var n int64
	seen := map[string]bool{}
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return unread(err)
		}
		fi, err := d.Info()
		if err != nil {
			return unread(err)
		}
		if id := DevIno(fi); id != "" {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		n += allocated(fi)
		return nil
	})
	return n, err
}
