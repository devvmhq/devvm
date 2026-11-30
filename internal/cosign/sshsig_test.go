package cosign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"strings"
	"testing"
)

// A tag that git signed with a throwaway SSH key (git tag -s with
// gpg.format ssh, then git cat-file tag), whose secret half was deleted at
// once, and its public key and fingerprint as ssh-keygen -l printed it.
const (
	realTag = "object d01ab5251e08934b9d42ad68525b7e256caa9b86\n" +
		"type commit\n" +
		"tag v9.9.9\n" +
		"tagger t <t@t> 1796022525 -0700\n" +
		"\n" +
		"devvm 9.9.9\n" +
		"-----BEGIN SSH SIGNATURE-----\n" +
		"U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTkAAAAg2QhaUjkDWbQXtMkt1oPpNqMoJA\n" +
		"D5W4xlILk59b74zE0AAAADZ2l0AAAAAAAAAAZzaGE1MTIAAABTAAAAC3NzaC1lZDI1NTE5\n" +
		"AAAAQNwhN4erxoxMcRFv3KxlzLOwBqkRX2bYhO8PAkpMpnGxRv1pw07ruITmOme/Q6g+ya\n" +
		"ggeUd/sHx0DuHi8HAvVgY=\n" +
		"-----END SSH SIGNATURE-----\n"
	realTagPub         = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINkIWlI5A1m0F7TJLdaD6TajKCQA+VuMZSC5OfW++MxN throwaway"
	realTagFingerprint = "SHA256:2SO6VSsk4sBUYKXxIq3cUS6asJHlf5pf/G094rAJI+o"
)

// A tagKey signs tags as ssh-keygen -Y sign does, for the tests.
type tagKey struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newTagKey(t testing.TB) tagKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return tagKey{pub, priv}
}

func (k tagKey) signer() Signer { return Signer{Key: k.pub} }

// line is k's public key as an OpenSSH .pub file's line.
func (k tagKey) line() string {
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(sshKeyBlob(k.pub)) + " test"
}

// sign is payload with k's SSH signature in namespace ns, armored, as git
// stores a signed tag.
func (k tagKey) sign(payload, ns string) []byte {
	h := sha512.Sum512([]byte(payload))
	signed := append([]byte(sshsigMagic), sshString([]byte(ns))...)
	signed = append(signed, sshString(nil)...)
	signed = append(signed, sshString([]byte("sha512"))...)
	signed = append(signed, sshString(h[:])...)
	sigBlob := append(sshString([]byte(sshEd25519)), sshString(ed25519.Sign(k.priv, signed))...)
	blob := append([]byte(sshsigMagic), 0, 0, 0, 1)
	for _, s := range [][]byte{sshKeyBlob(k.pub), []byte(ns), nil, []byte("sha512"), sigBlob} {
		blob = append(blob, sshString(s)...)
	}
	b64 := base64.StdEncoding.EncodeToString(blob)
	var armored strings.Builder
	for len(b64) > 70 {
		armored.WriteString(b64[:70] + "\n")
		b64 = b64[70:]
	}
	armored.WriteString(b64 + "\n")
	return []byte(payload + sshsigBegin + armored.String() + sshsigEnd)
}

// tagPayload is a tag object's payload for name, at commit.
func tagPayload(name, commit string) string {
	return "object " + commit + "\ntype commit\ntag " + name + "\ntagger t <t@t> 1 +0000\n\nrelease\n"
}

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// git's own signed tag checks out with its signer's key, read from the
// .pub line, whose fingerprint is ssh-keygen's.
func TestVerifyRealTag(t *testing.T) {
	s, err := ParseSigner(realTagPub)
	if err != nil {
		t.Fatal(err)
	}
	if s.Fingerprint() != realTagFingerprint || s.Comment != "throwaway" {
		t.Errorf("signer %s %q, want %s", s.Fingerprint(), s.Comment, realTagFingerprint)
	}
	tag, err := VerifyTag([]byte(realTag), []Signer{s}, "v9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	if tag.Commit != "d01ab5251e08934b9d42ad68525b7e256caa9b86" || tag.Signer.Fingerprint() != realTagFingerprint {
		t.Errorf("tag %+v", tag)
	}
	if _, err := VerifyTag([]byte(realTag), []Signer{s}, "v9.9.8"); err == nil {
		t.Error("v9.9.9's object checked out as v9.9.8")
	}
}

