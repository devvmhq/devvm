package assets

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// carriedReal is the machine's own commands, but for id where the tests
// aren't root's: then what only root can set is left out of the tests. A
// container runs them as root (contributing/tests.md).
func carriedReal(t *testing.T) (bin string, root bool) {
	t.Helper()
	skiptest.NeedTool(t, "tar")
	if out, err := exec.CommandContext(t.Context(), "tar", "--version").Output(); err != nil || !bytes.Contains(out, []byte("GNU tar")) {
		skiptest.Skip(t, skiptest.ToolLacks("tar", "gnu"), "it copies with GNU tar")
	}
	if os.Geteuid() == 0 {
		return t.TempDir(), true
	}
	return carriedBin(t, nil), false
}

// acl is an access list as Linux keeps it in an attribute: the owner's
// access, the user id's, the group's, the mask and the others'.
func acl(id uint32, perms [5]uint16) string {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for i, tag := range []uint16{0x01, 0x02, 0x04, 0x10, 0x20} {
		who := uint32(0xffffffff)
		if tag == 0x02 {
			who = id
		}
		b = binary.LittleEndian.AppendUint16(b, tag)
		b = binary.LittleEndian.AppendUint16(b, perms[i])
		b = binary.LittleEndian.AppendUint32(b, who)
	}
	return string(b)
}

// capability is cap_net_raw+ep, as Linux keeps it.
func capability() string {
	b := binary.LittleEndian.AppendUint32(nil, 0x02000001)
	b = binary.LittleEndian.AppendUint32(b, 1<<13)
	return string(append(b, make([]byte, 12)...))
}

// carriedTree fills dir with one of everything a carried folder can hold
// that this user can make.
func carriedTree(t *testing.T, dir string, root bool) {
	t.Helper()
	at := func(name string) string { return filepath.Join(dir, name) }
	attr := func(name, key, value string) {
		t.Helper()
		if err := unix.Lsetxattr(at(name), key, []byte(value), 0); errors.Is(err, unix.ENOTSUP) {
			skiptest.Skip(t, skiptest.FSLacks("xattr"), "it sets "+key+", which the temporary folder's file system doesn't keep")
		} else if err != nil {
			t.Fatalf("%s's %s: %v", name, key, err)
		}
	}
	deep := strings.Repeat("d", 120)
	must(t, os.MkdirAll(at(deep+"/"+deep), 0o750))
	for name, mode := range map[string]os.FileMode{
		"plain": 0o644, "wide": 0o666, "none": 0, "-T": 0o600, "new\nline": 0o600, "not utf8 \xe9": 0o600,
		"acl": 0o644, "user attribute": 0o600, "ahead": 0o600, "old": 0o600, deep + "/" + deep + "/" + deep: 0o600,
	} {
		must(t, os.WriteFile(at(name), []byte("what "+name+" holds"), 0o600))
		must(t, os.Chmod(at(name), mode))
	}
	must(t, os.Link(at("plain"), at("plain again")))
	must(t, os.Symlink("/etc/passwd", at("link")))
	must(t, os.Symlink("nowhere", at("broken")))
	must(t, unix.Mkfifo(at("fifo"), 0o640))
	must(t, os.Mkdir(at("shared"), 0o750))
	sparse, err := os.Create(at("sparse"))
	must(t, err)
	_, err = sparse.WriteAt([]byte("hi"), 10_000_000)
	must(t, errors.Join(err, sparse.Truncate(20_000_000), sparse.Close()))
	attr("user attribute", "user.note", "a\x00b=\xff\n")
	attr("user attribute", "user.a=b%", "x")
	attr("acl", "system.posix_acl_access", acl(1234, [5]uint16{6, 6, 0, 6, 0}))
	attr("shared", "system.posix_acl_default", acl(1234, [5]uint16{7, 5, 5, 5, 0}))
	if root {
		must(t, os.WriteFile(at("capable"), []byte("a program"), 0o600))
		must(t, os.Chown(at("capable"), 100999, 100999))
		must(t, os.Chmod(at("capable"), 0o755|os.ModeSetuid)) //nolint:gosec // G302: a mode to keep
		attr("capable", "security.capability", capability())
		must(t, os.Lchown(at("link"), 4321, 1234))
		must(t, os.Chown(at("shared"), 4321, 1234))
		must(t, os.Chmod(at("shared"), 0o770|os.ModeSticky|os.ModeSetgid)) //nolint:gosec // G302: a mode to keep
		attr("shared", "trusted.overlay.opaque", "y")
		attr("link", "trusted.note", "a link's")
		must(t, unix.Mknod(at("shared/whiteout"), unix.S_IFCHR, 0))
	}
	must(t, os.Chtimes(at("ahead"), time.Time{}, time.Date(2037, 1, 2, 3, 4, 5, 6, time.UTC)))
	must(t, os.Chtimes(at("old"), time.Time{}, time.Date(1999, 1, 2, 3, 4, 5, 678_900_000, time.UTC)))
	must(t, os.Chtimes(at("shared"), time.Time{}, time.Date(1999, 1, 2, 3, 4, 5, 6, time.UTC)))
	must(t, os.Chtimes(dir, time.Time{}, time.Date(1999, 1, 2, 3, 4, 5, 6, time.UTC)))
}

