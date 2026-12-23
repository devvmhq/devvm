package sshagent

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/stubtest/stubkey"
)

// keygen runs OpenSSH's own ssh-keygen, and skips the test without one.
func keygen(t *testing.T, args ...string) string {
	t.Helper()
	path, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen isn't installed")
	}
	out, err := exec.CommandContext(t.Context(), path, args...).CombinedOutput() //nolint:gosec // the test's own keys
	if err != nil {
		t.Fatalf("ssh-keygen %q: %v\n%s", args, err, out)
	}
	return string(out)
}

// keygenSays is a key file's fingerprint as ssh-keygen -l prints it.
func keygenSays(t *testing.T, path string) string {
	t.Helper()
	f := strings.Fields(keygen(t, "-lf", path))
	if len(f) < 2 {
		t.Fatalf("ssh-keygen -lf %s: %q", path, f)
	}
	return f[1]
}

// fingerprint is the fingerprint of the key in a key file's text.
func fingerprint(text string) (string, error) {
	key, err := readKey(redact.NewSecret(text))
	return key.fingerprint, err
}

// opensshOpens is the fingerprint of the key that OpenSSH itself, reading
// as ssh-add does, opens in what devvm gives ssh-add.
func opensshOpens(t *testing.T, key sshKey, passphrase string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "own")
	if err := os.WriteFile(file, []byte(key.file.Reveal()), 0o600); err != nil {
		t.Fatal(err)
	}
	return publicFingerprint(keygen(t, "-y", "-P", passphrase, "-f", file))
}

// Every type and format of key that ssh-keygen makes has the fingerprint
// ssh-keygen gives its public half, but a PEM key with a passphrase, which
// has none without it.
func TestFingerprint(t *testing.T) {
	types := map[string][]string{
		"ed25519": {"-t", "ed25519"}, "rsa": {"-t", "rsa", "-b", "2048"},
		"p256": {"-t", "ecdsa", "-b", "256"}, "p384": {"-t", "ecdsa", "-b", "384"}, "p521": {"-t", "ecdsa", "-b", "521"},
	}
	for name, kind := range types {
		for _, format := range []string{"RFC4716", "PEM", "PKCS8"} {
			if name == "ed25519" && format != "RFC4716" {
				continue // ssh-keygen writes these only in OpenSSH's format
			}
			for _, passphrase := range []string{"", "secret"} {
				t.Run(name+" "+format+" "+passphrase, func(t *testing.T) {
					file := filepath.Join(t.TempDir(), "key")
					keygen(t, append(kind, "-q", "-m", format, "-N", passphrase, "-f", file)...)
					data, err := os.ReadFile(file) //nolint:gosec // the test's own key
					if err != nil {
						t.Fatal(err)
					}
					key, err := readKey(redact.NewSecret(string(data)))
					got := key.fingerprint
					if format != "RFC4716" && passphrase != "" {
						if !errors.Is(err, errEncrypted) || got != "" {
							t.Errorf("= %q, %v, want errEncrypted", got, err)
						}
						return
					}
					if want := keygenSays(t, file+".pub"); err != nil || got != want || key.locked != (passphrase != "") {
						t.Errorf("= %q, locked %v, %v, want %q", got, key.locked, err, want)
					}
					if opened := opensshOpens(t, key, passphrase); opened != got {
						t.Errorf("OpenSSH opens %q in devvm's own file, want %q", opened, got)
					}
					pub, err := os.ReadFile(file + ".pub") //nolint:gosec // the test's own key
					if err != nil {
						t.Fatal(err)
					}
					if p := publicFingerprint(string(pub)); p != got {
						t.Errorf("its public half: %q, want %q", p, got)
					}
				})
			}
		}
	}
}

// anEd25519 is an Ed25519 key's public half.
func anEd25519() []byte { return wire([]byte("ssh-ed25519"), bytes.Repeat([]byte{7}, 32)) }

// opensshFile is a key file in OpenSSH's format with n keys, public half
// pub and an encrypted part nobody can read.
func opensshFile(n uint32, pub []byte) string {
	b := append([]byte(opensshMagic), wire([]byte("aes256-ctr"), []byte("bcrypt"), wire([]byte("0123456789abcdef")))...)
	b = binary.BigEndian.AppendUint32(b, n)
	b = append(b, wire(pub, bytes.Repeat([]byte("x"), 256))...)
	return string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: b}))
}