// A tag checks out only when a pinned signer signed it, in git's
// namespace, over exactly its payload, naming the tag asked for.
func TestVerifyTag(t *testing.T) {
	pinned, other := newTagKey(t), newTagKey(t)
	good := pinned.sign(tagPayload("v1.2.3", testCommit), "git")
	for name, tc := range map[string]struct {
		raw []byte
		ok  bool
	}{
		"pinned":             {good, true},
		"an unpinned signer": {other.sign(tagPayload("v1.2.3", testCommit), "git"), false},
		"another namespace":  {pinned.sign(tagPayload("v1.2.3", testCommit), "file"), false},
		"another tag's name": {pinned.sign(tagPayload("v1.2.4", testCommit), "git"), false},
		"a changed payload":  {bytes.Replace(good, []byte("0123"), []byte("4567"), 1), false},
		"unsigned":           {[]byte(tagPayload("v1.2.3", testCommit)), false},
		"a tree, not a commit": {
			pinned.sign(strings.Replace(tagPayload("v1.2.3", testCommit), "type commit", "type tree", 1), "git"),
			false,
		},
		"two signatures":       {append(bytes.Clone(good), good[len(tagPayload("v1.2.3", testCommit)):]...), false},
		"a broken armor":       {bytes.Replace(good, []byte("U1NI"), []byte("!!!!"), 1), false},
		"a truncated blob":     {bytes.Replace(good, []byte("U1NIU0lH"), []byte("U1NIU0lI"), 1), false},
		"signature mid-line":   {bytes.Replace(good, []byte("release\n-----BEGIN"), []byte("release-----BEGIN"), 1), false},
		"a GPG signature":      {[]byte(tagPayload("v1.2.3", testCommit) + "-----BEGIN PGP SIGNATURE-----\nx\n-----END PGP SIGNATURE-----\n"), false},
		"past the size cap":    {append(bytes.Repeat([]byte("x"), maxTagObject), good...), false},
		"no tagger, empty tag": {pinned.sign("object "+testCommit+"\ntype commit\ntag v1.2.3\n\n", "git"), false},
	} {
		tag, err := VerifyTag(tc.raw, []Signer{pinned.signer()}, "v1.2.3")
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
		if err == nil && tag.Commit != testCommit {
			t.Errorf("%s: commit %s", name, tag.Commit)
		}
	}
}

// ParseSigner takes an Ed25519 .pub line, and refuses any other key type
// or a key that isn't one; AllowedSigners writes git's allowed signers
// lines for them.
func TestParseSigner(t *testing.T) {
	k := newTagKey(t)
	s, err := ParseSigner(k.line())
	if err != nil || !bytes.Equal(s.Key, k.pub) {
		t.Fatalf("ParseSigner: %v", err)
	}
	for _, bad := range []string{
		"", "ssh-ed25519", "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQ", "ssh-ed25519 !!!",
		"ssh-ed25519 " + base64.StdEncoding.EncodeToString(append(sshKeyBlob(k.pub), 0)),
		"ssh-ed25519 " + base64.StdEncoding.EncodeToString(sshString([]byte(sshEd25519))),
	} {
		if _, err := ParseSigner(bad); err == nil {
			t.Errorf("ParseSigner(%q): no error", bad)
		}
	}
	want := "devvm-release " + strings.Fields(k.line())[0] + " " + strings.Fields(k.line())[1] + "\n"
	if got := string(AllowedSigners([]Signer{s})); got != want {
		t.Errorf("AllowedSigners: %q, want %q", got, want)
	}
}

// FuzzVerifyTag: no tag object panics, and none checks out unless the
// pinned key signed its payload.
func FuzzVerifyTag(f *testing.F) {
	k := newTagKey(f)
	signed := k.sign(tagPayload("v1.2.3", testCommit), "git")
	f.Add(signed)
	f.Add([]byte(realTag))
	f.Add([]byte(sshsigBegin + "U1NIU0lH\n" + sshsigEnd))
	f.Fuzz(func(t *testing.T, raw []byte) {
		tag, err := VerifyTag(raw, []Signer{k.signer()}, "v1.2.3")
		if err != nil {
			return
		}
		payload := raw[:bytes.LastIndex(raw, []byte(sshsigBegin))]
		if string(payload) != tagPayload("v1.2.3", testCommit) || tag.Commit != testCommit {
			t.Fatalf("checked out a tag the key didn't sign: %q", raw)
		}
	})
}