// carriedShow is all that a copy of dir has to keep, by path: each file's
// type, mode, owner, time, size, device, links and attributes, and what it
// holds.
func carriedShow(t *testing.T, dir string) map[string]string {
	t.Helper()
	out, first := map[string]string{}, map[uint64]string{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, p)
		size := st.Size
		if d.IsDir() {
			size = 0 // the file system's own
		}
		s := fmt.Sprintf("%o %d:%d %d.%09d %d %d", st.Mode, st.Uid, st.Gid, st.Mtim.Sec, st.Mtim.Nsec, size, st.Rdev)
		if st.Nlink > 1 && !d.IsDir() {
			if first[st.Ino] == "" {
				first[st.Ino] = name
			}
			s += " is " + first[st.Ino]
		}
		if d.Type().IsRegular() && (st.Mode&0o400 != 0 || os.Geteuid() == 0) {
			data, err := os.ReadFile(p) //nolint:gosec // the test's own files
			if err != nil {
				return err
			}
			s += fmt.Sprintf(" %x", sha256.Sum256(data))
		} else if target, err := os.Readlink(p); err == nil {
			s += " -> " + target
		}
		keys := make([]byte, 4096)
		n, err := unix.Llistxattr(p, keys)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		for _, k := range slices.Sorted(strings.SplitSeq(strings.TrimSuffix(string(keys[:n]), "\x00"), "\x00")) {
			if k == "" || k == "security.selinux" { // the machine's own label
				continue
			}
			v := make([]byte, 4096)
			n, err := unix.Lgetxattr(p, k, v)
			if err != nil {
				return fmt.Errorf("%s's %s: %w", p, k, err)
			}
			s += fmt.Sprintf(" %s=%x", k, v[:n])
		}
		out[name] = s
		return nil
	}))
	return out
}

// Everything in the carried folder comes back as it was but sockets, in a
// folder that then holds nothing else, and what save writes has the length
// that measure said, whatever was read in between.
func TestCarriedCopies(t *testing.T) {
	bin, root := carriedReal(t)
	was, now := filepath.Join(t.TempDir(), "was"), filepath.Join(t.TempDir(), "made", "now")
	must(t, os.Mkdir(was, 0o700))
	carriedTree(t, was, root)
	if !root {
		// tar can't read it, which is a failure.
		if _, errs, code := carriedRun(t, bin, nil, "save", was); code == 0 {
			t.Errorf("a file it can't read: %q", errs)
		}
		must(t, os.Chmod(filepath.Join(was, "none"), 0o400))
	}
	measure := func() string {
		t.Helper()
		out, errs, code := carriedRun(t, bin, nil, "measure", was)
		if code != 0 || errs != "" {
			t.Fatalf("measure: %q, exit %d", errs, code)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	n := measure()
	must(t, filepath.WalkDir(was, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		return os.Chtimes(p, time.Date(2003, 1, 1, 0, 0, 0, 123, time.UTC), time.Time{}) //nolint:gosec // G122: the test's own folder, which nothing else changes
	}))
	if again := measure(); again != n {
		t.Errorf("measured %s, then %s once it was read", n, again)
	}
	want := carriedShow(t, was)
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(was, "s"))
	must(t, err)
	defer func() { _ = l.Close() }()
	must(t, os.Chtimes(was, time.Time{}, time.Date(1999, 1, 2, 3, 4, 5, 6, time.UTC)))
	stream, errs, code := carriedRun(t, bin, nil, "save", was)
	if code != 0 || errs != "" || strconv.Itoa(len(stream)) != n {
		t.Fatalf("saved %d bytes, measured %s: %q, exit %d", len(stream), n, errs, code)
	}

	must(t, os.MkdirAll(filepath.Join(now, "stale", "folder"), 0o700))
	if _, errs, code := carriedRun(t, bin, bytes.NewReader(stream), "restore", now); code != 0 {
		t.Fatalf("restore: %q, exit %d", errs, code)
	}
	got := carriedShow(t, now)
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("%q:\n\twas %s\n\tis  %s", name, want[name], got[name])
		}
		delete(got, name)
	}
	if len(got) > 0 {
		t.Errorf("there's more: %q", got)
	}
	var st unix.Stat_t
	must(t, unix.Stat(filepath.Join(now, "sparse"), &st))
	if st.Blocks*512 > 1<<20 {
		t.Errorf("the sparse file takes %d bytes", st.Blocks*512)
	}
}