// A key on a security key, whose file ssh-keygen makes only with one
// there, has its public half where every key in OpenSSH's format does:
// ssh-keygen -l reads the same fingerprint from the file.
func TestFingerprintSecurityKey(t *testing.T) {
	point := append([]byte{4}, make([]byte, 64)...)
	copy(point[1:], []byte{ // P-256's base point, which is on the curve
		0x6b, 0x17, 0xd1, 0xf2, 0xe1, 0x2c, 0x42, 0x47, 0xf8, 0xbc, 0xe6, 0xe5, 0x63, 0xa4, 0x40, 0xf2, 0x77, 0x03, 0x7d, 0x81, 0x2d, 0xeb, 0x33, 0xa0, 0xf4, 0xa1, 0x39, 0x45, 0xd8, 0x98, 0xc2, 0x96,
		0x4f, 0xe3, 0x42, 0xe2, 0xfe, 0x1a, 0x7f, 0x9b, 0x8e, 0xe7, 0xeb, 0x4a, 0x7c, 0x0f, 0x9e, 0x16, 0x2b, 0xce, 0x33, 0x57, 0x6b, 0x31, 0x5e, 0xce, 0xcb, 0xb6, 0x40, 0x68, 0x37, 0xbf, 0x51, 0xf5,
	})
	for name, pub := range map[string][]byte{
		"ed25519-sk": wire([]byte("sk-ssh-ed25519@openssh.com"), bytes.Repeat([]byte{7}, 32), []byte("ssh:")),
		"ecdsa-sk":   wire([]byte("sk-ecdsa-sha2-nistp256@openssh.com"), []byte("nistp256"), point, []byte("ssh:")),
	} {
		file := filepath.Join(t.TempDir(), "key")
		text := opensshFile(1, pub)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := fingerprint(text); err != nil || got != keygenSays(t, file) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, keygenSays(t, file))
		}
	}
}

// An Ed25519 key in PKCS #8, as openssl writes one, has the fingerprint
// ssh-keygen gives its public half.
func TestFingerprintEd25519PKCS8(t *testing.T) {
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "key.pub")
	line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(wire([]byte("ssh-ed25519"), pub)) + "\n"
	if err := os.WriteFile(file, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	text := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if got, err := fingerprint(string(text)); err != nil || got != keygenSays(t, file) {
		t.Errorf("= %q, %v, want %q", got, err, keygenSays(t, file))
	}
}

// An ECDSA key's curve is read by its name and, on any host, as macOS's
// ssh-keygen spells it out; another curve is refused.
func TestFingerprintCurveSpelledOut(t *testing.T) {
	type field struct {
		Type  asn1.ObjectIdentifier
		Prime *big.Int
	}
	type spelled struct {
		Version int
		Field   field
	}
	for _, c := range []elliptic.Curve{elliptic.P256(), elliptic.P384(), elliptic.P521()} {
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		want, err := ecPublic(der, nil)
		if err != nil {
			t.Fatal(err)
		}
		for prime, ok := range map[*big.Int]bool{c.Params().P: true, big.NewInt(23): false} {
			params, err := asn1.Marshal(spelled{1, field{asn1.ObjectIdentifier{1, 2, 840, 10045, 1, 1}, prime}})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := ecPublic(der, params); ok != bytes.Equal(got, want) || ok != (err == nil) {
				t.Errorf("%s, prime %v: %x, %v", c.Params().Name, prime, got, err)
			}
		}
	}
}

