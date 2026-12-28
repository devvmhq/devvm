package vm

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// hookSync has the seed's scripts run body, a shell script, at each sync,
// the VM's repo at $VM.
func hookSync(t *testing.T, vm, body string) {
	t.Helper()
	hook := filepath.Join(t.TempDir(), "sync")
	if err := exectest.WriteFile(hook, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SYNC", hook)
	t.Setenv("VM", vm)
}

// The IDs of the boot the seed's scripts run in (runSeedScript), and of
// the one after it (bootedAt).
const (
	firstBoot = "2d0b7a4e-first"
	nextBoot  = "91c3f6d8-next"
)

// Names of a process for vmProc: one that's gone before its name is read,
// and one that has the VM hide every process of another user's.
const (
	procGone = "(gone)"
	procHide = "(hidden)"
)

// vmProc is script with a /proc of the test's own, of a VM whose boot has
// the ID id and began at kernel, zero for one it can't say, and that runs
// systemd and the processes named running.
func vmProc(t *testing.T, script, id string, kernel time.Time, running ...string) string {
	t.Helper()
	proc := t.TempDir()
	writeIn(t, proc, "sys/kernel/random/boot_id", id+"\n")
	if !kernel.IsZero() {
		writeIn(t, proc, "stat", "cpu 1 2\nbtime "+strconv.FormatInt(kernel.Unix(), 10)+"\nctxt 1\n")
	}
	if !slices.Contains(running, procHide) {
		writeIn(t, proc, "1/comm", "systemd\n")
	}
	for i, name := range running {
		at := strconv.Itoa(100+i) + "/comm"
		if name == procGone {
			// A read of a folder fails, as one of a process that's gone.
			at += "/x"
		}
		writeIn(t, proc, at, name+"\n")
	}
	return strings.ReplaceAll(script, "/proc/", proc+"/")
}

// bootedAt is script as a VM runs it, in its next boot, whose kernel says
// it booted at kernel, and whose /dev has a device made at dev, the oldest
// since its clock was set, with one made before that, in 1970, and one
// touched since; a zero time is one it can't read. It runs the processes
// named running (vmProc). A file's own times are the test's file's, as
// either stat, GNU's or macOS's, gives them.
func bootedAt(t *testing.T, script string, kernel, dev time.Time, running ...string) string {
	t.Helper()
	devs := "echo 3"
	// A Mac's VM makes much of /dev with the time its systemd was built.
	devs += "; echo " + strconv.FormatInt(time.Now().AddDate(0, -3, 0).Unix(), 10)
	if !dev.IsZero() {
		devs += "; echo " + strconv.FormatInt(dev.Unix()+3600, 10) + "; echo " + strconv.FormatInt(dev.Unix(), 10)
	}
	stat, err := exec.LookPath("stat")
	if err != nil {
		t.Fatal(err)
	}
	// A program, as the scripts' own sh runs it too.
	bin := t.TempDir()
	fake := `#!/bin/sh
for f; do :; done
case $f in /dev/*) ` + devs + `; exit ;; esac
` + stat + ` -c "$2" -- "$f" 2>/dev/null && exit
case $2 in "%i %Y") exec ` + stat + ` -f "%i %m" "$f" ;; %a) exec ` + stat + ` -f %Lp "$f" ;; *) exec ` + stat + ` -f %m "$f" ;; esac
`
	if err := exectest.WriteFile(filepath.Join(bin, "stat"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	return "PATH='" + bin + "':$PATH; " + vmProc(t, script, nextBoot, kernel, running...)
}

// emptyAt makes the empty file name in dir, with the time at.
func emptyAt(t *testing.T, dir, name string, at time.Time) {
	t.Helper()
	writeIn(t, dir, name, "")
	if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
		t.Fatal(err)
	}
}

// cutAgain makes the finished clone in vm one whose seed was cut short at
// its end: pending, its refs recorded, its settings not in, begun an hour
// ago.
func cutAgain(t *testing.T, vm string) {
	t.Helper()
	g := filepath.Join(vm, ".git")
	writeIn(t, g, "devvm-seeded-refs", gitIn(t, vm, "rev-parse", "main")+" refs/heads/main\n")
	writeIn(t, g, seedMarker, "pending\n")
	emptyAt(t, g, seedTry, time.Now().Add(-time.Hour))
	if err := os.Remove(filepath.Join(g, seedConfigMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// hostRepo is a repo on the host with two files, in root.
func hostRepo(t *testing.T, root string) string {
	t.Helper()
	host := filepath.Join(root, "host")
	gitIn(t, root, "init", "-q", "-b", "main", host)
	writeIn(t, host, "a", "one\n")
	writeIn(t, host, "b", "two\n")
	gitIn(t, host, "add", ".")
	gitIn(t, host, "commit", "-q", "-m", "one")
	return host
}

// initOne runs initRepos, as script has it, for the one repo of the
// folder vm.
func initOne(t *testing.T, script, vm string) (string, error) {
	t.Helper()
	return runSeedScript(t, script, nil, vm, "-", ".", "sha1", "-", "started")
}

// A VM killed while the seed checked its files out leaves git's locks,
// which fail every later try. The next launch deletes those that are
// older than the VM's boot and no older than the seed's try. One of the
// VM's own git, running now or killed before the try began, stays, in
// whatever way the VM's clock moved since its boot, and so does every lock
// when the VM can't say when it booted, or that no git runs in it.
func TestSeedStaleLocks(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ago := func(s int) time.Time { return now.Add(-time.Duration(s) * time.Second) }
	locks := map[string]time.Time{
		"index.lock": ago(90), "refs/heads/main.lock": ago(90), "config.lock": ago(90), // the seed's
		"packed-refs.lock":       ago(200),                                 // before the try
		"HEAD.lock":              ago(20),                                  // since the boot
		"worktrees/w/index.lock": ago(90), "modules/m/index.lock": ago(90), // other repos'
	}
	own := []string{"HEAD.lock", "modules/m/index.lock", "packed-refs.lock", "worktrees/w/index.lock"}
	every := []string{"HEAD.lock", "config.lock", "index.lock", "modules/m/index.lock", "packed-refs.lock", "refs/heads/main.lock", "worktrees/w/index.lock"}
	for name, tc := range map[string]struct {
		kernel, dev time.Time
		marker      string
		running     []string
		want        []string
	}{
		"both say":                  {ago(50), ago(50), "pending\n", []string{"sshd", "bash"}, own},
		"an empty marker":           {ago(50), ago(50), "", nil, own},
		"the clock set forward":     {ago(5), ago(50), "pending\n", nil, own},
		"all of /dev touched":       {ago(50), ago(5), "pending\n", nil, own},
		"no boot time":              {time.Time{}, ago(50), "pending\n", nil, every},
		"a /dev of 1970 alone":      {ago(50), time.Time{}, "pending\n", nil, every},
		"a VM that ran already":     {ago(50), ago(50), "pending\n", nil, every},
		"the same boot":             {ago(120), ago(120), "pending\n", nil, every},
		"a finished clone's":        {ago(50), ago(50), "done\n", nil, every},
		"a repo the seed never had": {ago(50), ago(50), "none", nil, every},
		"a git runs":                {ago(50), ago(50), "pending\n", []string{"bash", "git"}, every},
		"git-lfs runs":              {ago(50), ago(50), "pending\n", []string{"git-lfs", "bash"}, every},
		"nix's git runs":            {ago(50), ago(50), "pending\n", []string{".git-wrapped"}, every},
		"processes come and go":     {ago(50), ago(50), "pending\n", []string{procGone}, every},
		"processes hidden":          {ago(50), ago(50), "pending\n", []string{procHide}, every},
	} {
		t.Run(name, func(t *testing.T) {
			vm := t.TempDir()
			g := filepath.Join(vm, ".git")
			gitIn(t, vm, "init", "-q", "-b", "main")
			if tc.marker != "none" {
				writeIn(t, g, seedMarker, tc.marker)
			}
			for l, at := range locks {
				writeIn(t, g, l, "")
				if err := os.Chtimes(filepath.Join(g, l), at, at); err != nil {
					t.Fatal(err)
				}
			}
			// As devvm 0.2.1 left it, which a retry of its own didn't help:
			// its stage is newer than the locks, its marker isn't.
			writeIn(t, g, "devvm-seed/HEAD", "refs/heads/main\n")
			if tc.marker != "none" {
				if err := os.Chtimes(filepath.Join(g, seedMarker), ago(100), ago(100)); err != nil {
					t.Fatal(err)
				}
			}
			how := "started"
			if name == "a VM that ran already" {
				how = "-"
			}
			if out, err := runSeedScript(t, bootedAt(t, clearCutRepos, tc.kernel, tc.dev, tc.running...), nil, vm, how, "."); err != nil || out != "" {
				t.Fatalf("%q, %v", out, err)
			}
			var left []string
			for _, l := range every {
				if exists(filepath.Join(g, l)) {
					left = append(left, l)
				}
			}
			if !slices.Equal(left, tc.want) {
				t.Errorf("left %q, want %q", left, tc.want)
			}
		})
	}
}

// A git that runs is seen by its name, as Linux has it: a real one, which
// waits for its input.
func TestNoGitSeesOne(t *testing.T) {
	if runtime.GOOS != "linux" {
		skiptest.Skip(t, skiptest.NotOS("linux"), "it finds a process by its name in Linux's /proc, as in a VM")
	}
	gitEnv(t)
	git := stubtest.Git(t.Context(), "hash-object", "--stdin")
	in, err := git.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Start(); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), "sh", "-c", cutFuncs+"no_git").Run(); err == nil {
		t.Error("no git runs, says the VM that runs one")
	}
	if err := in.Close(); err != nil {
		t.Error(err)
	}
	if err := git.Wait(); err != nil {
		t.Error(err)
	}
}

// Another devvm's try that began since this command started the VM, and
// was cut off while its git ran on, keeps its lock, though the clock was
// set forward since, so both times say that the VM booted after it: it
// noted this boot's ID, as each try does.
func TestSeedOfThisBootKept(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, _ := stagedSeed(t, host, vm)
	g := filepath.Join(vm, ".git")
	now := time.Now()
	begun, tried, jumped := now.Add(-time.Hour), now.Add(-30*time.Minute), now.Add(-time.Minute)
	if err := os.Chtimes(filepath.Join(g, seedMarker), begun, begun); err != nil {
		t.Fatal(err)
	}
	// The first try was in the boot before.
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, bootedAt(t, seedStage, tried, tried), bytes.NewReader(tarball), vm, "2"); err != nil {
		t.Fatal(err)
	}
	emptyAt(t, g, "index.lock", tried)
	if _, err := runSeedScript(t, bootedAt(t, clearCutRepos, jumped, jumped), nil, vm, "started", "."); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(g, "index.lock")) {
		t.Error("a lock made since the boot is gone")
	}
	if fi, err := os.Stat(filepath.Join(g, seedTry)); err != nil || fi.ModTime().Unix() != begun.Unix() {
		t.Errorf("the seed's start isn't kept: %v", err)
	}
}

// A copy that a lock fails names it, for a lock in the repo that devvm
// leaves, and deleting the lock is enough for the next try.
func TestSeedNamesLock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, pack := stagedSeed(t, host, vm)
	lock := filepath.Join(vm, ".git/refs/heads/main.lock")
	writeIn(t, vm, ".git/refs/heads/main.lock", "")
	writeIn(t, vm, ".git/worktrees/w/index.lock", "")
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	out, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1")
	if locks := seedLocked(out); err == nil || !slices.Equal(locks, []string{lock}) {
		t.Fatalf("named %q, %v", locks, err)
	}
	if err := os.Rename(lock, filepath.Join(vm, ".git/index.lock")); err != nil {
		t.Fatal(err)
	}
	// Past the files' start, where the script's end is noted too.
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "2"); err != nil {
		t.Fatal(err)
	}
	out, err = runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "2")
	if locks := seedLocked(out); err == nil || !slices.Equal(locks, []string{filepath.Join(vm, ".git/index.lock")}) {
		t.Fatalf("named %q, %v", locks, err)
	}
	if err := os.Remove(filepath.Join(vm, ".git/index.lock")); err != nil {
		t.Fatal(err)
	}
	if out, err := seedInto(t, host, vm); err != nil || len(seedLocked(out)) > 0 {
		t.Errorf("without the lock: %q, %v", out, err)
	}
}

