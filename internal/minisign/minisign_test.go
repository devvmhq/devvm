package minisign

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// A test key and signatures that minisign 0.12 made (minisign -G -W, then
// -S -t "devvm 0.2.0", and -S -l for the legacy one), of fixtureData.
const (
	fixturePub = "untrusted comment: minisign public key 44C6F1F3D107DB25\n" +
		"RWQl2wfR8/HGRBjOIm1RjKIjqVhIHEUrlNvdrBt9LF4WGpsLpyP5rtoa\n"
	fixtureData = "abc123  devvm-0.2.0-darwin-arm64.tar.gz\n"
	fixtureSig  = "untrusted comment: signature from minisign secret key\n" +
		"RUQl2wfR8/HGRCXVO0nzTpOil1leGY6nTu17st+xEaHkK8CtJp/j7NdutUNoz7VaWkwNCpuiA0xDeeTIQep8P48BZZNkUsg6pgU=\n" +
		"trusted comment: devvm 0.2.0\n" +
		"xtOEsk6qfbGM/ONm5O54uOVmLc5e9vQUz0FQv1snFDyA4oCjtQ5FTs1um12aGEjvebBU7T6K+7GHpnIDFJyzBg==\n"
	fixtureLegacy = "untrusted comment: signature from minisign secret key\n" +
		"RWQl2wfR8/HGRDFyarxcvUa6k36Nm3B9oKFge5ou69TDttMgD66jqZ4y1aHM26I/2rUEiRGnApFGBe6NBH5e7bd4tY0f9YZXNA8=\n" +
		"trusted comment: devvm 0.2.0\n" +
		"dC6ZE3WFpMqCgdMAgqDpsuLfWDWF1KkX1kofFzs2wsylWF/4W2YiQ/Ld4dW1kDjVfXNTsEa/N6cNp36ph4vgAg==\n"
)

// Another test key and a release's signature that minisign 0.12 made
// (minisign -G -W, then -S -x SHA256SUMS.ci.minisig -t "devvm-release
// 0.3.0"), of releaseData, in the form the release keys sign.
const (
	releasePub  = "RWREINOGxvrQOAwlpoU9VYd4JoW/UF9wR8dvBdCEsaMA0HlRUylTW7b5"
	releaseData = "abc123  devvm-0.3.0-darwin-arm64.tar.gz\n"
	releaseSig  = "untrusted comment: signature from minisign secret key\n" +
		"RUREINOGxvrQOHfGf720F8Oh3Xh8KUfSrAXG8nXS7IJM4YNi/7i3MNnf3AmN1tKXbQC7K9fPl2r+VlQ8PUh0Wbrwjl4Kq3dAyg4=\n" +
		"trusted comment: devvm-release 0.3.0\n" +
		"y7lCSQ6mK032fNa0k6nWxoAnfKx53afafJ5zAxIACaR4p7q4s3H+KWfd3m79I/GAKcBr+tie/vxgeSHnSSQMDA==\n"
)

// minisign's own signature checks out with its trusted comment, from the
// key's file or its line; anything changed, another trusted comment, a
// legacy signature and another key's don't.
func TestCheck(t *testing.T) {
	for _, pub := range []string{fixturePub, strings.Split(fixturePub, "\n")[1]} {
		k, err := ParsePublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		if err := k.Check([]byte(fixtureData), []byte(fixtureSig), "devvm 0.2.0"); err != nil {
			t.Errorf("Check: %v", err)
		}
	}
	rk, err := ParsePublicKey(releasePub)
	if err != nil {
		t.Fatal(err)
	}
	if err := rk.Check([]byte(releaseData), []byte(releaseSig), Release.Comment("0.3.0")); err != nil {
		t.Errorf("Check of minisign's release signature: %v", err)
	}
	k, _ := ParsePublicKey(fixturePub)
	other, _ := ParsePublicKey(minisigntest.NewKey().Public())
	for _, tc := range []struct {
		name               string
		key                PublicKey
		data, sig, comment string
	}{
		{"data changed", k, strings.Replace(fixtureData, "abc123", "abc124", 1), fixtureSig, "devvm 0.2.0"},
		{"trusted comment changed", k, fixtureData, strings.Replace(fixtureSig, "devvm 0.2.0", "devvm 9.9.9", 1), "devvm 9.9.9"},
		{"another trusted comment", k, fixtureData, fixtureSig, "devvm 0.2.1"},
		{"the comment's prefix", k, fixtureData, fixtureSig, "devvm 0.2"},
		{"the comment and more", k, fixtureData, fixtureSig, "devvm 0.2.0 "},
		{"another kind's comment", rk, releaseData, releaseSig, Base.Comment("0.3.0")},
		{"the old form's comment", rk, releaseData, releaseSig, "devvm 0.3.0"},
		{"legacy", k, fixtureData, fixtureLegacy, "devvm 0.2.0"},
		{"another key", other, fixtureData, fixtureSig, "devvm 0.2.0"},
		{"not a signature", k, fixtureData, "nope\n", "devvm 0.2.0"},
		{"empty", k, fixtureData, "", ""},
		{"signature cut short", k, fixtureData, strings.Replace(fixtureSig, "RUQl2wfR8/HGRCXV", "RUQl", 1), "devvm 0.2.0"},
		{"global signature gone", k, fixtureData, strings.Replace(fixtureSig, "xtOEsk6qfbGM", "xtOEsk6qfbGN", 1), "devvm 0.2.0"},
	} {
		if err := tc.key.Check([]byte(tc.data), []byte(tc.sig), tc.comment); err == nil {
			t.Errorf("%s: checked out", tc.name)
		}
	}
}

