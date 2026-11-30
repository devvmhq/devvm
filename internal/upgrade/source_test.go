package upgrade

import (
	"strings"
	"testing"
)

// A file's SHA-256 in SHA256SUMS is its line's, as sha256sum writes it:
// the hash, then the name, or *name for binary mode, and nothing else.
func TestSumOf(t *testing.T) {
	h := strings.Repeat("a", 64)
	for _, tc := range []struct {
		sums, name, want string
		ok               bool
	}{
		{h + "  devvm.tar.gz\n", "devvm.tar.gz", h, true},
		{h + " *devvm.tar.gz\n", "devvm.tar.gz", h, true},
		{"x  other\n" + h + "  devvm.tar.gz\r\n", "devvm.tar.gz", h, true},
		{h + "  devvm.tar.gz.minisig\n", "devvm.tar.gz", "", false},
		{h + "  devvm.tar.gz extra\n", "devvm.tar.gz", "", false},
		{h[1:] + "  devvm.tar.gz\n", "devvm.tar.gz", "", false},
		{"", "devvm.tar.gz", "", false},
	} {
		if got, ok := sumOf([]byte(tc.sums), tc.name); got != tc.want || ok != tc.ok {
			t.Errorf("sumOf(%q, %q) = %q, %v, want %q, %v", tc.sums, tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// FuzzSumOf: whatever SHA256SUMS holds, a name's hash is the first field of the first line
// that is exactly two fields, a 64-character hash and the name (or *name), and a SHA256SUMS
// within its cap that has such a line always gives its hash.
func FuzzSumOf(f *testing.F) {
	h := strings.Repeat("0", 64)
	for _, s := range []string{h + "  a\n", h + " *a\n", "x\n" + h + "  a\r\n", h + "  a b\n", h + "  a\n" + strings.Repeat("1", 64) + "  a\n", ""} {
		f.Add([]byte(s), "a")
	}
	f.Fuzz(func(t *testing.T, sums []byte, name string) {
		got, ok := sumOf(sums, name)
		var first string
		found := false
		for line := range strings.Lines(string(sums)) {
			fs := strings.Fields(line)
			if len(fs) == 2 && len(fs[0]) == 64 && strings.TrimPrefix(fs[1], "*") == name {
				first, found = fs[0], true
				break
			}
		}
		if ok && (!found || got != first) {
			t.Fatalf("sumOf(%q, %q) = %q, the first matching line's is %q (%v)", sums, name, got, first, found)
		}
		if !ok && found && len(sums) < sumsCap {
			t.Fatalf("sumOf(%q, %q) found nothing, but a line gives %q", sums, name, first)
		}
	})
}
