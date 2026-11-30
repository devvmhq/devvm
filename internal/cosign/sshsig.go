package cosign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// git's SSH signatures (gitformat-signature(5)): a signed tag's object
// is its payload, then the signature, armored, which ssh-keygen -Y sign
// made over the payload in the namespace git, in OpenSSH's SSHSIG format
// (PROTOCOL.sshsig): "SSHSIG", a version, the signer's public key, the
// namespace, a reserved string, the hash's name and the signature, each
// string with its length first.
const (
	sshsigMagic   = "SSHSIG"
	sshsigBegin   = "-----BEGIN SSH SIGNATURE-----\n"
	sshsigEnd     = "-----END SSH SIGNATURE-----\n"
	sshEd25519    = "ssh-ed25519"
	gitNamespace  = "git"
	maxTagObject  = 64 << 10
	sshsigVersion = 1
)

// A Signer is a tag signer the co-signer trusts: an SSH Ed25519 public
// key from its own config, never from GitHub or the tag's commit.
type Signer struct {
	Key     ed25519.PublicKey
	Comment string
}

// ParseSigner reads a signer's public key as an OpenSSH .pub file has it:
// ssh-ed25519, its base64 key and a comment, which is optional. Only
// Ed25519 keys are taken, which is what devvm's release tags are signed
// with.
func ParseSigner(line string) (Signer, error) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != sshEd25519 {
		return Signer{}, fmt.Errorf("a tag signer isn't an ssh-ed25519 public key: %q", line)
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return Signer{}, fmt.Errorf("a tag signer's key isn't base64: %q", line)
	}
	k, err := ed25519Key(blob)
	if err != nil {
		return Signer{}, fmt.Errorf("a tag signer's key %q: %w", line, err)
	}
	return Signer{Key: k, Comment: strings.Join(f[2:], " ")}, nil
}

// Fingerprint is s's key's fingerprint as ssh-keygen -l prints it,
// SHA256:<base64>.
func (s Signer) Fingerprint() string {
	sum := sha256.Sum256(sshKeyBlob(s.Key))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// AllowedSigners is the signers as git's gpg.ssh.allowedSignersFile
// reads them, for release.sh's own git verify-tag: each under the
// principal devvm-release.
func AllowedSigners(signers []Signer) []byte {
	var b strings.Builder
	for _, s := range signers {
		b.WriteString("devvm-release " + sshEd25519 + " " + base64.StdEncoding.EncodeToString(sshKeyBlob(s.Key)) + "\n")
	}
	return []byte(b.String())
}

// A Tag is what a signed tag object says, once its signature checked out.
type Tag struct {
	Name, Commit string
	Signer       Signer
}

// tagHeader is a tag object's header lines that matter: the object it
// tags, by its SHA-1 or SHA-256, its type and its name.
var tagHeader = regexp.MustCompile(`\Aobject ([0-9a-f]{40}|[0-9a-f]{64})\ntype commit\ntag ([^\n]+)\ntagger [^\n]+\n\n`)

// VerifyTag checks raw, a tag object as git cat-file tag prints it: its
// payload is signed, in git's namespace, by one of signers, and it tags
// a commit under the name want. It returns the commit.
func VerifyTag(raw []byte, signers []Signer, want string) (Tag, error) {
	if len(raw) > maxTagObject {
		return Tag{}, fmt.Errorf("tag %s's object is over %d bytes", want, maxTagObject)
	}
	i := bytes.LastIndex(raw, []byte(sshsigBegin))
	if i < 0 || (i > 0 && raw[i-1] != '\n') || !bytes.HasSuffix(raw, []byte(sshsigEnd)) {
		return Tag{}, fmt.Errorf("tag %s isn't signed with an SSH key", want)
	}
	payload, armored := raw[:i], raw[i+len(sshsigBegin):len(raw)-len(sshsigEnd)]
	sig, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(armored), "\n", ""))
	if err != nil {
		return Tag{}, fmt.Errorf("tag %s's signature isn't base64", want)
	}
	signer, err := verifySSHSig(sig, payload, signers)
	if err != nil {
		return Tag{}, fmt.Errorf("tag %s: %w", want, err)
	}
	m := tagHeader.FindSubmatch(payload)
	if m == nil {
		return Tag{}, fmt.Errorf("tag %s's object isn't a tag of a commit", want)
	}
	if string(m[2]) != want {
		return Tag{}, fmt.Errorf("the tag %s's object names the tag %q", want, m[2])
	}
	return Tag{Name: want, Commit: string(m[1]), Signer: signer}, nil
}

