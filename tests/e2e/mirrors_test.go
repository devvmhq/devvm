//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/fetch/fetchtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
	"github.com/devvmhq/devvm/packaging"
)

// nexusImage is Sonatype's own image of Nexus Repository OSS 3.76.1, by
// its digest: the last release before the Community Edition, which serves
// nothing until someone accepts its licence agreement, as no test can for
// the person who runs it. It's for amd64 alone, which Docker on an Apple
// silicon Mac emulates.
const nexusImage = "docker.io/sonatype/nexus3@sha256:390b8ec7e712c680ed8b449b766695a7c5ebbf41e489317618e63ca199f2cc09"

// The run's release server's versions: the newest, a draft and a
// prerelease newer than it, and one before it.
const (
	mirrorsLatest = "9.9.1"
	mirrorsDraft  = "9.9.3"
	mirrorsPre    = "9.9.2-rc.1"
)

// mirrorsSection checks config.toml's [mirrors] for devvm's own downloads
// on this machine, whose GitHub is refused: every request of devvm's that
// doesn't go to a mirror goes to a company proxy of the run's that refuses
// it and records it. GitHub is a stand-in with the published base the
// download section builds, and releases of devvm's of the run's own, and
// answers as GitHub does, with redirects to another host's signed
// addresses. Base downloads, and devvm upgrade finds the newest release,
// through a local mirror, then through a real proxying one, Sonatype
// Nexus, in a container on this machine's loopback alone, which is then
// put in front of GitHub itself: devvm finds there the release and the
// base that it finds without a mirror.
func mirrorsSection(s *S) {
	m := &mirrorsRun{d: &pubBase{s: s, cache: filepath.Join(slotWork(0), "basebuild", runtime.GOARCH)}, s: s}
	s.Defer(m.d.cleanup)
	s.Check("devvm-basebuild builds and packs the base that the mirrors serve, in its container", m.serve, Builds(), Tail(20))
	s.Check("with GitHub refused, base downloads through a local mirror, with no build VM", func() error { return m.base("mirror", m.local) }, Tail(20))
	s.Check("with GitHub refused, devvm upgrade finds the newest release through a local mirror", func() error { return m.release("mirror", m.local) }, Tail(20))
	s.Defer(m.stopNexus)
	s.Check("Sonatype Nexus starts in a container, on this machine's loopback alone", m.startNexus, Builds(), Tail(20))
	s.Check("with GitHub refused, base downloads through Nexus, with no build VM", func() error { return m.base("nexus", m.nexus) }, Tail(20))
	s.Check("with GitHub refused, devvm upgrade finds the newest release through Nexus", func() error { return m.release("nexus", m.nexus) }, Tail(20))
	s.Check("through Nexus, GitHub's own releases give devvm the newest release and base that GitHub does", m.real, Tail(20))
}

// mirrorsRun is the section's state: the published base, GitHub's
// stand-in and its releases, the refusing proxy, the mirrors, and Nexus's
// container and its API.
type mirrorsRun struct {
	s        *S
	d        *pubBase
	releases *upgradetest.Server
	signers  upgradetest.Signers
	// github is the stand-in over plain HTTP on this machine's loopback,
	// where the mirrors alone reach it.
	github *httptest.Server
	refuse *recording
	// local and nexus are the mirrors' addresses for github.com, over TLS
	// with httptest's certificate, which each check's devvm trusts.
	local, nexus string
	front        *recording // Nexus's TLS front, which records what devvm asks it
	name         string     // Nexus's container
	api, pass    string     // its address on this machine, and its admin's password
}

// A recording is a server that records each request it gets, with any
// header a plain download of devvm's doesn't have.
type recording struct {
	*httptest.Server
	mu  sync.Mutex
	got []string
}

func (r *recording) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// record is h, each request first recorded in r.
func (r *recording) record(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		line := req.Method + " " + req.Host + " " + req.URL.RequestURI()
		for k := range req.Header {
			if !slices.Contains([]string{"Accept-Encoding", "If-Range", "Range", "User-Agent"}, k) {
				line += " with the header " + k
			}
		}
		r.mu.Lock()
		r.got = append(r.got, line)
		r.mu.Unlock()
		h.ServeHTTP(w, req)
	})
}

// prefixed is a response of a server that stands at prefix: a redirect to
// a path of its own goes below it.
type prefixed struct {
	http.ResponseWriter
	prefix string
}

func (p prefixed) WriteHeader(code int) {
	if l := p.Header().Get("Location"); strings.HasPrefix(l, "/") {
		p.Header().Set("Location", p.prefix+l)
	}
	p.ResponseWriter.WriteHeader(code)
}