// An ECDSA key that names another public half or curve than its own, which
// OpenSSH would go by, isn't read.
func TestFingerprintECMismatch(t *testing.T) {
	type sec1 struct {
		Version int
		Number  []byte
		Curve   asn1.ObjectIdentifier `asn1:"optional,explicit,tag:0"`
		Public  asn1.BitString        `asn1:"optional,explicit,tag:1"`
	}
	p256, p384 := asn1.ObjectIdentifier{1, 2, 840, 10045, 3, 1, 7}, asn1.ObjectIdentifier{1, 3, 132, 0, 34}
	var points, numbers [2][]byte
	for i := range points {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		points[i], numbers[i] = k.PublicKey().Bytes(), k.Bytes()
	}
	outer, err := asn1.Marshal(p256)
	if err != nil {
		t.Fatal(err)
	}
	bits := func(b []byte) asn1.BitString { return asn1.BitString{Bytes: b, BitLength: len(b) * 8} }
	for name, c := range map[string]struct {
		key    sec1
		params []byte
		ok     bool
	}{
		"its own":                 {sec1{1, numbers[0], p256, bits(points[0])}, nil, true},
		"no public half":          {sec1{1, numbers[0], p256, asn1.BitString{}}, nil, true},
		"its curve twice":         {sec1{1, numbers[0], p256, bits(points[0])}, outer, true},
		"its curve outside":       {sec1{1, numbers[0], nil, bits(points[0])}, outer, true},
		"another's public half":   {sec1{1, numbers[0], p256, bits(points[1])}, nil, false},
		"another curve inside it": {sec1{1, numbers[0], p384, asn1.BitString{}}, outer, false},
	} {
		der, err := asn1.Marshal(c.key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ecPublic(der, c.params); (err == nil) != c.ok {
			t.Errorf("%s: %v, want it read: %v", name, err, c.ok)
		}
	}
}

// A file with no private key that devvm reads has no fingerprint, and the
// error says nothing of what it holds.
func TestFingerprintRefused(t *testing.T) {
	good := string(stubkey.Private("a"))
	for name, text := range map[string]string{
		"nothing":              "",
		"not a key":            "secret words\n",
		"a public key":         stubkey.Public("a") + "\n",
		"two keys in one":      opensshFile(2, anEd25519()),
		"no public half":       opensshFile(1, nil),
		"bytes after it":       opensshFile(1, append(anEd25519(), 0)),
		"a part too many":      opensshFile(1, append(anEd25519(), wire(nil)...)),
		"another type":         opensshFile(1, wire([]byte("ssh-dss"), []byte("p"))),
		"a NUL in a curve":     opensshFile(1, wire([]byte("ecdsa-sha2-nistp384"), []byte("nistp384\x00"), []byte{4})),
		"another curve":        opensshFile(1, wire([]byte("ecdsa-sha2-nistp384"), []byte("nistp521"), []byte{4})),
		"a NUL in sk's curve":  opensshFile(1, wire([]byte("sk-ecdsa-sha2-nistp256@openssh.com"), []byte("nistp256\x00"), []byte{4}, []byte("ssh:"))),
		"a NUL in sk's name":   opensshFile(1, wire([]byte("sk-ecdsa-sha2-nistp256@openssh.com"), []byte("nistp256"), []byte{4}, []byte("ssh:\x00"))),
		"a NUL in ed25519-sk":  opensshFile(1, wire([]byte("sk-ssh-ed25519@openssh.com"), make([]byte, 32), []byte("ssh:\x00"))),
		"cut short":            good[:60] + "\n-----END OPENSSH PRIVATE KEY-----\n",
		"no END":               good[:len(good)/2],
		"another format in it": strings.ReplaceAll(good, "OPENSSH PRIVATE", "RSA PRIVATE"),
		"no such type":         strings.ReplaceAll(good, "OPENSSH PRIVATE", "SECRET PRIVATE"),
	} {
		fp, err := fingerprint(text)
		if !errors.Is(err, errNotKey) || fp != "" {
			t.Errorf("%s: %q, %v, want errNotKey", name, fp, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret words") {
			t.Errorf("%s: its error quotes the file: %v", name, err)
		}
	}
}

// forgedKey is a key file whose one block encoding/pem reads as an RSA key
// with n and e, a public half anyone can copy, and OpenSSL as hidden, an
// encrypted key: encoding/pem ends the headers where they stop and keeps
// the last Proc-Type, OpenSSL ends them at the empty line and keeps the
// first.
func forgedKey(t testing.TB, hidden string) (text, shown string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := asn1.Marshal(struct{ Version, N, E *big.Int }{new(big.Int), k.N, big.NewInt(int64(k.E))})
	if err != nil {
		t.Fatal(err)
	}
	return "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00112233445566778899AABBCCDDEEFF\nProc-Type: x\n" +
			base64.StdEncoding.EncodeToString(der) + "\n\n" + hidden + "\n-----END RSA PRIVATE KEY-----\n",
		sum(wire([]byte("ssh-rsa"), mpint(big.NewInt(int64(k.E))), mpint(k.N)))
}

// onlyKey checks that what devvm gives ssh-add for key is one block, with
// no header and nothing around it.
func onlyKey(t *testing.T, name string, key sshKey) {
	t.Helper()
	text := key.file.Reveal()
	b, rest := pem.Decode([]byte(text))
	if b == nil || len(b.Headers) != 0 || len(rest) != 0 || !strings.HasPrefix(text, "-----BEGIN "+b.Type+"-----\n") || strings.Count(text, "-----BEGIN") != 1 {
		t.Errorf("%s: ssh-add gets more than the key", name)
	}
}

// Whatever a file holds beside the key that devvm reads, OpenSSH opens that
// key in what ssh-add gets: another private key, in a block of any name,
// never reaches it.
func TestReadKeyAlone(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := x509.MarshalECPrivateKey(other)
	if err != nil {
		t.Fatal(err)
	}
	block := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	crlf := func(text string) string { return strings.ReplaceAll(text, "\n", "\r\n") }
	inRSA := block("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(k))
	begin, body, _ := strings.Cut(inRSA, "\n")
	for form, good := range map[string]string{"PEM": inRSA, "OpenSSH": string(stubkey.Private("a"))} {
		want, err := fingerprint(good)
		if err != nil {
			t.Fatalf("%s, the key itself: %v", form, err)
		}
		texts := map[string]string{
			"CRLF":         crlf(good),
			"text around":  "a note\n" + good + "a note\n",
			"a second key": good + string(stubkey.Private("b")),
		}
		for _, kind := range []string{"EC PARAMETERS", "RSA PUBLIC KEY", "PUBLIC KEY", "CERTIFICATE"} {
			texts[kind+" before"] = block(kind, hidden) + good
			texts[kind+" after"] = crlf(good) + block(kind, hidden)
		}
		if form == "PEM" {
			texts["a header"] = begin + "\nComment: x\n\n" + body
		}
		for name, text := range texts {
			name = form + ", " + name
			key, err := readKey(redact.NewSecret(text))
			if err != nil || key.fingerprint != want {
				t.Errorf("%s: %q, %v, want %q", name, key.fingerprint, err, want)
				continue
			}
			onlyKey(t, name, key)
			if got := opensshOpens(t, key, ""); got != want {
				t.Errorf("%s: OpenSSH opens %q, want %q", name, got, want)
			}
		}
	}
	if _, err := fingerprint(block("RSA PRIVATE KEY", append(x509.MarshalPKCS1PrivateKey(k), 0x30, 0))); !errors.Is(err, errNotKey) {
		t.Errorf("bytes after the key's value: %v, want errNotKey", err)
	}
}

// Of two Proc-Type headers, ssh-add gets neither, so it never decrypts what
// the first one is for. An encrypted key hidden after the one that devvm
// reads is bytes after its value, which are refused.
func TestReadKeyTwoHeaders(t *testing.T) {
	forged, _ := forgedKey(t, "AAAA")
	if got, err := fingerprint(forged); !errors.Is(err, errNotKey) || got != "" {
		t.Errorf("another key hidden in it: %q, %v, want errNotKey", got, err)
	}
	forged, shown := forgedKey(t, "")
	key, err := readKey(redact.NewSecret(forged))
	if err != nil || key.fingerprint != shown {
		t.Fatalf("%q, %v, want %q", key.fingerprint, err, shown)
	}
	onlyKey(t, "two headers", key)
}

// load gives ssh-add the key it checked, not the file's own text, and a
// file with no key in it is refused with a message of its own.
func TestLoadKeyAlone(t *testing.T) {
	a, f, _, tmp, _ := testAgent(t)
	f.up = true
	var got redact.Secret
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		if !key.Empty() {
			got = key
		}
		return f.run(ctx, key, argv...)
	}
	good, file := string(stubkey.Private("a")), filepath.Join(tmp, "forged")
	putFile(t, file, []byte(strings.ReplaceAll(good, "\n", "\r\n")+"-----BEGIN EC PARAMETERS-----\nAAAA\n-----END EC PARAMETERS-----\n"))
	fp, err := a.load(t.Context(), AddedKey{File: file, Fingerprint: stubkey.Fingerprint("a")})
	if err != nil || fp != stubkey.Fingerprint("a") {
		t.Fatalf("%q, %v", fp, err)
	}
	onlyKey(t, "load", sshKey{file: got})
	putFile(t, file, []byte("secret words\n"))
	if _, err := a.load(t.Context(), AddedKey{File: file}); msg.NamesOf(err) != "agent_key_unread key="+file {
		t.Errorf("not a key: %s", msg.NamesOf(err))
	}
}

// opensshAgent is devvm's agent as OpenSSH's own ssh-agent and ssh-add,
// with none of its keys, and a folder for the test's.
func opensshAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	a, _, _, tmp, _ := testAgent(t)
	short, err := os.MkdirTemp("/tmp", "dva.") // a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	sock := filepath.Join(short, "s")
	startAgent(t, sock)
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		return run(ctx, sock, a.lock, func() io.Writer { return io.Discard }, key, argv...)
	}
	return a, tmp
}