// The script that makes the repos names the lock that fails it too.
func TestInitReposNamesLock(t *testing.T) {
	gitEnv(t)
	vm := t.TempDir()
	gitIn(t, vm, "init", "-q", "-b", "main")
	writeIn(t, vm, ".git/config.lock", "")
	out, err := initOne(t, initRepos, vm)
	if locks := seedLocked(out); err == nil || !slices.Equal(locks, []string{filepath.Join(vm, ".git/config.lock")}) {
		t.Errorf("named %q, %v", locks, err)
	}
}

// A seed whose VM was killed during its checkout, its lock on the index
// and a ref's left behind, and a ref emptied by the crash, goes in whole
// at the next launch, where it failed at each.
func TestSeedAgainAfterKill(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, seedApply, bytes.NewReader(pack[:len(pack)/2]), vm, "1"); err == nil {
		t.Fatal("the seed wasn't cut short")
	}
	g := filepath.Join(vm, ".git")
	writeIn(t, g, "index.lock", "")
	writeIn(t, g, "refs/heads/main.lock", "")
	writeIn(t, g, "refs/heads/main", "")
	boot := time.Now().Add(10 * time.Second)
	if out, err := initOne(t, bootedAt(t, initRepos, boot, boot), vm); err != nil || out != "" {
		t.Fatalf("init: %q, %v", out, err)
	}
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	if m := seedMark(t, vm); m != "done" {
		t.Errorf("marker %q", m)
	}
	if s := gitIn(t, vm, "status", "--porcelain"); s != "" {
		t.Errorf("status %q", s)
	}
}

// A try again writes the files that aren't there, a changed one, one a
// filter writes, a skipped one and one named as git names an index stage
// among them, and never one that is: cut, empty or the VM's own, each
// stays as it is and is named, a link, a mode, a hook and a file where the
// copy has a folder too, whenever the VM booted.
func TestSeedNeverReplaces(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a line of text\n", 4000)
	crlf := strings.ReplaceAll(long, "\n", "\r\n")
	copied := map[string]string{"a": "changed here\n", "b": "two\n", "crlf": crlf, "skip": "skipped\n", "1:stage": "staged\n", "sp ace/new\nline": "odd\n", "dir/f": "f\n", "dir/g": "g\n", "over": "over\n", "mode": "mode\n", "link": "linked\n"}
	for name, own := range map[string]map[string]string{
		"nothing there": {},
		"cut files":     {"a": "chan", "crlf": crlf[:4096], "skip": "ski", "1:stage": "", "b": "vm\n", "dir/f": ""},
		"in the way":    {"dir": "a file\n", "over/mine": "mine\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			writeIn(t, host, ".gitattributes", "crlf eol=crlf\n")
			for f, body := range copied {
				writeIn(t, host, f, strings.ReplaceAll(body, "\r", ""))
			}
			writeIn(t, host, "a", "one\n")
			gitIn(t, host, "add", ".")
			gitIn(t, host, "commit", "-q", "-m", "two")
			gitIn(t, host, "update-index", "--skip-worktree", "skip")
			// Checked out as git writes it here too.
			if err := os.Remove(filepath.Join(host, "crlf")); err != nil {
				t.Fatal(err)
			}
			gitIn(t, host, "checkout", "-q", "--", "crlf")
			writeIn(t, host, "a", "changed here\n")
			writeIn(t, host, ".git/hooks/pre-commit", "#!/bin/sh\n")
			if _, err := seedInto(t, host, vm); err != nil {
				t.Fatal(err)
			}
			cutAgain(t, vm)
			for f := range copied {
				if err := os.RemoveAll(filepath.Join(vm, strings.Split(f, "/")[0])); err != nil {
					t.Fatal(err)
				}
			}
			want := maps.Clone(copied)
			if len(own) > 0 {
				// The VM's own link, its own mode of a file it didn't change,
				// and its own hook, empty.
				writeIn(t, root, "elsewhere", "")
				if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(vm, "link")); err != nil {
					t.Fatal(err)
				}
				writeIn(t, vm, "mode", "mode\n")
				if err := os.Chmod(filepath.Join(vm, "mode"), 0o700); err != nil { //nolint:gosec // the test's own file
					t.Fatal(err)
				}
				writeIn(t, vm, ".git/hooks/pre-commit", "")
				want["link"] = ""
			}
			for f, body := range own {
				writeIn(t, vm, f, body)
				if f == "dir" {
					delete(want, "dir/f")
					delete(want, "dir/g")
				}
				if f == "over/mine" {
					delete(want, "over")
				}
			}
			maps.Copy(want, own)
			boot := time.Now().Add(time.Minute)
			// The VM's start, then the next try.
			if _, err := runSeedScript(t, bootedAt(t, clearCutRepos, boot, boot), nil, vm, "started", "."); err != nil {
				t.Fatal(err)
			}
			out, tree, err := seedTreeInto(t, host, vm)
			if err != nil {
				t.Fatal(err)
			}
			for f, w := range want {
				if b, err := os.ReadFile(filepath.Join(vm, f)); err != nil || string(b) != w { //nolint:gosec // the test's own files
					t.Errorf("%q has %d bytes, want %d: %v", f, len(b), len(w), err)
				}
			}
			k := parseKept(out)
			kept := tree.ownFiles(k.files, k.pre)
			slices.Sort(kept)
			wantKept := map[string][]string{
				// Its skipped file is as git status in the VM has it: hidden.
				"cut files":  {"1:stage", "a", "b", "crlf", "dir/f", "link", "mode"},
				"in the way": {"dir/f", "dir/g", "link", "mode", "over"},
			}[name]
			if !slices.Equal(kept, wantKept) {
				t.Errorf("kept %q, want %q", kept, wantKept)
			}
			if len(own) == 0 {
				return
			}
			if to, err := os.Readlink(filepath.Join(vm, "link")); err != nil || to != filepath.Join(root, "elsewhere") {
				t.Errorf("the VM's link is %q, %v", to, err)
			}
			if fi, err := os.Stat(filepath.Join(vm, "mode")); err != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("the VM's mode of a file: %v, %v", fi, err)
			}
			if b, err := os.ReadFile(filepath.Join(vm, ".git/hooks/pre-commit")); err != nil || len(b) != 0 || !slices.Equal(k.settings, []string{"hooks/pre-commit"}) { //nolint:gosec // the test's own files
				t.Errorf("the VM's hook is %q, %v, named %q", b, err, k.settings)
			}
		})
	}
}