// gitHub answers as GitHub does for devvmhq/base and devvmhq/devvm, from
// each one's own handler: a release's file is a redirect to a signed
// address, which alone has it.
func gitHub(repos map[string]http.Handler) http.Handler {
	mux := http.NewServeMux()
	for repo, h := range repos {
		below := func(prefix string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.StripPrefix(prefix, h).ServeHTTP(prefixed{w, repo}, r)
			})
		}
		mux.Handle(repo+"/", below(repo))
		mux.Handle(repo+"/releases/download/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/assets"+r.URL.Path+"?sp=r&sig=signed", http.StatusFound) //nolint:gosec // G710: a path on the run's own server
		}))
		mux.Handle("/assets"+repo+"/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("sig") != "signed" {
				http.Error(w, "unsigned", http.StatusForbidden)
				return
			}
			below("/assets"+repo).ServeHTTP(w, r)
		}))
	}
	return mux
}

// serve publishes the base as the download section does, makes the run's
// releases, and starts GitHub's stand-in, the local mirror of it and the
// proxy that refuses everything else.
func (m *mirrorsRun) serve() error {
	if err := m.d.publish(); err != nil {
		return err
	}
	m.signers, m.releases = upgradetest.NewSigners(), upgradetest.Start()
	m.s.Defer(func(context.Context) { m.releases.Close() })
	for _, v := range []string{"9.9.0", mirrorsLatest, mirrorsPre} {
		m.releases.Add(v, upgradetest.NewRelease(m.signers, v, nil), v == mirrorsLatest)
	}
	m.releases.Draft(mirrorsDraft)
	m.github = httptest.NewServer(gitHub(map[string]http.Handler{"/devvmhq/base": m.d.srv, "/devvmhq/devvm": m.releases.Config.Handler}))
	m.s.Defer(func(context.Context) { m.github.Close() })
	local := fetchtest.NewMirror(map[string]string{"/github": m.github.URL}, nil)
	m.s.Defer(func(context.Context) { local.Close() })
	m.local = local.URL + "/github"
	m.refuse = &recording{}
	m.refuse.Server = httptest.NewServer(m.refuse.record(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "refused", http.StatusForbidden)
	})))
	m.s.Defer(func(context.Context) { m.refuse.Close() })
	return nil
}

// env is a check's folder, name, and its devvm's environment: github.com
// is where its base and releases are, its one mirror is at address, and
// the company proxy refuses anything else.
func (m *mirrorsRun) env(name, address string) ([]string, string, error) {
	if address == "" || m.refuse == nil {
		return nil, "", errNo
	}
	env, dir, err := m.d.home(name)
	if err != nil {
		return nil, "", err
	}
	config := "features = [\"omb\"]\n\n[mirrors]\n\"github.com\" = \"" + address + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config", "devvm", "config.toml"), []byte(config), 0o600); err != nil {
		return nil, "", err
	}
	return append(
		env, "DEVVM_BASE_URL="+build.PublishedURL,
		"HTTPS_PROXY="+m.refuse.URL, "HTTP_PROXY="+m.refuse.URL, "https_proxy=", "http_proxy=", "NO_PROXY=", "no_proxy=",
	), dir, nil
}

// refused is an error for each request to a host without a mirror since
// the run had made before of them.
func (m *mirrorsRun) refused(before int) error {
	if got := m.refuse.log()[before:]; len(got) != 0 {
		return fmt.Errorf("devvm asked for hosts without a mirror: %q", got)
	}
	return nil
}

// base downloads base into a fresh data folder through the mirror at
// address, and checks that its files are there, that no build VM ran and
// that nothing was asked of GitHub.
func (m *mirrorsRun) base(name, address string) error {
	env, dir, err := m.env(name, address)
	if err != nil {
		return err
	}
	before := len(m.refuse.log())
	res, err := m.d.buildBase(env)
	if err != nil {
		return err
	}
	images := filepath.Join(dir, "data", "devvm", "images")
	runlog := readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`))
	recs, _ := filepath.Glob(filepath.Join(images, "*", "record.json"))
	switch {
	case !HasLine(res.Out, "==> base_downloaded tag="+baseindex.Tag(m.d.index.Serial)):
		return fmt.Errorf("base wasn't downloaded:\n%s", lastLines(res.Out, 10))
	case strings.Contains(res.Out, "building_image") || strings.Contains(runlog, "limactl shell"):
		return errors.New("a build VM ran")
	case len(recs) != 1:
		return fmt.Errorf("base's records: %q", recs)
	}
	if err := m.refused(before); err != nil {
		return err
	}
	return slimFiles(images, filepath.Base(filepath.Dir(recs[0])))
}

// release has devvm upgrade --json find the newest release through the
// mirror at address, passing over the draft and the prerelease.
func (m *mirrorsRun) release(name, address string) error {
	env, _, err := m.env(name+"-release", address)
	if err != nil {
		return err
	}
	var keys []string
	for r, k := range m.signers.Public() {
		keys = append(keys, string(r)+"="+k)
	}
	before := len(m.refuse.log())
	env = append(env, "DEVVM_REPO_URL=https://github.com/devvmhq/devvm", "DEVVM_RELEASE_KEYS="+strings.Join(keys, " "))
	got, err := m.latest(env)
	switch {
	case err != nil:
		return err
	case got != mirrorsLatest:
		return fmt.Errorf("the newest release is %s, want %s", got, mirrorsLatest)
	}
	return m.refused(before)
}

// latest is the newest release devvm upgrade --json finds in env.
func (m *mirrorsRun) latest(env []string) (string, error) {
	res, err := m.s.Run(Cmd{Args: []string{m.s.sb.devvm, "upgrade", "--json"}, Env: env})
	if err != nil {
		return "", err
	}
	var out struct {
		Latest string `json:"latest"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
		return "", fmt.Errorf("%w: %s", err, res.Stdout)
	}
	return out.Latest, nil
}

