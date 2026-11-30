package cosign

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A rebuild compared with CI's: a missing file, another one and another
// SHA256SUMS each differ, and a file only its SHA256SUMS lists is named;
// what else the build leaves, as GoReleaser's metadata, doesn't count,
// and a link in the build isn't read.
func TestCompareBuild(t *testing.T) {
	files := releaseFiles("1.0.0")
	m, err := ParseSums("1.0.0", files[sumsName])
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, change func(out string)) string {
		t.Helper()
		out := t.TempDir()
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(out, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		change(out)
		return out
	}
	for name, tc := range map[string]struct {
		change func(out string)
		diffs  []string
	}{
		"the same":        {func(string) {}, nil},
		"metadata":        {func(o string) { _ = os.Mkdir(filepath.Join(o, "devvm_linux_amd64_v1"), 0o700) }, nil},
		"an extra file":   {func(o string) { _ = os.WriteFile(filepath.Join(o, "artifacts.json"), nil, 0o600) }, nil},
		"a missing file":  {func(o string) { _ = os.Remove(filepath.Join(o, "install.sh")) }, []string{"install.sh"}},
		"no SHA256SUMS":   {func(o string) { _ = os.Remove(filepath.Join(o, sumsName)) }, []string{sumsName}},
		"another SUMS":    {func(o string) { _ = os.WriteFile(filepath.Join(o, sumsName), []byte("x"), 0o600) }, []string{sumsName}},
		"another tarball": {func(o string) { _ = os.WriteFile(filepath.Join(o, "install.sh"), []byte("x"), 0o600) }, []string{"install.sh"}},
		"a file CI lacks": {func(o string) {
			_ = os.WriteFile(filepath.Join(o, sumsName), append(bytes.Clone(files[sumsName]), []byte(sumA+"  extra.tar.gz\n")...), 0o600)
		}, []string{sumsName, "extra.tar.gz"}},
	} {
		diffs, err := compareBuild(m, write(t, tc.change))
		var got []string
		for _, d := range diffs {
			got = append(got, d.name)
		}
		if err != nil || strings.Join(got, " ") != strings.Join(tc.diffs, " ") {
			t.Errorf("%s: %v %v, want %v", name, got, err, tc.diffs)
		}
	}
	for _, name := range []string{"install.sh", sumsName} {
		link := write(t, func(o string) {
			_ = os.Remove(filepath.Join(o, name))
			_ = os.Symlink("/etc/passwd", filepath.Join(o, name))
		})
		if _, err := compareBuild(m, link); err == nil {
			t.Errorf("a link for %s in the build was read", name)
		}
	}
	if _, err := compareBuild(m, filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("no build")
	}
}

// An upload whose bytes, as sent, aren't the ones checked is deleted
// again, and the release isn't published.
func TestUploadChangedOnDisk(t *testing.T) {
	s := newSetup(t, "0.2.0")
	s.ci(t, "0.3.0")
	s.gh.afterUpload = func(*fakeRelease) {
		// The next staged file changes on disk before it's uploaded.
		matches, _ := filepath.Glob(filepath.Join(s.c.Dir, "stage", "*", "install.sh"))
		for _, m := range matches {
			_ = os.WriteFile(m, []byte("#!/bin/bash\n# 0.3.1\n"), 0o600)
		}
	}
	if err := s.c.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "changed on disk") {
		t.Errorf("Run: %v", err)
	}
	if r := s.gh.release("v0.3.0"); r == nil || !r.Draft || r.file("install.sh") != nil {
		t.Errorf("the draft: %+v", r)
	}
}
