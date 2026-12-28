package skiptest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// recorder is a testing.TB that records how a test ended, in place of
// ending it.
type recorder struct {
	testing.TB
	skipped, failed string
}

// ended is what the recorder panics with where a test would end.
type ended struct{}

func (r *recorder) Helper() {}

func (r *recorder) Skip(args ...any) {
	r.skipped = fmt.Sprint(args...)
	panic(ended{})
}

func (r *recorder) Fatal(args ...any) {
	r.failed = fmt.Sprint(args...)
	panic(ended{})
}

func (r *recorder) Fatalf(format string, args ...any) { r.Fatal(fmt.Sprintf(format, args...)) }

// record is how f's test ends.
func record(f func(testing.TB)) (r *recorder) {
	r = &recorder{}
	defer func() {
		if p := recover(); p != nil && p != (ended{}) {
			panic(p)
		}
	}()
	f(r)
	return r
}

// linuxHost is an unprivileged Linux host with git alone, and REAL set.
func linuxHost() host {
	return host{
		goos: "linux", goarch: "arm64", uid: 1000,
		hasTool: func(name string) bool { return name == "git" },
		getenv:  func(name string) string { return map[string]string{"REAL": "1"}[name] },
	}
}

// TestSkipChecks checks that a condition skips where it holds, with the
// message the skip report reads, and fails the test where it doesn't.
func TestSkipChecks(t *testing.T) {
	root, short, withCgo := linuxHost(), linuxHost(), linuxHost()
	root.uid, short.short, withCgo.cgo = 0, true, true
	mac := linuxHost()
	mac.goos = "darwin"
	for _, tc := range []struct {
		c     Cond
		text  string
		holds host
		fails host // no host fails a told condition
	}{
		{OS("linux"), "os:linux", linuxHost(), mac},
		{NotOS("linux"), "os:!linux", mac, linuxHost()},
		{Arch("arm64"), "arch:arm64", linuxHost(), host{goarch: "amd64"}},
		{NotArch("amd64"), "arch:!amd64", linuxHost(), host{goarch: "amd64"}},
		{Root(), "root", root, linuxHost()},
		{NotRoot(), "not-root", linuxHost(), root},
		{NoTool("jq"), "no-tool:jq", linuxHost(), host{hasTool: func(string) bool { return true }}},
		{Short(), "short", short, linuxHost()},
		{Build("cgo"), "build:cgo", withCgo, linuxHost()},
		{Helper("CHILD"), "helper:CHILD", linuxHost(), host{getenv: func(string) string { return "1" }}},
		{RealTools("OTHER"), "real-tools:OTHER", linuxHost(), host{getenv: func(string) string { return "1" }}},
		{OwnRun("SITE"), "own-run:SITE", linuxHost(), host{getenv: func(string) string { return "1" }}},
		{E2E("VM"), "e2e:VM", linuxHost(), host{getenv: func(string) string { return "1" }}},
		{ReplacedByReal("REAL"), "replaced-by-real:REAL", linuxHost(), host{getenv: func(string) string { return "" }}},
		{GuestOffLinux(), "guest-off-linux", mac, linuxHost()},
		{NotOS("darwin").And(NotArch("amd64")), "os:!darwin,arch:!amd64", linuxHost(), mac},
	} {
		r := record(func(t testing.TB) { tc.holds.skip(t, tc.c, "it needs that") })
		if want := "skiptest: " + tc.text + ": it needs that"; r.skipped != want || r.failed != "" {
			t.Errorf("%s where it holds: skipped %q, failed %q; want the skip %q", tc.text, r.skipped, r.failed, want)
		}
		r = record(func(t testing.TB) { tc.fails.skip(t, tc.c, "it needs that") })
		if r.skipped != "" || !strings.Contains(r.failed, "doesn't hold here") {
			t.Errorf("%s where it doesn't hold: skipped %q, failed %q; want a failure", tc.text, r.skipped, r.failed)
		}
	}
}

// told are the conditions that the test finds out itself.
func told() []Cond {
	return []Cond{
		UsernsBlocked(), ToolLacks("tar", "gnu"), FSLacks("case-folding"), HostLacks("kvm"),
		HostConfig("git-system-config"), Build("test-build"), BackendLacks("restart"), CarryShard(),
	}
}