// nexusHost is this machine's loopback as Nexus's container reaches it,
// and the runtime's arguments that let it: Docker Desktop's own name for
// it, or an address that podman's pasta maps to it.
func nexusHost() (host string, args []string) {
	if runtime.GOOS == "darwin" {
		return "host.docker.internal", []string{"--add-host", "host.docker.internal:host-gateway"}
	}
	return "169.254.1.3", []string{"--network", "pasta:--map-host-loopback,169.254.1.3"}
}

// startNexus starts Nexus with nothing of this machine's but a port on its
// loopback, waits until it answers, lets anyone read from it, as a
// company's mirror does, and makes its two mirrors: of the stand-in and of
// GitHub itself. Its front is the TLS a company's mirror has.
func (m *mirrorsRun) startNexus() error {
	if m.github == nil {
		return errNo
	}
	run := downloadTools()[0].cmd
	if _, err := m.s.Run(Cmd{Args: []string{run, "pull", "-q", "--platform", "linux/amd64", nexusImage}}); err != nil {
		return err
	}
	// Named for the run's own folder, which its lock covers, so no other
	// live run's container, another slot's or --newest-base's, has it.
	m.name = filepath.Base(m.s.sb.work) + "-nexus"
	if err := m.removeNexus(m.s.r.window().ctx); err != nil { // one a killed run left
		return err
	}
	host, args := nexusHost()
	args = append([]string{run, "run", "-d", "--rm", "--platform", "linux/amd64", "--name", m.name, "-p", "127.0.0.1::8081"}, args...)
	args = append(args, "-e", "INSTALL4J_ADD_VM_PARAMS=-Xms1g -Xmx1g -XX:MaxDirectMemorySize=1g", nexusImage)
	if _, err := m.s.Run(Cmd{Args: args}); err != nil {
		return err
	}
	res, err := m.s.Run(Cmd{Args: []string{run, "port", m.name, "8081"}})
	if err != nil {
		return err
	}
	at := strings.TrimSpace(strings.SplitN(res.Stdout, "\n", 2)[0])
	if !strings.HasPrefix(at, "127.0.0.1:") {
		return fmt.Errorf("Nexus listens on %q, not on this machine's loopback alone", res.Stdout)
	}
	m.api = "http://" + at
	if err := m.s.Until(15*time.Minute, func() error {
		_, err := m.ask(http.MethodGet, "/service/rest/v1/status/writable", "")
		return err
	}); err != nil {
		return fmt.Errorf("Nexus didn't start: %w", err)
	}
	// Its password, never in a command's arguments.
	if res, err = m.s.Run(Cmd{Args: []string{run, "exec", m.name, "cat", "/nexus-data/admin.password"}}); err != nil {
		return err
	}
	m.pass = strings.TrimSpace(res.Stdout)
	if _, err := m.ask(http.MethodPut, "/service/rest/v1/security/anonymous", `{"enabled":true,"userId":"anonymous","realmName":"NexusAuthorizingRealm"}`); err != nil {
		return err
	}
	_, port, _ := strings.Cut(strings.TrimPrefix(m.github.URL, "http://"), ":")
	for name, remote := range map[string]string{"github": "http://" + host + ":" + port + "/", "github-itself": "https://github.com/"} {
		repo := map[string]any{
			"name": name, "online": true,
			"storage":       map[string]any{"blobStoreName": "default", "strictContentTypeValidation": false},
			"proxy":         map[string]any{"remoteUrl": remote, "contentMaxAge": 1440, "metadataMaxAge": 1440},
			"negativeCache": map[string]any{"enabled": true, "timeToLive": 1440},
			"httpClient":    map[string]any{"blocked": false, "autoBlock": true},
			"raw":           map[string]any{"contentDisposition": "ATTACHMENT"},
		}
		data, _ := json.Marshal(repo) // strings, numbers and maps of them: it can't fail
		if _, err := m.ask(http.MethodPost, "/service/rest/v1/repositories/raw/proxy", string(data)); err != nil {
			return err
		}
	}
	u, err := url.Parse(m.api)
	if err != nil {
		return err
	}
	m.front = &recording{}
	m.front.Server = httptest.NewTLSServer(m.front.record(httputil.NewSingleHostReverseProxy(u)))
	m.s.Defer(func(context.Context) { m.front.Close() })
	m.nexus = m.front.URL + "/repository/github"
	return nil
}

