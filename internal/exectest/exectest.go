// Package exectest writes the programs a test runs (WriteFile): its stubs,
// its scripts and its copies of devvm.
//
// On Linux, a process another goroutine starts while a test writes a file
// holds the file's descriptor until it execs, as Go closes it only there,
// and running a file that any process has open for writing fails with
// "text file busy" (ETXTBSY). So a test that writes a program with
// os.WriteFile and runs it at once fails now and then, when another test
// starts a process meanwhile, and the more loaded the host, the more often.
//
// It's for tests only, and standard library only, so internal/proxy's
// tests use it too.
package exectest

import (
	"io/fs"
	"os"
	"syscall"
)

// WriteFile is os.WriteFile for a program, a script included: no process
// starts while the file is open (syscall.ForkLock), so none holds it, and
// it can run as soon as it's written.
func WriteFile(name string, data []byte, perm fs.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(name, data, perm) //nolint:forbidigo // a test's program, written in place under the lock
}