// opensshKey is an Ed25519 or RSA key file in OpenSSH's format with no
// passphrase, which names its public half as pub.
func opensshKey(pub, private []byte, comment string) string {
	secret := append(make([]byte, 8), private...) // two check numbers, the same
	secret = append(secret, wire([]byte(comment))...)
	for i := byte(1); len(secret)%8 != 0; i++ {
		secret = append(secret, i)
	}
	b := append([]byte(opensshMagic), wire([]byte("none"), []byte("none"), nil)...)
	b = binary.BigEndian.AppendUint32(b, 1)
	return string(pem.EncodeToMemory(&pem.Block{Type: opensshType, Bytes: append(b, wire(pub, secret)...)}))
}

// Whatever a key file names its public half or its comment, a key that
// load loads is one that unload finds and removes: a file whose key the
// agent would list as another one isn't read.
func TestUnloadFindsWhatLoadLoaded(t *testing.T) {
	a, tmp := opensshAgent(t)
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ed, certType := []byte("ssh-ed25519"), []byte("ssh-ed25519-cert-v01@openssh.com")
	edPub := wire(ed, pub)
	pubFile, ca := filepath.Join(tmp, "k.pub"), filepath.Join(tmp, "ca")
	putFile(t, pubFile, []byte("ssh-ed25519 "+base64.StdEncoding.EncodeToString(edPub)+"\n"))
	keygen(t, "-q", "-t", "ed25519", "-N", "", "-f", ca)
	keygen(t, "-q", "-s", ca, "-I", "a VM's", "-n", "root", pubFile)
	line, err := os.ReadFile(filepath.Join(tmp, "k-cert.pub")) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	cert, err := base64.StdEncoding.DecodeString(strings.Fields(string(line))[1])
	if err != nil {
		t.Fatal(err)
	}
	n, e, name := mpint(k.N), mpint(big.NewInt(int64(k.E))), []byte("ssh-rsa")
	inRSA := wire(name, n, e, mpint(k.D), mpint(k.Precomputed.Qinv), mpint(k.Primes[0]), mpint(k.Primes[1]))
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asECDH, err := ec.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	ecType, curve, point := []byte("ecdsa-sha2-nistp256"), []byte("nistp256"), asECDH.PublicKey().Bytes()
	inEC := wire(ecType, curve, point, mpint(new(big.Int).SetBytes(asECDH.Bytes())))
	for what, c := range map[string]struct {
		text   string
		loaded bool
	}{
		"an ECDSA key":                {opensshKey(wire(ecType, curve, point), inEC, "c"), true},
		"a NUL after a curve":         {opensshKey(wire(ecType, append(bytes.Clone(curve), 0), point), inEC, "c"), false},
		"an Ed25519 key":              {opensshKey(edPub, wire(ed, pub, private), "c"), true},
		"an RSA key":                  {opensshKey(wire(name, e, n), inRSA, "c"), true},
		"no comment":                  {opensshKey(edPub, wire(ed, pub, private), ""), true},
		"a line break first":          {opensshKey(edPub, wire(ed, pub, private), "\nx"), true},
		"another key's line":          {opensshKey(edPub, wire(ed, pub, private), "x\n"+stubkey.Public("b")), true},
		"zeros before an RSA number":  {opensshKey(wire(name, e, append([]byte{0}, n...)), inRSA, "c"), false},
		"another name for RSA's type": {opensshKey(wire([]byte("rsa-sha2-256"), e, n), inRSA, "c"), false},
		"a certificate":               {opensshKey(cert, wire(certType, cert, pub, private), "c"), false},
	} {
		file := filepath.Join(tmp, "key")
		putFile(t, file, []byte(c.text))
		k := AddedKey{File: file}
		k.Fingerprint, err = a.load(t.Context(), k)
		if c.loaded != (err == nil) || !c.loaded && msg.NamesOf(err) != "agent_key_unread key="+file {
			t.Errorf("%s: loading it: %s", what, msg.NamesOf(err))
		}
		if out, code := a.list(t.Context()); c.loaded != (code == 0) {
			t.Errorf("%s: the agent holds\n%s", what, out)
		}
		if err := unload(t.Context(), a, k); err != nil {
			t.Errorf("%s: removing it: %s", what, msg.NamesOf(err))
		}
		if out, code := a.list(t.Context()); code != 1 {
			t.Fatalf("%s: removed, the agent holds\n%s", what, out)
		}
	}
}