// ask makes a request of Nexus's API, as its admin once it has a password.
func (m *mirrorsRun) ask(method, path, body string) ([]byte, error) {
	req, err := http.NewRequestWithContext(m.s.r.window().ctx, method, m.api+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.pass != "" {
		req.SetBasicAuth("admin", m.pass)
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode >= 300 {
		err = fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(out))
	}
	return out, err
}

// removeNexus removes the run's container and its volume, if it's there;
// its image stays for the next run, as the base builder's does. It runs in
// the sandbox's environment, as startNexus's commands do: rootless podman
// keeps its containers below XDG_DATA_HOME, so in another it finds none,
// and says nothing.
func (m *mirrorsRun) removeNexus(ctx context.Context) error {
	if m.name == "" {
		return nil
	}
	if out, err := m.s.sb.command(ctx, downloadTools()[0].cmd, "rm", "-f", "-v", m.name).CombinedOutput(); err != nil {
		return fmt.Errorf("removing the container %s: %w: %s", m.name, err, bytes.TrimSpace(out))
	}
	return nil
}

// stopNexus is removeNexus at the run's end, which says when it fails.
func (m *mirrorsRun) stopNexus(ctx context.Context) {
	if err := m.removeNexus(ctx); err != nil {
		m.s.Note(err.Error())
	}
}

// real has Nexus stand in front of GitHub itself, whose redirects and
// releases feed it follows: devvm upgrade finds the release it finds
// without a mirror, and the newest published base's index checks out with
// devvm's own base keys, the one GitHub gives. And in all the section, no
// request to Nexus had a header of the user's or of devvm's.
func (m *mirrorsRun) real() error {
	if m.front == nil {
		return errNo
	}
	before := len(m.refuse.log())
	env, dir, err := m.env("github", m.front.URL+"/repository/github-itself")
	if err != nil {
		return err
	}
	// The test build's own release server goes: devvm's repository.
	through, err := m.latest(append(env, "DEVVM_REPO_URL=", "DEVVM_RELEASE_KEYS="))
	if err != nil {
		return err
	}
	if err := m.refused(before); err != nil {
		return err
	}
	direct, err := m.latest([]string{"XDG_CONFIG_HOME=" + filepath.Join(dir, "none"), "XDG_DATA_HOME=" + filepath.Join(dir, "none")})
	if err != nil {
		return err
	}
	if through != direct {
		return fmt.Errorf("the newest release through Nexus is %s, and GitHub's is %s", through, direct)
	}
	tag := func(dirs paths.Dirs) (string, error) {
		e := &build.Env{
			Dirs: dirs, Assets: assets.FS, Reporter: quietReporter{}, Net: settings.Net(dirs),
			BaseURL: build.PublishedURL, BaseKeys: minisign.KeysIn(minisign.Base, packaging.Trusted),
		}
		f, err := build.PublishedBases{Env: e}.Latest(m.s.r.window().ctx)
		return f.Tag, err
	}
	mirrored, err := tag(paths.Dirs{Data: filepath.Join(dir, "data", "devvm"), Config: filepath.Join(dir, "config", "devvm")})
	if err != nil {
		return fmt.Errorf("the newest base through Nexus: %w", err)
	}
	github, err := tag(paths.Dirs{Data: filepath.Join(dir, "none"), Config: filepath.Join(dir, "none")})
	if err != nil {
		return fmt.Errorf("GitHub's newest base: %w", err)
	}
	if mirrored != github {
		return fmt.Errorf("the newest base through Nexus is %s, and GitHub's is %s", mirrored, github)
	}
	m.s.Note("through Nexus, GitHub's newest release is " + through + " and its newest base " + mirrored + ", as without it")
	for _, l := range m.front.log() {
		if strings.Contains(l, " with the header ") || !strings.HasPrefix(l, "GET ") {
			return fmt.Errorf("Nexus got more than a plain download: %s", l)
		}
	}
	return nil
}
