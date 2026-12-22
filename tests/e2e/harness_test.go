//go:build e2e

package e2e

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/registry"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/ports"
)

// The harness's own tests, which need no VM: mise run test runs them
// (go test -tags e2e -run '^TestHarness' ./tests/e2e).

func TestHarnessOptions(t *testing.T) {
	secs := []section{{name: "images"}, {name: "gc"}, {name: "desktop"}, {name: "from"}}
	for _, tc := range []struct {
		args    []string
		sel     []string
		every   bool
		wantErr string
	}{
		{args: nil, sel: []string{"images", "gc"}},
		{args: []string{"--only", "desktop,gc"}, sel: []string{"gc", "desktop"}},
		{args: []string{"--from"}, sel: []string{"images", "gc", "desktop", "from"}, every: true},
		{args: []string{"--only=from"}, sel: []string{"from"}, every: true},
		{args: []string{"--only=nope"}, wantErr: `no section "nope"`},
		{args: []string{"--slots=2", "--slot=1"}, wantErr: "--slots runs from slot 0"},
		{args: []string{"--slots", "10"}, wantErr: "1 to 9"},
		{args: []string{"--slot", "10"}, wantErr: "0 to 9"},
		{args: []string{"--newest-base", "--slot=1"}, wantErr: "sandbox of its own"},
		{args: []string{"--state", "here"}, wantErr: "--state takes"},
		{args: []string{"--state", "/x", "--slots=2"}, wantErr: "--state takes"},
		{args: []string{"--state", "/x", "--only", "desktop"}, sel: []string{"desktop"}},
		{args: []string{"--legacy"}, sel: []string{"desktop"}},
		{args: []string{"--legacy", "--only", "desktop"}, sel: []string{"desktop"}, every: false},
		{args: []string{"--legacy", "--only", "gc"}, wantErr: "--legacy runs"},
		{args: []string{"--legacy", "--from"}, wantErr: "--legacy runs legacy VMs"},
	} {
		fs := flag.NewFlagSet("e2e", flag.ContinueOnError)
		registerFlags(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		o, err := readOptions(fs, secs)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%v: got %v, want an error with %q", tc.args, err, tc.wantErr)
			}
			continue
		}
		if err != nil || !slices.Equal(o.sel, tc.sel) || o.every != tc.every {
			t.Errorf("%v: got %v %v every=%v, want %v every=%v", tc.args, o.sel, err, o.every, tc.sel, tc.every)
		}
	}
}

// A failed git's error carries the end of its stderr, on one line and
// bounded; another command's carries nothing more.
func TestHarnessGitSaid(t *testing.T) {
	long := strings.Repeat("x", gitSaidMax+50)
	for _, c := range []struct{ prog, stderr, want string }{
		{"git", "fatal: cannot lock ref 'HEAD'\n", " (git said: fatal: cannot lock ref 'HEAD')"},
		{"/usr/bin/git", "hint: a\nfatal:  b\n", " (git said: hint: a fatal: b)"},
		{"git", "", ""},
		{"devvm", "devvm: no\n", ""},
		{"git", long, " (git said: …" + long[50:] + ")"},
	} {
		if got := gitSaid(c.prog, c.stderr); got != c.want {
			t.Errorf("gitSaid(%q, %q) = %q", c.prog, c.stderr, got)
		}
	}
}

