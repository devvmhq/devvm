//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/proxy"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// The shared helpers' own tests, which need no VM.

// harnessS is a section of a sandbox in dir, its run's window open: what
// the helpers' tests run them in.
func harnessS(t *testing.T) *S {
	t.Helper()
	dir := t.TempDir()
	sb := &sandbox{work: dir, env: os.Environ()}
	r := &runner{ctx: t.Context(), out: newOutput(io.Discard), sb: sb, mark: time.Now()}
	r.open(time.Minute, "check")
	s := &S{r: r, sb: sb, Paths: sb.paths()}
	t.Cleanup(func() { runEnd(t, sb) })
	return s
}

// runEnd is what the run's end does that the helpers count on, what
// sections deferred and the files they made, without sandbox.cleanup's
// pkill, which would match this machine's own forwarders here.
func runEnd(t *testing.T, sb *sandbox) {
	t.Helper()
	for i := len(sb.deferred) - 1; i >= 0; i-- {
		sb.deferred[i](t.Context())
	}
	sb.deferred = nil
	for _, f := range sb.made {
		_ = os.RemoveAll(f)
	}
}

func TestHarnessNoLeak(t *testing.T) {
	dir := t.TempDir()
	secret := "e2e-secret-7f3a" //nolint:gosec // G101: a made-up secret for the scan to find
	write := func(name string, at int64, size int64, text string) string {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		fh, err := os.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		if err := fh.Truncate(size); err != nil {
			t.Fatal(err)
		}
		if _, err := fh.WriteAt([]byte(text), at); err != nil {
			t.Fatal(err)
		}
		return f
	}
	clean := filepath.Join(dir, "clean")
	_ = write("clean/a.txt", 0, 0, "nothing here")
	_ = write("clean/sub/b.txt", 0, 0, "nor here")
	// A link to a file with the secret, outside the folder: never followed.
	outside := write("outside.txt", 0, 0, secret)
	if err := os.Symlink(outside, filepath.Join(clean, "link")); err != nil {
		t.Fatal(err)
	}
	if err := NoLeak([]string{secret}, clean, filepath.Join(dir, "missing")); err != nil {
		t.Errorf("a clean folder: got %v", err)
	}
	// A sparse file of 1 GiB, the secret in its only data: found, and the
	// holes never read.
	disk := write("disk/disk.img", 700<<20, 1<<30, secret)
	read, err := scanLeaks([]string{"other", secret}, filepath.Dir(disk))
	if err == nil || !strings.Contains(err.Error(), disk) || strings.Contains(err.Error(), secret) {
		t.Errorf("a sparse disk: got %v, want an error naming the file, not the secret", err)
	}
	if read >= 64<<20 {
		t.Errorf("a sparse disk: read %d bytes, want its data alone", read)
	}
	// A secret across two chunks of the scan.
	dense := filepath.Join(dir, "dense", "f")
	if err := os.MkdirAll(filepath.Dir(dense), 0o700); err != nil {
		t.Fatal(err)
	}
	b := []byte(strings.Repeat("x", leakChunk+1000))
	copy(b[leakChunk-5:], secret)
	if err := os.WriteFile(dense, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NoLeak([]string{secret}, dense); err == nil {
		t.Error("a secret across two chunks: not found")
	}
	if err := NoLeak(nil, clean); err == nil {
		t.Error("no secrets: want an error")
	}
	if err := NoLeak([]string{""}, clean); err == nil {
		t.Error("an empty secret: want an error")
	}
	if os.Getuid() != 0 {
		locked := write("locked/f", 0, 0, "x")
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		if err := NoLeak([]string{secret}, filepath.Dir(locked)); err == nil {
			t.Error("an unreadable file: want an error")
		}
	}
}

func TestHarnessToolVersion(t *testing.T) {
	f := filepath.Join(t.TempDir(), "mise.lock")
	lock := `lockfile_version = 3

[[tools.bun]]
version = "1.4.4"
backend = "core:bun"

[tools.bun."platforms.linux-arm64"]
url = "x"

[[tools.node]]
backend = "core:node"

[[tools.go]]
version = "1.26.0"
`
	if err := os.WriteFile(f, []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
	p := Paths{ToolLock: f}
	for tool, want := range map[string]string{"bun": "1.4.4", "go": "1.26.0", "node": "", "rust": ""} {
		if got := p.ToolVersion(tool); got != want {
			t.Errorf("ToolVersion(%q): got %q, want %q", tool, got, want)
		}
	}
}

// A background command: Start runs it past its window, Stop ends its
// process group, and the run's end stops what's left.
func TestHarnessStart(t *testing.T) {
	s := harnessS(t)
	p, err := s.Start(Cmd{Args: []string{"sh", "-c", "echo up; sleep 60 & wait"}})
	if err != nil {
		t.Fatal(err)
	}
	s.r.open(time.Minute, "setup") // the window it started in ends
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(p.Out(), "up") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !p.Running() || p.Out() != "up\n" {
		t.Fatalf("got running=%v %q", p.Running(), p.Out())
	}
	start := time.Now()
	p.Stop()
	if p.Running() || time.Since(start) > 10*time.Second {
		t.Errorf("Stop: running=%v after %v", p.Running(), time.Since(start))
	}
	p.Stop() // again: nothing
	q, err := s.Start(Cmd{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	runEnd(t, s.sb)
	if q.Running() {
		t.Error("the run's end: still running")
	}
}

// The process watch sees a command line that was there while it ran, and
// not one that never was; ProcsHave sees one now.
func TestHarnessProcWatch(t *testing.T) {
	s := harnessS(t)
	mark := "e2e-mark-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	w, err := WatchProcs(s)
	if err != nil {
		t.Fatal(err)
	}
	// The shell stays, its arguments the mark: it doesn't exec sleep.
	p, err := s.Start(Cmd{Args: []string{"sh", "-c", "echo up; sleep 60 & wait", mark}})
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); p.Out() == "" && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	if have, err := ProcsHave(s, mark); err != nil || !have {
		t.Errorf("ProcsHave while it runs: got %v %v", have, err)
	}
	time.Sleep(500 * time.Millisecond)
	p.Stop()
	if have, err := ProcsHave(s, mark); err != nil || have {
		t.Errorf("ProcsHave once it ended: got %v %v", have, err)
	}
	if saw, err := w.Saw(mark); err != nil || !saw {
		t.Errorf("Saw: got %v %v", saw, err)
	}
	if saw, err := w.Saw("e2e-never-" + mark); err != nil || saw {
		t.Errorf("Saw a command line that never was: got %v %v", saw, err)
	}
	w.Stop() // again: nothing
	if !slices.Contains(s.sb.made, filepath.Join(s.sb.work, "ps.log")) {
		t.Error("ps.log isn't deleted at the run's end")
	}
}

// The company proxy's config is one the proxy reads, mode 600, its
// password only there and in Env, never in the proxy's arguments.
func TestHarnessCorp(t *testing.T) {
	s := harnessS(t)
	// What listens on its port stands in for the proxy, which a fake devvm
	// that only waits never would.
	ln := listen(t)
	defer ln.Close()
	s.sb.ports = ln.Addr().(*net.TCPAddr).Port - corpPort
	fake := filepath.Join(s.sb.work, "devvm")
	if err := exectest.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.sb.devvm = fake
	c, err := StartCorp(s)
	if err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(s.sb.work, "corp.json")
	cfg, err := proxy.ReadConfig(cfgFile)
	if err != nil {
		t.Fatalf("the proxy wouldn't read its config: %v", err)
	}
	if cfg.Password.Reveal() != c.Password() || cfg.Listen != ln.Addr().String() || cfg.Log != c.Events || len(cfg.Policies) != 1 {
		t.Errorf("config: got %+v", cfg)
	}
	if b, _ := os.ReadFile(cfg.Policies[0]); string(b) != "**\n" {
		t.Errorf("policy: got %q", b)
	}
	if args := strings.Join(c.proc.cmd.Args, " "); strings.Contains(args, c.Password()) || args != fake+" _proxy -config "+cfgFile {
		t.Errorf("arguments: got %q", args)
	}
	want := "http://devvm:" + c.Password() + "@" + ln.Addr().String()
	if c.URL() != want || !slices.Equal(c.Env(), []string{"HTTPS_PROXY=" + want, "HTTP_PROXY=" + want}) || strings.Contains(c.Addr(), c.Password()) {
		t.Errorf("URL %q, Env %v, Addr %q", c.URL(), c.Env(), c.Addr())
	}
	if err := os.WriteFile(c.Events, []byte(`{"event":"tunnel","host":"github.com","port":443}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Saw(`"event":"tunnel","host":"github\.com"`) || c.Saw(`example\.com`) {
		t.Error("Saw: wrong match")
	}
	c.Stop()
	if c.Running() {
		t.Error("Stop: still running")
	}
	// A proxy that ends before it listens fails the start, with what it said.
	_ = ln.Close()
	if err := exectest.WriteFile(fake, []byte("#!/bin/sh\necho no config >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := StartCorp(s); err == nil || !strings.Contains(err.Error(), "no config") {
		t.Errorf("a proxy that ends: got %v", err)
	}
}

// The run's CA: a client trusting it reaches Serve's server by
// localhost and 127.0.0.1, Sign's certificates verify against it, and
// Trust puts it in devvm's CA folder.
func TestHarnessCA(t *testing.T) {
	s := harnessS(t)
	c, err := NewCA(s)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := NewCA(s); again != c {
		t.Error("NewCA twice: want the run's one")
	}
	pemb, err := os.ReadFile(c.PEM)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemb) {
		t.Fatal("ca.pem holds no certificate")
	}
	ln := listen(t)
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if err := c.Serve(port); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	for _, host := range []string{"localhost", "127.0.0.1"} {
		if code, err := get(t, client, "https://"+host+":"+strconv.Itoa(port)+"/"); err != nil || code != http.StatusOK {
			t.Errorf("%s: got %d %v", host, code, err)
		}
	}
	c.StopServing()
	if _, err := get(t, client, "https://localhost:"+strconv.Itoa(port)+"/"); err == nil {
		t.Error("StopServing: still served")
	}
	cf, kf, err := c.Sign("auth", "auth.openai.com", "api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.LoadX509KeyPair(cf, kf); err != nil {
		t.Errorf("Sign's pair: %v", err)
	}
	b, _ := os.ReadFile(cf)
	cert, err := x509.ParseCertificate(pemBytes(t, b))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{DNSName: "api.anthropic.com", Roots: roots}); err != nil {
		t.Errorf("Sign's certificate: %v", err)
	}
	if !strings.HasPrefix(c.Line(1), "-----BEGIN CERTIFICATE") || c.Line(4) == "" || c.Line(1000) != "" {
		t.Errorf("Line: got %q %q", c.Line(1), c.Line(4))
	}
	if err := c.Trust(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(s.Paths.CAs, "e2e.pem")); string(got) != string(pemb) {
		t.Error("Trust: devvm's CA folder doesn't hold the CA")
	}
	if err := c.Untrust(); err != nil || Exists(s.Paths.CAs) {
		t.Errorf("Untrust: %v", err)
	}
	if !slices.Contains(s.sb.made, c.Dir) || !slices.Contains(s.sb.made, s.Paths.CAs) {
		t.Error("the CA's folder and devvm's CA folder aren't deleted at the run's end")
	}
}

// listen is a listener on a free port of 127.0.0.1.
func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// get is the status of a GET of u.
func get(t *testing.T, c *http.Client, u string) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	res, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	return res.StatusCode, nil
}

// An export's regular files, by name, and tarList's sorted list of them,
// its folders left out.
func TestHarnessExport(t *testing.T) {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, h := range []*tar.Header{
		{Name: ".claude/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: ".claude/z.jsonl", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1},
		{Name: ".claude/a.json", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			_, _ = tw.Write([]byte("x"))
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "h.tar.gz")
	if err := os.WriteFile(f, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := tarList(f); err != nil || list != ".claude/a.json\n.claude/z.jsonl" {
		t.Errorf("tarList: got %q, %v", list, err)
	}
	if _, err := tarList(f + "x"); err == nil {
		t.Error("tarList of no file: no error")
	}
}

func pemBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	blk, _ := pem.Decode(b)
	if blk == nil {
		t.Fatal("no PEM block")
	}
	return blk.Bytes
}

// A failed check keeps every proxy log in the sandbox, the VMs' and the builds', outside the
// folders the run deletes, and prints the end of each one written since the check before it; the
// images' and the shared tools' folders aren't searched. It keeps the run logs devvm wrote since,
// too, and not an earlier check's.
func TestHarnessKeepDevvmLogs(t *testing.T) {
	t.Parallel()
	sb := &sandbox{work: t.TempDir()}
	write := func(rel, text string) string {
		f := filepath.Join(sb.devvmDir(), rel)
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	write("vms/abc/logs/proxy.log", "devvm proxy: x.test:443: can't resolve it: lookup x.test: i/o timeout\n")
	write("run/builds/b/run/build-proxy/logs/proxy.log", "devvm proxy child: crl3.digicert.com:80: can't resolve it\n")
	old := write("vms/old/logs/proxy.log", "an earlier check's line\n")
	write("images/k/proxy.log", "an image's\n")
	write("vms/empty/logs/proxy.log", "")
	write("logs/runs/20261222-100000-7.log", "ssh: connect to host 127.0.0.1 port 9801: Connection refused\n")
	oldRun := write("logs/runs/20261222-090000-6.log", "an earlier check's run\n")
	since := time.Now().Add(-time.Minute)
	for _, f := range []string{old, oldRun} {
		if err := os.Chtimes(f, since.Add(-time.Hour), since.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	dir := filepath.Join(sb.keptLogs(), "7")
	keepLogs(sb, &logWatch{}, newOutput(&b), dir, since)
	kept, _ := os.ReadDir(dir)
	var names []string
	for _, e := range kept {
		names = append(names, e.Name())
	}
	want := []string{"logs_runs_20261222-100000-7.log", "run_builds_b_run_build-proxy_logs_proxy.log", "vms_abc_logs_proxy.log", "vms_old_logs_proxy.log"}
	if !slices.Equal(names, want) {
		t.Errorf("kept %q, want %q", names, want)
	}
	out := b.String()
	for _, s := range []string{"i/o timeout", "crl3.digicert.com", dir} {
		if !strings.Contains(out, s) {
			t.Errorf("printed no %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "an earlier check's") || strings.Contains(out, "an image's") {
		t.Errorf("printed a log the check didn't write:\n%s", out)
	}
	var none bytes.Buffer
	keepLogs(&sandbox{work: t.TempDir()}, &logWatch{}, newOutput(&none), filepath.Join(t.TempDir(), "none"), since)
	if none.Len() != 0 {
		t.Errorf("no logs, yet printed %q", none.String())
	}
}

// limaVM writes a VM's folder in a Lima home, its logs by name.
func limaVM(t *testing.T, home, vm string, logs map[string]string) string {
	t.Helper()
	dir := filepath.Join(home, vm)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range logs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A check whose VM didn't start keeps the VM's Lima and serial logs once the VM is deleted, in a
// folder its failure names, with the end of the hostagent's error log, which says why; a proxy
// password in them is never kept or shown, whole or cut short by a start that was stopped. So does a
// check after a step whose VM didn't start, and the run log of a section with a data folder of its
// own. A VM that last ran before the check has nothing kept, and no log stays open past it.
func TestHarnessKeepFailedStart(t *testing.T) {
	s := harnessS(t)
	var b bytes.Buffer
	s.r.out = newOutput(&b)
	home, own := t.TempDir(), filepath.Join(t.TempDir(), "upgrade-010")
	s.sb.env = append(s.sb.env, "LIMA_HOME="+home, "XDG_DATA_HOME="+filepath.Join(own, "data"))
	runs := filepath.Join(own, "data", "devvm", "logs", "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runs, "7.log"), []byte("+ limactl start\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("5e", 32)
	why := "qemu-system-x86_64: Could not set up host forwarding rule 'tcp:127.0.0.1:1720-:22'\n"
	before := limaVM(t, home, "devvm-old-1", map[string]string{"ha.stderr.log": "an earlier start's\n"})
	s.r.mark = time.Now().Add(-time.Minute)
	earlier := s.r.mark.Add(-time.Minute)
	if err := os.Chtimes(filepath.Join(before, "ha.stderr.log"), earlier, earlier); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(Cmd{Args: []string{"true"}}); err != nil { // names the Lima home and data folder
		t.Fatal(err)
	}
	step := limaVM(t, home, "devvm-step-3", map[string]string{"serial.log": "http_proxy=http://devvm:" + key[:40]})
	s.r.logs.look()
	if err := os.RemoveAll(step); err != nil {
		t.Fatal(err)
	}
	s.Check("its VM starts", func() error {
		dir := limaVM(t, home, "devvm-web-2", map[string]string{
			"ha.stderr.log": "HTTPS_PROXY=http://devvm:" + key + "@192.168.5.2:9000\n" + why,
			"ha.stdout.log": `{"status":{"exiting":true}}` + "\n",
			"serial.log":    strings.Repeat("x", limaLogMax) + key + "\nthe kernel's last line\n",
			"serialp.log":   "",
			"lima.yaml":     "password " + key,
		})
		s.r.logs.look()
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return errors.New("it didn't start")
	})
	dirs, _ := os.ReadDir(s.sb.keptLogs())
	if len(dirs) != 1 {
		t.Fatalf("kept %v, want one check's folder:\n%s", dirs, b.String())
	}
	dir := filepath.Join(s.sb.keptLogs(), dirs[0].Name())
	kept, _ := os.ReadDir(dir)
	var names []string
	for _, e := range kept {
		names = append(names, e.Name())
	}
	want := []string{"devvm-step-3_serial.log", "devvm-web-2_ha.stderr.log", "devvm-web-2_ha.stdout.log", "devvm-web-2_serial.log", "upgrade-010_logs_runs_7.log"}
	if !slices.Equal(names, want) {
		t.Errorf("kept %q, want %q", names, want)
	}
	if got := readText(filepath.Join(dir, "devvm-web-2_ha.stderr.log")); !strings.HasSuffix(got, "\n"+why) {
		t.Errorf("the hostagent's error log kept as %q", got)
	}
	if got := readText(filepath.Join(dir, "devvm-web-2_serial.log")); got != "the kernel's last line\n" {
		t.Errorf("a long console's log kept from its first whole line: got %d bytes", len(got))
	}
	if err := NoLeak([]string{key, key[:40]}, dir); err != nil || strings.Contains(b.String(), key) {
		t.Errorf("a proxy password is kept or shown (%v):\n%s", err, b.String())
	}
	for _, want := range []string{strings.TrimSpace(why), dir} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the failure doesn't say %q:\n%s", want, b.String())
		}
	}
	s.r.logs.look()
	if len(s.r.logs.held) != 0 {
		t.Errorf("%d logs held once the check ended, want none", len(s.r.logs.held))
	}
}

// The logs of a Lima home and a data folder that only a background command names are kept too.
func TestHarnessKeepStartedLogs(t *testing.T) {
	s := harnessS(t)
	home, own := t.TempDir(), filepath.Join(t.TempDir(), "download-refused")
	runs := filepath.Join(own, "data", "devvm", "logs", "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	s.Check("its build starts", func() error {
		p, err := s.Start(Cmd{Args: []string{"true"}, Env: []string{"LIMA_HOME=" + home, "XDG_DATA_HOME=" + filepath.Join(own, "data")}})
		if err != nil {
			return err
		}
		<-p.done
		limaVM(t, home, "devvm-img-1", map[string]string{"ha.stderr.log": "why\n"})
		return errors.Join(errors.New("it didn't"), os.WriteFile(filepath.Join(runs, "7.log"), []byte("+ limactl start\n"), 0o600))
	})
	var names []string
	kept, _ := filepath.Glob(filepath.Join(s.sb.keptLogs(), "*", "*"))
	for _, f := range kept {
		names = append(names, filepath.Base(f))
	}
	if want := []string{"devvm-img-1_ha.stderr.log", "download-refused_logs_runs_7.log"}; !slices.Equal(names, want) {
		t.Errorf("kept %q, want %q", names, want)
	}
}

// A log that can't be kept is named, with why: one it can't open, a folder it can't list, one with
// no whole line in its end, and one it can't write. One that's readable by the time the check fails
// is kept, with nothing said, and a passed check's failure isn't a later one's.
func TestHarnessKeepLogsLost(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs files it can't read, and root reads every one")
	}
	home := t.TempDir()
	long := strings.Repeat("x", limaLogMax+1)
	dir := limaVM(t, home, "devvm-web-2", map[string]string{"ha.stderr.log": "why\n", "serial.log": long, "serialv.log": long + "\n"})
	shut := limaVM(t, home, "devvm-shut-3", nil)
	log := filepath.Join(dir, "ha.stderr.log")
	mode := func(path string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, m); err != nil {
			t.Fatal(err)
		}
	}
	sb := &sandbox{work: t.TempDir()}
	l := &logWatch{}
	l.use([]string{"LIMA_HOME=" + home})
	said := func(to string) string {
		var b bytes.Buffer
		keepLogs(sb, l, newOutput(&b), to, time.Time{})
		return b.String()
	}
	mode(log, 0)
	mode(shut, 0)
	t.Cleanup(func() { _ = os.Chmod(shut, 0o700) }) //nolint:gosec // G302: a folder, for its removal
	out := said(filepath.Join(sb.work, "a"))
	for _, p := range []string{log, shut, filepath.Join(dir, "serial.log"), filepath.Join(dir, "serialv.log")} {
		if !strings.Contains(out, p+" isn't kept: ") {
			t.Errorf("doesn't name %s:\n%s", p, out)
		}
	}
	mode(log, 0o600)
	if out := said(filepath.Join(sb.work, "b")); strings.Contains(out, log+" isn't kept") || !strings.Contains(out, "why") {
		t.Errorf("a log it can read now:\n%s", out)
	}
	file := filepath.Join(sb.work, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := said(filepath.Join(file, "c")); !strings.Contains(out, "devvm-web-2_ha.stderr.log isn't kept: ") || strings.Contains(out, "are kept in") {
		t.Errorf("nowhere to keep it:\n%s", out)
	}
	// Its VM is gone before the next check, so no look reads the log again.
	mode(shut, 0o700)
	mode(log, 0)
	l.drop(func(limaLog) bool { return true })
	l.look()
	if len(l.lost) == 0 {
		t.Fatal("the watch read a log it can't open")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	l.forget(time.Now().Add(time.Minute))
	if out := said(filepath.Join(sb.work, "d")); out != "" {
		t.Errorf("a later check's failure says %q", out)
	}
}

// What can't be read in devvm's data folder is named too, with why: a proxy log, a folder in it,
// and the data folder itself. One that isn't there isn't named.
func TestHarnessKeepDevvmLogsLost(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs files it can't read, and root reads every one")
	}
	data := filepath.Join(t.TempDir(), "devvm")
	said := func() string {
		var b bytes.Buffer
		k := &keeper{dir: t.TempDir(), out: newOutput(&b)}
		k.data(data, "own/")
		return b.String()
	}
	if out := said(); out != "" {
		t.Errorf("no data folder: %q", out)
	}
	log, shut := filepath.Join(data, "vms", "web", "proxy.log"), filepath.Join(data, "vms", "shut")
	for _, dir := range []string{filepath.Dir(log), shut} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(log, []byte("refused\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, name string }{
		{log, "own/vms/web/proxy.log"}, {shut, "own/vms/shut"}, {data, data},
	} {
		if err := os.Chmod(c.path, 0); err != nil {
			t.Fatal(err)
		}
		out := said()
		if err := os.Chmod(c.path, 0o700); err != nil { //nolint:gosec // G302: two are folders, for their removal
			t.Fatal(err)
		}
		if !strings.Contains(out, c.name+" isn't kept: ") {
			t.Errorf("doesn't name %s:\n%s", c.name, out)
		}
	}
}

// The watch on Lima's logs finds one soon after it's written, not one from before the run, and
// lets every log go at the run's end.
func TestHarnessFollowLimaLogs(t *testing.T) {
	home := t.TempDir()
	old := limaVM(t, home, "devvm-img-1", map[string]string{"serial.log": "an earlier run's\n"})
	from := time.Now().Add(-time.Minute)
	if err := os.Chtimes(filepath.Join(old, "serial.log"), from.Add(-time.Hour), from.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		l := &logWatch{from: from}
		l.use([]string{"LIMA_HOME=/none", "LIMA_HOME=" + home})
		done := make(chan struct{})
		go l.follow(done)
		limaVM(t, home, "devvm-web-2", map[string]string{"ha.stderr.log": "why\n"})
		time.Sleep(2 * logWatchPoll)
		synctest.Wait()
		if len(l.held) != 1 || filepath.Base(filepath.Dir(l.held[0].path)) != "devvm-web-2" {
			t.Errorf("held %v, want the new VM's log alone", l.held)
		}
		close(done)
		synctest.Wait()
		if len(l.held) != 0 {
			t.Errorf("held %v past the run's end", l.held)
		}
	})
}

// A failed check that wraps no error says so in words.
func TestHarnessNilError(t *testing.T) {
	s := harnessS(t)
	var b bytes.Buffer
	s.r.out = newOutput(&b)
	var none error
	s.r.tail(fmt.Errorf("the answer was %q: %w", "no", none), "", 5)
	if got := b.String(); !strings.Contains(got, `failed: the answer was "no": no error`) || strings.Contains(got, "%!") {
		t.Errorf("printed %q", got)
	}
}

// A check that runs devvm update, itself or through a helper, builds a
// kernel first when Ubuntu has released a newer one, so it's marked
// Builds: a limit from its last time, without that build, would be short.
func TestHarnessUpdatesBuild(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	var funcs []*ast.FuncDecl
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, f)
		for _, d := range f.Decls {
			// A section's own checks are looked at one by one.
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil && !hasCheck(fn.Body) {
				funcs = append(funcs, fn)
			}
		}
	}
	// The functions that run devvm update, themselves or through another.
	helpers := map[string]bool{}
	for more := true; more; {
		more = false
		for _, fn := range funcs {
			if !helpers[fn.Name.Name] && runsUpdate(fn.Body, helpers) {
				helpers[fn.Name.Name], more = true, true
			}
		}
	}
	found := 0
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isCheck(call) || !runsUpdate(call.Args[1], helpers) {
				return true
			}
			found++
			for _, o := range call.Args[2:] {
				if c, ok := o.(*ast.CallExpr); ok && isIdent(c.Fun, "Builds") {
					return true
				}
			}
			t.Errorf("%s: a check runs devvm update, and isn't marked Builds()", fset.Position(call.Pos()))
			return true
		})
	}
	if len(helpers) == 0 || found < 5 {
		t.Errorf("found %d checks that run devvm update, and the helpers %v: this test reads them wrong", found, helpers)
	}
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// isCheck is whether call is an S's Check.
func isCheck(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Check" && len(call.Args) >= 2
}

func hasCheck(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isCheck(call) {
			found = true
		}
		return !found
	})
	return found
}

// runsUpdate is whether n has devvm's update among a command's arguments,
// not devvm tools update's or git submodule update's, or calls one of
// helpers, or names one as a method.
func runsUpdate(n ast.Node, helpers map[string]bool) bool {
	found := false
	args := func(list []ast.Expr) {
		before := ""
		for _, e := range list {
			lit, ok := e.(*ast.BasicLit)
			if !ok {
				before = ""
				continue
			}
			if lit.Value == `"update"` && before != `"tools"` && before != `"submodule"` {
				found = true
			}
			before = lit.Value
		}
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			args(n.Args)
			if id, ok := n.Fun.(*ast.Ident); ok {
				found = found || helpers[id.Name]
			}
		case *ast.CompositeLit:
			args(n.Elts)
		case *ast.SelectorExpr:
			found = found || helpers[n.Sel.Name]
		}
		return !found
	})
	return found
}

// A build's proxy left running is this sandbox's, never another's on this
// host.
func TestHarnessBuildProxyLeft(t *testing.T) {
	p := Paths{Devvm: "/tmp/devvm-go-e2e-1/data/devvm"}
	const at = "/data/devvm/run/builds/devvm-img-0123456789ab/run/build-proxy/proxy.json\n"
	for ps, want := range map[string]string{
		"devvm _proxy -config /tmp/devvm-go-e2e-1" + at:                                             "broker",
		"devvm _proxy-child -for /tmp/devvm-go-e2e-1" + at:                                          "child",
		"devvm _proxy -config /tmp/devvm-go-e2e-2" + at:                                             "",
		"devvm _proxy-child -for /tmp/devvm-go-e2e" + at:                                            "",
		"devvm _proxy -config /tmp/devvm-go-e2e-1/data/devvm/vms/devvm-desk/run/proxy/proxy.json\n": "",
	} {
		if got := p.buildProxyLeft(ps); got != want {
			t.Errorf("%s: %q, want %q", ps, got, want)
		}
	}
}

// A folder an earlier run's killed resolve left, which a kept sandbox still
// has, is neither this resolve's folder nor what it left.
func TestHarnessResolveWatch(t *testing.T) {
	for name, tc := range map[string]struct {
		inTmp, inData, stays bool
		want                 string
	}{
		"in the data folder, and gone": {inData: true},
		"none made":                    {want: "had no folder"},
		"one left":                     {inData: true, stays: true, want: "left: "},
		"one in /tmp":                  {inTmp: true, inData: true, want: "worked in"},
	} {
		t.Run(name, func(t *testing.T) {
			mkdir := func(dir, name string) string {
				p := filepath.Join(dir, name)
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
				return p
			}
			tmpDir, dataDir := t.TempDir(), t.TempDir()
			mkdir(tmpDir, "devvm-tools.old")
			old := mkdir(dataDir, "devvm-tools.old")
			tmp, data := watchResolve(tmpDir), watchResolve(dataDir)
			var made []string
			if tc.inTmp {
				made = append(made, mkdir(tmpDir, "devvm-tools.new"))
			}
			if tc.inData {
				made = append(made, mkdir(dataDir, "devvm-tools.new"))
			}
			tmp.look()
			data.look()
			if !tc.stays {
				for _, p := range made {
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
				}
			}
			tmp.look()
			data.look()
			err := resolvedIn(tmp, data)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), old) {
				t.Errorf("an earlier run's folder is blamed: %v", err)
			}
		})
	}
}

// Where a kernel's packages came from is checked only for a build that
// downloaded them, or that names no run log, not for a run that built
// none, one that made no kernel, or one that took them from devvm's cache.
func TestHarnessFromArchive(t *testing.T) {
	const built = "==> building_image image=base key=0123456789ab\n"
	const bundle = "+ limactl shell --start=false x sudo bash -s -- bundle 20261222T000000Z\n"
	const get = "Get:1 %s resolute-updates/main arm64 linux-modules-7.0.0-56-generic arm64 7.0.0-56.56 [41 MB]\n"
	archive := fmt.Sprintf(get, "http://ports.ubuntu.com/ubuntu-ports")
	for name, c := range map[string]struct {
		out, log  string
		skip, bad bool
	}{
		"no build":       {out: "==> image_current image=base\n", log: bundle + archive, skip: true},
		"no run log":     {out: built, bad: true},
		"no kernel":      {log: archive, skip: true},
		"from the cache": {log: bundle + "Get:1" + replayed + "./ InRelease\n", skip: true},
		"from the cache's share": {
			log: bundle + "Get:1 copy:/mnt/devvm-packages ./ linux-modules-7.0.0-56-generic 7.0.0-56.56 [41 MB]\n", skip: true,
		},
		"the archive":          {log: bundle + archive},
		"the snapshot service": {log: bundle + archive + fmt.Sprintf(get, "https://snapshot.ubuntu.com/ubuntu/20261222T000000Z"), bad: true},
		"no download":          {log: bundle, bad: true},
	} {
		if c.out == "" {
			c.out = built
		}
		if why := noArchive(c.out, c.log); (why != "") != c.skip {
			t.Errorf("%s: skipped for %q", name, why)
		}
		if err := modulesFromArchive(c.log); !c.skip && (err != nil) != c.bad {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The slim section's bundle is the current one, whatever base's record
// names, once the VM boots it.
func TestHarnessBooted(t *testing.T) {
	s := harnessS(t)
	sv := kernelRun{&slimVMs{s: s}}
	write := func(file, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const vm = "devvm-slim-0123456789abcd"
	vmJSON := filepath.Join(s.Paths.VMDir(vm), "vm.json")
	write(vmJSON, `{"kernel": {"boot": {"bundle": "bbbbbbbbbbbb"}}}`)
	if b, err := sv.booted(vm); err == nil {
		t.Errorf("with no current bundle, %q", b)
	}
	write(filepath.Join(s.Paths.Images, "aaaaaaaaaaaa", "record.json"), `{"kernel": "aaaaaaaaaaaa"}`)
	write(filepath.Join(s.Paths.Images, "kernel.json"), `{"current": "bbbbbbbbbbbb", "snapshot": "20261222T000000Z"}`)
	if b, err := sv.booted(vm); err != nil || b != "bbbbbbbbbbbb" {
		t.Errorf("booted %q, %v", b, err)
	}
	write(vmJSON, `{"kernel": {"boot": {"bundle": "aaaaaaaaaaaa"}}}`)
	if b, err := sv.booted(vm); err == nil {
		t.Errorf("a VM on another bundle: %q", b)
	}
}

// The slim section's kernel checks put back the kernel pin they started
// from, as a failed update back would leave an older snapshot's current
// for the next run; with no pin, they write none.
func TestHarnessKeepPin(t *testing.T) {
	s := harnessS(t)
	sv := kernelRun{&slimVMs{s: s}}
	file := filepath.Join(s.Paths.Images, "kernel.json")
	if err := os.MkdirAll(s.Paths.Images, 0o700); err != nil {
		t.Fatal(err)
	}
	none := sv.keepPin()
	none()
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("with none to keep, a pin was written: %v", err)
	}
	const own = `{"current": "aaaaaaaaaaaa", "snapshot": "20261128T000000Z"}`
	if err := os.WriteFile(file, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	// The update back writes the same bundle again, with when it was made
	// and what it replaced: that's the pin they started from, kept as it is.
	putBack := sv.keepPin()
	const again = `{"current": "aaaaaaaaaaaa", "snapshot": "20261128T000000Z", "made": "2026-12-02T10:00:00Z", "replaced": "bbbbbbbbbbbb"}`
	if err := os.WriteFile(file, []byte(again), 0o600); err != nil {
		t.Fatal(err)
	}
	putBack()
	if got := readText(file); got != again {
		t.Errorf("the same bundle's pin was written over: %s", got)
	}
	if err := os.WriteFile(file, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	putBack = sv.keepPin()
	if err := os.WriteFile(file, []byte(`{"current": "bbbbbbbbbbbb", "snapshot": "`+oldSnapshot+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	putBack()
	if got := readText(file); got != own {
		t.Errorf("the pin is %s, not the one the checks started from", got)
	}
}
