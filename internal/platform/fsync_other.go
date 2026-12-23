//go:build !unix

package platform

import "os"

// Fsync is os.File.Sync here.
func Fsync(f *os.File) error { return f.Sync() }