// What minisigntest signs, minisign's way, checks out here: the tests'
// fake releases are checked as a real one is.
func TestCheckTestKey(t *testing.T) {
	key := minisigntest.NewKey()
	k, err := ParsePublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Check([]byte("x"), key.Sign([]byte("x"), "devvm 1.0.0"), "devvm 1.0.0"); err != nil {
		t.Errorf("Check: %v", err)
	}
}

// A public key is minisign's: Ed, a key ID and 32 bytes, alone or as a
// minisign.pub file.
func TestParsePublicKey(t *testing.T) {
	for _, s := range []string{
		"", "nope", "untrusted comment: x\nnope\n", "a\nb\nc",
		"RUQl2wfR8/HGRBjOIm1RjKIjqVhIHEUrlNvdrBt9LF4WGpsLpyP5rtoa", // ED, not Ed
		"RWQl2wfR8/HGRBjOIm1RjKIjqVhIHEUrlNvdrBt9LF4WGpsLpyP5",     // short
	} {
		if _, err := ParsePublicKey(s); err == nil {
			t.Errorf("ParsePublicKey(%q) succeeded", s)
		}
	}
}

// FuzzParsePublicKey: a public key is read only from one base64 line, alone or after an
// untrusted comment, that is "Ed", a key ID and an Ed25519 key, and is read as exactly those.
func FuzzParsePublicKey(f *testing.F) {
	for _, s := range []string{
		fixturePub, strings.Split(fixturePub, "\n")[1], minisigntest.NewKey().Public(), "untrusted comment: x\nnope\n", "a\nb\nc",
		"RUQl2wfR8/HGRBjOIm1RjKIjqVhIHEUrlNvdrBt9LF4WGpsLpyP5rtoa", "  RWQl2wfR8/HGRBjOIm1RjKIjqVhIHEUrlNvdrBt9LF4WGpsLpyP5rtoa\r\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		k, err := ParsePublicKey(s)
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimSpace(s), "\n")
		if len(lines) > 2 || len(lines) == 2 && !strings.HasPrefix(lines[0], "untrusted comment: ") {
			t.Fatalf("read a key from %d lines: %q", len(lines), s)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[len(lines)-1]))
		want := append(append([]byte("Ed"), k.ID[:]...), k.Key...)
		if err != nil || len(k.Key) != ed25519.PublicKeySize || !bytes.Equal(raw, want) {
			t.Fatalf("%q read as %x, %x", s, k.ID, k.Key)
		}
	})
}

// FuzzCheck: whatever the data, the signature file and the trusted comment asked for, a
// signature checks out only for what the key's holder signed, the fixture's data, and only
// with the trusted comment it was signed with, exactly.
func FuzzCheck(f *testing.F) {
	k, err := ParsePublicKey(fixturePub)
	if err != nil {
		f.Fatal(err)
	}
	for _, sig := range []string{fixtureSig, fixtureLegacy, strings.ReplaceAll(fixtureSig, "\n", "\r\n"), fixtureSig + "\n\n", "nope\n"} {
		for _, comment := range []string{"devvm 0.2.0", "devvm 0.2.0\r", "devvm-release 0.2.0", ""} {
			f.Add([]byte(fixtureData), []byte(sig), comment)
		}
	}
	f.Fuzz(func(t *testing.T, data, sig []byte, comment string) {
		if k.Check(data, sig, comment) == nil && (string(data) != fixtureData || comment != "devvm 0.2.0") {
			t.Fatalf("checked out %q with the trusted comment %q", data, comment)
		}
	})
}