// A VM killed at any sync of a try has each file whole at its path, or
// not at all, and the next try brings the rest.
func TestSeedKilledLeavesNoneCut(t *testing.T) {
	gitEnv(t)
	for n := 1; ; n++ {
		root := t.TempDir()
		host, vm := hostRepo(t, root), filepath.Join(root, "vm")
		writeIn(t, host, "a", "changed here\n")
		_, tarball, pack := stagedSeed(t, host, vm)
		if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
			t.Fatal(err)
		}
		// Each sync has all that's at its path whole; the nth is the last.
		count := filepath.Join(root, "syncs")
		hookSync(t, vm, `echo x >> '`+count+`'
if [ -e "$VM/a" ] && [ "$(cat "$VM/a")" != "changed here" ]; then echo cut >> '`+count+`'; fi
if [ -s "$VM/.git/devvm-seed/1/tree/b" ] && [ ! -e "$VM/b" ] && [ ! -e "$VM/a" ]; then echo staged >> '`+count+`'; fi
if [ "$(grep -c x '`+count+`')" = `+strconv.Itoa(n)+` ]; then kill -9 $PPID; fi`)
		_, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1")
		t.Setenv("TEST_SYNC", "")
		b, rerr := os.ReadFile(count) //nolint:gosec // the test's own files
		if rerr != nil || strings.Contains(string(b), "cut") || err == nil && !strings.Contains(string(b), "staged") {
			t.Fatalf("at sync %d, a file is cut, or none was synced before it went in: %q, %v", n, b, rerr)
		}
		if err == nil {
			if n < 4 {
				t.Errorf("only %d syncs", n-1)
			}
			return
		}
		if seedMark(t, vm) == "done" {
			continue
		}
		// A killed git holds no lock once the VM starts again.
		boot := time.Now().Add(time.Minute)
		if _, err := runSeedScript(t, bootedAt(t, clearCutRepos, boot, boot), nil, vm, "started", "."); err != nil {
			t.Fatal(err)
		}
		if out, err := seedInto(t, host, vm); err != nil || len(parseKept(out).settings) != 0 {
			t.Fatalf("after a kill at sync %d: %q, %v", n, out, err)
		}
		for f, want := range map[string]string{"a": "changed here\n", "b": "two\n"} {
			if b, err := os.ReadFile(filepath.Join(vm, f)); err != nil || string(b) != want { //nolint:gosec // the test's own files
				t.Errorf("after a kill at sync %d, %s is %q, %v", n, f, b, err)
			}
		}
	}
}

// An LFS object that a killed VM has empty gives way to the seed's, as
// its name is its content's.
func TestSeedRewritesLFS(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	data, _, pack := stagedSeed(t, host, vm)
	oid := strings.Repeat("ab", 32)
	at := filepath.Join(".git/lfs/objects/ab/ab", oid)
	writeIn(t, vm, at, "")
	var tb bytes.Buffer
	if err := data.writeTar(&tb); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, seedStage, &tb, vm, "1"); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, ".git/devvm-seed/1/lfs/"+oid, "the object")
	if _, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(vm, at)); err != nil || string(b) != "the object" { //nolint:gosec // the test's own files
		t.Errorf("the object is %q, %v", b, err)
	}
}

// A seed that finishes just as another devvm's launch clears what's left
// of it is finished for that launch too, which then never copies over it.
func TestInitReposSeesOtherFinish(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	cutAgain(t, vm)
	writeIn(t, vm, ".git/devvm-seed/1/done", "done\n")
	// The other's last steps, once this one has found it pending.
	const clears = "  rm -rf -- devvm-seed\n"
	if !strings.Contains(initRepos, clears) {
		t.Fatal("initRepos clears another way")
	}
	script := strings.Replace(initRepos, clears, "  mv -f devvm-seed/1/done "+seedMarker+"; rm -f devvm-seeded-refs\n"+clears, 1)
	if out, err := initOne(t, script, vm); err != nil || out != "landed .\n" {
		t.Errorf("init: %q, %v", out, err)
	}
}

// With HEAD kept where the VM put it, as when the host switched branches
// since the try that was killed, a file that try didn't write is written
// from the VM's index, and an index a kill left empty is made again.
func TestSeedKeptHeadAfterKill(t *testing.T) {
	t.Parallel()
	for name, index := range map[string]string{"its index whole": "", "its index empty": "empty", "its index unreadable": "bad"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			if _, err := seedInto(t, host, vm); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			cutAgain(t, vm)
			if err := os.Remove(filepath.Join(vm, "b")); err != nil {
				t.Fatal(err)
			}
			switch index {
			case "empty":
				writeIn(t, vm, ".git/index", "")
			case "bad":
				writeIn(t, vm, ".git/index", strings.Repeat("\x00", 64))
			}
			gitIn(t, host, "checkout", "-q", "-b", "elsewhere")
			gitIn(t, host, "commit", "-q", "--allow-empty", "-m", "two")
			_, tarball, pack := stagedSeed(t, host, vm)
			if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
				t.Fatal(err)
			}
			out, err := runSeedScript(t, bootedAt(t, seedApply, now, now), bytes.NewReader(pack), vm, "1")
			if err != nil {
				t.Fatal(err)
			}
			if k := parseKept(out); !k.head || len(k.files) != 0 {
				t.Errorf("kept %+v", k)
			}
			if s := gitIn(t, vm, "status", "--porcelain"); s != "" || seedMark(t, vm) != "done" {
				t.Errorf("status %q, marker %q", s, seedMark(t, vm))
			}
			if exists(filepath.Join(vm, ".git/index.unreadable")) != (index == "bad") {
				t.Error("the unreadable index isn't kept, or another is")
			}
		})
	}
}

// The VM's own stash entry stays in the stash when a kill emptied the
// stash's log, whose ref still names it, with the host's.
func TestSeedKeepsOwnStash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	writeIn(t, host, "a", "the host's\n")
	gitIn(t, host, "stash", "push", "-q", "-m", "host")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, "a", "the VM's\n")
	gitIn(t, vm, "stash", "push", "-q", "-m", "mine")
	mine := gitIn(t, vm, "rev-parse", "refs/stash")
	cutAgain(t, vm)
	writeIn(t, vm, ".git/logs/refs/stash", "")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(gitIn(t, vm, "reflog", "show", "--format=%H", "refs/stash"))
	if want := gitIn(t, host, "rev-parse", "refs/stash"); len(got) != 2 || !slices.Contains(got, mine) || !slices.Contains(got, want) {
		t.Errorf("the stash has %q, want %s and %s", got, mine, want)
	}
}

// A workspace's own files go in whole: one left by a copy cut short is in
// devvm's folder alone, and what's at a path already stays, named when it
// isn't the copy's.
func TestPutFiles(t *testing.T) {
	ws := t.TempDir()
	files := map[string]string{"Makefile": "all:\n", ".envrc": "host\n", "etc/app.conf": "host\n", "etc/same": "same\n", "ro/f": "x\n"}
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	// Each folder right before what's in it, as workspaceFiles writes them.
	dirs := map[string]int64{"etc/": 0o755, "ro/": 0o555}
	for _, f := range slices.Sorted(maps.Keys(files)) {
		if d := filepath.Dir(f) + "/"; dirs[d] != 0 {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: dirs[d]}); err != nil {
				t.Fatal(err)
			}
			delete(dirs, d)
		}
		if err := writeEntry(tw, tarEntry{f, []byte(files[f])}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(ws, "ro"), 0o700) }) //nolint:gosec // the test's own folder
	writeIn(t, ws, filesStage+"/Makefile", "cut")
	writeIn(t, ws, "etc/app.conf", "the VM's\n")
	writeIn(t, ws, "etc/same", "same\n")
	now := time.Now()
	out, err := runSeedScript(t, bootedAt(t, putFiles, now, now), bytes.NewReader(tb.Bytes()), ws)
	if err != nil || out != "etc/app.conf\x00" {
		t.Errorf("kept %q, %v", out, err)
	}
	files["etc/app.conf"] = "the VM's\n"
	for f, want := range files {
		if b, err := os.ReadFile(filepath.Join(ws, f)); err != nil || string(b) != want { //nolint:gosec // the test's own files
			t.Errorf("%s is %q, want %q: %v", f, b, want, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(ws, "ro")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the read-only folder: %v, %v", fi, err)
	}
	if exists(filepath.Join(ws, filesStage)) {
		t.Error("devvm's folder is left")
	}
	// Killed as it syncs: nothing is at its path yet.
	killed := t.TempDir()
	hookSync(t, killed, `kill -9 $PPID`)
	if _, err := runSeedScript(t, putFiles, bytes.NewReader(tb.Bytes()), killed); err == nil || exists(filepath.Join(killed, "Makefile")) {
		t.Errorf("a file is at its path before it's synced: %v", err)
	}
	_ = os.Chmod(filepath.Join(killed, filesStage, "ro"), 0o700) //nolint:gosec // so the folder can go
}

// A clone that another devvm's seed finished since this one's init takes
// no stage, so this one never runs over it.
func TestSeedStageRefusesFinished(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, _ := stagedSeed(t, host, vm)
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	if out, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "late"); err == nil || exists(filepath.Join(vm, ".git", "devvm-seed")) {
		t.Errorf("a finished clone took a stage: %q, %v", out, err)
	}
}

// A stash that a killed VM has emptied, whatever the record says, gets
// every entry again, and one whose record didn't get written gets none
// twice.
func TestSeedStashAfterKill(t *testing.T) {
	t.Parallel()
	for name, cut := range map[string]func(g string) []string{
		"the ref and its log emptied": func(string) []string { return []string{"refs/stash", "logs/refs/stash"} },
		"its log emptied":             func(string) []string { return []string{"logs/refs/stash"} },
		"its record emptied":          func(string) []string { return []string{seedStashRecord} },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			for _, body := range []string{"first\n", "second\n"} {
				writeIn(t, host, "a", body)
				gitIn(t, host, "stash", "push", "-q", "-m", strings.TrimSpace(body))
			}
			if _, err := seedInto(t, host, vm); err != nil {
				t.Fatal(err)
			}
			want := gitIn(t, vm, "stash", "list")
			if strings.Count(want, "\n") != 1 {
				t.Fatalf("the first copy's stash: %q", want)
			}
			cutAgain(t, vm)
			g := filepath.Join(vm, ".git")
			for _, f := range cut(g) {
				writeIn(t, g, f, "")
			}
			if _, err := seedInto(t, host, vm); err != nil {
				t.Fatal(err)
			}
			if got := gitIn(t, vm, "stash", "list"); got != want {
				t.Errorf("the stash is %q, want %q", got, want)
			}
		})
	}
}

