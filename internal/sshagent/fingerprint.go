package sshagent

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"

	"github.com/devvmhq/devvm/internal/redact"
)

// Why devvm has no fingerprint for a private key. Neither says anything
// of what the file holds.
var (
	// errEncrypted is a PEM key with a passphrase: its public half is
	// encrypted too.
	errEncrypted = errors.New("the key is encrypted, its public half too")
	errNotKey    = errors.New("no private key of a kind that OpenSSH loads")
)

const (
	opensshType  = "OPENSSH PRIVATE KEY"
	opensshMagic = "openssh-key-v1\x00"
)

// A sshKey is a private key as devvm read it from a key file.
type sshKey struct {
	// fingerprint is as ssh-keygen -l prints it: SHA256:<base64> of the
	// key's public half.
	fingerprint string
	public      string // its public half's line, as ssh-add -L prints one
	locked      bool   // it needs a passphrase
	// file is a key file of devvm's own writing, which holds the key and
	// nothing else.
	file redact.Secret
}

// readKey reads the first private key in file, a key file's contents. It's
// read here because ssh-keygen reads a private key only from a file, and a
// copy of one could outlive devvm. A key in OpenSSH's own format, of any
// type, names its public half before the part a passphrase encrypts, and
// OpenSSH loads one only when its private part names the same one, and the
// agent lists it as this one (asSSHSends). A PEM key's public
// half is read from the private key, unless that's encrypted
// (errEncrypted).
//
// What ssh-add gets is the key's file, never the one that was read, as
// readers of PEM differ: OpenSSL also takes a private key from a block
// that's named EC PARAMETERS, and the first of two Proc-Type headers where
// encoding/pem takes the last. So a file could show devvm one key and give
// ssh-add another.
func readKey(file redact.Secret) (sshKey, error) {
	b, rest := pem.Decode([]byte(file.Reveal())) //nolint:forbidigo // its public half is read from it, in memory
	for b != nil && !strings.HasSuffix(b.Type, "PRIVATE KEY") {
		b, rest = pem.Decode(rest) // such as openssl's EC PARAMETERS
	}
	if b == nil {
		return sshKey{}, errNotKey
	}
	if b.Type == "ENCRYPTED PRIVATE KEY" || strings.Contains(b.Headers["Proc-Type"], "ENCRYPTED") {
		return sshKey{}, errEncrypted
	}
	var blob []byte
	var locked bool
	err := errNotKey
	switch b.Type {
	case opensshType:
		blob, locked, err = opensshPublic(b.Bytes)
	case "RSA PRIVATE KEY":
		blob, err = rsaPublic(b.Bytes)
	case "EC PRIVATE KEY":
		blob, err = ecPublic(b.Bytes, nil)
	case "PRIVATE KEY":
		blob, err = pkcs8Public(b.Bytes)
	}
	if err != nil {
		return sshKey{}, err
	}
	own := pem.EncodeToMemory(&pem.Block{Type: b.Type, Bytes: b.Bytes})
	name, _, _ := wireString(blob)
	return sshKey{
		fingerprint: sum(blob), public: string(name) + " " + base64.StdEncoding.EncodeToString(blob),
		locked: locked, file: redact.NewSecret(string(own)),
	}, nil
}

// unmarshal reads der, one ASN.1 value with nothing after it, into v.
func unmarshal(der []byte, v any) error {
	if rest, err := asn1.Unmarshal(der, v); err != nil || len(rest) != 0 {
		return errNotKey
	}
	return nil
}

// publicFingerprint is the fingerprint of a public key's line, as ssh-add
// -L prints one, or "" when it isn't one, whose type is the key's own.
func publicFingerprint(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return ""
	}
	if name, _, ok := wireString(blob); !ok || string(name) != f[0] {
		return ""
	}
	return sum(blob)
}

// sum is the fingerprint of a public key as SSH sends it.
func sum(blob []byte) string {
	s := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(s[:])
}