// ssh-add can't list an agent whose keys' comments are too long together,
// and exits as it does for one with no keys. A key that makes it so isn't
// loaded, and one that's there already is never said to be removed.
func TestLoadTooLongToList(t *testing.T) {
	a, tmp := opensshAgent(t)
	var keys []AddedKey
	for i := range 40 {
		pub, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		name := []byte("ssh-ed25519")
		k := AddedKey{File: filepath.Join(tmp, "k"+strconv.Itoa(i))}
		text := opensshKey(wire(name, pub), wire(name, pub, private), strings.Repeat("c", 45000))
		putFile(t, k.File, []byte(text))
		if k.Fingerprint, err = a.load(t.Context(), k); err == nil {
			keys = append(keys, k)
			continue
		}
		if msg.NamesOf(err) != "agent_key_unlisted key="+k.File {
			t.Fatal(msg.NamesOf(err))
		}
		if held, err := a.held(t.Context()); err != nil || len(held) != len(keys) {
			t.Errorf("after the one too many: %d keys, %v, want %d", len(held), err, len(keys))
		}
		// The same, past load's check.
		if _, code := a.Run(t.Context(), redact.NewSecret(text), "ssh-add", "-k", "-"); code != 0 {
			t.Fatalf("ssh-add: %d", code)
		}
		if err := unload(t.Context(), a, keys[0]); msg.NamesOf(err) != "agent_list_failed sock="+a.Socket() {
			t.Errorf("removing one from a list too long: %s", msg.NamesOf(err))
		}
		return
	}
	t.Error("ssh-add listed them all")
}

