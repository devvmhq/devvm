package vm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// headers is a home folder's gzipped tar stream with these entries, each
// file of two bytes, and after more bytes past its end.
func headers(t *testing.T, more int, hs ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, h := range hs {
		if h.Typeflag == tar.TypeReg {
			h.Size = 2
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(tw, "ok"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), func() error { _, err := zw.Write(make([]byte, more)); return err }(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A file or folder in a home folder's copy keeps the attributes its user
// can set, the user.* ones and its ACLs, byte for byte, and no other: a
// file capability, what only root sets, and an ACL's second copy as an
// attribute all stay behind. A link has none.
func TestCopyHomeAttributes(t *testing.T) {
	theirs := map[string]string{
		"SCHILY.xattr.user.note":     "a\x00b=\xff\n",
		"SCHILY.xattr.user.a%3Db":    "",
		"SCHILY.acl.access":          "user::rw-\nuser:1234:rw-\ngroup::---\nmask::rw-\nother::---\n",
		"SCHILY.acl.default":         "user::rwx\ngroup::r-x\nother::---\n",
		"SCHILY.xattr.user.last.one": "x",
	}
	all := maps.Clone(theirs)
	for _, k := range []string{
		"SCHILY.xattr.security.capability", "SCHILY.xattr.security.selinux", "SCHILY.xattr.trusted.overlay.opaque",
		"SCHILY.xattr.system.posix_acl_access", "SCHILY.xattr.system.posix_acl_default", "SCHILY.xattr.User.note",
		"SCHILY.acl.other", "SCHILY.fflags", "RHT.security.selinux", "DEVVM.other",
	} {
		all[k] = "x"
	}
	in := headers(t, 0,
		&tar.Header{Typeflag: tar.TypeReg, Name: "./file", Mode: 0o664, PAXRecords: maps.Clone(all)},
		&tar.Header{Typeflag: tar.TypeDir, Name: "./dir/", Mode: 0o775, PAXRecords: maps.Clone(all)},
		&tar.Header{Typeflag: tar.TypeSymlink, Name: "./link", Linkname: "file", PAXRecords: maps.Clone(all)},
		&tar.Header{Typeflag: tar.TypeLink, Name: "./again", Linkname: "./file", PAXRecords: maps.Clone(all)},
	)
	var out bytes.Buffer
	if err := copyHome(bytes.NewReader(in), &out, nil, homeNamesMax); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	n := 0
	for h, err := tr.Next(); err == nil; h, err = tr.Next() {
		n++
		var want map[string]string
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeDir {
			want = theirs
		}
		if !maps.Equal(h.PAXRecords, want) {
			t.Errorf("%s keeps %q, want %q", h.Name, h.PAXRecords, want)
		}
	}
	if n != 4 {
		t.Errorf("kept %d entries, want 4", n)
	}
}

// What a VM's home folder can make devvm remember, or read past its end,
// is bounded, a path no new VM could make is left out, and a stream that's
// damaged fails, even past its last file.
func TestCopyHomeBounds(t *testing.T) {
	file := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Format: tar.FormatPAX}
	}
	damaged := headers(t, 0, file("a"))
	damaged[len(damaged)-8] ^= 1 // gzip's checksum
	long := strings.Repeat("d/", homePathMax/2)
	for _, c := range []struct {
		name  string
		in    []byte
		names int
		kept  int // -1 for a failure
	}{
		{"room for both names", headers(t, 0, file("a"), file("b")), 2 * (1 + homeNameCost), 2},
		{"room for one", headers(t, 0, file("a"), file("b")), 2*(1+homeNameCost) - 1, -1},
		{"the longest name", headers(t, 0, file(long+"a")), homeNamesMax, 1},
		{"a longer one", headers(t, 0, file(long+"ab"), file("a")), homeNamesMax, 1},
		{"the most after its end", headers(t, homeTailMax, file("a")), homeNamesMax, 1},
		{"more", headers(t, 2*homeTailMax, file("a")), homeNamesMax, -1},
		{"the most after gzip's", append(headers(t, 0, file("a")), make([]byte, homeTailMax)...), homeNamesMax, 1},
		{"more after gzip's", append(headers(t, 0, file("a")), make([]byte, homeTailMax+1)...), homeNamesMax, -1},
		{"damaged", damaged, homeNamesMax, -1},
		{"cut short", damaged[:len(damaged)-8], homeNamesMax, -1},
	} {
		var out bytes.Buffer
		err := copyHome(bytes.NewReader(c.in), &out, nil, c.names)
		switch {
		case (err != nil) != (c.kept < 0):
			t.Errorf("%s: %v", c.name, err)
		case err == nil && len(entries(t, out.Bytes())) != c.kept:
			t.Errorf("%s: kept %d, want %d", c.name, len(entries(t, out.Bytes())), c.kept)
		}
	}
}

// atLast calls last before it passes on the last of what it reads, while
// its reader still has a use for all it holds.
type atLast struct {
	*bytes.Reader
	last func()
}

func (r *atLast) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && r.Len() == 0 {
		r.last()
	}
	return n, err
}

// What copyHome holds in memory for the entries it kept is what it counts,
// whether they're many or each has as many records as a header can.
func TestCopyHomeMemory(t *testing.T) {
	heap := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc) //nolint:gosec // G115: a test's heap
	}
	for _, c := range []struct {
		name         string
		files, extra int // the bytes in each one's records
	}{
		{"many files", 200_000, 0},
		{"large records", 100, 1000 << 10},
	} {
		hs, padding := make([]*tar.Header, c.files), strings.Repeat("x", c.extra)
		for i := range hs {
			// The é has tar keep the name in the records too.
			hs[i] = &tar.Header{Typeflag: tar.TypeDir, Name: fmt.Sprintf("é%07d/", i), Mode: 0o755, Format: tar.FormatPAX}
			if c.extra > 0 {
				hs[i].PAXRecords = map[string]string{"DEVVM.padding": padding}
			}
		}
		in := headers(t, 0, hs...)
		const slack = 8 << 20 // the gzip and tar readers and writers
		budget := c.files * (len("é0000000") + homeNameCost)
		var held int64
		before := heap()
		r := &atLast{Reader: bytes.NewReader(in), last: func() { held = heap() - before }}
		if err := copyHome(r, io.Discard, nil, budget); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if held > int64(budget)+slack {
			t.Errorf("%s: held %d bytes, counted %d", c.name, held, budget)
		}
	}
}