// verifySSHSig checks sig, an SSHSIG blob, over payload in git's
// namespace, by one of signers, which it returns.
func verifySSHSig(sig, payload []byte, signers []Signer) (Signer, error) {
	r := sshReader{b: sig}
	magic := r.next(len(sshsigMagic))
	version := r.uint32()
	pub, namespace, reserved, hashName, sigBlob := r.str(), r.str(), r.str(), r.str(), r.str()
	if r.bad || len(r.b) != 0 || string(magic) != sshsigMagic || version != sshsigVersion {
		return Signer{}, errors.New("its signature isn't an SSH signature")
	}
	if string(namespace) != gitNamespace {
		return Signer{}, fmt.Errorf("its signature is for %q, not git", namespace)
	}
	k, err := ed25519Key(pub)
	if err != nil {
		return Signer{}, fmt.Errorf("its signer's key: %w", err)
	}
	var signer *Signer
	for i := range signers {
		if bytes.Equal(signers[i].Key, k) {
			signer = &signers[i]
		}
	}
	if signer == nil {
		return Signer{}, fmt.Errorf("signed by %s, which isn't a tag signer in the co-signer's config", Signer{Key: k}.Fingerprint())
	}
	var digest []byte
	switch string(hashName) {
	case "sha512":
		s := sha512.Sum512(payload)
		digest = s[:]
	case "sha256":
		s := sha256.Sum256(payload)
		digest = s[:]
	default:
		return Signer{}, fmt.Errorf("its signature hashes with %q", hashName)
	}
	sr := sshReader{b: sigBlob}
	alg, raw := sr.str(), sr.str()
	if sr.bad || len(sr.b) != 0 || string(alg) != sshEd25519 || len(raw) != ed25519.SignatureSize {
		return Signer{}, errors.New("its signature isn't an Ed25519 signature")
	}
	signed := append([]byte(sshsigMagic), sshString(namespace)...)
	signed = append(signed, sshString(reserved)...)
	signed = append(signed, sshString(hashName)...)
	signed = append(signed, sshString(digest)...)
	if !ed25519.Verify(k, signed, raw) {
		return Signer{}, errors.New("its signature doesn't verify")
	}
	return *signer, nil
}

// ed25519Key reads an SSH public key blob: ssh-ed25519, then the key.
func ed25519Key(blob []byte) (ed25519.PublicKey, error) {
	r := sshReader{b: blob}
	alg, k := r.str(), r.str()
	if r.bad || len(r.b) != 0 || string(alg) != sshEd25519 || len(k) != ed25519.PublicKeySize {
		return nil, errors.New("not an ssh-ed25519 key")
	}
	return ed25519.PublicKey(bytes.Clone(k)), nil
}

// sshKeyBlob is k as an SSH public key blob.
func sshKeyBlob(k ed25519.PublicKey) []byte {
	return append(sshString([]byte(sshEd25519)), sshString(k)...)
}

// sshString is b as an SSH string: its length, then b.
func sshString(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) //nolint:gosec // a tag object is capped at 64 KiB
}

// An sshReader reads SSH's wire format; bad is set once a read runs past
// the end, and every read after it returns nothing.
type sshReader struct {
	b   []byte
	bad bool
}

func (r *sshReader) next(n int) []byte {
	if r.bad || n < 0 || n > len(r.b) {
		r.bad = true
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *sshReader) uint32() uint32 {
	b := r.next(4)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint32(b)
}

func (r *sshReader) str() []byte {
	n := r.uint32()
	if uint64(n) > uint64(len(r.b)) {
		r.bad = true
		return nil
	}
	return r.next(int(n))
}
