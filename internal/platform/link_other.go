//go:build !unix

package platform

import (
	"errors"
	"os"
)

// LinkAt is unsupported here: its callers copy instead.
func LinkAt(*os.File, string, *os.File, string) error { return errors.ErrUnsupported }