// A file outside ~/.cache that shares its bytes with one in it, as a
// package manager's hard links do, is saved as a file of its own.
func TestHomeOutCacheLinks(t *testing.T) {
	if out, err := exec.CommandContext(t.Context(), "tar", "--version").Output(); err != nil || !bytes.Contains(out, []byte("GNU tar")) {
		t.Skip("no GNU tar")
	}
	home := t.TempDir()
	if err := errors.Join(
		os.MkdirAll(filepath.Join(home, ".cache/uv"), 0o700),
		os.MkdirAll(filepath.Join(home, "tool/.cache"), 0o700),
		os.WriteFile(filepath.Join(home, ".cache/uv/a"), []byte("shared"), 0o600),
		os.WriteFile(filepath.Join(home, "tool/.cache/b"), []byte("kept"), 0o600),
		os.Link(filepath.Join(home, ".cache/uv/a"), filepath.Join(home, "tool/a")),
	); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "-c", homeOut)
	cmd.Env = append(os.Environ(), "HOME="+home)
	stream, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	// As tar sends it: tar gives the file's bytes to whichever of its names
	// the folder lists first, so once the cache is filtered out, a stream
	// that had it could look right.
	got := entries(t, stream)
	for _, want := range []string{"0 600 ./tool/a shared", "0 600 ./tool/.cache/b kept"} {
		if !slices.Contains(got, want) {
			t.Errorf("kept %q, want %q in it", got, want)
		}
	}
	if slices.ContainsFunc(got, func(e string) bool { return strings.Contains(e, " ./.cache") }) {
		t.Errorf("sent the cache: %q", got)
	}
}

