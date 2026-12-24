package hostgit

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // G505: git's object IDs are SHA-1s
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// zlibOf is b deflated as git's pack holds an object.
func zlibOf(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

// packHeader is a pack entry's header: its type and size (gitformat-pack(5)).
func packHeader(typ byte, size uint64) []byte {
	b := []byte{typ<<4 | byte(size&15)}
	for size >>= 4; size > 0; size >>= 7 {
		b[len(b)-1] |= 0x80
		b = append(b, byte(size&0x7f))
	}
	return b
}

// deltaSize is a size in a delta's header.
func deltaSize(n uint64) []byte {
	var b []byte
	for ; n >= 0x80; n >>= 7 {
		b = append(b, byte(n&0x7f)|0x80)
	}
	return append(b, byte(n))
}

// deltaOffset is an OFS_DELTA's offset back to its base.
func deltaOffset(ofs uint64) []byte {
	buf := []byte{byte(ofs & 127)}
	for ofs >>= 7; ofs > 0; ofs >>= 7 {
		ofs--
		buf = append([]byte{byte(ofs&127) | 128}, buf...)
	}
	return buf
}

// objectID is git's ID of an object of typ with n bytes that write gives.
func objectID(typ string, n uint64, write func(w func([]byte))) []byte {
	h := sha1.New() //nolint:gosec // G401: git's object IDs
	_, _ = fmt.Fprintf(h, "%s %d\x00", typ, n)
	write(func(b []byte) { h.Write(b) })
	return h.Sum(nil)
}

// zeros writes n zero bytes, a MiB at a time.
func zeros(n uint64) func(w func([]byte)) {
	return func(w func([]byte)) {
		z := make([]byte, 1<<20)
		for left := n; left > 0; {
			k := min(left, uint64(len(z)))
			w(z[:k])
			left -= k
		}
	}
}

// deltaBomb is a whole git bundle, a few KiB, of a commit whose tree holds
// a blob that's a delta of copies copies of a 16 MiB base of zeros, so
// whatever resolves it asks for copies×16 MiB at once.
func deltaBomb(copies uint64) (commit string, bundle []byte) {
	const base, chunk = 1 << 24, 0xFFFFFF
	result := objectID("blob", copies*chunk, zeros(copies*chunk))
	tree := append([]byte("100644 b\x00"), result...)
	tree = append(append(tree, []byte("100644 base\x00")...), objectID("blob", base, zeros(base))...)
	treeID := hex.EncodeToString(objectID("tree", uint64(len(tree)), func(w func([]byte)) { w(tree) }))
	c := []byte("tree " + treeID + "\nauthor a <a@a> 0 +0000\ncommitter a <a@a> 0 +0000\n\nm\n")
	commit = hex.EncodeToString(objectID("commit", uint64(len(c)), func(w func([]byte)) { w(c) }))
	var pack bytes.Buffer
	pack.WriteString("PACK")
	_ = binary.Write(&pack, binary.BigEndian, uint32(2))
	_ = binary.Write(&pack, binary.BigEndian, uint32(4))
	pack.Write(packHeader(1, uint64(len(c))))
	pack.Write(zlibOf(c))
	pack.Write(packHeader(2, uint64(len(tree))))
	pack.Write(zlibOf(tree))
	delta := append(deltaSize(base), deltaSize(copies*chunk)...)
	for range copies {
		// Copy 0xFFFFFF bytes from the base's start.
		delta = append(delta, 0xF0, 0xFF, 0xFF, 0xFF)
	}
	at := uint64(len(pack.Bytes()))
	pack.Write(packHeader(3, base))
	pack.Write(zlibOf(make([]byte, base)))
	d := uint64(len(pack.Bytes()))
	pack.Write(packHeader(6, uint64(len(delta))))
	pack.Write(deltaOffset(d - at))
	pack.Write(zlibOf(delta))
	sum := sha1.Sum(pack.Bytes()) //nolint:gosec // G401: a pack's trailer
	pack.Write(sum[:])
	return commit, append([]byte("# v2 git bundle\n"+commit+" refs/heads/pinned\n\n"), pack.Bytes()...)
}

// public is Public's fetch into a new bare repo of url, which also
// reaches the protocols allow names (GIT_ALLOW_PROTOCOL), so a test reaches
// a repository on disk.
func public(t *testing.T, url, allow string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--bare")
	cmd, _ := Public(t.Context(), "-C", dir, "fetch", "--no-tags", "--", url, "+refs/heads/*:refs/remotes/up/*")
	if allow != "" {
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL="+allow)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Public's git reaches https alone: not a path, file://, ssh or ext::,
// whatever the repo's config allows.
func TestPublicHTTPSOnly(t *testing.T) {
	src := repo(t)
	t.Setenv("HOME", t.TempDir())
	_, ran := marker(t)
	for _, url := range []string{src, "file://" + src, "ssh://127.0.0.1:9/x", "ext::sh -c touch% " + ran} {
		if out, err := public(t, url, ""); err == nil || ranOnce(ran) {
			t.Errorf("%s: fetched, or ran ext::: %v\n%s", url, err, out)
		}
	}
	if out, err := public(t, "file://"+src, "file"); err != nil {
		t.Errorf("with file allowed: %v\n%s", err, out)
	}
}

// A pack built to take the machine's memory as git resolves it, a delta
// whose result is 1 GiB from a few KiB, stops at once at Public's
// allocation limit, where git without it would build the whole blob.
func TestPublicAllocLimit(t *testing.T) {
	repo(t)
	t.Setenv("HOME", t.TempDir())
	_, bundle := deltaBomb(64)
	path := filepath.Join(t.TempDir(), "bomb.bundle")
	if err := os.WriteFile(path, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := public(t, path, "file")
	if err == nil || !strings.Contains(out, "over limit") {
		t.Errorf("a delta bomb of %d bytes: %v\n%s", len(bundle), err, out)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("it took %v", d)
	}
}

// Public's git follows no redirect, so it reaches only the address it's
// given, a mirror's included: a server that sends it elsewhere fails the
// fetch, and the other server hears nothing.
func TestPublicNoRedirect(t *testing.T) {
	repo(t)
	t.Setenv("HOME", t.TempDir())
	var heard, asked atomic.Int32
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { heard.Add(1) }))
	defer elsewhere.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, elsewhere.URL+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound) //nolint:gosec // G710: the test's own server, sending git elsewhere on purpose
	}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	var pems []byte
	for _, s := range []*httptest.Server{srv, elsewhere} {
		pems = append(pems, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})...)
	}
	if err := os.WriteFile(ca, pems, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--bare")
	cmd, _ := Public(t.Context(), "-C", dir, "fetch", "--", srv.URL+"/r", "+refs/heads/*:refs/heads/*")
	cmd.Env = append(cmd.Env, "GIT_SSL_CAINFO="+ca)
	out, err := cmd.CombinedOutput()
	// It reached the server, so the redirect, not the certificate, failed it.
	if err == nil || asked.Load() == 0 || heard.Load() != 0 {
		t.Errorf("asked %d times, followed the redirect %d times: %v\n%s", asked.Load(), heard.Load(), err, out)
	}
}