// A branch that a killed VM has empty gets its last commit back, so one
// the VM made there is kept, and named, not replaced by the host's.
func TestSeedEmptyRefKeepsCommit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	seeded := gitIn(t, vm, "rev-parse", "main")
	gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", "the VM's own")
	mine := gitIn(t, vm, "rev-parse", "main")
	cutAgain(t, vm)
	writeIn(t, vm, ".git/devvm-seeded-refs", seeded+" refs/heads/main\n")
	writeIn(t, vm, ".git/refs/heads/main", "")
	out, err := seedInto(t, host, vm)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, vm, "rev-parse", "main"); got != mine {
		t.Errorf("main is at %s, want the VM's %s", got, mine)
	}
	if k := parseKept(out); !slices.Equal(k.refs, []string{"main"}) {
		t.Errorf("kept %q", k.refs)
	}
}

// A finished clone whose marker still says pending, as devvm 0.2.1 killed
// in its last step leaves it, isn't copied over: what's staged stays.
func TestSeedPendingMarkerDone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, "a", "staged\n")
	gitIn(t, vm, "add", "a")
	writeIn(t, filepath.Join(vm, ".git"), seedMarker, "pending\n")
	if out, err := initOne(t, initRepos, vm); err != nil || out != "landed .\n" {
		t.Errorf("init: %q, %v", out, err)
	}
	if s := gitIn(t, vm, "status", "--porcelain"); s != "M  a" || seedMark(t, vm) != "done" {
		t.Errorf("status %q, marker %q", s, seedMark(t, vm))
	}
}

// A lock that git left without the VM restarting stays through the tries
// of that boot, and goes at the first one after the next, as the time the
// first try began is kept.
func TestSeedLockOutlivesATry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, _ := stagedSeed(t, host, vm)
	stage := func(try string) {
		t.Helper()
		if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, try); err != nil {
			t.Fatal(err)
		}
	}
	lock := filepath.Join(vm, ".git", "index.lock")
	// Times of their own, as some shells compare files' whole seconds.
	begun := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(filepath.Join(vm, ".git", seedMarker), begun, begun); err != nil {
		t.Fatal(err)
	}
	stage("1")
	emptyAt(t, vm, ".git/index.lock", begun.Add(time.Minute))
	boot := time.Now().Add(-time.Hour)
	if _, err := initOne(t, bootedAt(t, initRepos, boot, boot), vm); err != nil || !exists(lock) {
		t.Fatalf("in the same boot: %v, the lock there %v", err, exists(lock))
	}
	stage("2")
	boot = time.Now().Add(10 * time.Second)
	if _, err := initOne(t, bootedAt(t, initRepos, boot, boot), vm); err != nil || exists(lock) {
		t.Errorf("after the next: %v, the lock there %v", err, exists(lock))
	}
}

// A repo that devvm 0.2.1 made whole and was killed configuring has its
// config locked, with no marker and nothing in it: that lock goes once
// it's older than the boot, and a newer one, or one of a repo that holds
// something, stays.
func TestInitReposConfigLocked(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		boot    time.Duration
		hold    string
		running []string
		goes    bool
	}{
		"killed":          {10 * time.Second, "", nil, true},
		"in this boot":    {-time.Hour, "", nil, false},
		"holds an object": {10 * time.Second, "object", nil, false},
		"holds a ref":     {10 * time.Second, "ref", nil, false},
		"a git runs":      {10 * time.Second, "", []string{"git"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			vm := t.TempDir()
			gitIn(t, vm, "init", "-q", "-b", "main")
			switch tc.hold {
			case "object":
				writeIn(t, vm, "f", "x\n")
				gitIn(t, vm, "hash-object", "-w", "f")
			case "ref":
				writeIn(t, vm, ".git/refs/heads/other", strings.Repeat("ab", 20)+"\n")
			}
			writeIn(t, vm, ".git/config.lock", "")
			boot := time.Now().Add(tc.boot)
			_, err := initOne(t, bootedAt(t, initRepos, boot, boot, tc.running...), vm)
			if there := exists(filepath.Join(vm, ".git/config.lock")); there == tc.goes || (err == nil) != tc.goes {
				t.Errorf("the lock there %v, %v", there, err)
			}
		})
	}
}

// Killed between taking an older devvm's unreadable .git away and putting
// the new one in its place, the next launch starts from the old one, its
// hooks with it.
func TestInitReposKilledBetweenRenames(t *testing.T) {
	gitEnv(t)
	vm := t.TempDir()
	writeIn(t, vm, ".git.devvm-init/old/hooks/mine", "x\n")
	if out, err := initOne(t, initRepos, vm); err != nil || out != "" {
		t.Fatalf("init: %q, %v", out, err)
	}
	if !exists(filepath.Join(vm, ".git/hooks/mine")) || exists(filepath.Join(vm, ".git.devvm-init")) || seedMark(t, vm) != "pending" {
		t.Errorf("the hook is gone, or devvm's folder left, marker %q", seedMark(t, vm))
	}
}

// A marker that a crash emptied never makes a copy cut short count as a
// whole one: the next launch copies it again, and the VM has every file.
func TestSeedEmptyMarkerPending(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	// As a seed leaves it, killed in its checkout: its refs are set.
	g := filepath.Join(vm, ".git")
	for _, f := range []string{filepath.Join(vm, "b"), filepath.Join(g, "index"), filepath.Join(g, "devvm-seed-tips")} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	writeIn(t, g, "devvm-seeded-refs", gitIn(t, vm, "rev-parse", "main")+" refs/heads/main\n")
	writeIn(t, g, seedMarker, "")
	if out, err := initOne(t, initRepos, vm); err != nil || out != "" {
		t.Fatalf("a copy cut short counts as whole: %q, %v", out, err)
	}
	if m := seedMark(t, vm); m != "pending" {
		t.Errorf("marker %q", m)
	}
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	if s := gitIn(t, vm, "status", "--porcelain"); s != "" || seedMark(t, vm) != "done" {
		t.Errorf("status %q, marker %q", s, seedMark(t, vm))
	}
}

// A finished clone whose marker was emptied is still finished: no later
// copy runs over it, so what the VM has staged and changed stays, and its
// marker says done again.
func TestSeedEmptyMarkerDone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, "a", "staged\n")
	gitIn(t, vm, "add", "a")
	writeIn(t, vm, "b", "changed\n")
	writeIn(t, filepath.Join(vm, ".git"), seedMarker, "")
	if out, err := initOne(t, initRepos, vm); err != nil || out != "landed .\n" {
		t.Errorf("init: %q, %v", out, err)
	}
	if s := gitIn(t, vm, "status", "--porcelain"); s != "M  a\n M b" || seedMark(t, vm) != "done" {
		t.Errorf("status %q, marker %q", s, seedMark(t, vm))
	}
}

// The marker says done only once every file is in and synced, as a VM
// killed soon after can have an unsynced file empty beside a marker that
// says done, and the marker itself is synced before the stage goes.
func TestSeedSyncsBeforeDone(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	log := filepath.Join(root, "syncs")
	hookSync(t, vm, `cd "$VM/.git" 2>/dev/null || exit 0 # not made yet
has() { if [ -e "$1" ]; then echo "$2"; else echo "no $2"; fi; }
echo "$(cat `+seedMarker+` 2>/dev/null): $(cat ../a ../b 2>/dev/null | tr '\n' ' ')$(has `+seedConfigMarker+` settings) $(has devvm-seed/1/done mark) $(has devvm-seed stage)" >> '`+log+`'`)
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log) //nolint:gosec // the test's own files
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"pending: one two no settings no mark stage", // before the settings count as in
		"pending: one two settings mark stage",       // before the marker says done
		"done: one two settings no mark stage",       // before the stage goes
	}
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); len(got) < 3 || !slices.Equal(got[len(got)-3:], want) {
		t.Errorf("at the last syncs: %q, want %q", got, want)
	}
}

// A seed whose stage goes at the very end, as a later try's takes its
// place, fails and leaves the repo pending: only the try whose stage is
// still there marks it done.
func TestSeedStageGoneAtEnd(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	// At the last moment: its marker is written, and not yet in place.
	hookSync(t, vm, `if [ -e "$VM/.git/devvm-seed/1/done" ]; then rm -rf "$VM/.git/devvm-seed" && mkdir -p "$VM/.git/devvm-seed/2"; fi`)
	if out, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1"); err == nil {
		t.Errorf("a seed whose stage is gone succeeded: %q", out)
	}
	if m := seedMark(t, vm); m != "pending" {
		t.Errorf("marker %q", m)
	}
	if !exists(filepath.Join(vm, ".git", "devvm-seed", "2")) {
		t.Error("the later try's stage is gone")
	}
}

// A git init cut short leaves no .git at all, only devvm's folder beside
// it, which the next launch deletes.
func TestInitReposKilled(t *testing.T) {
	gitEnv(t)
	vm := t.TempDir()
	hookSync(t, vm, `kill -9 $PPID`)
	if out, err := initOne(t, initRepos, vm); err == nil {
		t.Fatalf("init wasn't killed: %q", out)
	}
	if exists(filepath.Join(vm, ".git")) || !exists(filepath.Join(vm, ".git.devvm-init")) {
		t.Error("a killed init left a .git, or never began")
	}
	t.Setenv("TEST_SYNC", "")
	if out, err := initOne(t, initRepos, vm); err != nil || out != "" {
		t.Fatalf("init: %q, %v", out, err)
	}
	if exists(filepath.Join(vm, ".git.devvm-init")) || seedMark(t, vm) != "pending" {
		t.Errorf("marker %q, or devvm's folder is left", seedMark(t, vm))
	}
	gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", "works")
}

