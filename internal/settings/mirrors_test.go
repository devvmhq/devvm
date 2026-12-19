package settings

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// config.toml's [mirrors] gives a client the mirror of each host it names:
// quoted or not, in any case, at https, or at http for Ubuntu's signed
// archives. Without a table, or with an empty one, each host is asked
// itself.
func TestNet(t *testing.T) {
	d := testDirs(t)
	at := func(u string) string {
		t.Helper()
		n := Net(d)
		if err := n.Err(); err != nil {
			t.Fatal(err)
		}
		to, _ := fetch.NewClient(n, time.Minute, fetch.HTTPSOnly).At(u)
		return to
	}
	if got := at("https://github.com/x"); got != "https://github.com/x" {
		t.Errorf("no config.toml: %s", got)
	}
	write(t, d.ConfigFile(), "[mirrors]\n")
	if got := at("https://github.com/x"); got != "https://github.com/x" {
		t.Errorf("an empty table: %s", got)
	}
	write(t, d.ConfigFile(), `features = []
[mirrors]
"GitHub.com" = "https://nexus.example.com/repository/github/"
cloud-images.ubuntu.com = "https://nexus.example.com:8443/cloud"
"snapshot.ubuntu.com" = "http://10.0.0.5/snapshot"
"ports.ubuntu.com" = "http://nexus.example.com/ports"
"archive.ubuntu.com" = "http://nexus.example.com/archive"
"security.ubuntu.com" = "http://nexus.example.com/security"
"internal_tools.example.org" = "https://nexus.example.com/internal"
`)
	for in, want := range map[string]string{
		"https://github.com/devvmhq/base":         "https://nexus.example.com/repository/github/devvmhq/base",
		"https://cloud-images.ubuntu.com/x":       "https://nexus.example.com:8443/cloud/x",
		"https://snapshot.ubuntu.com/ubuntu/x":    "http://10.0.0.5/snapshot/ubuntu/x",
		"http://ports.ubuntu.com/ubuntu-ports/x":  "http://nexus.example.com/ports/ubuntu-ports/x",
		"http://archive.ubuntu.com/ubuntu/x":      "http://nexus.example.com/archive/ubuntu/x",
		"http://security.ubuntu.com/ubuntu/x":     "http://nexus.example.com/security/ubuntu/x",
		"https://internal_tools.example.org/tool": "https://nexus.example.com/internal/tool",
		"https://nexus.example.com/x":             "https://nexus.example.com/x",
	} {
		if got := at(in); got != want {
			t.Errorf("%s goes to %s, want %s", in, got, want)
		}
	}
}

// refusedMirrors are tables devvm refuses: the lines after [mirrors], the
// message, and the line it's on, counted from [mirrors]'s own, 1.
func refusedMirrors() map[string]struct {
	lines string
	want  msg.M
	line  int
} {
	address, host := msg.MirrorAddressInvalid("github.com"), msg.MirrorHostInvalid
	type refused = struct {
		lines string
		want  msg.M
		line  int
	}
	out := map[string]refused{
		"a host with a scheme":     {`"https://github.com" = "https://m.example"`, host("https://github.com"), 2},
		"a host with a path":       {`"github.com/devvmhq" = "https://m.example"`, host("github.com/devvmhq"), 2},
		"a host with a port":       {`"github.com:443" = "https://m.example"`, host("github.com:443"), 2},
		"a wildcard":               {`"*.github.com" = "https://m.example"`, host("*.github.com"), 2},
		"an address for a host":    {`"10.0.0.5" = "https://m.example"`, host("10.0.0.5"), 2},
		"an IPv6 address":          {`"::1" = "https://m.example"`, host("::1"), 2},
		"an empty host":            {`"" = "https://m.example"`, host(""), 2},
		"a host twice":             {"\"github.com\" = \"https://m.example\"\n\"GITHUB.com.\" = \"https://n.example\"", msg.MirrorHostTwice("github.com"), 2},
		"a host twice, one bare":   {"\"github.com\" = \"https://m.example\"\ngithub.com = \"https://n.example\"", msg.MirrorHostTwice("github.com"), 2},
		"a mirror of itself":       {`"github.com" = "https://github.com/x"`, msg.MirrorLoops("github.com", "github.com"), 2},
		"a mirror with a mirror":   {"\"a.example\" = \"https://m.example\"\n\"github.com\" = \"https://A.example:8443/x\"", msg.MirrorLoops("a.example", "github.com"), 3},
		"http for GitHub":          {`"github.com" = "http://m.example"`, msg.MirrorNeedsHTTPS("github.com"), 2},
		"http for the cloud image": {"\"snapshot.ubuntu.com\" = \"http://m.example\"\n\"cloud-images.ubuntu.com\" = \"http://m.example\"", msg.MirrorNeedsHTTPS("cloud-images.ubuntu.com"), 3},
		"not a string":             {`"github.com" = 3`, address, 2},
		"a list":                   {`"github.com" = ["https://m.example"]`, address, 2},
	}
	for _, bad := range []string{
		"", "m.example", "ftp://m.example", "https://", "https://:8443/x", "https://me:pw@m.example/", "https://me@m.example/",
		"https://m.example/?x=1", "https://m.example/?", "https://m.example/#x", "https://m.example/a b", `https://m.example/\n`, "https://m_é.example/",
	} {
		out["the address "+bad] = refused{`"github.com" = "` + bad + `"`, address, 2}
	}
	// No host a login or an API key goes to has one.
	for _, p := range agents.Providers {
		for _, h := range p.Hosts {
			out[h] = refused{`"` + h + `" = "https://m.example"`, msg.MirrorHostLogin(h), 2}
		}
	}
	for _, e := range agentlogin.Endpoints() {
		out[e.Host] = refused{`"` + e.Host + `" = "https://m.example"`, msg.MirrorHostLogin(e.Host), 2}
	}
	return out
}

