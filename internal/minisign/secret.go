package minisign

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// minisign's secret key file (https://jedisct1.github.io/minisign/): an
// untrusted comment line, then base64 of the signature algorithm ("Ed"),
// the KDF ("Sc" for scrypt, two zero bytes for none), the checksum's
// algorithm ("B2"), the KDF's salt and limits, the key ID, the Ed25519
// secret key (its seed, then its public key) and a BLAKE2b-256 checksum
// of the algorithm, the key ID and the secret key. A key made with no
// password (minisign -G -W) is stored as it is, and minisign leaves its
// checksum zero: its generate() zeroes the whole key, then computes the
// checksum only in encrypt_key, which -W skips (minisign.c, 0.12 and
// master), so a key whose checksum isn't zero is checked.
const (
	secretKeyIDAt = 2 + 2 + 2 + 32 + 8 + 8
	secretKeyAt   = secretKeyIDAt + keyIDLen
	secretSumAt   = secretKeyAt + ed25519.PrivateKeySize
	secretLen     = secretSumAt + blake2b.Size256
)

// errSecret is a secret key that isn't an unencrypted minisign key.
var errSecret = errors.New("not a minisign secret key")

// A SecretKey is a minisign secret key that a machine signs with
// unattended, such as the co-signer's: one made with no password
// (minisign -G -W), as nobody is there to type one. The zero SecretKey
// signs nothing.
type SecretKey struct {
	id  [keyIDLen]byte
	key ed25519.PrivateKey
}

// ParseSecretKey reads a minisign secret key file, or its base64 line
// alone. An encrypted key is refused, as is one whose checksum, when
// minisign wrote one, is wrong, or whose public half isn't its seed's.
func ParseSecretKey(data []byte) (SecretKey, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	line := lines[0]
	if len(lines) == 2 && strings.HasPrefix(lines[0], untrustedPrefix) {
		line = lines[1]
	} else if len(lines) != 1 {
		return SecretKey{}, errSecret
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
	if err != nil || len(raw) != secretLen || string(raw[:2]) != keyAlg || string(raw[4:6]) != "B2" {
		return SecretKey{}, errSecret
	}
	if string(raw[2:4]) != "\x00\x00" {
		return SecretKey{}, fmt.Errorf("%w: it's encrypted, so it needs a password; make it with minisign -G -W", errSecret)
	}
	if sum := raw[secretSumAt:]; !bytes.Equal(sum, make([]byte, blake2b.Size256)) && !bytes.Equal(sum, secretSum(raw)) {
		return SecretKey{}, fmt.Errorf("%w: its checksum is wrong", errSecret)
	}
	k := SecretKey{key: ed25519.PrivateKey(bytes.Clone(raw[secretKeyAt:secretSumAt]))}
	copy(k.id[:], raw[secretKeyIDAt:secretKeyAt])
	if derived := ed25519.NewKeyFromSeed(k.key.Seed()); !bytes.Equal(derived[ed25519.SeedSize:], k.key[ed25519.SeedSize:]) {
		return SecretKey{}, fmt.Errorf("%w: its public half isn't its secret half's", errSecret)
	}
	return k, nil
}

// secretSum is the checksum minisign gives raw's key: BLAKE2b-256 of its
// algorithm, its key ID and its secret key.
func secretSum(raw []byte) []byte {
	sum := blake2b.Sum256(append(bytes.Clone(raw[:2]), raw[secretKeyIDAt:secretSumAt]...))
	return sum[:]
}

// Public is k's public key, as ParsePublicKey reads its file.
func (k SecretKey) Public() PublicKey {
	p := PublicKey{ID: k.id}
	if len(k.key) == ed25519.PrivateKeySize {
		p.Key = ed25519.PublicKey(bytes.Clone(k.key[ed25519.SeedSize:]))
	}
	return p
}

// Sign returns data's minisign signature file, as minisign -S -t trusted
// writes it: prehashed (ED), with trusted as its trusted comment, which
// its global signature covers. A comment of more than one line, or with a
// NUL, is refused, as no minisign could have signed it.
func (k SecretKey) Sign(data []byte, trusted string) ([]byte, error) {
	if len(k.key) != ed25519.PrivateKeySize {
		return nil, errors.New("no secret key to sign with")
	}
	if strings.ContainsAny(trusted, "\r\n\x00") {
		return nil, fmt.Errorf("a trusted comment of more than one line: %q", trusted)
	}
	sum := blake2b.Sum512(data)
	sig := ed25519.Sign(k.key, sum[:])
	global := ed25519.Sign(k.key, append(bytes.Clone(sig), trusted...))
	line := append(append([]byte(prehashedAlg), k.id[:]...), sig...)
	return []byte(untrustedPrefix + "signature from minisign secret key\n" +
		base64.StdEncoding.EncodeToString(line) + "\n" +
		trustedPrefix + trusted + "\n" +
		base64.StdEncoding.EncodeToString(global) + "\n"), nil
}