// When the agent's keys can't be listed, a launch goes on with a warning
// and loads nothing, and add, rm and the list fail once, saying so.
func TestAgentUnlisted(t *testing.T) {
	a, f, out, tmp, _ := testAgent(t)
	file := filepath.Join(tmp, "k")
	writeKey(t, file, "k")
	if err := a.Add(t.Context(), file, AddOptions{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	f.unlisted, f.calls, out.lines = true, nil, nil
	want := "agent_list_failed sock=" + a.Socket()
	if err := a.Ensure(t.Context()); err != nil || !slices.Equal(out.lines, []string{"devvm: " + want}) {
		t.Errorf("a launch: %s, said %q", msg.NamesOf(err), out.lines)
	}
	out.lines = nil
	_, listErr := a.KeyList(t.Context())
	for what, err := range map[string]error{
		"add": a.Add(t.Context(), file, AddOptions{}), "rm": a.Remove(t.Context(), file), "the list": listErr,
	} {
		if msg.NamesOf(err) != want {
			t.Errorf("%s: %s, want %s", what, msg.NamesOf(err), want)
		}
	}
	if len(out.lines) != 0 || len(f.calls) != 0 || len(readKeys(t, a)) != 1 {
		t.Errorf("said %q, calls %q, keys %+v", out.lines, f.calls, readKeys(t, a))
	}
}

// An ssh-add that ends early says nothing of the agent: its socket stays,
// and no second agent starts, which rm would then ask instead.
func TestStartUnknown(t *testing.T) {
	a, _, _, _, _ := testAgent(t)
	if err := os.MkdirAll(filepath.Dir(a.Socket()), 0o700); err != nil {
		t.Fatal(err)
	}
	putFile(t, a.Socket(), nil)
	a.Run = func(_ context.Context, _ redact.Secret, argv ...string) (string, int) {
		if argv[0] == "ssh-agent" {
			t.Error("another agent started")
		}
		return "", -1
	}
	if _, err := a.start(t.Context()); msg.NamesOf(err) != "agent_start_failed sock="+a.Socket() {
		t.Error(msg.NamesOf(err))
	}
	if _, err := os.Stat(a.Socket()); err != nil {
		t.Error(err)
	}
}

// A run that's interrupted once ssh-add has loaded a key, and before devvm
// records it, takes the key out again, also one the agent held before with
// no record. One that's recorded stays.
func TestAddInterrupted(t *testing.T) {
	for _, tc := range []struct {
		held, recorded, interrupted bool // held and recorded before the add
		after                       []string
	}{
		{false, false, true, nil},
		{true, false, true, nil},
		{true, true, true, []string{"k"}},
		{false, false, false, []string{"k"}},
	} {
		a, f, out, tmp, _ := testAgent(t)
		f.up = true
		file := filepath.Join(tmp, "k")
		if tc.held {
			f.held = []string{"k"}
		}
		if tc.recorded {
			saveKeys(t, a, AddedKey{File: file, Fingerprint: fp("k")})
		}
		var cleanup func(context.Context)
		ui := out.ui()
		ui.OnCleanup = func(c func(context.Context)) func() {
			cleanup = c
			return func() { cleanup = nil }
		}
		a.Reporter = ui
		ctx, cancel := context.WithCancel(t.Context())
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			o, code := f.run(ctx, key, argv...)
			if argv[1] == "-k" && tc.interrupted {
				f.held = slices.Compact(f.held) // ssh-agent holds a key once
				ui.Interrupt = true
				cancel()
			}
			return o, code
		}
		writeKey(t, file, "k")
		err := a.Add(ctx, file, AddOptions{})
		if tc.interrupted != errors.Is(err, context.Canceled) {
			t.Errorf("%+v: %v", tc, err)
		}
		if cleanup != nil {
			a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
				if _, bounded := ctx.Deadline(); !bounded {
					t.Error("the cleanup can wait for the agent for ever")
				}
				return f.run(ctx, key, argv...)
			}
			cleanup(t.Context())
		}
		if !slices.Equal(f.held, tc.after) || len(readKeys(t, a)) != len(tc.after) {
			t.Errorf("%+v: held %q, keys %+v", tc, f.held, readKeys(t, a))
		}
		cancel()
	}
}

// A key that devvm can't record, or whose ssh-add ended early once the
// agent had it, doesn't stay in the agent.
func TestAddNotRecorded(t *testing.T) {
	for _, killed := range []bool{true, false} {
		a, f, _, tmp, _ := testAgent(t)
		f.up = true
		file := filepath.Join(tmp, "k")
		writeKey(t, file, "k")
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			out, code := f.run(ctx, key, argv...)
			if argv[1] != "-k" {
				return out, code
			}
			if killed {
				return "", -1
			}
			if err := os.MkdirAll(filepath.Dir(a.Dirs.AgentKeys()), 0o700); err != nil {
				t.Fatal(err)
			}
			putFile(t, a.Dirs.AgentKeys(), []byte("not JSON"))
			return out, code
		}
		if err := a.Add(t.Context(), file, AddOptions{}); err == nil || len(f.held) != 0 {
			t.Errorf("killed %v: %v, held %q", killed, err, f.held)
		}
	}
}