// A [mirrors] devvm can't use is refused wherever config.toml is read,
// naming its line, and each download fails with it rather than going round
// the mirror it may have meant.
func TestNetRefused(t *testing.T) {
	cases := refusedMirrors()
	for _, h := range []string{"api.anthropic.com", "api.openai.com", "auth.openai.com", "platform.claude.com"} {
		if _, ok := cases[h]; !ok {
			t.Errorf("no case for %s", h)
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := testDirs(t)
			write(t, d.ConfigFile(), "# mine\n[mirrors]\n"+tc.lines+"\n")
			_, err := Read(d)
			c, ok := errors.AsType[*state.CorruptError](err)
			if !ok || c.Msg.Names() != tc.want.Names() || c.Line != tc.line+1 || c.Path != d.ConfigFile() {
				t.Fatalf("Read: %v, want %s on line %d", err, tc.want.Names(), tc.line+1)
			}
			if err := Net(d).Err(); err == nil || err.Error() != c.Error() {
				t.Errorf("Net: %v, want %v", err, c)
			}
		})
	}
}

// However [mirrors] is malformed, it's refused at a line, never passed
// over: another value in its place, a table for a host, a second table in
// another case. An entry in an inline table or with an escape in its name
// is on the line of the table.
func TestMalformedMirrors(t *testing.T) {
	address := msg.MirrorAddressInvalid("github.com")
	for _, tc := range []struct {
		config string
		line   int
		want   msg.M // the zero message for a reason in words
	}{
		{"mirrors = \"https://m.example\"\n", 1, msg.M{}},
		{"mirrors = 3\n", 1, msg.M{}},
		{"mirrors = [\"https://m.example\"]\n", 1, msg.M{}},
		{"[[mirrors]]\n\"github.com\" = \"https://m.example\"\n", 1, msg.M{}},
		{"[Mirrors]\n\"github.com\" = \"https://m.example\"\n", 1, msg.M{}},
		{"[mirrors]\n\"github.com\" = \"https://m.example\"\n[Mirrors]\n\"github.com\" = \"https://n.example\"\n", 3, msg.M{}},
		{"[mirrors.\"github.com\"]\nurl = \"https://m.example\"\n", 1, address},
		{"[mirrors]\n\"github.com\" = {}\n", 2, address},
		{"[mirrors]\ngithub.com = {}\n", 2, address},
		{"mirrors = { \"github.com\" = \"http://m.example\" }\n", 1, msg.MirrorNeedsHTTPS("github.com")},
		{"[mirrors]\n\"git\\u0068ub.com\" = \"http://m.example\"\n", 1, msg.MirrorNeedsHTTPS("github.com")},
	} {
		d := testDirs(t)
		write(t, d.ConfigFile(), tc.config)
		for range 20 { // a map's order is never the same
			_, err := Read(d)
			c, ok := errors.AsType[*state.CorruptError](err)
			if !ok || c.Line != tc.line || c.Msg.Names() != tc.want.Names() {
				t.Errorf("%q: %v, want line %d", tc.config, err, tc.line)
				break
			}
			if Net(d).Err() == nil {
				t.Errorf("%q: a Net that goes round it", tc.config)
				break
			}
		}
	}
}

// The hosts that have no mirror are those devvm itself sends a login to:
// where each agent's login is refreshed is among them.
func TestLoginHosts(t *testing.T) {
	got := loginHosts()
	for _, u := range []string{agentlogin.OpenAITokenURL, agentlogin.ClaudeTokenURL} {
		e, ok := serverURL(u)
		if !ok || !slices.Contains(got, e.Hostname()) {
			t.Errorf("%s isn't among %q", u, got)
		}
	}
}
