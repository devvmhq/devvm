package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/vmname"
)

// writeAt writes s at p, making its folder.
func writeAt(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// symlinkAt makes p a link to target.
func symlinkAt(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// A path of yours resolves to the file it leads to when no VM can change
// that: with no link, or with links and a file all outside every VM's
// project folder. One that leads into a VM's folder, or through a link
// there, is that VM's to change, as is one whose links you could change
// while a VM's state can't be read; one that isn't there is its folder's.
func TestOwnTarget(t *testing.T) {
	t.Parallel()
	e, _, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name()
	home := e.Dirs.Home
	dotfiles := filepath.Join(home, "dotfiles", "config")
	secret, inside := filepath.Join(home, ".aws", "config"), filepath.Join(e.Dir, "ssh-config")
	writeAt(t, secret, "x")
	writeAt(t, inside, "x")
	writeAt(t, dotfiles, "x")
	writeAt(t, filepath.Join(home, "plain"), "x")
	symlinkAt(t, secret, filepath.Join(e.Dir, "via"))
	symlinkAt(t, inside, filepath.Join(home, "in"))
	symlinkAt(t, filepath.Join(e.Dir, "via"), filepath.Join(home, "out"))
	symlinkAt(t, dotfiles, filepath.Join(home, "linked"))
	symlinkAt(t, filepath.Join(e.Dir, "gone"), filepath.Join(home, "dangling-in"))
	symlinkAt(t, filepath.Join(home, "dotfiles", "gone", "x"), filepath.Join(home, "dangling-out"))
	symlinkAt(t, home, filepath.Join(e.Dir, "link"))
	symlinkAt(t, filepath.Join(e.Dir, "link", "gone"), filepath.Join(home, "missing-through"))
	symlinkAt(t, "gone/../linked", filepath.Join(home, "gone-dotdot"))
	resolve := ownTarget(e.Dirs)
	for name, want := range map[string]struct {
		target string
		vm     vmname.VM
		ok     bool
	}{
		"plain":        {paths.Physical(filepath.Join(home, "plain")), "", true},
		"linked":       {paths.Physical(dotfiles), "", true},
		"missing":      {filepath.Join(paths.Physical(home), "missing"), "", true},
		"missing/x":    {filepath.Join(paths.Physical(home), "missing", "x"), "", true},
		"dangling-out": {filepath.Join(paths.Physical(home), "dotfiles", "gone", "x"), "", true},
		"in":           {"", vm, false},
		"out":          {"", vm, false},
		"dangling-in":  {"", vm, false},
		// Nothing's there, outside the VM's folder, but its link chose where.
		"missing-through": {"", vm, false},
		// A .. after a name that isn't there: what it leads to depends on
		// what that name becomes.
		"gone-dotdot": {"", "", false},
		"plain/x":     {"", "", false}, // a file on the way: unresolvable, not "not there"
	} {
		target, got, _, ok := resolve(filepath.Join(home, name))
		if target != want.target || got != want.vm || ok != want.ok {
			t.Errorf("%s: %q, %q, %v, want %+v", name, target, got, ok, want)
		}
	}
	// A state devvm can't read: a link you could change is refused,
	// naming the state, a path with no link isn't.
	broken := e.Dirs.VM("devvm-gone-0123456789abc5").State()
	writeAt(t, broken, "not json")
	if _, got, why, ok := resolve(filepath.Join(home, "linked")); ok || got != "" || why != broken {
		t.Errorf("a link with a state unread: %q, %q, %v", got, why, ok)
	}
	if _, _, _, ok := resolve(filepath.Join(home, "plain")); !ok {
		t.Error("a path with no link, with a state unread: refused")
	}
}

// A link that goes between devvm's look at it and its read of it, as a VM
// can make one in its project folder do, is still that VM's to change; one
// of yours that goes resolves to its own name, as one that isn't there.
func TestOwnTargetLinkGone(t *testing.T) {
	t.Parallel()
	e, _, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name()
	home := e.Dirs.Home
	writeAt(t, filepath.Join(home, "plain"), "x")
	for name, tc := range map[string]struct {
		link, target string
		vm           vmname.VM
		ok           bool
	}{
		"in a VM's folder": {filepath.Join(e.Dir, "via"), "", vm, false},
		"yours":            {filepath.Join(home, "mine"), filepath.Join(paths.Physical(home), "mine"), "", true},
	} {
		symlinkAt(t, filepath.Join(home, "plain"), tc.link)
		target, got, _, ok := ownTargetWith(e.Dirs, func(p string) (string, error) {
			if err := os.Remove(p); err != nil {
				t.Error(err)
			}
			return os.Readlink(p)
		})(tc.link)
		if target != tc.target || got != tc.vm || ok != tc.ok {
			t.Errorf("%s: %q, %q, %v, want %+v", name, target, got, ok, tc)
		}
	}
}

// deepChain makes levels folders in base, each inside the one before and
// about 400 bytes of names further down, and in each a link n to the next
// one's n, the last to end. So base/n leads to end by links that every
// filesystem holds (XFS takes at most 1024 bytes), through folders whose
// physical path is past PATH_MAX. Each is made from its parent, opened, as
// no path names them all.
func deepChain(t *testing.T, base string, levels int, end string) {
	t.Helper()
	down := strings.TrimSuffix(strings.Repeat(strings.Repeat("a", 100)+"/", 4), "/")
	dir, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	for i := range levels {
		if err := dir.MkdirAll(down, 0o700); err != nil {
			t.Fatal(i, err)
		}
		if err := dir.Symlink(down+"/n", "n"); err != nil {
			t.Fatal(i, err)
		}
		next, err := dir.OpenRoot(down)
		if err != nil {
			t.Fatal(i, err)
		}
		_ = dir.Close()
		dir = next
	}
	if err := dir.Symlink(end, "n"); err != nil {
		t.Fatal(err)
	}
}

// A VM whose project folder ~/.ssh is linked into can point it, while
// devvm asks, through a chain whose physical path is past PATH_MAX, which
// the kernel follows but devvm's walk can't: that's refused too, and the
// file of yours it leads to is as it was.
func TestEnsureIncludeLongChain(t *testing.T) {
	t.Parallel()
	e, _, _ := upEnv(t, allNative())
	existingVM(t, e, Options{Network: "open"})
	home := e.Dirs.Home
	aws := filepath.Join(home, ".aws")
	writeAt(t, filepath.Join(aws, "config"), "[default]\n")
	sshdir := filepath.Join(e.Dir, "sshdir")
	symlinkAt(t, aws, sshdir)
	symlinkAt(t, sshdir, filepath.Join(home, ".ssh"))
	deepChain(t, e.Dir, 14, aws)
	fake(e).Terminal = true
	fake(e).OnConfirm = func(msg.M) bool {
		_ = os.Remove(sshdir)
		symlinkAt(t, "n", sshdir)
		// The kernel follows it, or the chain would prove nothing.
		if got, err := os.ReadFile(filepath.Join(home, ".ssh", "config")); err != nil || string(got) != "[default]\n" { //nolint:gosec // the test's own file
			t.Errorf("~/.ssh/config through the chain: %q, %v", got, err)
		}
		return true
	}
	if ok, err := e.sshConfig().EnsureInclude(home); ok || err != nil {
		t.Errorf("EnsureInclude = %v, %v", ok, err)
	}
	if got, err := os.ReadFile(filepath.Join(aws, "config")); err != nil || string(got) != "[default]\n" { //nolint:gosec // the test's own file
		t.Errorf("~/.aws/config: %q, %v", got, err)
	}
}

// ~/.ssh/config linked into a VM's project folder gets no Include line,
// even when the VM points its link at a file of yours while devvm reads
// the config and back while it asks: neither file changes.
func TestEnsureIncludeThroughVM(t *testing.T) {
	t.Parallel()
	e, _, _ := upEnv(t, allNative())
	vm := existingVM(t, e, Options{Network: "open"}).Name().String()
	home := e.Dirs.Home
	victim, inside, via := filepath.Join(home, ".zshrc"), filepath.Join(e.Dir, "ssh-config"), filepath.Join(e.Dir, "via")
	writeAt(t, victim, "export X=1\n")
	writeAt(t, inside, "Host foo\n")
	symlinkAt(t, victim, via)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkAt(t, via, filepath.Join(home, ".ssh", "config"))
	var warned msg.Recorder
	fake(e).OnWarn = warned.Add
	fake(e).Terminal = true
	fake(e).OnConfirm = func(msg.M) bool {
		_ = os.Remove(via)
		symlinkAt(t, inside, via)
		return true
	}
	if ok, err := e.sshConfig().EnsureInclude(home); ok || err != nil {
		t.Errorf("EnsureInclude = %v, %v", ok, err)
	}
	for p, want := range map[string]string{victim: "export X=1\n", inside: "Host foo\n"} {
		if got, err := os.ReadFile(p); err != nil || string(got) != want { //nolint:gosec // the test's own file
			t.Errorf("%s: %q, %v, want %q", p, got, err, want)
		}
	}
	if names := strings.Join(warned.Names(), "; "); !strings.Contains(names, "ssh_include_link_via_vm") || !strings.Contains(names, "vm="+vm) {
		t.Errorf("warned %q", names)
	}
}