// What a git init of an older devvm left, cut short wherever git can't
// read it, is made again, its hooks kept: with its config locked, and for
// a reftable repo with its refs locked, half written, or whole. One that
// holds a ref, an object or an index is nobody's to make again, and stays
// as it is.
func TestInitReposOldCutInit(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	if stubtest.Git(t.Context(), "init", "-q", "--ref-format=reftable", filepath.Join(root, "probe")).Run() != nil {
		skiptest.Skip(t, skiptest.ToolLacks("git", "reftable"), "it makes a reftable repo")
	}
	table := func(g string) string {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(g, "reftable", "*.ref"))
		if err != nil || len(m) != 1 {
			t.Fatalf("tables %q, %v", m, err)
		}
		return m[0]
	}
	remove := func(names ...string) func(string) {
		return func(g string) {
			for _, n := range names {
				if err := os.Remove(filepath.Join(g, n)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for name, tc := range map[string]struct {
		format string
		cut    func(g string)
		refuse bool
	}{
		"its config locked": {"files", func(g string) { remove("HEAD")(g); writeIn(t, g, "config.lock", "") }, false},
		"its refs locked": {"reftable", func(g string) {
			writeIn(t, g, "reftable/0x1-0x1-a.temp.X", "half")
			writeIn(t, g, "reftable/tables.list.lock", "")
			remove("HEAD", "reftable/tables.list")(g)
			if err := os.Remove(table(g)); err != nil {
				t.Fatal(err)
			}
		}, false},
		"its table not listed": {"reftable", func(g string) {
			writeIn(t, g, "reftable/tables.list.lock", "")
			remove("HEAD", "reftable/tables.list")(g)
		}, false},
		"its table whole": {"reftable", remove("HEAD"), false},
		"a reftable ref": {"reftable", func(g string) {
			gitIn(t, filepath.Dir(g), "commit", "-q", "--allow-empty", "-m", "one")
			// The ref alone is left to refuse for.
			for _, f := range []string{"objects", "index"} {
				if err := os.RemoveAll(filepath.Join(g, f)); err != nil {
					t.Fatal(err)
				}
			}
			remove("HEAD")(g)
		}, true},
		"a ref":    {"files", func(g string) { remove("HEAD")(g); writeIn(t, g, "refs/heads/main", "x\n") }, true},
		"an index": {"files", func(g string) { remove("HEAD")(g); writeIn(t, g, "index", "x") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			vm := t.TempDir()
			g := filepath.Join(vm, ".git")
			gitIn(t, vm, "init", "-q", "-b", "main", "--ref-format="+tc.format)
			writeIn(t, g, "hooks/mine", "x\n")
			writeIn(t, g, "info/exclude", "mine\n")
			tc.cut(g)
			// The VM's git makes the same kind again, by its own setting.
			t.Setenv("GIT_DEFAULT_REF_FORMAT", tc.format)
			out, err := initOne(t, "export GIT_DEFAULT_REF_FORMAT="+tc.format+"; "+initRepos, vm)
			if exists(filepath.Join(vm, ".git.devvm-init")) {
				t.Error("devvm's folder is left")
			}
			if b, err := os.ReadFile(filepath.Join(g, "info", "exclude")); !exists(filepath.Join(g, "hooks", "mine")) || err != nil || string(b) != "mine\n" { //nolint:gosec // the test's own files
				t.Errorf("its hooks or its info are gone: %q, %v", b, err)
			}
			if tc.refuse {
				if err == nil || exists(filepath.Join(g, seedMarker)) || exists(filepath.Join(g, "HEAD")) {
					t.Errorf("made again over what it holds: %q, %v", out, err)
				}
				return
			}
			if err != nil || out != "" || seedMark(t, vm) != "pending" {
				t.Fatalf("%q, %v, marker %q", out, err, seedMark(t, vm))
			}
			gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", "works")
			if got := gitIn(t, vm, "rev-parse", "--show-ref-format"); got != tc.format {
				t.Errorf("ref format %s", got)
			}
		})
	}
}

// The repos that a cut seed can have left something in are those begun and
// not done, one added to a finished clone too, and a workspace whose own
// files aren't in yet has something to clear with its repos all done.
func TestCutRepos(t *testing.T) {
	done, begun, waiting := cloneRepo{Path: "a", Remote: "devvm", Seeded: true}, cloneRepo{Path: "b", Remote: "devvm"}, cloneRepo{Path: "c"}
	for name, tc := range map[string]struct {
		c     cloneInVM
		repos []string
		some  bool
	}{
		"added to a finished clone": {cloneInVM{On: true, Workspace: true, Repos: []cloneRepo{done, begun}, Made: cloneMade{Seeded: true, Files: true}}, []string{"b"}, true},
		"its own files left":        {cloneInVM{On: true, Workspace: true, Repos: []cloneRepo{done}}, nil, true},
		"one begun, one waiting":    {cloneInVM{On: true, Workspace: true, Repos: []cloneRepo{begun, waiting}}, []string{"b"}, true},
		"none begun":                {cloneInVM{On: true, Workspace: true, Repos: []cloneRepo{waiting}}, nil, false},
		"finished":                  {cloneInVM{On: true, Workspace: true, Repos: []cloneRepo{done}, Made: cloneMade{Seeded: true, Files: true}}, nil, false},
		"a submodule never copied":  {cloneInVM{On: true, Made: cloneMade{Remote: "devvm", Seeded: true, Submodules: []cloneRepo{begun}}}, nil, false},
		"a submodule being copied":  {cloneInVM{On: true, Made: cloneMade{Remote: "devvm", Submodules: []cloneRepo{begun}}}, []string{".", "b"}, true},
		"the folder mounted again":  {cloneInVM{Made: cloneMade{Remote: "devvm"}}, nil, false},
	} {
		if repos, some := cutRepos(tc.c); !slices.Equal(repos, tc.repos) || some != tc.some {
			t.Errorf("%s: %q, %v; want %q, %v", name, repos, some, tc.repos, tc.some)
		}
	}
}

// A cut seed is cleared by any command that needs its VM, started or
// running, but for one that another devvm is copying now, which holds the
// seed's lock.
func TestStartClearsCutSeed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		running, held bool
		want          int
	}{{false, false, 1}, {true, false, 1}, {true, true, 0}} {
		e, f, _ := cloneEnv(t)
		vm := existingVM(t, e, Options{Clone: true, Network: "open"}).Name()
		if tc.held {
			unlock, ok, err := platform.TryLockFile(paths.SeedLock(e.Dirs.VM(vm)))
			if err != nil || !ok {
				t.Fatalf("the lock: %v, %v", ok, err)
			}
			defer unlock()
		}
		if !tc.running {
			if err := f.Stop(t.Context(), vm); err != nil {
				t.Fatal(err)
			}
		}
		tg, err := (finder{e}).target(t.Context(), need{})
		if err != nil {
			t.Fatal(err)
		}
		if err := update(t.Context(), tg.st, cloneSection, func(c *cloneInVM) error { c.Made.Seeded = false; return nil }); err != nil {
			t.Fatal(err)
		}
		run, cleared := f.ExecFunc, 0
		f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
			if len(argv) > 2 && argv[2] == clearCutRepos {
				cleared++
				// Only a command that started the VM knows it booted since.
				if want := map[bool]string{false: "started", true: "-"}[tc.running]; argv[5] != want {
					t.Errorf("%+v: told %q, want %q", tc, argv[5], want)
				}
			}
			return run(vm, argv, o)
		}
		if err := tg.ensureRunning(t.Context()); err != nil {
			t.Fatal(err)
		}
		if cleared != tc.want {
			t.Errorf("%+v: cleared %d times", tc, cleared)
		}
	}
}

// A launch that another devvm's copy finished during, as one that waited
// for it finds, copies nothing over the finished clone.
func TestUpSeesOtherSeed(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	vm := existingVM(t, e, Options{Clone: true, Network: "open"}).Name()
	seeded := func(v bool) {
		t.Helper()
		st, err := state.ReadVM(e.Dirs, vm)
		if err != nil {
			t.Fatal(err)
		}
		if err := update(t.Context(), st, cloneSection, func(c *cloneInVM) error { c.Made.Seeded = v; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	seeded(false)
	run, copied, waited := f.ExecFunc, 0, false
	// The other devvm holds the lock from before this launch's setup, and
	// lets go of it, its copy done, once this one waits for it.
	unlock, ok, err := platform.TryLockFile(paths.SeedLock(e.Dirs.VM(vm)))
	if err != nil || !ok {
		t.Fatalf("the lock: %v, %v", ok, err)
	}
	finish := sync.OnceFunc(func() { waited = true; seeded(true); unlock() })
	defer finish()
	fake(e).OnStatus = func(m msg.M) {
		if m.ID() == "clone_seed_waiting" {
			finish()
		}
	}
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) > 2 && (argv[2] == initRepos || argv[2] == seedStage || argv[2] == clearCutRepos) {
			copied++
		}
		return run(vm, argv, o)
	}
	if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !waited || copied != 0 {
		t.Errorf("waited %v, ran %d of the copy's scripts", waited, copied)
	}
}

// devvm clone add waits for another devvm's copy, then goes by the state
// that one left: a repo it added meanwhile is there already, and a VM it
// made again with its folder mounted takes none.
func TestCloneAddSeesOther(t *testing.T) {
	t.Parallel()
	for want, change := range map[string]func(*cloneInVM){
		"clone_add_already": func(c *cloneInVM) {
			addRepo(c, "sub")
			c.setRepo("sub", func(r *cloneRepo) { r.Remote, r.Seeded = "devvm", true })
		},
		"clone_add_mounted": func(c *cloneInVM) { c.On = false },
	} {
		t.Run(want, func(t *testing.T) {
			e, f, _ := cloneEnv(t)
			vm := existingVM(t, e, Options{Clone: true, Network: "open"}).Name()
			sub := filepath.Join(e.Dir, "sub")
			gitIn(t, e.Dir, "init", "-q", "-b", "main", sub)
			gitIn(t, sub, "commit", "-q", "--allow-empty", "-m", "one")
			unlock, ok, err := platform.TryLockFile(paths.SeedLock(e.Dirs.VM(vm)))
			if err != nil || !ok {
				t.Fatalf("the lock: %v, %v", ok, err)
			}
			finish := sync.OnceFunc(func() {
				defer unlock()
				st, err := state.ReadVM(e.Dirs, vm)
				if err == nil {
					err = update(t.Context(), st, cloneSection, func(c *cloneInVM) error { change(c); return nil })
				}
				if err != nil {
					t.Error(err)
				}
			})
			defer finish()
			waited := false
			fake(e).OnStatus = func(m msg.M) {
				if m.ID() == "clone_seed_waiting" {
					waited = true
					finish()
				}
			}
			var said msg.Recorder
			fake(e).OnInfo = said.Add
			run, copied := f.ExecFunc, 0
			f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
				if len(argv) > 2 && (argv[2] == initRepos || argv[2] == seedStage) {
					copied++
				}
				return run(vm, argv, o)
			}
			err = (Clone{e}).Add(t.Context(), sub)
			if got := append(said.IDs(), msg.IDOf(err)); !slices.Contains(got, want) {
				t.Errorf("said %q", got)
			}
			if !waited || copied != 0 {
				t.Errorf("waited %v, ran %d of the copy's scripts", waited, copied)
			}
		})
	}
}