// A stream that isn't a carried folder's, as a VM could send one, puts
// nothing outside the folder it's restored in and changes nothing there.
func TestCarriedHostileStreams(t *testing.T) {
	bin, _ := carriedReal(t)
	const file, link, hard, dir = tar.TypeReg, tar.TypeSymlink, tar.TypeLink, tar.TypeDir
	type entry struct {
		name string
		typ  byte
		to   string
	}
	parent := t.TempDir()
	in, victim := filepath.Join(parent, "in"), filepath.Join(parent, "victim")
	for name, entries := range map[string][]entry{
		"up":                       {{"../out", file, ""}},
		"an absolute path":         {{parent + "/out", file, ""}},
		"up further in":            {{"a/../../out", file, ""}},
		"through a link":           {{"l", link, parent}, {"l/out", file, ""}},
		"through a relative link":  {{"l", link, ".."}, {"l/out", file, ""}},
		"through links in a row":   {{"a", dir, ""}, {"a/b", link, "."}, {"c", link, "a/b/../.."}, {"c/out", file, ""}},
		"through a link of a link": {{"a", dir, ""}, {"a/b", dir, ""}, {"a/b/u", link, ".."}, {"a/b/v", link, "u/../.."}, {"a/b/v/out", file, ""}},
		"a folder, then a link":    {{"l", dir, ""}, {"l", link, parent}, {"l/out", file, ""}},
		"through a link's link":    {{"x", link, parent}, {"y", hard, "x"}, {"y/out", file, ""}},
		"a link to a file":         {{"l", link, victim}, {"l", file, ""}},
		"another name for it":      {{"h", hard, victim}, {"h", file, ""}},
		"and a relative one":       {{"h", hard, "../victim"}, {"h", file, ""}},
		"the folder above":         {{"..", dir, ""}},
	} {
		must(t, os.WriteFile(victim, []byte("safe"), 0o600))
		must(t, os.Chmod(parent, 0o711)) //nolint:gosec // a mode a stream would change
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, e := range entries {
			h := &tar.Header{Name: e.name, Typeflag: e.typ, Linkname: e.to, Mode: 0o755}
			if e.typ == file {
				h.Size = 4
			}
			must(t, tw.WriteHeader(h))
			if e.typ == file {
				_, err := tw.Write([]byte("evil"))
				must(t, err)
			}
		}
		must(t, tw.Close())
		_, errs, _ := carriedRun(t, bin, &b, "restore", in)
		data, err := os.ReadFile(victim) //nolint:gosec // the test's own file
		must(t, err)
		var st, up unix.Stat_t
		must(t, errors.Join(unix.Lstat(victim, &st), unix.Lstat(parent, &up)))
		found, err := os.ReadDir(parent)
		must(t, err)
		if string(data) != "safe" || st.Nlink != 1 || up.Mode&0o7777 != 0o711 || len(found) != 2 {
			t.Errorf("%s: %q, %d links, mode %o, %v there: %s", name, data, st.Nlink, up.Mode&0o7777, found, errs)
		}
	}
}