// opensshPublic is the public half of a key in OpenSSH's own format, as
// its PROTOCOL.key describes it: the cipher, the key derivation and its
// options, the number of keys, which OpenSSH takes only as one, and the
// public key, before the part that's encrypted when there's a cipher
// (locked).
func opensshPublic(data []byte) (blob []byte, locked bool, err error) {
	rest, ok := bytes.CutPrefix(data, []byte(opensshMagic))
	var head [3][]byte
	for i := range head {
		if ok {
			head[i], rest, ok = wireString(rest)
		}
	}
	if !ok || len(rest) < 4 || binary.BigEndian.Uint32(rest) != 1 {
		return nil, false, errNotKey
	}
	blob, _, ok = wireString(rest[4:])
	if !ok || !asSSHSends(blob) {
		return nil, false, errNotKey
	}
	return blob, string(head[0]) != "none", nil
}

// asSSHSends reports whether blob, a public key a file names, is just as
// OpenSSH writes that key. OpenSSH also reads others, such as an RSA key
// whose numbers have zeros before them, a curve's name with a NUL after it
// or a certificate, and then the agent lists the key with another
// fingerprint than blob's, which devvm wouldn't find to remove it.
// checkLoaded looks for what this doesn't know of.
func asSSHSends(blob []byte) bool {
	// How many strings each type that devvm loads has, its name included:
	// RFC 4253, 5656 and 8709, and OpenSSH's PROTOCOL.u2f.
	count := map[string]int{
		"ssh-rsa": 3, "ssh-ed25519": 2,
		"ecdsa-sha2-nistp256": 3, "ecdsa-sha2-nistp384": 3, "ecdsa-sha2-nistp521": 3,
		"sk-ssh-ed25519@openssh.com": 3, "sk-ecdsa-sha2-nistp256@openssh.com": 4,
	}
	var parts [][]byte
	for len(blob) > 0 {
		p, rest, ok := wireString(blob)
		if !ok {
			return false
		}
		parts, blob = append(parts, p), rest
	}
	if len(parts) == 0 || len(parts) != count[string(parts[0])] {
		return false
	}
	number := func(n []byte) bool { return bytes.Equal(n, mpint(new(big.Int).SetBytes(n))) }
	text := func(s []byte) bool { return !bytes.Contains(s, []byte{0}) }
	switch kind := string(parts[0]); kind {
	case "ssh-rsa":
		return number(parts[1]) && number(parts[2])
	case "ssh-ed25519":
		return true
	case "sk-ssh-ed25519@openssh.com":
		return text(parts[2]) // its application
	case "sk-ecdsa-sha2-nistp256@openssh.com":
		return string(parts[1]) == "nistp256" && text(parts[3])
	default:
		return "ecdsa-sha2-"+string(parts[1]) == kind
	}
}

// pkcs8Public is the public half of a PKCS #8 key, by its algorithm's
// identifier: RFC 8017's rsaEncryption, RFC 5480's id-ecPublicKey or RFC
// 8410's id-Ed25519.
func pkcs8Public(der []byte) ([]byte, error) {
	var outer struct {
		Version   int
		Algorithm pkix.AlgorithmIdentifier
		Key       []byte
	}
	if err := unmarshal(der, &outer); err != nil {
		return nil, err
	}
	switch outer.Algorithm.Algorithm.String() {
	case "1.2.840.113549.1.1.1":
		return rsaPublic(outer.Key)
	case "1.2.840.10045.2.1":
		return ecPublic(outer.Key, outer.Algorithm.Parameters.FullBytes)
	case "1.3.101.112":
		var seed []byte
		if err := unmarshal(outer.Key, &seed); err != nil || len(seed) != ed25519.SeedSize {
			return nil, errNotKey
		}
		return wire([]byte("ssh-ed25519"), ed25519.NewKeyFromSeed(seed)[ed25519.SeedSize:]), nil // RFC 8709
	}
	return nil, errNotKey
}

