package cosign

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// roundTrip is an http.RoundTripper in memory.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// An installation token is kept until ten minutes before it expires, then
// replaced, on the bubble's clock; each JWT is issued a minute in the
// past and lasts nine minutes.
func TestAppTokenRefreshed(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var asked []time.Time
		var claims []map[string]any
		a := &AppToken{
			API: "https://api.example", AppID: appID, Installation: install, Key: key, Repos: []string{"devvm"},
			HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				asked = append(asked, time.Now())
				jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				var c map[string]any
				if err := json.Unmarshal(decodeSegment(t, strings.Split(jwt, ".")[1]), &c); err != nil {
					t.Fatal(err)
				}
				claims = append(claims, c)
				exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				return answer(http.StatusCreated, `{"token":"tok-`+time.Now().Format("150405")+`","expires_at":"`+exp+`"}`), nil
			})},
		}
		first, err := a.Token(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(49 * time.Minute)
		if again, err := a.Token(t.Context()); err != nil || again != first || len(asked) != 1 {
			t.Errorf("at 49 minutes: %q %v, %d asked, want the first", again, err, len(asked))
		}
		time.Sleep(2 * time.Minute)
		if next, err := a.Token(t.Context()); err != nil || next == first || len(asked) != 2 {
			t.Errorf("at 51 minutes: %q %v, %d asked, want a new one", next, err, len(asked))
		}
		iat, exp := claims[0]["iat"].(float64), claims[0]["exp"].(float64)
		if now := float64(asked[0].Unix()); iat != now-60 || exp != now+540 || claims[0]["iss"] != appID {
			t.Errorf("the JWT's claims: %v at %v", claims[0], asked[0].Unix())
		}
	})
}

// A token GitHub refuses, doesn't give, or gives about to expire, is an
// error; so is no key.
func TestAppTokenRefused(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"401":          {http.StatusUnauthorized, `{"message":"A JSON web token could not be decoded"}`},
		"no token":     {http.StatusCreated, `{"expires_at":"2099-01-01T00:00:00Z"}`},
		"expiring":     {http.StatusCreated, `{"token":"t","expires_at":"` + soon + `"}`},
		"not JSON":     {http.StatusCreated, `{`},
		"a bad expiry": {http.StatusCreated, `{"token":"t","expires_at":"soon"}`},
	} {
		a := &AppToken{
			API: "https://api.example", AppID: appID, Installation: install, Key: key,
			HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return answer(tc.status, tc.body), nil })},
		}
		if _, err := a.Token(t.Context()); err == nil {
			t.Errorf("%s: a token", name)
		}
	}
	if _, err := (&AppToken{AppID: appID}).Token(t.Context()); err == nil {
		t.Error("a token with no key")
	}
}

func decodeSegment(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ParseAppKey takes GitHub's PKCS #1 file and PKCS #8, and refuses other
// keys, small ones and what isn't one PEM block.
func TestParseAppKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // a test of the refusal
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := func(k any) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	pkcs1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	for name, tc := range map[string]struct {
		data []byte
		ok   bool
	}{
		"PKCS #1":      {pkcs1, true},
		"PKCS #8":      {pkcs8(key), true},
		"1024 bits":    {pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(small)}), false},
		"an EC key":    {pkcs8(ec), false},
		"two blocks":   {append(pkcs1, pkcs1...), false},
		"a public key": {pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")}), false},
		"bad PKCS #1":  {pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("x")}), false},
		"bad PKCS #8":  {pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}), false},
		"not PEM":      {[]byte("key"), false},
	} {
		if _, err := ParseAppKey(tc.data); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
	}
}