// A workspace's own file that the VM had its own of is named.
func TestCopyFilesNamesKept(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	writeIn(t, e.Dir, "etc/app.conf", "host\n")
	existingVM(t, e, Options{Network: "open"})
	tg, err := (finder{e}).target(t.Context(), need{})
	if err != nil {
		t.Fatal(err)
	}
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) > 2 && argv[2] == putFiles {
			_, _ = io.Copy(io.Discard, o.Stdin)
			_, _ = io.WriteString(o.Stdout, "etc/app.conf\x00")
		}
		return nil
	}
	var warned msg.Recorder
	fake(e).OnWarn = warned.Add
	if err := (seeder{clones{e}}).copyFiles(t.Context(), tg); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got := warned.Names(); len(got) != 1 || !strings.HasPrefix(got[0], "clone_kept_files count=1 ") || !strings.HasSuffix(got[0], `files="etc/app.conf"`) {
		t.Errorf("warned %q", got)
	}
}

// What each sync of a seed is for: the refs it's about to set are recorded
// first, the stash is in before its record is, and an earlier try's files
// are on the disk before this one's window replaces theirs.
func TestSeedSyncOrder(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	writeIn(t, host, "a", "stashed\n")
	gitIn(t, host, "stash", "push", "-q")
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "syncs")
	hookSync(t, vm, `cd "$VM/.git" || exit 1
has() { if [ -s "$1" ]; then printf '%s ' "$2"; fi; }
{ has devvm-seeded-refs recorded; has `+seedWrote+` noted; has refs/heads/main main; has refs/stash stash; has `+seedStashRecord+` listed; echo; } >> '`+log+`'`)
	if _, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log) //nolint:gosec // the test's own files
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"recorded noted ", "recorded noted main stash ", "recorded noted main stash listed "}
	if got := strings.Split(string(b), "\n"); len(got) < 3 || !slices.Equal(got[:3], want) {
		t.Errorf("at each sync: %q, want %q first", got, want)
	}
}

// A repo with no index on the host is checked out whole again too, with
// the files that the last try didn't write.
func TestSeedAgainNoIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cutAgain(t, vm)
	if err := os.Remove(filepath.Join(vm, "b")); err != nil {
		t.Fatal(err)
	}
	// Its index too, which git reset refuses to read.
	writeIn(t, vm, ".git/index", "")
	data, _, pack := stagedSeed(t, host, vm)
	data.tree = nil
	var tb bytes.Buffer
	if err := data.writeTar(&tb); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, seedStage, &tb, vm, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, bootedAt(t, seedApply, now, now), bytes.NewReader(pack), vm, "1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(vm, "b")); err != nil || string(b) != "two\n" { //nolint:gosec // the test's own files
		t.Errorf("b is %q, %v", b, err)
	}
}

// A try that can't write a file, or whose checkout fails or dies, fails,
// and never marks the repo done.
func TestSeedFailsUnsure(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]string{"a file it can't write": "", "a checkout that dies": "137", "a checkout that fails": "1"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			if _, err := seedInto(t, host, vm); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			cutAgain(t, vm)
			if err := os.Remove(filepath.Join(vm, "b")); err != nil {
				t.Fatal(err)
			}
			_, tarball, pack := stagedSeed(t, host, vm)
			if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
				t.Fatal(err)
			}
			script := bootedAt(t, seedApply, now, now)
			if status == "" {
				script = strings.Replace(script, `elif link "$f" "$at"`, `elif false`, 1)
			} else {
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				fake := "#!/bin/sh\ncase \"$*\" in *checkout-index*) exit " + status + " ;; esac\nexec '" + git + "' \"$@\"\n"
				if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700); err != nil {
					t.Fatal(err)
				}
				script = "PATH='" + bin + "':$PATH; " + script
			}
			if out, err := runSeedScript(t, script, bytes.NewReader(pack), vm, "1"); err == nil || seedMark(t, vm) != "pending" {
				t.Errorf("%q, %v, marker %q", out, err, seedMark(t, vm))
			}
		})
	}
}

// A try again goes in with a git before 2.30, whose checkout-index -a exits
// 128 for a file that's there already, as for a fatal error.
func TestSeedAgainOldGit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	cutAgain(t, vm)
	writeIn(t, vm, "a", "the VM's own\n")
	// With no working tree sent, every path is checked out.
	data, _, pack := stagedSeed(t, host, vm)
	data.tree = nil
	var tarball bytes.Buffer
	if err := data.writeTar(&tarball); err != nil {
		t.Fatal(err)
	}
	if _, err := runSeedScript(t, seedStage, &tarball, vm, "1"); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	old := "#!/bin/sh\n'" + git + "' \"$@\"; s=$?\ncase \"$*\" in *'checkout-index -a'*) [ $s = 0 ] || exit 128 ;; esac\nexit $s\n"
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte(old), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := runSeedScript(t, "PATH='"+bin+"':$PATH; "+seedApply, bytes.NewReader(pack), vm, "1")
	if k := parseKept(out); err != nil || !slices.Equal(k.files, []string{"a"}) || seedMark(t, vm) != "done" {
		t.Errorf("kept %q, %v, marker %q", k.files, err, seedMark(t, vm))
	}
}

// The script that makes a clone's repos is told that this command started
// the VM, as only then may it delete a lock.
func TestInitReposToldOfStart(t *testing.T) {
	t.Parallel()
	for _, stopped := range []bool{true, false} {
		e, f, _ := cloneEnv(t)
		if err := (Launch{e}).Up(t.Context(), Options{Clone: true, Network: "open"}); err != nil {
			t.Fatal(err)
		}
		tg, err := (finder{e}).target(t.Context(), need{})
		if err != nil {
			t.Fatal(err)
		}
		if err := update(t.Context(), tg.st, cloneSection, func(c *cloneInVM) error { c.Made.Seeded = false; return nil }); err != nil {
			t.Fatal(err)
		}
		if stopped {
			if err := f.Stop(t.Context(), tg.f.Name); err != nil {
				t.Fatal(err)
			}
		}
		run, told := f.ExecFunc, ""
		f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
			if len(argv) > 2 && argv[2] == initRepos {
				told = argv[len(argv)-1]
			}
			return run(vm, argv, o)
		}
		if err := (Launch{e}).Up(context.WithoutCancel(t.Context()), Options{}); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: "started", false: "-"}[stopped]; told != want {
			t.Errorf("stopped %v: told %q, want %q", stopped, told, want)
		}
	}
}

// What the VM's user staged, or the operation they're in, in a repo whose
// copy was cut short, is never replaced: the next try fails, saying so,
// with nothing changed, and goes in once they've committed or finished.
// What an earlier try put there gives way, and so does a refreshed index.
func TestSeedKeepsOwnChanges(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		vm, host func(t *testing.T, dir string)
		own      bool
	}{
		"staged": {vm: func(t *testing.T, dir string) {
			writeIn(t, dir, "a", "mine\n")
			gitIn(t, dir, "add", "a")
		}, own: true},
		"staged, then changed": {vm: func(t *testing.T, dir string) {
			writeIn(t, dir, "a", "mine\n")
			gitIn(t, dir, "add", "a")
			writeIn(t, dir, "a", "one\n")
		}, own: true},
		"to be added": {vm: func(t *testing.T, dir string) {
			writeIn(t, dir, "new", "mine\n")
			gitIn(t, dir, "add", "-N", "new")
		}, own: true},
		"a merge": {vm: func(t *testing.T, dir string) {
			gitIn(t, dir, "checkout", "-q", "-b", "side")
			gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "side")
			gitIn(t, dir, "checkout", "-q", "main")
			gitIn(t, dir, "merge", "-q", "--no-ff", "--no-commit", "side")
		}, own: true},
		"a bisect": {vm: func(t *testing.T, dir string) {
			gitIn(t, dir, "bisect", "start")
		}, own: true},
		"only read": {vm: func(t *testing.T, dir string) {
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(filepath.Join(dir, "a"), later, later); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dir, "status")
		}},
		"the host's own, changed since": {vm: func(*testing.T, string) {}, host: func(t *testing.T, dir string) {
			writeIn(t, dir, "a", "staged again\n")
			gitIn(t, dir, "add", "a")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			if tc.host != nil {
				writeIn(t, host, "a", "staged\n")
				gitIn(t, host, "add", "a")
			}
			// A try cut short with everything but its end in.
			_, tarball, pack := stagedSeed(t, host, vm)
			if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
				t.Fatal(err)
			}
			cut := strings.Replace(seedApply, "echo 'done' > ", "false && echo 'done' > ", 1)
			if out, err := runSeedScript(t, cut, bytes.NewReader(pack), vm, "1"); err == nil {
				t.Fatalf("the try wasn't cut: %q", out)
			}
			tc.vm(t, vm)
			if tc.host != nil {
				tc.host(t, host)
			}
			before := gitIn(t, vm, "status", "--porcelain=v2", "--branch") + gitIn(t, vm, "ls-files", "-s", "-v")
			out, err := seedInto(t, host, vm)
			if tc.own != (err != nil) || tc.own != (msg.IDOf(seedFailed("devvm-x", out)) == "clone_own_changes") {
				t.Fatalf("%q, %v", out, err)
			}
			if tc.own {
				if after := gitIn(t, vm, "status", "--porcelain=v2", "--branch") + gitIn(t, vm, "ls-files", "-s", "-v"); after != before || exists(filepath.Join(vm, ".git/index.lock")) {
					t.Errorf("changed from %q to %q", before, after)
				}
				return
			}
			if got, want := gitIn(t, vm, "ls-files", "-s"), gitIn(t, host, "ls-files", "-s"); got != want {
				t.Errorf("the index is %q, want %q", got, want)
			}
		})
	}
}