// A limactl command with an empty argument, or a start or create that
// names no VM, fails with errNo and never runs, so no check makes Lima's
// VM "default"; one that names its VM runs.
func TestHarnessLimaNamesNone(t *testing.T) {
	for _, c := range []struct {
		args []string
		none bool
	}{
		{[]string{"start", "--tty=false", ""}, true},
		{[]string{"start", "--tty=false"}, true},
		{[]string{"start"}, true},
		{[]string{"create", "--tty=false", "--mount-none"}, true},
		{[]string{"stop", ""}, true},
		{[]string{"shell", "--workdir", "/", "", "bash", "-lc", "true"}, true},
		{[]string{"start", "--tty=false", "devvm-web-0123456789abcd"}, false},
		{[]string{"create", "--tty=false", "--mount-none", "--name=devvm-img-0123456789ab", "-"}, false},
		{[]string{"clone", "--tty=false", "--mount-none", "devvm-img-0123456789ab", "check"}, false},
		{[]string{"list", "-q"}, false},
		{nil, false},
	} {
		if got := limaNamesNone(c.args); got != c.none {
			t.Errorf("limaNamesNone(%q) = %v, want %v", c.args, got, c.none)
		}
	}
	s := harnessS(t)
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	if err := exectest.WriteFile(filepath.Join(bin, "limactl"), []byte("#!/bin/sh\necho \"$@\" >> "+ran+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := s.Limactl("start", "--tty=false", ""); !errors.Is(err, errNo) {
		t.Errorf("limactl start with an empty name: got %v, want errNo", err)
	}
	if _, err := s.Run(Cmd{Args: []string{"limactl", "start", "--tty=false"}}); !errors.Is(err, errNo) {
		t.Errorf("limactl start with no name: got %v, want errNo", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("limactl ran for a command that names no VM: %v", err)
	}
	if _, err := s.Limactl("start", "--tty=false", "devvm-web-0123456789abcd"); err != nil {
		t.Fatalf("limactl start with a name: %v", err)
	}
	if b, _ := os.ReadFile(ran); string(b) != "start --tty=false devvm-web-0123456789abcd\n" {
		t.Errorf("limactl ran with %q", b)
	}
}

func TestHarnessNewestTier(t *testing.T) {
	o := options{every: true, newest: true}
	if got := o.tier(); got != "features-newest" {
		t.Errorf("tier: got %q", got)
	}
}

func TestHarnessState(t *testing.T) {
	f := filepath.Join(t.TempDir(), "vm.json")
	body := `{"name": "devvm-a-0123456789abcd", "chain": "base=ab", "layers": ["docker", "nix"], "none": [],
		"net": {"tier": "allowlist", "on": true}, "links": {"links": [{"name": "db", "port": 80}]}}`
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"name": "devvm-a-0123456789abcd", "chain": "base=ab", "layers": "docker nix", "none": "",
		"net.tier": "allowlist", "net.on": "true", "links.links.0.name": "db", "links.links.0.port": "80",
	}
	if got := readState(f); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := readState(filepath.Join(t.TempDir(), "none.json")); len(got) != 0 {
		t.Errorf("a missing file: got %v", got)
	}
}

func TestHarnessPlan(t *testing.T) {
	dir := t.TempDir()
	secs := []section{
		{name: "a", guess: 100},
		{name: "b", guess: 300},
		{name: "c", guess: 200},
		{name: "from", guess: 50},
		{name: "link", guess: 500},
	}
	// a's last complete run took 400 s, more than its guess.
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x\t300\ny\t100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := options{sel: []string{"a", "b", "c", "from", "link"}, slots: 2}
	// from+link (550) first, then a (400), b (300), c (200).
	want := map[int][]string{0: {"c", "from", "link"}, 1: {"a", "b"}}
	if got := plan(o, dir, secs); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	o = options{sel: []string{"a"}, slots: 3}
	if got := plan(o, dir, secs); !reflect.DeepEqual(got, map[int][]string{0: {"a"}}) {
		t.Errorf("one section: got %v", got)
	}
}

func TestHarnessLimitsAndLeft(t *testing.T) {
	r := &runner{last: []string{"quick\t10", "slow\t100", "slow\t50", "end\t20"}, later: time.Minute}
	for _, tc := range []struct {
		label  string
		builds bool
		want   time.Duration
	}{
		{"quick", false, limitFloor},
		{"slow", false, 300 * time.Second},
		{"new", false, limitDefault},
		{"quick", true, limitBuild},
	} {
		if got := r.limitOf(tc.label, tc.builds); got != tc.want {
			t.Errorf("limitOf(%q, %v): got %v, want %v", tc.label, tc.builds, got, tc.want)
		}
	}
	if left, ok := r.left("quick"); !ok || left != 170*time.Second+time.Minute {
		t.Errorf("left after quick: got %v %v", left, ok)
	}
	if _, ok := r.left("new"); ok {
		t.Error("left after a check with no time: want none")
	}
}

// A run's setup deletes the settings an earlier run saved, such as
// default agents a run that stopped part way chose, so none carries over;
// a --reuse run keeps them, and a sandbox with none is fine.
func TestHarnessResetsSettings(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		sb := &sandbox{work: t.TempDir()}
		if err := resetSettings(sb.devvmDir(), reuse); err != nil {
			t.Fatalf("no settings (reuse %v): %v", reuse, err)
		}
		f := filepath.Join(sb.devvmDir(), "settings.json")
		if err := os.MkdirAll(sb.devvmDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(`{"agents": ["codex"]}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := resetSettings(sb.devvmDir(), reuse); err != nil {
			t.Fatalf("reuse %v: %v", reuse, err)
		}
		if _, err := os.Stat(f); reuse != (err == nil) {
			t.Errorf("reuse %v: settings.json kept is %v, want %v", reuse, err == nil, reuse)
		}
	}
}

func TestHarnessCountGuard(t *testing.T) {
	sb := &sandbox{tdir: t.TempDir()}
	f := filepath.Join(sb.tdir, "gc")
	if err := os.WriteFile(f, []byte("a\t1\nb\t2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f+".sum", []byte("go x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &runner{ctx: t.Context(), sb: sb, sum: "go x", cur: "gc", last: readTimings(f), timings: []string{"a\t3"}}
	r.sectionEnd()
	if len(r.short) != 1 || !strings.Contains(r.short[0], "gc ran 1 checks, but its last complete run ran 2") {
		t.Errorf("fewer checks with the same sources: got %v", r.short)
	}
	// Other sources set the count afresh.
	r = &runner{ctx: t.Context(), sb: sb, sum: "go y", cur: "gc", last: readTimings(f), timings: []string{"a\t3"}}
	r.sectionEnd()
	if len(r.short) != 0 || !slices.Equal(readTimings(f), []string{"a\t3"}) {
		t.Errorf("other sources: got %v %v", r.short, readTimings(f))
	}
	if b, _ := os.ReadFile(f + ".sum"); string(b) != "go y\n" {
		t.Errorf("sum: got %q", b)
	}
}

// A check's command past its window's limit: its process group gets TERM,
// and the window says why it ran out.
func TestHarnessTimeLimit(t *testing.T) {
	sb := &sandbox{work: t.TempDir(), env: os.Environ()}
	var b strings.Builder
	r := &runner{ctx: t.Context(), out: newOutput(&b), sb: sb, mark: time.Now()}
	s := &S{r: r, sb: sb}
	w := r.open(300*time.Millisecond, "check")
	start := time.Now()
	res, err := s.Run(Cmd{Args: []string{"sh", "-c", "echo started; sleep 30 & wait; echo late"}})
	if err == nil || time.Since(start) > 10*time.Second || strings.Contains(res.Out, "late") || !res.Has("started") {
		t.Errorf("got %q %v after %v, want it stopped at once", res.Out, err, time.Since(start))
	}
	why, ok := timedOut(w)
	if !ok || !strings.Contains(why, "the check ran past its limit of 0m00s") {
		t.Errorf("timedOut: got %q %v", why, ok)
	}
	if !strings.Contains(b.String(), "time limit reached (0m00s): stopping what the check started") {
		t.Errorf("output: got %q", b.String())
	}
	if _, ok := timedOut(r.open(time.Hour, "setup")); ok {
		t.Error("a new window: want it in time")
	}
}

// A check that needs a feature the backend lacks (none, or emulated but
// unreviewed) is skipped, titled and counted, its function never run; one
// whose features the backend has runs. The fake doctor answers once a run.
func TestHarnessNeeds(t *testing.T) {
	sb := &sandbox{work: t.TempDir(), env: os.Environ()}
	var b strings.Builder
	r := &runner{ctx: t.Context(), out: newOutput(&b), sb: sb, mark: time.Now(), total: "?"}
	asked := 0
	doctor := func() (Res, error) {
		asked++
		return Res{Stdout: `{"backend": "fake", "features": {"fake": {"ports": "native", "ports-all": "emulated", "link": "none", "nix-layer": "unreviewed"}}}`}, nil
	}
	if _, ok := r.lacks([]backend.Feature{backend.FeaturePorts}, doctor); ok {
		t.Fatal("ports: want it there")
	}
	r.open(time.Hour, "setup")
	s := &S{r: r, sb: sb}
	ran := 0
	run := func() error { ran++; return nil }
	s.Needing(backend.FeatureLink).Check("a link reaches its target", run)
	s.Check("nix runs", run, Needs(backend.FeatureNixLayer))
	s.Needing(backend.FeaturePorts).Check("a port reaches this machine", run, Needs(backend.FeaturePortsAll))
	if _, ok := r.lacks([]backend.Feature{backend.FeatureLink}, doctor); !ok || asked != 1 {
		t.Errorf("link: want it lacking, doctor asked once (%d)", asked)
	}
	for _, want := range []string{
		"SKIP  [1/?] a link reaches its target (the fake backend has no link)",
		"SKIP  [2/?] nix runs (the fake backend has no nix-layer)",
		"PASS  [3/?] a port reaches this machine",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output: want %q in\n%s", want, b.String())
		}
	}
	if ran != 1 || r.skipped != 2 || r.pass != 1 {
		t.Errorf("ran %d, skipped %d, passed %d: want 1, 2, 1", ran, r.skipped, r.pass)
	}
}

func TestHarnessAnonymous(t *testing.T) {
	in := `{"dir":"/Users/x/p","comment":"X Y","timezone":"Europe/Paris","env":{"A":"1","B":"2"}}`
	want := `{"dir":"/home/me/p","comment":"me","timezone":"UTC","env":{"NAME":"value"}}`
	if got := anonymous(in, "/Users/x"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestHarnessEnviron(t *testing.T) {
	got := environ([]string{"PATH=/bin", "SSH_AUTH_SOCK=/a", "DEVVM_MESSAGES=names", "LIMA_HOME=/mine", "GIT_DIR=/repo/.git", "GIT_CONFIG_PARAMETERS=x"},
		map[string]string{"LIMA_HOME": "/sandbox", "A": "1"})
	if want := []string{"PATH=/bin", "A=1", "LIMA_HOME=/sandbox"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// No two sandboxes, of every slot and --newest-base's, have a port in
// common that their devvms choose from, whatever your environment says:
// each has as many ssh ports as a user's devvm, and a range for the rest.
// All are above the ports only root has and below the CLI tests'
// sandboxes', which are below the ones a user's devvm chooses, and none
// is one browsers refuse, where a user's VMs' ssh is.
func TestHarnessHostPorts(t *testing.T) {
	t.Setenv("DEVVM_SSH_PORTS", "1719")
	t.Setenv("DEVVM_PORT_RANGE", "20000-20001")
	const cliPortsLo = 10000 // internal/cli's sandboxPortsLo
	runs := []options{{newest: true}}
	for k := range slotMax + 1 {
		runs = append(runs, options{slot: k})
	}
	owner := map[int]string{}
	for _, p := range ports.SSHPorts() {
		owner[p] = "browsers' list"
	}
	for _, o := range runs {
		name := fmt.Sprintf("slot %d, newest %v", o.slot, o.newest)
		sb, err := newSandbox(o)
		if err != nil {
			t.Fatal(err)
		}
		// As devvm reads them.
		var given registry.Overrides
		for _, kv := range sb.env {
			switch k, v, _ := strings.Cut(kv, "="); k {
			case "DEVVM_SSH_PORTS":
				given.SSHPorts += v
			case "DEVVM_PORT_RANGE":
				given.PortRange += v
			}
		}
		ssh, rest := given.SSHList(), given.Range()
		if len(ssh) != len(ports.SSHPorts()) || !slices.Equal(ssh, sb.ssh) {
			t.Errorf("%s: ssh ports %v, want %d, the sandbox's %v", name, ssh, len(ports.SSHPorts()), sb.ssh)
		}
		if rest.Hi-rest.Lo+1 != portRange {
			t.Errorf("%s: the range of the rest is %v", name, rest)
		}
		for p := rest.Lo; p <= rest.Hi; p++ {
			ssh = append(ssh, p)
		}
		for _, p := range ssh {
			if had := owner[p]; had != "" || p < 1024 || p >= cliPortsLo {
				t.Errorf("%s: port %d is out of bounds or %q has it", name, p, had)
			}
			owner[p] = name
		}
	}
}

// One run at a time has the lock on the ports browsers refuse: another
// waits, saying for what, and gets it once it's let go, with a new window
// and none of the wait in its next check's time.
func TestHarnessWaitLock(t *testing.T) {
	f := filepath.Join(t.TempDir(), "ports.lock")
	first := harnessS(t)
	release, err := waitLock(first, f, "another run")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		second := harnessS(t)
		var b strings.Builder
		second.r.out = newOutput(&b)
		was, began := second.r.open(limitBuild, "setup"), time.Now()
		got := make(chan error, 1)
		go func() {
			r, err := waitLock(second, f, "another run")
			if err == nil {
				r()
			}
			got <- err
		}()
		time.Sleep(2 * limitBuild)
		synctest.Wait()
		select {
		case err := <-got:
			t.Fatalf("got the lock while it's held: %v", err)
		default:
		}
		release()
		if err := <-got; err != nil {
			t.Fatal(err)
		}
		if out := b.String(); out != "  NOTE  waiting for another run\n" {
			t.Errorf("said %q, want the wait once and no time limit", out)
		}
		if second.r.window() == was || second.r.window().ctx.Err() != nil || second.r.mark.Before(began.Add(2*limitBuild)) {
			t.Error("the wait counts against the next check")
		}
		second.r.window().cancel()
	})
}

// The locks on what every sandbox on a machine shares, the ports browsers
// refuse and Codex's login port, are the machine's: in no slot's or
// --newest-base's folder, and each its own, so the two sections that
// take them can run at once.
func TestHarnessHostLocks(t *testing.T) {
	locks := []string{realPortsLock, codexPortLock}
	if locks[0] == locks[1] {
		t.Fatalf("one lock, %s, for both", locks[0])
	}
	for _, f := range locks {
		for k := range 10 {
			if strings.HasPrefix(f, slotWork(k)+"/") {
				t.Errorf("%s is in slot %d's folder", f, k)
			}
		}
		if strings.HasPrefix(f, slotWork(0)+"-newest/") || filepath.Dir(f) != filepath.Dir(workBase) {
			t.Errorf("%s isn't beside every sandbox's folder", f)
		}
	}
}

// The sandbox's git has an identity of its own, whatever the host's git
// config holds, so the harness's commits and annotated tags work on a
// host with none, and yours never goes into them.
func TestHarnessGitIdentity(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "mine")
	sb, err := newSandbox(options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"GIT_AUTHOR_NAME=devvm e2e", "GIT_AUTHOR_EMAIL=e2e@devvm.invalid", "GIT_COMMITTER_NAME=devvm e2e", "GIT_COMMITTER_EMAIL=e2e@devvm.invalid"} {
		if !slices.Contains(sb.env, kv) {
			t.Errorf("no %s", kv)
		}
	}
	if slices.Contains(sb.env, "GIT_AUTHOR_NAME=mine") {
		t.Error("the host's identity is in the sandbox")
	}
}

// --state keeps the whole sandbox in its folder, under the slot's lock and
// one of the folder's own, and never in a folder a slot uses.
func TestHarnessStateFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "e2e")
	t.Setenv("DEVVM_E2E_LIMA_HOME", filepath.Join(t.TempDir(), "lima"))
	sb, err := newSandbox(options{state: dir, slots: 1, slot: 2})
	if err != nil {
		t.Fatal(err)
	}
	if sb.work != dir || sb.lima != filepath.Join(dir, "lima") || !strings.HasPrefix(sb.data(), dir+"/") || !strings.HasPrefix(sb.config(), dir+"/") {
		t.Errorf("its folders: %s, %s, %s, %s", sb.work, sb.lima, sb.data(), sb.config())
	}
	if got, want := sb.lockFiles(), []string{slotWork(2) + ".lock", filepath.Join(dir, "e2e.lock")}; !slices.Equal(got, want) {
		t.Errorf("locks %q, want %q", got, want)
	}
	for _, bad := range []string{slotWork(0), slotWork(3), slotWork(1) + "/x", slotWork(0) + "-newest", slotLima(0), slotLima(2), filepath.Dir(slotLima(0)), "/"} {
		if _, err := newSandbox(options{state: bad, slots: 1}); err == nil {
			t.Errorf("--state %s: not refused", bad)
		}
	}
}

func TestHarnessOutput(t *testing.T) {
	if got := mins(187 * time.Second); got != "3m07s" {
		t.Errorf("mins: got %q", got)
	}
	if got := counts(3, 1, 2, 1); got != "3 passed, 1 failed, 2 skipped, 1 retried" {
		t.Errorf("counts: got %q", got)
	}
	log := filepath.Join(t.TempDir(), "e2e.log")
	if err := os.WriteFile(log, []byte("one\ntw"), 0o600); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	out := newOutput(&b)
	sr := &slotRun{k: 2, log: log}
	sr.show(out, false)
	if err := os.WriteFile(log, []byte("one\ntwo\nthr"), 0o600); err != nil {
		t.Fatal(err)
	}
	sr.show(out, false)
	sr.show(out, true)
	if want := "[2] one\n[2] two\n[2] thr\n"; b.String() != want {
		t.Errorf("show: got %q, want %q", b.String(), want)
	}
	if got := lastLine(log); got != "thr" {
		t.Errorf("lastLine: got %q", got)
	}
}

func TestHarnessLeftovers(t *testing.T) {
	list := "devvm-img-0123abcd\ndevvm-x-0123456789abcd\nmine\ndevvm-img-ffee\n"
	if got, want := leftoverVMs(list), []string{"devvm-x-0123456789abcd"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := leftoverVMs("devvm-img-a\n"); len(got) != 0 {
		t.Errorf("images only: got %v", got)
	}
}

func TestHarnessProjectVMs(t *testing.T) {
	p := Paths{Devvm: t.TempDir()}
	for h, body := range map[string]string{
		"a": `{"name": "devvm-lib-a", "dir": "/w/p/web/src/lib"}`,
		"b": `{"name": "devvm-web-b", "dir": "/w/p/web"}`,
		"c": `{"name": "devvm-webx-c", "dir": "/w/p/webx"}`,
		"d": `{"name": "devvm-o-d", "dir": "/elsewhere"}`,
	} {
		d := filepath.Join(p.Devvm, "vms", h)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "vm.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := projectVMs(p, "/w/p/web")
	slices.Sort(got)
	if want := []string{"devvm-lib-a", "devvm-web-b"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// repin deletes a sandbox's Ubuntu pin that names a release other than
// e2eUbuntuRelease, or doesn't parse, so the next build pins
// e2eUbuntuRelease, and keeps e2eUbuntuRelease's.
func TestHarnessRepin(t *testing.T) {
	for _, tc := range []struct {
		name string
		pin  string // "" for none
		kept bool
	}{
		{name: "no pin"},
		{name: "the pinned release", pin: `{"release": "` + e2eUbuntuRelease + `"}`, kept: true},
		{name: "another release", pin: `{"release": "release-20200101"}`},
		{name: "a record that doesn't parse", pin: `{"release":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			images := filepath.Join(t.TempDir(), "images")
			if tc.pin != "" {
				if err := os.MkdirAll(images, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ubuntuPin(images), []byte(tc.pin), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := repin(images); err != nil {
				t.Fatalf("repin: %v", err)
			}
			_, err := os.Stat(ubuntuPin(images))
			if kept := err == nil; kept != tc.kept {
				t.Errorf("pin kept: %v, want %v (stat: %v)", kept, tc.kept, err)
			}
		})
	}
}
