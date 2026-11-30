package cosign

import (
	"archive/zip"
	"bytes"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// zipOf is a zip of entries, each made by its function on the writer.
func zipOf(t *testing.T, entries ...func(*zip.Writer) error) string {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, e := range entries {
		if err := e(zw); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// entry is a file name with data, with mode.
func entry(name string, data []byte, mode fs.FileMode) func(*zip.Writer) error {
	return func(zw *zip.Writer) error {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
}

// A good artifact unzips to its files, each hashed as written; anything
// but a flat list of regular files with plain names, each once and the
// size its header gives, is refused.
func TestUnzip(t *testing.T) {
	good := zipOf(t, entry("SHA256SUMS", []byte("sums\n"), 0o644), entry("install.sh", []byte("#!/bin/bash\n"), 0o755))
	dir := t.TempDir()
	files, err := unzip(good, dir)
	if err != nil {
		t.Fatal(err)
	}
	if f := files["install.sh"]; f.sum != sha256Hex([]byte("#!/bin/bash\n")) || f.size != 12 || f.path != filepath.Join(dir, "install.sh") {
		t.Errorf("unzip: %+v", files)
	}
	if data, err := files["SHA256SUMS"].read(maxManifest); err != nil || string(data) != "sums\n" {
		t.Errorf("read: %q %v", data, err)
	}
	if err := os.WriteFile(files["SHA256SUMS"].path, []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := files["SHA256SUMS"].read(maxManifest); err == nil {
		t.Error("a staged file changed since it was unzipped was read")
	}

	many := make([]func(*zip.Writer) error, maxArtifactFiles+1)
	for i := range many {
		many[i] = entry("f"+strconv.Itoa(i), []byte("x"), 0o644)
	}
	lying := func(zw *zip.Writer) error {
		data := []byte("ten bytes!")
		w, err := zw.CreateRaw(&zip.FileHeader{Name: "lie", Method: zip.Store, CRC32: crc32.ChecksumIEEE(data), CompressedSize64: 10, UncompressedSize64: 3})
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	for name, path := range map[string]string{
		"a folder":         zipOf(t, entry("dir/", nil, fs.ModeDir|0o755)),
		"a path":           zipOf(t, entry("a/b", []byte("x"), 0o644)),
		"a parent":         zipOf(t, entry("../x", []byte("x"), 0o644)),
		"a dot file":       zipOf(t, entry(".git", []byte("x"), 0o644)),
		"a link":           zipOf(t, entry("link", []byte("/etc/passwd"), fs.ModeSymlink|0o777)),
		"a file twice":     zipOf(t, entry("x", []byte("1"), 0o644), entry("x", []byte("2"), 0o644)),
		"too many files":   zipOf(t, many...),
		"a size that lies": zipOf(t, lying),
	} {
		if _, err := unzip(path, t.TempDir()); err == nil {
			t.Errorf("%s: unzipped", name)
		}
	}
	notZip := filepath.Join(t.TempDir(), "x.zip")
	if err := os.WriteFile(notZip, []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unzip(notZip, t.TempDir()); err == nil || !strings.Contains(err.Error(), "isn't a zip") {
		t.Errorf("not a zip: %v", err)
	}
	// A file already there is never written over.
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unzip(good, dir); err == nil {
		t.Error("unzipped over a file that was there")
	}
}