// A branch that the VM's user moves once a try has read it stays where
// they put it, and the try fails; the next one keeps it.
func TestSeedRefMovedMeanwhile(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	mine := gitIn(t, vm, "commit-tree", "-p", "main", "-m", "mine", "main^{tree}")
	gitIn(t, vm, "branch", "other")
	gitIn(t, host, "branch", "other")
	cutAgain(t, vm)
	_, tarball, pack := stagedSeed(t, host, vm)
	if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
		t.Fatal(err)
	}
	hookSync(t, vm, `git -C "$VM" update-ref refs/heads/other `+mine)
	if out, err := runSeedScript(t, seedApply, bytes.NewReader(pack), vm, "1"); err == nil {
		t.Errorf("the try didn't fail: %q", out)
	}
	t.Setenv("TEST_SYNC", "")
	out, err := seedInto(t, host, vm)
	if k := parseKept(out); err != nil || !slices.Equal(k.refs, []string{"other"}) || gitIn(t, vm, "rev-parse", "other") != mine {
		t.Errorf("%q, %v, other is %s", out, err, gitIn(t, vm, "rev-parse", "other"))
	}
}

// A merge that an earlier try copied gives way to the host's state now,
// one it finished since, and with one that the VM's user went on with, the
// next try fails.
func TestSeedOperationAgain(t *testing.T) {
	t.Parallel()
	for name, goesOn := range map[string]bool{"finished on the host": false, "gone on with in the VM": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			host, vm := hostRepo(t, root), filepath.Join(root, "vm")
			gitIn(t, host, "checkout", "-q", "-b", "side")
			gitIn(t, host, "commit", "-q", "--allow-empty", "-m", "side")
			gitIn(t, host, "checkout", "-q", "main")
			gitIn(t, host, "merge", "-q", "--no-ff", "--no-commit", "side")
			_, tarball, pack := stagedSeed(t, host, vm)
			if _, err := runSeedScript(t, seedStage, bytes.NewReader(tarball), vm, "1"); err != nil {
				t.Fatal(err)
			}
			cut := strings.Replace(seedApply, "echo 'done' > ", "false && echo 'done' > ", 1)
			if out, err := runSeedScript(t, cut, bytes.NewReader(pack), vm, "1"); err == nil {
				t.Fatalf("the try wasn't cut: %q", out)
			}
			if !exists(filepath.Join(vm, ".git/MERGE_HEAD")) {
				t.Fatal("the merge wasn't copied")
			}
			gitIn(t, host, "commit", "-q", "-m", "merged")
			if goesOn {
				writeIn(t, vm, ".git/MERGE_HEAD", gitIn(t, vm, "rev-parse", "main")+"\n")
			}
			out, err := seedInto(t, host, vm)
			if goesOn {
				if err == nil || !exists(filepath.Join(vm, ".git/MERGE_HEAD")) {
					t.Errorf("the VM's merge is gone: %q, %v", out, err)
				}
				return
			}
			if s := gitIn(t, vm, "status", "--porcelain"); err != nil || s != "" || exists(filepath.Join(vm, ".git/MERGE_HEAD")) || exists(filepath.Join(vm, ".git/MERGE_MSG")) {
				t.Errorf("%q, %v, status %q", out, err, s)
			}
		})
	}
}

// A setting that the VM's user gave its own value stays, named, with its
// lines whole, and the rest of the host's go in.
func TestSeedKeepsOwnSettings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	gitIn(t, host, "config", "user.email", "host@example.com")
	gitIn(t, host, "config", "user.name", "Host")
	gitIn(t, host, "remote", "add", "origin", "https://example.com/r.git")
	gitIn(t, host, "remote", "set-url", "--add", "origin", "https://example.com/r2.git")
	writeIn(t, host, ".git/info/attributes", "a -text\n")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, vm, "config", "--local", "--get-all", "remote.origin.url"); got != "https://example.com/r.git\nhttps://example.com/r2.git" {
		t.Errorf("both URLs didn't go in: %q", got)
	}
	cutAgain(t, vm)
	gitIn(t, vm, "config", "user.email", "vm@example.com")
	gitIn(t, vm, "config", "--unset", "user.name")
	writeIn(t, vm, ".git/info/attributes", "a text\n")
	out, err := seedInto(t, host, vm)
	if err != nil {
		t.Fatal(err)
	}
	if k := parseKept(out); !slices.Equal(k.settings, []string{"info/attributes", "user.email"}) {
		t.Errorf("kept %q", k.settings)
	}
	for k, want := range map[string]string{"user.email": "vm@example.com", "user.name": "Host", "remote.origin.url": "https://example.com/r.git\nhttps://example.com/r2.git"} {
		if got := gitIn(t, vm, "config", "--local", "--get-all", k); got != want {
			t.Errorf("%s is %q, want %q", k, got, want)
		}
	}
	if b, err := os.ReadFile(filepath.Join(vm, ".git/info/attributes")); err != nil || string(b) != "a text\n" { //nolint:gosec // the test's own files
		t.Errorf("the VM's attributes are %q, %v", b, err)
	}
}

// The history that the VM's user fetched into a shallow clone whose copy
// was cut short stays in reach at the next try, and one whose shallow file
// a kill left empty gets it back.
func TestSeedKeepsDeepened(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	full, host, vm := hostRepo(t, root), filepath.Join(root, "shallow"), filepath.Join(root, "vm")
	gitIn(t, full, "commit", "-q", "--allow-empty", "-m", "two")
	gitIn(t, full, "commit", "-q", "--allow-empty", "-m", "three")
	gitIn(t, root, "clone", "-q", "--depth", "1", "file://"+full, host)
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	cutAgain(t, vm)
	writeIn(t, vm, ".git/shallow", "")
	if out, err := seedInto(t, host, vm); err != nil || gitIn(t, vm, "rev-list", "--count", "HEAD") != "1" {
		t.Fatalf("%q, %v", out, err)
	}
	cutAgain(t, vm)
	gitIn(t, vm, "fetch", "-q", "--depth", "2", "file://"+full, "main")
	if out, err := seedInto(t, host, vm); err != nil || gitIn(t, vm, "rev-list", "--count", "HEAD") != "2" {
		t.Errorf("%q, %v, %s commits", out, err, gitIn(t, vm, "rev-list", "--count", "HEAD"))
	}
}

// A git that's writing a pack in the VM keeps it, and with no git there,
// what a killed one left goes. A file of the user's whose name ends in
// .lock, where git makes no lock, stays, and so does a lock that took the
// place of the one that was listed.
func TestClearCutKeepsOthers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	stagedSeed(t, host, vm)
	g := filepath.Join(vm, ".git")
	now := time.Now()
	begun := now.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(g, seedMarker), begun, begun); err != nil {
		t.Fatal(err)
	}
	writeIn(t, g, "objects/pack/tmp_pack_x", "PACK")
	writeIn(t, g, "hooks/Gemfile.lock", "GEM\n")
	writeIn(t, g, "index.lock", "")
	boot := now.Add(time.Minute)
	clears := func(script string, running ...string) {
		t.Helper()
		if _, err := runSeedScript(t, bootedAt(t, script, boot, boot, running...), nil, vm, "started", "."); err != nil {
			t.Fatal(err)
		}
	}
	clears(clearCutRepos, "git")
	if !exists(filepath.Join(g, "objects/pack/tmp_pack_x")) {
		t.Error("a live git's pack is gone")
	}
	// Deleted by hand, then taken by a git, once no git was seen.
	const goes = `    printf '%s\n' "$old" | while read`
	if !strings.Contains(clearCutRepos, goes) {
		t.Fatal("clear_cut deletes locks another way")
	}
	clears(strings.Replace(clearCutRepos, goes, "    echo new > index.lock.x; mv -f index.lock.x index.lock\n"+goes, 1))
	if !exists(filepath.Join(g, "index.lock")) {
		t.Error("a lock made since they were listed is gone")
	}
	clears(clearCutRepos)
	if exists(filepath.Join(g, "objects/pack/tmp_pack_x")) || exists(filepath.Join(g, "index.lock")) {
		t.Error("what a killed git left is still there")
	}
	if !exists(filepath.Join(g, "hooks/Gemfile.lock")) {
		t.Error("the user's hooks/Gemfile.lock is gone")
	}
}

