//go:build !unix

package platform

import (
	"errors"
	"os/exec"
)

// ownGroup has cmd run in a process group of its own: not on this system
// yet.
func ownGroup(*exec.Cmd) {}

// Exec replaces devvm with another program: not on this system yet.
func Exec(string, []string, []string) error { return errors.ErrUnsupported }
