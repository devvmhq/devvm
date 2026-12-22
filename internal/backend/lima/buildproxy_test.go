package lima

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/vmlog"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A build VM's logs are held to their cap until its build has succeeded:
// one that failed can leave its VM running, so its logs stay held until the
// run ends, or until a build of the same VM later in the run holds them,
// alone. Another VM's keeper goes on.
func TestBuildProxyKeepsLogs(t *testing.T) {
	l, _, _ := testLima(t, "darwin")
	synctest.Test(t, func(t *testing.T) {
		// flood fills vm's serial console past the cap, and reports whether
		// it's held to it a few looks later.
		flood := func(vm string) bool {
			t.Helper()
			path := filepath.Join(l.Dirs.Lima, vm, serialLog)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.Repeat([]byte("a line of a console\n"), vmlog.VMMax/20+1), 0o600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * vmlog.KeepEvery)
			synctest.Wait()
			_, err := os.Stat(path + ".1")
			_ = os.Remove(path + ".1")
			_ = os.Remove(path)
			time.Sleep(2 * vmlog.KeepEvery)
			return err == nil
		}
		start := func(vm vmname.VM) func(ok bool) {
			t.Helper()
			_, _, done, err := buildProxy(t.Context(), l, vm, backend.NetInternet)
			if err != nil {
				t.Fatal(err)
			}
			return done
		}
		other := start(ToolsVM)
		failed := start(OCIVM)
		if !flood(OCIVM.String()) {
			t.Error("the logs of a build that runs aren't held")
		}
		failed(false)
		if !flood(OCIVM.String()) {
			t.Error("the logs of a failed build aren't held")
		}
		again := start(OCIVM)
		if !flood(OCIVM.String()) {
			t.Error("the logs of the next build aren't held")
		}
		again(true)
		if flood(OCIVM.String()) {
			t.Error("the logs are still held after a build that succeeded, so the failed build's keeper went on beside it")
		}
		if !flood(ToolsVM.String()) {
			t.Error("another VM's logs aren't held any more")
		}
		other(true)
	})
}