// In a cleanup, OpenSSH's tools run in a process group of their own, so a
// second Ctrl+C doesn't end them.
func TestRunInCleanup(t *testing.T) {
	group := func(ctx context.Context) string {
		out, code := run(ctx, "/s", nil, nil, redact.Secret{}, "sh", "-c", "ps -o pgid= -p $$")
		if code != 0 {
			t.Fatalf("ps: %d", code)
		}
		return strings.TrimSpace(out)
	}
	own := strconv.Itoa(syscall.Getpgrp())
	if got := group(t.Context()); got != own {
		t.Errorf("group %s, want the test's, %s", got, own)
	}
	if got := group(platform.AsCleanup(t.Context())); got == own {
		t.Error("in a cleanup, it shares the test's group")
	}
}

// When the agent lists what was loaded as another key than the one devvm
// checked, load takes it out again and fails, also when it held the right
// one before, which stays.
func TestLoadListedAsAnother(t *testing.T) {
	for _, before := range [][]string{nil, {"a"}, {"c"}} {
		a, f, _, tmp, _ := testAgent(t)
		f.up, f.held = true, slices.Clone(before)
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			if argv[0] == "ssh-add" && argv[1] == "-k" {
				key = redact.NewSecret(string(stubkey.Private("b"))) // as one ssh-add reads another way
			}
			return f.run(ctx, key, argv...)
		}
		file := filepath.Join(tmp, "k")
		putFile(t, file, stubkey.Private("a"))
		if _, err := a.load(t.Context(), AddedKey{File: file}); msg.NamesOf(err) != "agent_load_failed key="+file {
			t.Errorf("before %q: %s", before, msg.NamesOf(err))
		}
		if !slices.Equal(f.held, before) {
			t.Errorf("before %q, after: %q", before, f.held)
		}
	}
}

// The header of a key with a passphrase isn't encrypted, so whoever writes
// the file can change it without the passphrase: it's refused before
// ssh-add asks for one.
func TestLoadForgedHeader(t *testing.T) {
	a, f, _, tmp, _ := testAgent(t)
	f.up = true
	file := filepath.Join(tmp, "k")
	keygen(t, "-q", "-t", "rsa", "-b", "2048", "-N", "secret", "-f", file)
	data, err := os.ReadFile(file) //nolint:gosec // the test's own key
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(data)
	blob, locked, err := opensshPublic(b.Bytes)
	if err != nil || !locked {
		t.Fatalf("the key itself: locked %v, %v", locked, err)
	}
	name, rest, _ := wireString(blob)
	e, rest, _ := wireString(rest)
	n, _, _ := wireString(rest)
	b.Bytes = bytes.Replace(b.Bytes, wire(blob), wire(wire(name, e, append([]byte{0}, n...))), 1)
	putFile(t, file, pem.EncodeToMemory(b))
	if _, err := a.load(t.Context(), AddedKey{File: file}); msg.NamesOf(err) != "agent_key_unread key="+file || len(f.calls) != 0 {
		t.Errorf("%s, calls %q", msg.NamesOf(err), f.calls)
	}
}

