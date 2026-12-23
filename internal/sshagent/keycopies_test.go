package sshagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/stubtest/stubkey"
)

// putCopy makes the folder name in temp as an older devvm left it, with
// the stub key a in each of files, last changed an hour ago, and returns
// its path.
func putCopy(t *testing.T, temp, name string, files ...string) string {
	t.Helper()
	dir := filepath.Join(temp, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		putFile(t, filepath.Join(dir, f), stubkey.Private("a"))
	}
	hourOld(t, dir)
	return dir
}

func putFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func hourOld(t *testing.T, dir string) {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	if err := os.Chtimes(dir, at, at); err != nil {
		t.Fatal(err)
	}
}

// keyCopies are the copies in temp, with procs as the running processes,
// or err as why they can't be listed, and what they say.
func keyCopies(temp, procs string, err error) (KeyCopies, *said) {
	out := &said{}
	c := NewKeyCopies(out.ui())
	c.Temp, c.Processes = temp, func(context.Context) (string, error) { return procs, err }
	return c, out
}

// Each set of files an older devvm can leave goes, folder and all, a key
// named by its fingerprint and whether it needs a passphrase.
func TestKeyCopiesRemoved(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		data  []byte // the files' contents, else the stub key a
		said  string // %d for the folder
	}{
		{"a key with no passphrase", []string{"key"}, nil, "devvm: key_copy_deleted_plain fingerprint=" + fp("a") + " path=%d/key"},
		{"one with a passphrase", []string{"key"}, []byte(opensshFile(1, anEd25519())), "key_copy_deleted_locked fingerprint=" + sum(anEd25519()) + " path=%d/key"},
		{"one in PEM with a passphrase", []string{"key"}, []byte("-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----\n"), "devvm: key_copy_deleted_unread path=%d/key"},
		{"one being written", []string{".key.tmp-4294967295"}, nil, "devvm: key_copy_deleted_plain fingerprint=" + fp("a") + " path=%d/.key.tmp-4294967295"},
		{"one cut short", []string{".key.tmp-0"}, []byte("-----BEGIN"), "devvm: key_copy_deleted_unread path=%d/.key.tmp-0"},
		{"one too long to read", []string{"key"}, make([]byte, maxKey+1), "devvm: key_copy_deleted_unread path=%d/key"},
		{"a public key", []string{"key.pub"}, nil, "key_copy_deleted_public path=%d/key.pub"},
		{"one being written", []string{".key.pub.tmp-12"}, nil, "key_copy_deleted_public path=%d/.key.pub.tmp-12"},
		{"one with the next", []string{".key.pub.tmp-12", "key.pub"}, nil, "key_copy_deleted_public path=%d/.key.pub.tmp-12"},
	} {
		temp := t.TempDir()
		dir := putCopy(t, temp, "devvm-key.123", tc.files...)
		if tc.data != nil {
			putFile(t, filepath.Join(dir, tc.files[0]), tc.data)
		}
		c, out := keyCopies(temp, "ssh-add -t 12h /elsewhere/devvm-key.1234/key\n", nil)
		c.Remove(t.Context())
		if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
			t.Errorf("%s: left %v, %v", tc.name, left, err)
		}
		if want := []string{strings.ReplaceAll(tc.said, "%d", dir)}; !slices.Equal(out.lines, want) {
			t.Errorf("%s: said %q, want %q", tc.name, out.lines, want)
		}
	}
}

// However many folders stay, only the first few are named, and one line
// counts the rest.
func TestKeyCopiesKeptNamed(t *testing.T) {
	for more, last := range map[int]string{0: "", 1: "count=1", 40: "count=40"} {
		temp := t.TempDir()
		for i := range keptNamed + more {
			putCopy(t, temp, "devvm-key."+strconv.Itoa(i), "notes")
		}
		c, out := keyCopies(temp, "", nil)
		c.Remove(t.Context())
		want := keptNamed
		if last != "" {
			want++
		}
		if len(out.lines) != want || !strings.HasPrefix(out.lines[0], "devvm: key_copy_unknown ") {
			t.Errorf("%d more: said %d lines, want %d", more, len(out.lines), want)
		}
		if end := out.lines[len(out.lines)-1]; last != "" && end != "devvm: key_copies_kept "+last+" dir="+temp {
			t.Errorf("%d more: ends with %q", more, end)
		}
	}
}

// A folder that holds anything else than an older devvm put there stays as
// it is, and it's named.
func TestKeyCopiesUnknown(t *testing.T) {
	for _, files := range [][]string{
		{"key", "notes"},
		{"id_ed25519"},
		{".key.tmp-"},
		{".key.tmp-12x"},
		{".key.tmp-012"},
		{".key.tmp-12345678901"},
		{"key.tmp-12"},
		{".key.tmp-1", ".key.tmp-2"},
		{".key.tmp-12", "key"},
		{".key.pub.tmp-1", "key"},
		{"key", "key.pub"},
		{"key.old"},
		{"KEY"},
	} {
		temp := t.TempDir()
		dir := putCopy(t, temp, "devvm-key.123", files...)
		c, out := keyCopies(temp, "", nil)
		c.Remove(t.Context())
		if left, err := os.ReadDir(dir); err != nil || len(left) != len(files) {
			t.Errorf("%q: left %v, %v", files, left, err)
		}
		if want := []string{"devvm: key_copy_unknown path=" + dir}; !slices.Equal(out.lines, want) {
			t.Errorf("%q: said %q, want %q", files, out.lines, want)
		}
	}
}

