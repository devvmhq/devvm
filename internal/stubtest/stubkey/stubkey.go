// Package stubkey makes the SSH keys the tests add to devvm's own agent:
// real Ed25519 keys in OpenSSH's own format, each made from its name
// alone, so a test and the ssh-add stub agree on a key by its name.
// Nothing real trusts one, as anyone can make it.
package stubkey

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"strings"
)

const (
	keyType = "ssh-ed25519" // as OpenSSH names an Ed25519 key's type
	pemType = "OPENSSH PRIVATE KEY"
	// before is how much of a key file's data comes before its comment,
	// the same for every key here: OpenSSH's PROTOCOL.key gives each part
	// a length of its own first.
	before = len("openssh-key-v1\x00") + 4 + len("none") + 4 + len("none") + 4 + 4 +
		4 + (4 + len(keyType) + 4 + ed25519.PublicKeySize) + // the public key
		4 + 8 + 4 + len(keyType) + 4 + ed25519.PublicKeySize + 4 + ed25519.PrivateKeySize
)

// Private is the file of the private key named name, with no passphrase,
// as ssh-keygen writes one, and name as its comment.
func Private(name string) []byte {
	priv := key(name)
	secret := []byte("testtest") // two check numbers, the same
	secret = append(secret, wire(keyType, string(priv[ed25519.SeedSize:]), string(priv), name)...)
	for pad := byte(1); len(secret)%8 != 0; pad++ {
		secret = append(secret, pad)
	}
	b := append([]byte("openssh-key-v1\x00"), wire("none", "none", "")...)
	b = binary.BigEndian.AppendUint32(b, 1) // one key
	b = append(b, wire(string(blob(name)), string(secret))...)
	return pem.EncodeToMemory(&pem.Block{Type: pemType, Bytes: b})
}

// Public is the public half of the key named name, as its .pub file and
// ssh-add -L have it, without a line's end.
func Public(name string) string {
	return keyType + " " + base64.StdEncoding.EncodeToString(blob(name)) + " " + name
}

// Fingerprint is the key's fingerprint, as ssh-add -l prints it.
func Fingerprint(name string) string {
	sum := sha256.Sum256(blob(name))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Name is the name of the key in data, as Private or Public made it, and
// false for anything else.
func Name(data []byte) (string, bool) {
	text := string(data)
	if f := strings.Fields(text); len(f) == 3 && Public(f[2]) == strings.TrimSpace(text) {
		return f[2], true
	}
	b, _ := pem.Decode(data)
	if b == nil || len(b.Bytes) < before+4 {
		return "", false
	}
	rest := b.Bytes[before:]
	n := int64(binary.BigEndian.Uint32(rest))
	if n > int64(len(rest)-4) {
		return "", false
	}
	name := string(rest[4 : 4+n])
	return name, string(Private(name)) == text
}

// key is the key named name.
func key(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("devvm test key " + name))
	return ed25519.NewKeyFromSeed(seed[:])
}

// blob is the key's public half as SSH sends it.
func blob(name string) []byte { return wire(keyType, string(key(name)[ed25519.SeedSize:])) }

// wire is each part as SSH writes a string, its length first.
func wire(parts ...string) []byte {
	var b []byte
	for _, p := range parts {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p))) //nolint:gosec // a test key's few bytes
		b = append(b, p...)
	}
	return b
}
