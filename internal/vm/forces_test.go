package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/skiptest"
)

// forceCase is a settings file of an agent's as the VM has it before its setup (before, nil for
// none) and as the setup leaves it (want); asJSON compares them as JSON, any other byte for byte,
// and warns, that the setup says it couldn't write it. The file is the agent's first forced
// one, or file, with the setup's list of lines when they're set, in place of the registry's.
type forceCase struct {
	name, agent string
	file, lines string
	before      *string
	want        string
	asJSON      bool
	warns       bool
}

func text(s string) *string { return &s }

// unsetLine is a line of the setup's forces file: t.on, one key, dots and all, false unless set.
const unsetLine = "a/s.json\tjson\t-\tt.on\tfalse\tunset\tit could report its use\n"

// The settings a VM's setup forces into the VM's own copies of the agents' settings files, after
// the store's copy is in place: Cursor CLI's static channel, which its self-update skips, set in a
// file it makes with its version, and Codex's analytics and metrics off unless its config sets
// their tables, and its login kept in its file, in place of any other choice. A VM without the
// agent gets nothing, and a JSON file that isn't one object stays as it is, said.
func TestForceSettings(t *testing.T) {
	const toml = "cli_auth_credentials_store = \"file\"\n\n[analytics]\nenabled = false\n\n[otel]\nmetrics_exporter = \"none\"\n"
	cases := []forceCase{
		{name: "no Cursor file", agent: agents.Cursor, want: `{"version":1,"channel":"static"}`, asJSON: true},
		{name: "an empty Cursor file", agent: agents.Cursor, before: text(""), want: `{"version":1,"channel":"static"}`, asJSON: true},
		{
			name: "Cursor on another channel", agent: agents.Cursor, before: text(`{"version":1,"channel":"lab","x":2}`),
			want: `{"version":1,"channel":"static","x":2}`, asJSON: true,
		},
		{name: "Cursor already static", agent: agents.Cursor, before: text(`{"channel":"static","x":1}`), want: `{"channel":"static","x":1}`},
		{name: "Cursor's file without its version", agent: agents.Cursor, before: text(`{"x":1}`), want: `{"x":1,"channel":"static"}`, asJSON: true},
		{name: "Cursor's file that isn't JSON", agent: agents.Cursor, before: text("{not json"), want: "{not json", warns: true},
		{name: "Cursor's file that isn't an object", agent: agents.Cursor, before: text("[1]"), want: "[1]", warns: true},
		{name: "no Codex file", agent: agents.Codex, want: toml},
		{name: "an empty Codex file", agent: agents.Codex, before: text(""), want: toml},
		{
			name: "Codex's own settings", agent: agents.Codex,
			before: text("model = \"m\"\ncli_auth_credentials_store = \"keyring\"\n\n[analytics]\nenabled = true\n"),
			want:   "cli_auth_credentials_store = \"file\"\nmodel = \"m\"\n\n[analytics]\nenabled = true\n\n[otel]\nmetrics_exporter = \"none\"\n",
		},
		{
			name: "Codex's tables set", agent: agents.Codex,
			before: text("cli_auth_credentials_store = \"file\"\n[analytics]\n[otel]\nexporter = \"x\"\n"),
			want:   "cli_auth_credentials_store = \"file\"\n[analytics]\n[otel]\nexporter = \"x\"\n",
		},
		// A key at the top of a JSON file that's written unless the file sets it, as no agent's
		// is yet: an object's own value stays, and a file it makes gets it.
		{
			name: "a JSON key unless it's set", file: "a/s.json", lines: unsetLine,
			before: text(`{"t.on":true,"x":1}`), want: `{"t.on":true,"x":1}`,
		},
		{name: "a JSON key that isn't set", file: "a/s.json", lines: unsetLine, before: text(`{"x":1}`), want: `{"x":1,"t.on":false}`, asJSON: true},
		{name: "a JSON file it makes", file: "a/s.json", lines: unsetLine, want: `{"t.on":false}`, asJSON: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.check(t) })
	}
	t.Run("no agent", func(t *testing.T) {
		home := t.TempDir()
		if out, err := forceRun(t, home, "", ""); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if es, _ := os.ReadDir(home); len(es) != 0 {
			t.Errorf("a VM without the agents got %v", es)
		}
	})
}

// check runs the setup's forced settings on c's file in a home of its own.
func (c forceCase) check(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	rel := c.file
	if rel == "" {
		rel = agents.Of(c.agent).Forces[0].File
	}
	f := filepath.Join(home, filepath.FromSlash(rel))
	if c.before != nil {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(*c.before), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := forceRun(t, home, c.agent, c.lines)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if warned := strings.Contains(out, "isn't plain JSON"); warned != c.warns {
		t.Errorf("said %q", out)
	}
	if c.warns {
		// The warning says what goes on in the VM, from the agent's Force.
		for _, force := range agents.Of(c.agent).Forces {
			if force.Why != "" && !strings.Contains(out, "isn't plain JSON, so "+force.Why+" in this VM") {
				t.Errorf("said %q, not why", out)
			}
		}
	}
	got, err := os.ReadFile(f) //nolint:gosec // a file in the test's own home
	if err != nil {
		t.Fatal(err)
	}
	have := string(got)
	if c.asJSON {
		have, c.want = jqCompact(t, got), jqCompact(t, []byte(c.want))
	}
	if have != c.want {
		t.Errorf("the file is\n%s\nwant\n%s", got, c.want)
	}
}

// jqCompact is a JSON text as jq -c writes it, keys in their order.
func jqCompact(t *testing.T, data []byte) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "jq", "-c", ".")
	cmd.Stdin = strings.NewReader(string(data))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("jq: %v on %q", err, data)
	}
	return strings.TrimSpace(string(out))
}

// forceRun runs the setup's forced settings in home for a VM with agent, none for "", or of
// lines when it's set, and returns what it said.
func forceRun(t *testing.T, home, agent, lines string) (string, error) {
	t.Helper()
	jq := skiptest.NeedTool(t, "jq")
	var tools []string
	if agent != "" {
		tools = []string{agent}
	}
	data := agentForces(tools)
	if lines != "" {
		data = []byte(lines)
	}
	list := filepath.Join(t.TempDir(), "forces")
	if err := os.WriteFile(list, data, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "set -euo pipefail\nforce_settings() {\n" + between(t, "guest/sync.sh", "force_settings() {", "}") + "\n}\n" +
		`force_settings "$1"`
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script, "bash", list) //nolint:gosec // sync.sh's own function, on the test's files
	cmd.Env = []string{"HOME=" + home, "PATH=" + filepath.Dir(jq) + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
