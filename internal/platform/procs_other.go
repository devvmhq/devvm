//go:build !darwin && !linux

package platform

import "errors"

// Processes is unsupported here.
func Processes() ([]int, error) { return nil, errors.ErrUnsupported }