// A copy's file that is a link or a folder stays, with what a link leads to.
func TestKeyCopiesNotAFile(t *testing.T) {
	temp, outside := t.TempDir(), t.TempDir()
	link, folder := putCopy(t, temp, "devvm-key.1"), putCopy(t, temp, "devvm-key.2")
	target := filepath.Join(putCopy(t, outside, "devvm-key.3", "key"), "key")
	if err := errors.Join(os.Symlink(target, filepath.Join(link, "key")), os.Mkdir(filepath.Join(folder, "key"), 0o700)); err != nil {
		t.Fatal(err)
	}
	hourOld(t, link)
	hourOld(t, folder)
	c, out := keyCopies(temp, "", nil)
	c.Remove(t.Context())
	for _, p := range []string{filepath.Join(link, "key"), filepath.Join(folder, "key"), target} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("deleted: %v", err)
		}
	}
	if want := []string{"devvm: key_copy_unknown path=" + link, "devvm: key_copy_unknown path=" + folder}; !slices.Equal(out.lines, want) {
		t.Errorf("said %q, want %q", out.lines, want)
	}
}

// What isn't an older devvm's, or may be in use, stays with no word.
func TestKeyCopiesKept(t *testing.T) {
	temp, outside := t.TempDir(), t.TempDir()
	kept := []string{
		putCopy(t, temp, "devvm-key.", "key"),
		putCopy(t, temp, "devvm-key.x1", "key"),
		putCopy(t, temp, "devvm-key.12345678901", "key"),
		putCopy(t, temp, "my-devvm-key.1", "key"),
		putCopy(t, temp, "devvm-key.3"),        // empty
		putCopy(t, temp, "devvm-key.4", "key"), // open to others: not as devvm makes one
		putCopy(t, temp, "devvm-key.7", "key"), // new: its devvm may be about to use it
		putCopy(t, temp, "devvm-key.8", "key"), // ssh-add still asks for its passphrase
	}
	target := putCopy(t, outside, "devvm-key.9", "key")
	steps := []error{
		os.Chmod(filepath.Join(temp, "devvm-key.4"), 0o755), //nolint:gosec // what the test is about
		os.Chtimes(filepath.Join(temp, "devvm-key.7"), time.Now(), time.Now()),
		os.Symlink(target, filepath.Join(temp, "devvm-key.9")),
		os.WriteFile(filepath.Join(temp, "devvm-key.10"), []byte("k"), 0o600),
	}
	if err := errors.Join(steps...); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, filepath.Join(temp, "devvm-key.9"), filepath.Join(temp, "devvm-key.10"), filepath.Join(target, "key"))
	c, out := keyCopies(temp, "/usr/bin/true\nssh-add -t 12h /private/tmp/devvm-key.8/key\n", nil)
	c.Remove(t.Context())
	for _, p := range kept {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("deleted: %v", err)
		}
	}
	if len(out.lines) != 0 {
		t.Errorf("said %q", out.lines)
	}
}

// When the processes can't be listed, one may still use a copy: each stays
// and is named with why. An interrupt meanwhile says nothing.
func TestKeyCopiesProcessesUnread(t *testing.T) {
	temp := t.TempDir()
	dir := putCopy(t, temp, "devvm-key.1", "key")
	c, out := keyCopies(temp, "", errors.New("no ps"))
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	c.Remove(stopped)
	if len(out.lines) != 0 {
		t.Errorf("interrupted, said %q", out.lines)
	}
	c.Remove(t.Context())
	if _, err := os.Stat(filepath.Join(dir, "key")); err != nil {
		t.Errorf("deleted: %v", err)
	}
	if want := []string{"devvm: key_copy_kept path=" + dir + " reason=no ps"}; !slices.Equal(out.lines, want) {
		t.Errorf("said %q, want %q", out.lines, want)
	}
}

// Several devvms at once delete every copy, and say so of each, with no
// warning from the one that came second.
func TestKeyCopiesAtOnce(t *testing.T) {
	const copies = 40
	temp := t.TempDir()
	for i := range copies {
		putCopy(t, temp, "devvm-key."+string(rune('1'+i/10))+string(rune('0'+i%10)), "key.pub")
	}
	var mu sync.Mutex
	var lines []string
	add := func(m msg.M) { mu.Lock(); defer mu.Unlock(); lines = append(lines, m.Names()) }
	var wg sync.WaitGroup
	for range 4 {
		c, _ := keyCopies(temp, "", nil)
		c.Reporter = &msg.Fake{OnNote: add, OnWarn: add}
		wg.Go(func() { c.Remove(t.Context()) })
	}
	wg.Wait()
	left, err := os.ReadDir(temp)
	if err != nil || len(left) != 0 {
		t.Errorf("left %v, %v", left, err)
	}
	slices.Sort(lines)
	lines = slices.Compact(lines) // macOS can tell two that each deleted the same file
	if len(lines) != copies || slices.ContainsFunc(lines, func(l string) bool { return !strings.HasPrefix(l, "key_copy_deleted_public ") }) {
		t.Errorf("said %d different lines, want %d: %q", len(lines), copies, lines)
	}
}