// ssh-add looks for the certificate of a key on its input in the folder it
// runs in, and devvm's is mostly a project's, which a VM writes. One there
// never reaches the agent, where it would stay, private key and all, when
// the key is removed.
func TestLoadNoCertificate(t *testing.T) {
	a, tmp := opensshAgent(t)
	file, ca := filepath.Join(tmp, "k"), filepath.Join(tmp, "ca")
	for _, f := range []string{file, ca} {
		keygen(t, "-q", "-t", "ed25519", "-N", "", "-f", f)
	}
	keygen(t, "-q", "-s", ca, "-I", "a VM's", "-n", "root", file+".pub")
	project := t.TempDir()
	if err := os.Rename(file+"-cert.pub", filepath.Join(project, "(stdin)-cert.pub")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	k := AddedKey{File: file, Fingerprint: keygenSays(t, file)}
	one := func(how string) {
		t.Helper()
		if out, _ := a.list(t.Context()); strings.Count(out, "SHA256:") != 1 || strings.Contains(out, "CERT") {
			t.Errorf("%s: the agent holds\n%s", how, out)
		}
	}
	if _, err := a.load(t.Context(), k); err != nil {
		t.Fatal(err)
	}
	one("loaded")
	if err := unload(t.Context(), a, k); err != nil {
		t.Fatal(err)
	}
	if out, code := a.list(t.Context()); code != 1 {
		t.Errorf("removed: the agent holds\n%s", out)
	}
	// Without -k, the folder it runs in is enough.
	data, err := os.ReadFile(file) //nolint:gosec // the test's own key
	if err != nil {
		t.Fatal(err)
	}
	if _, code := a.Run(t.Context(), redact.NewSecret(string(data)), "ssh-add", "-"); code != 0 {
		t.Fatalf("ssh-add: %d", code)
	}
	one("without -k")
}

// A key file too long to be a key, or that isn't a regular file, such as a
// pipe that never ends, isn't read, and nothing reaches ssh-add.
func TestLoadBounds(t *testing.T) {
	a, f, _, tmp, _ := testAgent(t)
	f.up = true
	long, pipe := filepath.Join(tmp, "long"), filepath.Join(tmp, "pipe")
	if err := os.WriteFile(long, append(stubkey.Private("a"), make([]byte, maxKey)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{long, pipe} {
		if _, err := a.load(t.Context(), AddedKey{File: file}); msg.NamesOf(err) != "agent_load_failed key="+file {
			t.Errorf("%s: %s", file, msg.NamesOf(err))
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q", f.calls)
	}
}

// A key reaches the tool on its input alone, never in its arguments or
// environment, with devvm's agent as its agent, and what it prints goes to
// the log. Without a key, its output is returned.
func TestRunKey(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "tool")
	script := "#!/bin/sh\nif [ \"$1\" = add ]; then cat > \"$2\"; fi\necho \"$SSH_AUTH_SOCK $*\"\nenv\nexit 3\n"
	if err := exectest.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	key, got := string(stubkey.Private("a")), filepath.Join(t.TempDir(), "got")
	run := func(key redact.Secret, argv ...string) (string, int) {
		return run(t.Context(), "/the.sock", nil, func() io.Writer { return &log }, key, append([]string{tool}, argv...)...)
	}
	if out, code := run(redact.NewSecret(key), "add", got); out != "" || code != 3 {
		t.Errorf("with a key: %q, %d", out, code)
	}
	if in, err := os.ReadFile(got); err != nil || string(in) != key { //nolint:gosec // the test's own file
		t.Errorf("its input: %q, %v", in, err)
	}
	if l := log.String(); !strings.HasPrefix(l, "/the.sock add "+got+"\n") || strings.Contains(l, strings.Split(key, "\n")[4]) {
		t.Errorf("logged %q", l)
	}
	log.Reset()
	if out, code := run(redact.Secret{}, "list"); !strings.HasPrefix(out, "/the.sock list\n") || code != 3 || log.Len() != 0 {
		t.Errorf("without a key: %q, %d, logged %q", out, code, log.String())
	}
}

// ssh-add is told to ask on the terminal only when devvm has one, and
// never over the user's own choice.
func TestAskOnTerminal(t *testing.T) {
	if got := askOnTerminal("", true); len(got) != 1 || got[0] != "SSH_ASKPASS_REQUIRE=never" {
		t.Errorf("on a terminal: %q", got)
	}
	if a, b := askOnTerminal("", false), askOnTerminal("force", true); a != nil || b != nil {
		t.Errorf("with none %q, with the user's own choice %q", a, b)
	}
}

// Whatever a file holds, reading it for a key ends without a panic, and a
// fingerprint, when there is one, is whole.
func FuzzKeyFingerprint(f *testing.F) {
	f.Add(stubkey.Private("a"))
	f.Add([]byte(opensshFile(1, anEd25519())))
	f.Add([]byte(opensshFile(2, anEd25519())))
	f.Add([]byte(opensshFile(1, wire([]byte("ssh-rsa"), []byte{3}, []byte{0, 0x80}))))
	for _, kind := range []string{"RSA ", "EC ", "", "ENCRYPTED "} {
		f.Add(pem.EncodeToMemory(&pem.Block{Type: kind + "PRIVATE KEY", Bytes: []byte{0x30, 0x06, 2, 1, 0, 2, 1, 3}}))
	}
	forged, _ := forgedKey(f, "AAAA")
	f.Add([]byte(forged))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxKey {
			return // load reads no more
		}
		key, err := readKey(redact.NewSecret(string(data)))
		if fp := key.fingerprint; (err == nil) != (len(fp) == len("SHA256:")+43) {
			t.Errorf("= %q, %v", fp, err)
		}
		if err != nil {
			return
		}
		// What ssh-add gets is that key alone, and reads as the same one.
		onlyKey(t, "fuzzed", key)
		again, err := readKey(key.file)
		if err != nil || again.fingerprint != key.fingerprint || again.locked != key.locked {
			t.Errorf("devvm's own file: %q, locked %v, %v, want %q, %v", again.fingerprint, again.locked, err, key.fingerprint, key.locked)
		}
	})
}
