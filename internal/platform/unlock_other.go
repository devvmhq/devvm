//go:build !darwin

package platform

import "os"

// Unlock does nothing here: only macOS has flags that a file's owner sets
// to keep it from changing.
func Unlock(*os.File) error { return nil }
