package stubtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// stubPackage is the stubs' binary.
const stubPackage = "github.com/devvmhq/devvm/internal/stubtest/stub"

// sources are the folders the stub binary is built from, from the
// module's root.
func sources() []string {
	return []string{"internal/stubtest/stub", "internal/stubtest/stubkey", "internal/stubtest/stubstate"}
}

// stubCache is the test process's stubs' folder.
var stubCache = sync.OnceValue(func() *cache { return &cache{} })

// A cache is the stubs' folder once found or built, and the folder held
// open with a shared lock for as long as the test process runs, so no
// other process's prune removes it.
type cache struct {
	mu   sync.Mutex
	dir  string
	held *os.File
}

// built is the stubs' folder: the binary and its links, in
// $TMPDIR/devvm-stubs-<hash>, the hash of its sources and Go's version.
// Every test process, and every run until the sources change, finds it
// there, so the binary builds once. Each process that uses a folder holds
// it with a shared lock until it ends, and folders a day old that no
// process holds are removed. One that's gone (a test's TMPDIR) is built
// again.
func built() (string, error) {
	c := stubCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir != "" && exists(filepath.Join(c.dir, "stub")) {
		return c.dir, nil
	}
	dir, held, err := build()
	if err != nil {
		return "", err
	}
	if c.held != nil {
		_ = c.held.Close()
	}
	c.dir, c.held = dir, held
	return dir, nil
}

// buildTries is how many times build builds a folder that another
// process's prune removes before this one could hold it.
const buildTries = 3

// build holds the stubs' folder, building it first unless it's there
// already, and returns it with the held folder.
func build() (string, *os.File, error) {
	root, err := moduleRoot()
	if err != nil {
		return "", nil, err
	}
	sum, err := sourcesHash(root)
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(os.TempDir(), "devvm-stubs-"+sum)
	for try := 0; ; try++ {
		held, err := hold(dir)
		if err != nil {
			return "", nil, err
		}
		if held != nil {
			prune(dir)
			return dir, held, nil
		}
		if try == buildTries {
			break
		}
		if err := buildAt(root, dir); err != nil {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("stubtest: %s was removed %d times while it was being built", dir, buildTries)
}

// hold opens dir and takes its shared lock, which prune never removes a
// folder under; nil when dir, or its stub, isn't there, or when the
// folder locked is no longer dir (pruned, then built again meanwhile).
func hold(dir string) (*os.File, error) {
	f, err := os.Open(dir) //nolint:gosec // the stubs' own folder
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, err
	}
	locked, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !stillAt(dir, locked) {
		_ = f.Close()
		return nil, nil
	}
	return f, nil
}

// stillAt reports whether the folder locked is still dir, with its stub:
// not pruned before the lock was taken, nor built again since.
func stillAt(dir string, locked os.FileInfo) bool {
	now, err := os.Stat(dir)
	return err == nil && os.SameFile(locked, now) && exists(filepath.Join(dir, "stub"))
}

// buildAt builds the stubs' folder at dir, in a folder of its own that
// it then renames to dir, so no process sees one half built. When
// another process built it meanwhile, its folder stays, and when one is
// still being pruned there, build's next hold finds it gone.
func buildAt(root, dir string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "devvm-stubs-new.")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := buildInto(root, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil && !exists(dir) {
		return err
	}
	return nil
}

// buildInto builds the binary into dir, then links each stub's name to
// it there.
func buildInto(root, dir string) error {
	ctx := context.Background() //nolint:forbidigo // built once for the whole test process, past any one test
	bin := filepath.Join(dir, "stub")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, stubPackage) //nolint:gosec // the test's own temporary folder
	cmd.Dir = root
	cmd.Env = append(GitEnv(os.Environ()), "CGO_ENABLED=0") // go reads the checkout's own repo to stamp the binary
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("building the stubs: %w\n%s", err, out)
	}
	out, err := exec.CommandContext(ctx, bin, "names").Output() //nolint:gosec // the stub just built
	if err != nil {
		return fmt.Errorf("the stubs' names: %w", err)
	}
	for name := range strings.FieldsSeq(string(out)) {
		if name == "stub" {
			continue
		}
		if err := os.Symlink("stub", filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// sourcesHash is the hash of the stub's Go files (not its tests), Go's
// version and the platform, cut to 16 hex digits.
func sourcesHash(root string) (string, error) {
	h := sha256.New()
	h.Write([]byte(runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"))
	for _, src := range sources() {
		files, err := filepath.Glob(filepath.Join(root, src, "*.go"))
		if err != nil {
			return "", err
		}
		slices.Sort(files)
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f) //nolint:gosec // the repo's own sources
			if err != nil {
				return "", err
			}
			h.Write([]byte(f[len(root):] + "\n"))
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// prune removes the stubs' folders beside keep, other than keep, that are
// a day old and that no test process holds (hold): another worktree's
// tests may still use a folder its sources built a day ago.
func prune(keep string) {
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(keep), "devvm-stubs-*"))
	for _, d := range old {
		if d != keep {
			removeUnheld(d)
		}
	}
}

// removeUnheld removes dir when it's a day old and no process holds its
// lock, holding it exclusively meanwhile, so no process takes it while it
// goes. Its age is read once locked, and only while dir is still the
// folder locked, so one pruned and built afresh meanwhile stays.
func removeUnheld(dir string) {
	f, err := os.Open(dir) //nolint:gosec // the stubs' own folder
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return
	}
	locked, err := f.Stat()
	if err != nil || time.Since(locked.ModTime()) <= 24*time.Hour {
		return
	}
	if now, err := os.Stat(dir); err == nil && os.SameFile(locked, now) {
		_ = os.RemoveAll(dir)
	}
}

// moduleRoot is the module's root, found from the test's own folder up.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if exists(filepath.Join(dir, "go.mod")) {
			return dir, nil
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", errors.New("stubtest: no go.mod above the test's folder")
		}
		dir = up
	}
}

// exists reports whether path is there.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