// rsaPublic is the public half of a PKCS #1 RSA key (RFC 8017), as SSH
// sends it (RFC 4253). It reads the key's first numbers alone, where
// crypto/x509 also computes with the private ones, which a file can make
// as long as it likes.
func rsaPublic(der []byte) ([]byte, error) {
	var k struct {
		Version int
		N, E    *big.Int
	}
	if err := unmarshal(der, &k); err != nil || k.N.Sign() <= 0 || k.E.Sign() <= 0 {
		return nil, errNotKey
	}
	return wire([]byte("ssh-rsa"), mpint(k.E), mpint(k.N)), nil
}

// ecPublic is the public half of a SEC 1 ECDSA key (RFC 5915), as SSH
// sends it (RFC 5656), its point computed from the private number. params
// is its curve in DER, nil when the key itself has it. A key that names
// another curve or another public half itself, which OpenSSH would go by,
// is errNotKey.
func ecPublic(der, params []byte) ([]byte, error) {
	var k struct {
		Version int
		Number  []byte
		Curve   asn1.RawValue  `asn1:"optional,explicit,tag:0"`
		Public  asn1.BitString `asn1:"optional,explicit,tag:1"`
	}
	if err := unmarshal(der, &k); err != nil {
		return nil, err
	}
	if params == nil {
		params = k.Curve.Bytes
	}
	name, curve, size := ecCurve(params)
	if own, _, _ := ecCurve(k.Curve.Bytes); len(k.Curve.Bytes) != 0 && own != name {
		return nil, errNotKey
	}
	number := new(big.Int).SetBytes(k.Number)
	if curve == nil || number.BitLen() > size*8 {
		return nil, errNotKey
	}
	private, err := curve.NewPrivateKey(number.FillBytes(make([]byte, size)))
	if err != nil {
		return nil, errNotKey
	}
	public := private.PublicKey().Bytes()
	if k.Public.BitLength != 0 && !bytes.Equal(k.Public.Bytes, public) {
		return nil, errNotKey
	}
	return wire([]byte("ecdsa-sha2-"+name), []byte(name), public), nil
}

// ecCurve is the curve that params, in DER, names, with SSH's name for it
// and its numbers' size in bytes, or nil for one that SSH has none for.
// They name it or, as macOS's ssh-keygen writes them, spell it out (RFC
// 3279's ECParameters), when its prime tells which it is: the curves that
// OpenSSH takes each have their own.
func ecCurve(params []byte) (name string, c ecdh.Curve, size int) {
	var oid asn1.ObjectIdentifier
	var spelled struct {
		Version int
		Field   struct {
			Type  asn1.ObjectIdentifier
			Prime *big.Int
		}
	}
	if unmarshal(params, &oid) != nil {
		if unmarshal(params, &spelled) != nil {
			return "", nil, 0
		}
	}
	for _, k := range []struct {
		name, oid string
		c         ecdh.Curve
		params    *elliptic.CurveParams
	}{
		{"nistp256", "1.2.840.10045.3.1.7", ecdh.P256(), elliptic.P256().Params()},
		{"nistp384", "1.3.132.0.34", ecdh.P384(), elliptic.P384().Params()},
		{"nistp521", "1.3.132.0.35", ecdh.P521(), elliptic.P521().Params()},
	} {
		if prime := spelled.Field.Prime; oid.String() == k.oid || prime != nil && prime.Cmp(k.params.P) == 0 {
			return k.name, k.c, (k.params.BitSize + 7) / 8
		}
	}
	return "", nil, 0
}

// wire is each part as SSH writes a string, its length first (RFC 4251).
func wire(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p))) //nolint:gosec // a public key's parts, from a file of at most maxKey bytes
		b = append(b, p...)
	}
	return b
}

// wireString is the string that b starts with, as wire writes one, and
// what follows it.
func wireString(b []byte) (s, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := uint64(binary.BigEndian.Uint32(b))
	if b = b[4:]; n > uint64(len(b)) {
		return nil, nil, false
	}
	return b[:n], b[n:], true
}

// mpint is n, above zero, as SSH writes a number: a zero byte goes before
// a first byte that would read as a sign.
func mpint(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) > 0 && b[0]&0x80 != 0 {
		return append([]byte{0}, b...)
	}
	return b
}
