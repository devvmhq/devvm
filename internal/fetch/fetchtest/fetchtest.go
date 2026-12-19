// Package fetchtest is a proxying mirror for tests, as a company's Nexus or
// Artifactory is one: it stands for other servers under a path each, asks
// them itself and keeps what they answered.
package fetchtest

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"
)

// A Mirror is such a server, over TLS. It asks an upstream with a GET and
// follows its redirects, so a client never sees where one went, and it
// answers with what they end at, found or not, then gives the same answer
// again until Forget. A HEAD for what it hasn't kept is not found, and
// kept so, as a mirror may answer one.
type Mirror struct {
	*httptest.Server
	upstreams map[string]string
	client    *http.Client

	mu      sync.Mutex
	kept    map[string]answer
	log     []string
	headers map[string]bool
}

// An answer is what a Mirror keeps of one: not found when body is nil.
type answer struct {
	body  []byte
	ctype string
}

// NewMirror starts a mirror of upstreams, each server's address by the
// path the mirror has it at (/github/devvmhq/base), trusting roots. Its
// caller closes it.
func NewMirror(upstreams map[string]string, roots *x509.CertPool) *Mirror {
	m := &Mirror{upstreams: upstreams, kept: map[string]answer{}, headers: map[string]bool{}}
	m.client = &http.Client{}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.Proxy = nil
		m.client.Transport = t
	}
	m.Server = httptest.NewTLSServer(m)
	if t, ok := m.client.Transport.(*http.Transport); ok {
		t.TLSClientConfig.RootCAs = roots
	}
	return m
}

// Log is each request the mirror got, in order: GET /github/x?y.
func (m *Mirror) Log() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.log)
}

// Headers are the names of the headers any request had, sorted.
func (m *Mirror) Headers() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.headers))
}

// Forget drops each kept answer whose path holds part.
func (m *Mirror) Forget(part string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.kept, func(p string, _ answer) bool { return strings.Contains(p, part) })
}

// CA is the mirror's certificate as PEM.
func (m *Mirror) CA() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: m.Certificate().Raw})
}

// Roots trusts the mirror's certificate alone.
func (m *Mirror) Roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(m.Certificate())
	return p
}

// ServeHTTP answers r as the mirror does, a kept file with ranges.
func (m *Mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = append(m.log, r.Method+" "+r.URL.RequestURI())
	for h := range r.Header {
		m.headers[h] = true
	}
	p := r.URL.RequestURI()
	a, ok := m.kept[p]
	if !ok {
		if r.Method == http.MethodGet {
			a = m.ask(r)
		}
		m.kept[p] = a
	}
	if a.body == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", a.ctype)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.body))
}

// ask is the answer of r's upstream.
func (m *Mirror) ask(r *http.Request) answer {
	for prefix, at := range m.upstreams {
		rest, ok := strings.CutPrefix(r.URL.RequestURI(), prefix)
		if !ok {
			continue
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, at+rest, http.NoBody) //nolint:gosec // G704: an upstream the test gave
		if err != nil {
			return answer{}
		}
		resp, err := m.client.Do(req) //nolint:gosec // G704: an upstream the test gave
		if err != nil {
			return answer{}
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<30)) // the whole of any file a test serves
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			return answer{}
		}
		return answer{append([]byte{}, body...), resp.Header.Get("Content-Type")}
	}
	return answer{}
}