// stubborn is the fake backend with a VM that sends a home folder devvm
// refuses, and goes on until it's stopped.
type stubborn struct{ *backendtest.Fake }

func (s stubborn) Exec(ctx context.Context, vm vmname.VM, argv []string, o backend.ExecOpts) error {
	if len(argv) == 3 && argv[2] == homeOut {
		_, _ = io.WriteString(o.Stdout, "not gzip's")
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Fake.Exec(ctx, vm, argv, o)
}

// A VM whose home folder's stream devvm refuses isn't waited for.
func TestRemakeHomeStubborn(t *testing.T) {
	e, f, st, _ := remakeEnv(t)
	reg, err := backend.NewRegistry(stubborn{f})
	if err != nil {
		t.Fatal(err)
	}
	reg.NewVMs = "fake"
	e.Registry = reg
	want := "remake_home_failed command=devvm layer add docker vm=" + st.Name().String()
	if err := addDocker(t, e, RemakeOptions{}); msg.NamesOf(err) != want {
		t.Errorf("%s, want %s", msg.NamesOf(err), want)
	}
}

// The new VM's tar warns, on a line of its own, about each attribute it
// can't set: tarLines sees one wherever its writes are cut, and nothing
// in the middle of a line or of another program's.
func TestTarLines(t *testing.T) {
	for text, want := range map[string]bool{
		"":                          false,
		"tar: a: Cannot setxattr\n": true,
		"a line\ntar: b\n":          true,
		"a line\ntar: b":            true,
		"not tar: this\n":           false,
		"tar\n: no\n":               false,
		"star: no\ntarp: no\n":      false,
	} {
		for cut := range len(text) + 1 {
			var to bytes.Buffer
			l := &tarLines{to: &to}
			for _, p := range []string{text[:cut], text[cut:]} {
				if n, err := io.WriteString(l, p); n != len(p) || err != nil {
					t.Errorf("wrote %d of %q, %v", n, p, err)
				}
			}
			if l.any != want || to.String() != text {
				t.Errorf("%q cut at %d: %v, passed on %q", text, cut, l.any, to.String())
			}
		}
	}
}

// A home folder that takes more than this machine's disk can spare stops
// the remake before anything of the VM changes, though the VM sends
// without end. An attribute the new VM can't set is said, and the remake
// goes on.
func TestRemakeHomeRoom(t *testing.T) {
	t.Parallel()
	e, f, st, _ := remakeEnv(t)
	vm := st.Name()
	rest := f.ExecFunc
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) != 3 || argv[2] != homeOut {
			return rest(vm, argv, o)
		}
		// One file without end, of bytes gzip can't make smaller.
		zw := gzip.NewWriter(o.Stdout)
		tw := tar.NewWriter(zw)
		err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "big", Mode: 0o644, Size: 1 << 50})
		noise := make([]byte, 64<<10)
		random := rand.NewChaCha8([32]byte{})
		for err == nil {
			_, _ = random.Read(noise)
			_, err = tw.Write(noise)
		}
		return err
	}
	e.FreeSpace = func(string) (uint64, error) { return f.Floors().VM + 1<<20, nil }
	n := len(f.Calls())
	if err, want := addDocker(t, e, RemakeOptions{}), "remake_home_room command=devvm layer add docker room=0.0 vm="+vm.String(); msg.NamesOf(err) != want {
		t.Errorf("%s, want %s", msg.NamesOf(err), want)
	}
	unchanged(t, e, f, st, n)

	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) == 3 && argv[2] == homeIn {
			if _, err := io.WriteString(o.Stderr, "tar: dir: Cannot setxattr\n"); err != nil {
				return err
			}
		}
		return rest(vm, argv, o)
	}
	var warned msg.Recorder
	fake(e).OnWarn = warned.Add
	if err := addDocker(t, e, RemakeOptions{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if want := "remake_home_partial vm=" + vm.String(); !slices.Contains(warned.Names(), want) {
		t.Errorf("warned %q, want %s", warned.Names(), want)
	}
}
