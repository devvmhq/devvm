package cosign

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A GitHub App's tokens (GitHub's "Generating a JSON Web Token (JWT) for
// a GitHub App" and "Create an installation access token for an app"):
// the app signs a JWT with its private key (RS256), issued 60 seconds in
// the past for clock drift and for at most 10 minutes, then trades it for
// an installation token, which lasts an hour.
const (
	jwtBackdate = 60 * time.Second
	jwtLife     = 9 * time.Minute
	// tokenSlack is how long before its expiry a token is replaced, so
	// no call starts with one about to expire.
	tokenSlack = 10 * time.Minute
)

// An AppToken is a GitHub App installation's token, made from the app's
// private key and kept until shortly before it expires. Each token is
// limited to Repos, to writing contents (releases and the tap) and to
// reading actions (CI's artifacts), whatever else the
// installation was granted.
type AppToken struct {
	// API is GitHub's API root, and HTTP the client that calls it.
	API  string
	HTTP *http.Client
	// AppID is the app's ID or its client ID, the JWT's issuer, and
	// Installation its installation's ID on devvm's account.
	AppID        string
	Installation int64
	Key          *rsa.PrivateKey
	// Repos are the repositories' names, without their owner, the token
	// may write: devvm's and the tap's.
	Repos []string
	// Now is the clock; time.Now by default.
	Now func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// Token is a token for the installation: the one it has, until
// tokenSlack before it expires, then a new one.
func (a *AppToken) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.token != "" && now.Before(a.expires.Add(-tokenSlack)) {
		return a.token, nil
	}
	jwt, err := a.jwt(now)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]any{"repositories": a.Repos, "permissions": map[string]string{"contents": "write", "actions": "read"}})
	if err != nil {
		return "", err
	}
	u := strings.TrimSuffix(a.API, "/") + "/app/installations/" + strconv.FormatInt(a.Installation, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", apiVersion)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking GitHub for the app's installation token: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON))
	if err != nil {
		return "", fmt.Errorf("reading the app's installation token: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return "", &APIError{Method: http.MethodPost, Path: req.URL.Path, Status: resp.StatusCode, Body: snippet(data)}
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &t); err != nil {
		return "", fmt.Errorf("reading the app's installation token: %w", err)
	}
	if t.Token == "" || !t.ExpiresAt.After(now.Add(tokenSlack)) {
		return "", errors.New("GitHub gave the app no installation token, or one that's about to expire")
	}
	a.token, a.expires = t.Token, t.ExpiresAt
	return a.token, nil
}

func (a *AppToken) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// jwt is the app's JSON Web Token at now: RS256 over its header and
// claims, issued jwtBackdate before now, expiring jwtLife after.
func (a *AppToken) jwt(now time.Time) (string, error) {
	if a.Key == nil || a.AppID == "" {
		return "", errors.New("no GitHub App to make a token with")
	}
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-jwtBackdate).Unix(),
		"exp": now.Add(jwtLife).Unix(),
		"iss": a.AppID,
	})
	if err != nil {
		return "", err
	}
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("signing the app's JWT: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// ParseAppKey reads a GitHub App's private key, the PEM file GitHub gives
// (PKCS #1), or the same key as PKCS #8; 2048 bits or more.
func ParseAppKey(data []byte) (*rsa.PrivateKey, error) {
	block, rest := pem.Decode(data)
	if block == nil || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("the GitHub App's private key isn't one PEM block")
	}
	var k *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		var err error
		if k, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return nil, fmt.Errorf("the GitHub App's private key: %w", err)
		}
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("the GitHub App's private key: %w", err)
		}
		var ok bool
		if k, ok = parsed.(*rsa.PrivateKey); !ok {
			return nil, errors.New("the GitHub App's private key isn't an RSA key")
		}
	default:
		return nil, fmt.Errorf("the GitHub App's private key is a %q, not an RSA private key", block.Type)
	}
	if k.N.BitLen() < 2048 {
		return nil, fmt.Errorf("the GitHub App's private key has %d bits, under 2048", k.N.BitLen())
	}
	return k, nil
}
