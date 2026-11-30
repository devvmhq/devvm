package minisign

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

// A throwaway key that minisign 0.12 made with no password (minisign -G
// -W), whose secret half was never used for anything else, and the
// signature minisign made with it (-S -t "devvm-release 9.9.9") of
// "hello\n".
const (
	secretFixture = "untrusted comment: minisign encrypted secret key\n" +
		"RWQAAEIyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA8R7XgBXIgyRwK+BC06iMBDTmoYTw4tPKdXRABNMI4asG8ZvbR+GKaufx6t1cG6Zu3bvPrqZVqO5e16BwboUdAjK62IHOaFDdAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"
	secretFixturePub = "RWTxHteAFciDJOfx6t1cG6Zu3bvPrqZVqO5e16BwboUdAjK62IHOaFDd" //nolint:gosec // a throwaway test key's public half
	secretFixtureSig = "untrusted comment: signature from minisign secret key\n" +
		"RUTxHteAFciDJM7OlM5SCeYL3K0UPf42it1ao2tRskSejN6vtdKqbdC6XrYKcEKrOc2f4Nt5/kA2NfdWF0q23gn9qyCJHn2xNA4=\n" +
		"trusted comment: devvm-release 9.9.9\n" +
		"zlQp9d4Ofj+AB1q05D/R0XGUNeEEX41CzNNkbTL/7OTu+0+YM8HOUyiq9c/r58t5omppPB2DznsGhMwGAHGhAg==\n"
)

// Sign makes the bytes minisign itself makes with the same key, which
// check out with its public key, and the key's public half is minisign's.
func TestSignAsMinisign(t *testing.T) {
	k, err := ParseSecretKey([]byte(secretFixture))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(secretFixturePub)
	if err != nil {
		t.Fatal(err)
	}
	if got := k.Public(); got.ID != pub.ID || !bytes.Equal(got.Key, pub.Key) {
		t.Errorf("Public: %x %x, want minisign's %x %x", got.ID, got.Key, pub.ID, pub.Key)
	}
	sig, err := k.Sign([]byte("hello\n"), "devvm-release 9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	if string(sig) != secretFixtureSig {
		t.Errorf("Sign:\n%s\nwant minisign's:\n%s", sig, secretFixtureSig)
	}
	if err := pub.Check([]byte("hello\n"), sig, "devvm-release 9.9.9"); err != nil {
		t.Errorf("Check of Sign's signature: %v", err)
	}
}

// secretBytes is secretFixture's key as bytes, for a test to change.
func secretBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.Split(secretFixture, "\n")[1])
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// file is raw as a secret key's file.
func file(raw []byte) []byte {
	return []byte("untrusted comment: a test key\n" + base64.StdEncoding.EncodeToString(raw) + "\n")
}

// ParseSecretKey refuses what isn't an unencrypted minisign secret key,
// or one whose halves don't agree; it takes the key's base64 line alone,
// and the checksum minisign writes for an encrypted key when it's right.
func TestParseSecretKey(t *testing.T) {
	good := secretBytes(t)
	with := func(f func(b []byte)) []byte {
		b := bytes.Clone(good)
		f(b)
		return file(b)
	}
	withSum := with(func(b []byte) { copy(b[secretSumAt:], secretSum(b)) })
	for name, tc := range map[string]struct {
		data []byte
		ok   bool
	}{
		"minisign's":         {[]byte(secretFixture), true},
		"its line alone":     {[]byte(strings.Split(secretFixture, "\n")[1]), true},
		"with its checksum":  {withSum, true},
		"a wrong checksum":   {with(func(b []byte) { b[len(b)-1] = 1 }), false},
		"encrypted (scrypt)": {with(func(b []byte) { copy(b[2:4], "Sc") }), false},
		"another algorithm":  {with(func(b []byte) { copy(b[0:2], "XX") }), false},
		"another checksum":   {with(func(b []byte) { copy(b[4:6], "XX") }), false},
		"a public key mixed": {with(func(b []byte) { b[secretKeyAt+40] ^= 1 }), false},
		"short":              {file(good[:len(good)-1]), false},
		"not base64":         {[]byte("untrusted comment: x\n!!!\n"), false},
		"three lines":        {[]byte(secretFixture + "x\n"), false},
		"empty":              {nil, false},
	} {
		_, err := ParseSecretKey(tc.data)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
	}
}

// Sign refuses a trusted comment that would be two lines, which minisign
// could never have signed.
func TestSignRefusesLines(t *testing.T) {
	k, err := ParseSecretKey([]byte(secretFixture))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"a\nb", "a\rb", "a\x00"} {
		if _, err := k.Sign([]byte("x"), c); err == nil {
			t.Errorf("Sign with comment %q: no error", c)
		}
	}
}

// A key Sign makes from a fresh Ed25519 key checks out, and its zero
// value signs nothing.
func TestSignFreshKey(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := secretBytes(t)
	copy(raw[secretKeyAt:], priv)
	k, err := ParseSecretKey(file(raw))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := k.Sign([]byte("data"), "c")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Public().Check([]byte("data"), sig, "c"); err != nil {
		t.Errorf("Check: %v", err)
	}
	if _, err := (SecretKey{}).Sign([]byte("data"), "c"); err == nil {
		t.Error("the zero SecretKey signed")
	}
}

// FuzzParseSecretKey: no input panics, and a key it parses signs what its
// public half checks out.
func FuzzParseSecretKey(f *testing.F) {
	f.Add([]byte(secretFixture))
	f.Add([]byte("untrusted comment: x\nRWQ=\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		k, err := ParseSecretKey(data)
		if err != nil {
			return
		}
		sig, err := k.Sign([]byte("m"), "c")
		if err != nil {
			t.Fatal(err)
		}
		if err := k.Public().Check([]byte("m"), sig, "c"); err != nil {
			t.Errorf("a parsed key's signature: %v", err)
		}
	})
}