// TestTold checks that a told condition skips on the test's word.
func TestTold(t *testing.T) {
	for _, c := range told() {
		if r := record(func(t testing.TB) { Skip(t, c, "found") }); r.skipped != Marker+c.String()+": found" {
			t.Errorf("%s: skipped %q, failed %q", c, r.skipped, r.failed)
		}
	}
}

// TestSkipRefuses checks that a skip with no condition, one with a value
// that its condition doesn't take and one without a reason of one line
// each fail the test.
func TestSkipRefuses(t *testing.T) {
	for name, skip := range map[string]func(testing.TB){
		"no condition":    func(t testing.TB) { Skip(t, Cond{}, "x") },
		"no reason":       func(t testing.TB) { Skip(t, CarryShard(), " ") },
		"a long reason":   func(t testing.TB) { Skip(t, CarryShard(), "x\ny") },
		"a value's space": func(t testing.TB) { Skip(t, NoTool("a b"), "x") },
		"no value":        func(t testing.TB) { Skip(t, FSLacks(""), "x") },
	} {
		if r := record(skip); r.failed == "" || r.skipped != "" {
			t.Errorf("%s: skipped %q, failed %q; want a failure", name, r.skipped, r.failed)
		}
	}
}

// TestNeedTool checks that a tool that's there is found and one that isn't
// skips the test.
func TestNeedTool(t *testing.T) {
	if r := record(func(t testing.TB) { NeedTool(t, "no-such-tool-here") }); !strings.HasPrefix(r.skipped, Marker+"no-tool:no-such-tool-here: ") {
		t.Errorf("a missing tool: skipped %q, failed %q", r.skipped, r.failed)
	}
	var p string
	if r := record(func(t testing.TB) { p = NeedTool(t, "go") }); p == "" || r.skipped+r.failed != "" {
		t.Errorf("go, which runs these tests: %q, skipped %q, failed %q", p, r.skipped, r.failed)
	}
}

// TestHost checks that the host is this process's.
func TestHost(t *testing.T) {
	t.Setenv("SKIPTEST_SET", "1")
	h := hostOf()
	if h.goos != runtime.GOOS || h.goarch != runtime.GOARCH || h.getenv("SKIPTEST_SET") != "1" || !h.hasTool("go") || h.hasTool("no-such-tool-here") {
		t.Errorf("%+v isn't this host", h)
	}
}

// TestParse checks that each condition reads back as it's written, and
// that what isn't one is refused.
func TestParse(t *testing.T) {
	for _, c := range append(told(), OS("darwin"), NotOS("linux"), Arch("arm64"), NotArch("amd64"), Root(), NotRoot(), NoTool("ssh-keygen"),
		Short(), Helper("A_B"), RealTools("A"), ReplacedByReal("A"), OwnRun("A"), E2E("A"), GuestOffLinux(), NotOS("darwin").And(NotOS("linux"))) {
		got, err := Parse(c.String())
		if err != nil || got.String() != c.String() {
			t.Errorf("Parse(%q): %s, %v", c, got, err)
		}
	}
	for _, s := range []string{"", "nope", "os", "os:", "os:a b", "root:x", "root:", "short,", ",short", "tool-lacks:tar", "no-tool:a:b", "arch:!!x"} {
		if c, err := Parse(s); err == nil {
			t.Errorf("Parse(%q): %s, want an error", s, c)
		}
	}
}

// TestFromScript checks what each of testscript's conditions means here,
// and that one that says no reason to skip is refused.
func TestFromScript(t *testing.T) {
	for in, want := range map[string]string{
		"[!darwin] [!linux]": "os:!darwin,os:!linux",
		"[darwin] [!arm64]":  "os:darwin,arch:!arm64",
		"[linux]":            "os:linux",
		"[!exec:git]":        "no-tool:git",
		"[short]":            "short",
	} {
		if c, err := FromScript(in); err != nil || c.String() != want {
			t.Errorf("FromScript(%q): %s, %v; want %s", in, c, err, want)
		}
	}
	for _, in := range []string{"", "darwin", "[exec:git]", "[net]", "[!link]", "[!short]", "[unix]", "[!darwin] x"} {
		if c, err := FromScript(in); err == nil {
			t.Errorf("FromScript(%q): %s, want an error", in, c)
		}
	}
}