// A file made at a path once the copy found it free stays, a folder and
// one behind a link too.
func TestPutFilesNeverReplaces(t *testing.T) {
	ws := t.TempDir()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "to")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"d/f", "f", "to/f"} {
		if err := writeEntry(tw, tarEntry{f, []byte("host\n")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "f"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	const found = `then free=1; fi`
	if !strings.Contains(putFiles, found) {
		t.Fatal("put looks for what's there another way")
	}
	script := strings.Replace(putFiles, found, found+`
    case $at in "$ws/d") mkdir "$at"; echo vm > "$at/f" ;; "$ws/f" | "$ws/l") echo vm > "$at" ;; esac`, 1)
	out, err := runSeedScript(t, "ws=$1; "+script, bytes.NewReader(tb.Bytes()), ws)
	if err != nil || out != "d/f\x00f\x00l\x00to\x00" {
		t.Errorf("kept %q, %v", out, err)
	}
	if exists(filepath.Join(outside, "f")) {
		t.Error("a file went in through the VM's link")
	}
	for _, f := range []string{"d/f", "f", "l"} {
		if b, err := os.ReadFile(filepath.Join(ws, f)); err != nil || string(b) != "vm\n" { //nolint:gosec // the test's own files
			t.Errorf("%s is %q, %v", f, b, err)
		}
	}
}

// Git LFS's files whose objects the VM has are whole at their paths, one
// that an earlier try left a pointer among them; a pointer whose object
// isn't there, or whose file the VM's user changed, stays.
func TestSeedFillsLFS(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	// As git-lfs smudge does with its object there, and never else.
	bin := t.TempDir()
	fake := "#!/bin/sh\ncase $1 in\nsmudge) [ \"$GIT_LFS_SKIP_SMUDGE\" = 0 ] || { cat; exit; }\n" +
		"o=$(sed -n 's/^oid sha256://p'); a=$(echo \"$o\" | cut -c1-2); b=$(echo \"$o\" | cut -c3-4)\n" +
		"exec cat \"$(git rev-parse --absolute-git-dir)/lfs/objects/$a/$b/$o\" ;;\nclean) cat ;;\nesac\n"
	if err := exectest.WriteFile(filepath.Join(bin, "git-lfs"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	writeIn(t, host, ".gitattributes", "*.bin filter=lfs\n")
	for f, body := range map[string]string{"in/new.bin": "the new one", "old.bin": "the old one", "mine.bin": "another one", "other.bin": "a last one"} {
		lfsFile(t, host, f, body, true)
	}
	lfsFile(t, host, "gone.bin", "not here", false)
	pointer, err := os.ReadFile(filepath.Join(host, "old.bin")) //nolint:gosec // the test's own files
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, host, "add", ".")
	gitIn(t, host, "commit", "-q", "-m", "lfs")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	cutAgain(t, vm)
	if err := os.RemoveAll(filepath.Join(vm, "in")); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, "old.bin", string(pointer))
	writeIn(t, vm, "mine.bin", "mine\n")
	writeIn(t, vm, "other.bin", string(pointer)) // the user's: not its own
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"in/new.bin": "the new one", "old.bin": "the old one", "mine.bin": "mine\n", "other.bin": string(pointer)} {
		if b, err := os.ReadFile(filepath.Join(vm, f)); err != nil || string(b) != want { //nolint:gosec // the test's own files
			t.Errorf("%s is %q, want %q: %v", f, b, want, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(vm, "gone.bin")); err != nil || !strings.HasPrefix(string(b), "version ") { //nolint:gosec // the test's own files
		t.Errorf("a pointer with no object is %q, %v", b, err)
	}
}

// An LFS file that's a pointer in the host's working tree, of another size
// than the content that the VM gets, is clean in the VM, and isn't named,
// while what the index says of the others stays.
func TestSeedLFSClean(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	bin := t.TempDir()
	content := "the content\n"
	// git-lfs's filter, for this one file.
	fake := "#!/bin/sh\ncase $1 in\ninstall) git config filter.lfs.clean 'git-lfs clean' ;;\nsmudge) cat > /dev/null; echo 'the content' ;;\n" +
		"clean) cat > /dev/null; git show :big.bin ;;\nesac\n"
	if err := exectest.WriteFile(filepath.Join(bin, "git-lfs"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	writeIn(t, host, ".gitattributes", "*.bin filter=lfs\n")
	lfsFile(t, host, "big.bin", content, true)
	writeIn(t, host, "empty", "")
	writeIn(t, host, "marked", "marked\n")
	gitIn(t, host, "add", ".")
	gitIn(t, host, "commit", "-q", "-m", "lfs")
	gitIn(t, host, "update-index", "--assume-unchanged", "marked")
	writeIn(t, host, "new", "new\n")
	writeIn(t, host, "new.bin", "new\n") // checked out from the index, as it has a filter
	gitIn(t, host, "add", "-N", "new", "new.bin")
	out, err := seedInto(t, host, vm)
	if k := parseKept(out); err != nil || slices.Contains(k.files, "big.bin") {
		t.Errorf("kept %q, %v", k.files, err)
	}
	if b, err := os.ReadFile(filepath.Join(vm, "big.bin")); err != nil || string(b) != content { //nolint:gosec // the test's own files
		t.Errorf("big.bin is %q, %v", b, err)
	}
	for _, args := range [][]string{{"status", "--porcelain"}, {"ls-files", "-s", "-v"}} {
		if got, want := gitIn(t, vm, args...), gitIn(t, host, args...); got != want {
			t.Errorf("git %v: %q, want %q", args, got, want)
		}
	}
}

// Each of the seed's scripts keeps its exit status and names the locks
// only when it fails, however it ends, in every shell there is.
func TestSeedScriptStatus(t *testing.T) {
	g := t.TempDir()
	writeIn(t, g, "index.lock", "")
	_, traps, _ := strings.Cut(seedApply, "started=-; held=\n")
	traps, _, _ = strings.Cut(traps, "\ngit() {")
	for _, sh := range [][]string{{"sh"}, {"bash"}, {"dash"}, {"busybox", "sh"}} {
		if _, err := exec.LookPath(sh[0]); err != nil {
			t.Logf("no %s", sh[0])
			continue
		}
		for body, want := range map[string]int{"exit 3": 3, "exit 0": 0, "true && false": 1, "kill -TERM $$; sleep 1": 1, "(exit 7)": 7} {
			script := cutFuncs + placeFuncs + ownFuncs + "g=$1; held=\n" + traps + "\n" + body
			c := exec.CommandContext(t.Context(), sh[0], append(sh[1:], "-c", script, "sh", g)...) //nolint:gosec // the test's own
			var out strings.Builder
			c.Stdout = &out
			_ = c.Run()
			if got := c.ProcessState.ExitCode(); got != want || (len(seedLocked(out.String())) > 0) != (want != 0) {
				t.Errorf("%v %q: %d, want %d, %q", sh, body, got, want, out.String())
			}
		}
	}
}

// A copy that another devvm finishes just as this one takes its stage away
// is seen: this one takes no stage.
func TestSeedStageSeesOtherFinish(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	host, vm := hostRepo(t, root), filepath.Join(root, "vm")
	if _, err := seedInto(t, host, vm); err != nil {
		t.Fatal(err)
	}
	cutAgain(t, vm)
	_, tarball, _ := stagedSeed(t, host, vm)
	const takes = `rm -rf -- "$1/.git/devvm-seed" &&`
	if !strings.Contains(seedStage, takes) {
		t.Fatal("seedStage takes the other's stage away another way")
	}
	script := strings.Replace(seedStage, takes, `echo done > "$1/.git/`+seedMarker+`"; `+takes, 1)
	if out, err := runSeedScript(t, script, bytes.NewReader(tarball), vm, "1"); err == nil || exists(filepath.Join(vm, ".git/devvm-seed")) {
		t.Errorf("a finished clone took a stage: %q, %v", out, err)
	}
}

// An emptied branch whose newest commit went too gets the newest one that
// its repo still has.
func TestSeedEmptyRefOlderCommit(t *testing.T) {
	gitEnv(t)
	vm := t.TempDir()
	gitIn(t, vm, "init", "-q", "-b", "main")
	for _, m := range []string{"one", "two", "three"} {
		gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", m)
	}
	two, three := gitIn(t, vm, "rev-parse", "main~1"), gitIn(t, vm, "rev-parse", "main")
	if err := os.Remove(filepath.Join(vm, ".git/objects", three[:2], three[2:])); err != nil {
		t.Fatal(err)
	}
	writeIn(t, vm, ".git/refs/heads/main", "")
	writeIn(t, vm, ".git/"+seedMarker, "pending\n")
	if out, err := runSeedScript(t, clearCutRepos, nil, vm, "-", "."); err != nil || out != "" {
		t.Fatalf("%q, %v", out, err)
	}
	if got := gitIn(t, vm, "rev-parse", "main"); got != two {
		t.Errorf("main is at %s, want %s", got, two)
	}
}

// A launch into a VM whose copy was cut short deletes what it left before
// the setup, which a disk that the copy filled fails; a finished clone,
// and one whose copy never began, isn't asked.
func TestUpClearsCutSeed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		made  cloneMade
		clear bool
	}{
		"cut short": {cloneMade{Remote: "devvm"}, true},
		"not begun": {cloneMade{}, false},
		"finished":  {cloneMade{Remote: "devvm", Seeded: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e, f, _ := cloneEnv(t)
			if err := (Launch{e}).Up(t.Context(), Options{Clone: true, Network: "open"}); err != nil {
				t.Fatal(err)
			}
			tg, err := (finder{e}).target(t.Context(), need{})
			if err != nil {
				t.Fatal(err)
			}
			if err := update(t.Context(), tg.st, cloneSection, func(c *cloneInVM) error { c.Made = tc.made; return nil }); err != nil {
				t.Fatal(err)
			}
			run, cleared := f.ExecFunc, false
			full := errors.New("no space left on device")
			f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
				switch {
				case len(argv) > 2 && argv[2] == clearCutRepos:
					cleared = true
					if want := []string{tg.f.Dir, "-", "."}; !slices.Equal(argv[4:], want) {
						t.Errorf("cleared %q, want %q", argv[4:], want)
					}
				case len(argv) > 2 && argv[2] == syncCmd:
					if cleared != tc.clear {
						t.Errorf("cleared before the setup: %v, want %v", cleared, tc.clear)
					}
					return full
				}
				return run(vm, argv, o)
			}
			if err := (Launch{e}).Up(context.WithoutCancel(t.Context()), Options{}); err == nil {
				t.Error("a setup that fails passed")
			}
			if cleared != tc.clear {
				t.Errorf("cleared %v, want %v", cleared, tc.clear)
			}
		})
	}
}
