//go:build !darwin && !linux

package platform

import "errors"

// ProcessParent is unsupported here.
func ProcessParent(int) (int, error) { return 0, errors.ErrUnsupported }
