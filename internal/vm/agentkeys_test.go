package vm

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
)

// testKey is a made-up key, which no file that a VM reads may hold.
const testKey = "testfake-key-0123456789abcdef"

// keyFilesOf are settings files with testKey in them for every agent whose
// VMs get a redacted copy of the file or none.
func keyFilesOf() map[string]string {
	return map[string]string{
		".claude/settings.json":          `{"env": {"MY_API_KEY": "` + testKey + `"}}`,
		".codex/config.toml":             "[mcp_servers.x.env]\nMY_API_KEY = \"" + testKey + "\"\n",
		".config/opencode/opencode.json": `{"provider": {"x": {"options": {"apiKey": "` + testKey + `"}}}}`,
		".config/opencode/.env":          "MY_API_KEY=" + testKey + "\n",
		".config/opencode/service.json":  `{"password": "` + testKey + `"}`,
		".pi/agent/models.json":          `{"providers": {"x": {"apiKey": "` + testKey + `"}}}`,
		".pi/agent/mcp.json":             `{"mcpServers": {"x": {"env": {"K": "` + testKey + `"}}}}`,
		".cursor/mcp.json":               `{"mcpServers": {"x": {"env": {"K": "` + testKey + `"}}}}`,
	}
}

// rawInStore returns the files of the agents' stores that a VM reads as
// they are and that hold testKey: in a settings folder, which it mounts,
// or a file it gets as it is.
func rawInStore(t *testing.T, im *importer) []string {
	t.Helper()
	var raw []string
	for _, a := range agents.Names() {
		store := agentStore(im.Dirs, a)
		err := filepath.WalkDir(store, func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			rel, _ := filepath.Rel(store, p)
			if !redactedForVMs(filepath.ToSlash(rel)) && strings.Contains(readFile(t, p), testKey) {
				raw = append(raw, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// No link in an agent's settings brings a file that can hold keys into a
// folder that VMs mount, nor into a file they get as it is: by whatever way
// it leads there, the import leaves it out and names it, and copies the
// rest.
func TestAgentImportKeepsKeysOut(t *testing.T) {
	for _, c := range []struct {
		name, agent, at, target string
		id                      string // the warning, agent_import_key_file unless it's another
		follow                  bool   // with --follow-links
	}{
		{name: "claude", agent: "claude", at: ".claude/skills/mine/x.json", target: "../../settings.json"},
		{name: "claude, absolute", agent: "claude", at: ".claude/skills/mine/x.json", target: "HOME/.claude/settings.json", id: "agent_import_link_left_out"},
		{name: "claude, a folder itself", agent: "claude", at: ".claude/skills", target: "settings.json"},
		{name: "claude, in a file VMs get as it is", agent: "claude", at: ".claude/CLAUDE.md", target: "settings.json"},
		{name: "codex", agent: "codex", at: ".codex/skills/c.toml", target: "../config.toml"},
		{name: "codex, AGENTS.md", agent: "codex", at: ".codex/AGENTS.md", target: "config.toml"},
		{name: "opencode", agent: "opencode", at: ".config/opencode/agents/o.md", target: "../opencode.json"},
		{name: "opencode, .env", agent: "opencode", at: ".config/opencode/agents/e.md", target: "../.env"},
		{name: "opencode, a Markdown file", agent: "opencode", at: ".config/opencode/e.md", target: ".env"},
		{name: "opencode, its service", agent: "opencode", at: ".config/opencode/agents/s.md", target: "../service.json", id: "agent_import_link_not_setting"},
		{name: "pi", agent: "pi", at: ".pi/agent/skills/x/m.json", target: "../../models.json"},
		{name: "pi, SYSTEM.md", agent: "pi", at: ".pi/agent/SYSTEM.md", target: "mcp.json"},
		{name: "cursor", agent: "cursor", at: ".cursor/rules/m.json", target: "../mcp.json"},
		{name: "another agent's", agent: "claude", at: ".claude/skills/m.json", target: "HOME/.cursor/mcp.json", follow: true},
		{name: "another agent's, not asked about", agent: "claude", at: ".claude/skills/m.json", target: "HOME/.pi/agent/models.json"},
		{name: "another agent's service", agent: "claude", at: ".claude/skills/m.json", target: "HOME/.config/opencode/service.json", follow: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			im := newImporter(t)
			home := im.Dirs.Home
			im.FollowLinks = c.follow
			write(t, home, keyFilesOf())
			link(t, home, c.at, strings.ReplaceAll(c.target, "HOME", home))
			if err := im.Run(t.Context(), []string{c.agent}, true); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if raw := rawInStore(t, im); len(raw) > 0 {
				t.Errorf("VMs read the key in %q", raw)
			}
			id := c.id
			if id == "" {
				id = "agent_import_key_file"
			}
			if !im.said(id, filepath.Join(home, c.at)) {
				t.Errorf("not named: %q", im.got)
			}
			if slices.Contains(im.got, "asked agent_import_follow") {
				t.Error("asked about a link it never follows")
			}
		})
	}
}

// Links through several steps, other names and other folders are judged by
// the file they end at.
func TestAgentImportKeepsKeysOutThroughChains(t *testing.T) {
	im := newImporter(t)
	home := im.Dirs.Home
	write(t, home, keyFilesOf())
	write(t, home, map[string]string{
		".claude/skills/s/SKILL.md":     "# s",
		".claude/skills/s/deep/note.md": "note",
		".claude/CLAUDE.md":             "notes",
	})
	bad := []string{"chain.md", "dotdot.json", "deep/up.json", "mid.json", "hard.json"}
	link(t, home, ".claude/skills/s/one", "two")
	link(t, home, ".claude/skills/s/two", "../../settings.json")
	link(t, home, ".claude/skills/s/chain.md", "one")
	link(t, home, ".claude/skills/s/dotdot.json", "deep/../../../skills/../settings.json")
	link(t, home, ".claude/skills/s/deep/up.json", "../../../settings.json")
	link(t, home, ".claude/up", ".")
	link(t, home, ".claude/skills/s/mid.json", "../../up/settings.json")
	link(t, home, ".claude/skills/s/ok.md", "../../CLAUDE.md")
	if err := os.Link(filepath.Join(home, ".claude/settings.json"), filepath.Join(home, ".claude/skills/s/hard.json")); err != nil {
		t.Fatal(err)
	}
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if raw := rawInStore(t, im); len(raw) > 0 {
		t.Errorf("VMs read the key in %q", raw)
	}
	for _, name := range append(bad, "one", "two") {
		if !im.said("agent_import_key_file", filepath.Join(home, ".claude/skills/s", name)) {
			t.Errorf("%s not named: %q", name, im.got)
		}
	}
	store, share := filepath.Join(agentStore(im.Dirs, "claude"), ".claude"), filepath.Join(agentShare(im.Dirs, "claude"), ".claude")
	if readFile(t, filepath.Join(share, "skills/s/SKILL.md")) != "# s" || readFile(t, filepath.Join(share, "skills/s/ok.md")) != "notes" ||
		!strings.Contains(readFile(t, filepath.Join(store, "settings.json")), testKey) {
		t.Error("the import left out what it copies")
	}
}

// With a settings file that's itself a link into a dotfiles folder, what
// it leads to there is that settings file, whatever leads to it: a
// follow-links folder, a linked folder that holds it, or --follow-links.
func TestAgentImportKeepsKeysOutOfDotfiles(t *testing.T) {
	for _, c := range []struct {
		name         string
		root, follow bool
		links        map[string]string
		named        string
	}{
		{"a link in the linked folder", true, false, map[string]string{".claude/skills/x": "dotfiles/claude/skills/x"}, "dotfiles/claude/skills/x/k.json"},
		{"the folder that holds it", true, false, map[string]string{".claude/skills/x": "dotfiles/claude"}, "dotfiles/claude/settings.json"},
		{"the folder that holds it, with the flag", false, true, map[string]string{".claude/skills/x": "dotfiles/claude"}, "dotfiles/claude/settings.json"},
		{"the file itself", true, false, map[string]string{".claude/skills/x.json": "dotfiles/claude/settings.json"}, ".claude/skills/x.json"},
		{"opencode's whole folder", false, true, map[string]string{".claude/skills/x": ".config/opencode"}, ".config/opencode/.env"},
	} {
		t.Run(c.name, func(t *testing.T) {
			im := newImporter(t)
			home := im.Dirs.Home
			im.FollowLinks = c.follow
			if c.root {
				followLinksIn(t, im.Dirs, "~/dotfiles")
			}
			files := keyFilesOf()
			files["dotfiles/claude/settings.json"] = files[".claude/settings.json"]
			files["dotfiles/claude/skills/x/SKILL.md"] = "# x"
			delete(files, ".claude/settings.json")
			write(t, home, files)
			link(t, home, ".claude/settings.json", filepath.Join(home, "dotfiles/claude/settings.json"))
			link(t, home, "dotfiles/claude/skills/x/k.json", "../../settings.json")
			for at, to := range c.links {
				link(t, home, at, filepath.Join(home, to))
			}
			if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if raw := rawInStore(t, im); len(raw) > 0 {
				t.Errorf("VMs read the key in %q", raw)
			}
			named := filepath.Join(home, c.named)
			if !strings.HasPrefix(c.named, ".claude/") {
				named = filepath.Join(paths.Physical(home), c.named) // in the linked folder, by its physical path
			}
			if !im.said("agent_import_key_file", named) {
				t.Errorf("%s not named: %q", c.named, im.got)
			}
			if got := readFile(t, filepath.Join(agentStore(im.Dirs, "claude"), ".claude/settings.json")); !strings.Contains(got, testKey) {
				t.Error("the linked settings file itself isn't copied")
			}
		})
	}
}

// A file directly in an agent's folder that isn't one of its settings, such
// as Claude Code's settings.local.json, can hold keys too: the import, which
// never copies it or a link in the folder to it, leaves it out under any
// other name, a hard link's or a dotfiles folder's, but not Markdown.
func TestAgentImportKeepsUnlistedFilesOut(t *testing.T) {
	im := newImporter(t)
	home := im.Dirs.Home
	im.FollowLinks = true
	write(t, home, map[string]string{
		".claude/local.json":                  testKey,
		".claude/skills/s/SKILL.md":           "# s",
		"dotfiles/claude/settings.local.json": keyFilesOf()[".claude/settings.json"],
		"dotfiles/claude/README.md":           "read me",
		"dotfiles/claude/mine.json":           "{}",
	})
	link(t, home, ".claude/settings.local.json", filepath.Join(home, "dotfiles/claude/settings.local.json"))
	link(t, home, ".claude/README.md", filepath.Join(home, "dotfiles/claude/README.md"))
	// A setting that's the same file as one that isn't is still copied.
	write(t, home, map[string]string{"dotfiles/s.json": "{}"})
	link(t, home, ".claude/settings.json", filepath.Join(home, "dotfiles/s.json"))
	link(t, home, ".claude/settings.old.json", filepath.Join(home, "dotfiles/s.json"))
	link(t, home, ".claude/skills/x", filepath.Join(home, "dotfiles/claude"))
	if err := os.Link(filepath.Join(home, ".claude/local.json"), filepath.Join(home, ".claude/skills/s/hard.json")); err != nil {
		t.Fatal(err)
	}
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if raw := rawInStore(t, im); len(raw) > 0 {
		t.Errorf("VMs read the key in %q", raw)
	}
	for _, p := range []string{filepath.Join(home, ".claude/skills/s/hard.json"), filepath.Join(paths.Physical(home), "dotfiles/claude/settings.local.json")} {
		if !im.said("agent_import_key_file", p) {
			t.Errorf("%s not named: %q", p, im.got)
		}
	}
	var names []string
	err := filepath.WalkDir(agentStore(im.Dirs, "claude"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			names = append(names, d.Name())
		}
		return err
	})
	if err != nil || !slices.Contains(names, "README.md") || !slices.Contains(names, "mine.json") || !slices.Contains(names, "settings.json") {
		t.Errorf("the store has %q, %v", names, err)
	}
}

// What was judged is what's read: a link turned to a settings file, or a
// file swapped for one, after the listing fails the import, through a link
// out of the folder too, and the store gets nothing of it.
func TestLinkedFileSwappedAfterListing(t *testing.T) {
	for _, c := range []struct {
		name string
		swap func(t *testing.T, home string)
	}{
		{"a link", func(t *testing.T, home string) {
			t.Helper()
			if err := os.Remove(filepath.Join(home, "dot/x/l.md")); err != nil {
				t.Fatal(err)
			}
			link(t, home, "dot/x/l.md", "../settings.json")
		}},
		{"the file it leads to", func(t *testing.T, home string) {
			t.Helper()
			if err := os.Rename(filepath.Join(home, "dot/settings.json"), filepath.Join(home, "dot/x/a.md")); err != nil {
				t.Fatal(err)
			}
		}},
		{"its folder", func(t *testing.T, home string) {
			t.Helper()
			if err := os.Rename(filepath.Join(home, "dot/x"), filepath.Join(home, "dot/was")); err != nil {
				t.Fatal(err)
			}
			write(t, home, map[string]string{"dot/k/a.md": testKey})
			link(t, home, "dot/x", "k")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			im := newImporter(t)
			home := im.Dirs.Home
			followLinksIn(t, im.Dirs, "~/dot")
			write(t, home, map[string]string{"dot/x/a.md": "a", "dot/settings.json": keyFilesOf()[".claude/settings.json"]})
			link(t, home, "dot/x/l.md", "a.md")
			link(t, home, ".claude/skills/x", filepath.Join(home, "dot/x"))
			link(t, home, ".claude/settings.json", filepath.Join(home, "dot/settings.json"))
			var all []*hostAgent
			if err := im.readAll(t.Context(), []string{"claude"}, &all); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			defer all[0].close()
			if err := im.followLinks(t.Context(), all, nil); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			c.swap(t, home)
			err := im.save(t.Context(), all)
			if raw := rawInStore(t, im); len(raw) > 0 {
				t.Errorf("VMs read the key in %q (%v)", raw, err)
			}
			if c.name != "a link" && err == nil { // the link's file, as it was judged, is still there
				t.Error("the import went on")
			}
		})
	}
}

// A link that a VM could have put in a linked folder, as its project folder
// is in there, is left out when it leads out of that project folder, to any
// file, as a link out of the agent's folder is.
func TestAgentImportLinkChosenInLinkedFolder(t *testing.T) {
	for _, vm := range []bool{false, true} {
		im := newImporter(t)
		home := im.Dirs.Home
		followLinksIn(t, im.Dirs, "~/dotfiles")
		write(t, home, map[string]string{"dotfiles/claude/skills/x/SKILL.md": "# x", "dotfiles/zsh/secrets.zsh": testKey})
		link(t, home, "dotfiles/claude/skills/x/l.md", "../../../zsh/secrets.zsh")
		link(t, home, "dotfiles/claude/skills/x/in.md", "SKILL.md")
		link(t, home, ".claude/skills/x", filepath.Join(home, "dotfiles/claude/skills/x"))
		if vm {
			vmState(t, im.Dirs, "devvm-x-0123456789abcd", func(st *state.VM) error {
				st.Dir = filepath.Join(home, "dotfiles/claude/skills/x")
				return nil
			})
		}
		if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		skill := filepath.Join(agentShare(im.Dirs, "claude"), ".claude/skills/x")
		planted := filepath.Join(paths.Physical(home), "dotfiles/claude/skills/x/l.md")
		if isFile(filepath.Join(skill, "l.md")) == vm || !isFile(filepath.Join(skill, "in.md")) || im.said("agent_import_link_via_vm", planted) != vm {
			t.Errorf("with a VM there %v: said %q", vm, im.got)
		}
	}
}

// The judge knows a file by where it is too, for one that's made after it
// read what's there, and once more by what was opened, for one that became
// a settings file since; and a login is copied nowhere, redacted or not.
func TestKeyFilesMadeMeanwhile(t *testing.T) {
	t.Run("made after the judge read", func(t *testing.T) {
		im := newImporter(t)
		home := im.Dirs.Home
		write(t, home, map[string]string{".claude/skills/s/SKILL.md": "# s"})
		link(t, home, ".claude/skills/s/l.json", "../../settings.json")
		im.betweenOpens = func() {
			write(t, home, map[string]string{".claude/settings.json": keyFilesOf()[".claude/settings.json"]})
		}
		if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if raw := rawInStore(t, im); len(raw) > 0 || !im.said("agent_import_key_file", filepath.Join(home, ".claude/skills/s/l.json")) {
			t.Errorf("raw %q, said %q", raw, im.got)
		}
	})
	t.Run("a listed file became it", func(t *testing.T) {
		im := newImporter(t)
		home := im.Dirs.Home
		write(t, home, map[string]string{".claude/skills/s/a.json": keyFilesOf()[".claude/settings.json"]})
		var all []*hostAgent
		if err := im.readAll(t.Context(), []string{"claude"}, &all); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		defer all[0].close()
		if err := os.Link(filepath.Join(home, ".claude/skills/s/a.json"), filepath.Join(home, ".claude/settings.json")); err != nil {
			t.Fatal(err)
		}
		if err := im.save(t.Context(), all); !strings.HasPrefix(msg.NamesOf(err), "agent_import_read_failed") || len(rawInStore(t, im)) > 0 {
			t.Errorf("save = %v, raw %q", msg.NamesOf(err), rawInStore(t, im))
		}
	})
	t.Run("a login under a settings name", func(t *testing.T) {
		im := newImporter(t)
		home := im.Dirs.Home
		write(t, home, map[string]string{".claude/.credentials.json": `{"t": "` + testKey + `"}`, ".config/opencode/opencode.json": "{}"})
		at := filepath.Join(home, ".config/opencode/mine.json")
		if err := os.Link(filepath.Join(home, ".claude/.credentials.json"), at); err != nil {
			t.Fatal(err)
		}
		if err := im.Run(t.Context(), []string{"opencode"}, true); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if !im.said("agent_import_key_file", at) || isFile(filepath.Join(agentStore(im.Dirs, "opencode"), ".config/opencode/mine.json")) {
			t.Errorf("said %q", im.got)
		}
	})
	t.Run("a folder past the bound", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, map[string]string{"a": "", "b": "", "c": ""})
		if es, err := readSome(dir, 3); err != nil || len(es) != 3 {
			t.Errorf("at the bound: %d, %v", len(es), err)
		}
		if _, err := readSome(dir, 2); !errors.Is(err, errFolderTooMany) {
			t.Errorf("past it: %v", err)
		}
	})
	t.Run("a link that changed as it was resolved", func(t *testing.T) {
		was, now := t.TempDir(), paths.Physical(t.TempDir())
		for _, dir := range []string{was, now} {
			write(t, dir, map[string]string{"a.md": "a"})
			link(t, dir, "l.md", "a.md")
		}
		root, err := openPhysical(paths.Physical(was))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		ls := &listing{root: root, l: &linkOut{root: now}}
		if target, _, _, ok := ls.resolve("l.md", filepath.Join(now, "l.md")); ok {
			t.Errorf("took %s for the file the root has", target)
		}
	})
}

// An import names the files that VMs read as they are and that hold a key
// of a settings file or a login, however it got there, and copies them, as
// they're the user's: once for each settings file, at most heldShown by
// name, and not for what a table of secrets holds besides keys, nor for a
// key shorter than keyMin. An exact copy it leaves out, as a start would.
func TestAgentImportNamesHeldKeys(t *testing.T) {
	im := newImporter(t)
	home := im.Dirs.Home
	settings := `{"env": {"MY_API_KEY": "` + testKey + `", "PIN_KEY": "short-key-15chr", "NODE_OPTIONS": "--max-old-space-size=4096"}}`
	write(t, home, map[string]string{
		".claude/settings.json": settings, ".claude/CLAUDE.md": "use " + testKey,
		".claude/skills/s/copy.json": settings, ".claude/skills/s/changed.json": settings + "\n",
		".claude/skills/s/SKILL.md": "node --max-old-space-size=4096 short-key-15chr",
		".claude.json":              `{"mcpServers": {"x": {"env": {"X_TOKEN": "testfake-login-0123456789"}}}}`,
		".claude/skills/s/login.md": "use testfake-login-0123456789",
	})
	for i := range heldShown {
		write(t, home, map[string]string{".claude/skills/s/more/" + strconv.Itoa(i): testKey})
	}
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	var held []string
	for _, s := range im.got {
		if strings.HasPrefix(s, "agent_key_held") {
			held = append(held, s)
		}
	}
	slices.Sort(held)
	if len(held) != 2 || !strings.Contains(held[1], "count="+strconv.Itoa(heldShown+2)) || strings.Count(held[1], filepath.Join(im.Dirs.Config, "agents")) != heldShown ||
		!strings.Contains(held[0], "login.md") || strings.Contains(strings.Join(held, ""), "SKILL.md") || strings.Contains(strings.Join(im.got, ""), testKey) {
		t.Errorf("said %q", im.got)
	}
	if !im.said("agent_import_key_copy", filepath.Join(home, ".claude/skills/s/copy.json")) {
		t.Errorf("the copy isn't named: %q", im.got)
	}
	if got := len(rawInStore(t, im)); got != heldShown+2 {
		t.Errorf("%d of the user's files are in the store", got)
	}
	// So the next start takes nothing out again.
	before := len(im.got)
	e := &Env{Dirs: im.Dirs, Reporter: im.Reporter}
	if err := e.cleanStore(t.Context(), []string{"claude"}); err != nil || len(im.got) != before {
		t.Errorf("a start: %v, said %q", msg.NamesOf(err), im.got[before:])
	}
}

// heldKeys finds a key wherever it is in a file, whatever its length, and
// tells two that start the same apart, in one pass whatever their number.
func TestHeldKeys(t *testing.T) {
	const start = "testfake-prefix-" // keyMin long
	hs := newHeldKeys()
	hs.add("a", []byte("a"), []string{start + "aaaa", "short"})
	hs.add("b", []byte("b"), []string{start + strings.Repeat("b", 100)})
	hs.add("none", []byte("none"), nil)
	for data, want := range map[string]string{
		start + "aaaa":                   "a",
		"x " + start + "aaaa y":          "a",
		start + "aaab":                   "",
		start + strings.Repeat("b", 100): "b",
		start + strings.Repeat("b", 10):  "",
		"short":                          "",
		"":                               "",
		start[:keyMin-1]:                 "",
		strings.Repeat(start, 3) + start + "aaaa": "a",
	} {
		if got := hs.in([]byte(data)); got != want {
			t.Errorf("in(%q) = %q, want %q", data, got, want)
		}
	}
	if hs.copyOf([]byte("a")) != "a" || hs.copyOf([]byte("c")) != "" || hs.copyOf([]byte("none")) != "" {
		t.Error("copyOf")
	}
	cuts := keyCuts()
	if !slices.IsSorted(cuts) || cuts[0] != keyMin {
		t.Errorf("keyCuts = %v", cuts)
	}
}

// What held reads of one folder is bounded: a file past what's left is
// skipped, and what another folder has doesn't count.
func TestKeyFilesHeldBound(t *testing.T) {
	home := t.TempDir()
	keyed := func(key string) string { return `{"k_token": "testfake-` + key + `-0123456789"}` }
	write(t, home, map[string]string{".pi/agent/models.json": keyed("models"), ".pi/agent/mcp.json": keyed("mcp"), ".cursor/mcp.json": keyed("cursor")})
	ks, err := readKeyFiles(t.Context(), home, nil)
	if err != nil {
		t.Fatal(err)
	}
	// pi's models.json is read before its mcp.json, and Cursor's after both:
	// a bound that fits each, but not pi's two, skips the second alone.
	models, mcp := int64(len(keyed("models"))), int64(len(keyed("mcp")))
	for most, want := range map[int64][]string{heldMax: {"models", "mcp", "cursor"}, models + mcp - 1: {"models", "cursor"}} {
		hs, err := ks.held(t.Context(), most)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, key := range []string{"models", "mcp", "cursor"} {
			if hs.in([]byte(keyed(key))) != "" {
				got = append(got, key)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("at most %d bytes: keys of %q, want %q", most, got, want)
		}
	}
}

// A link in one agent's folder never keeps another's settings out, whatever
// it's named, nor does one to what a setting is a link to, unless the file
// holds a key, or one that a VM could have put there.
func TestKeyFilesLinksKeepNoSettingsOut(t *testing.T) {
	for _, c := range []struct {
		name, at, target string
		dotfile, key, vm bool   // CLAUDE.md is a link to a dotfile, the target holds a key, a VM has the link's folder
		out              string // what the import leaves out, "" for nothing
	}{
		{name: "to CLAUDE.md", at: ".codex/RULES", target: ".claude/CLAUDE.md"},
		{name: "to a skill's file", at: ".cursor/a", target: ".claude/skills/s/SKILL.md"},
		{name: "a script of the same agent's", at: ".claude/statusline.sh", target: ".claude/skills/s/run.sh"},
		{name: "a login to the settings", at: ".codex/auth.json", target: ".claude/settings.json"},
		{name: "a settings file's name", at: ".cursor/mcp.json", target: ".claude/CLAUDE.md"},
		{name: "to CLAUDE.md's dotfile", at: ".cursor/a", target: "dotfiles/CLAUDE.md", dotfile: true},
		{name: "a settings file's name, to the dotfile", at: ".cursor/mcp.json", target: "dotfiles/CLAUDE.md", dotfile: true, vm: true},
		{name: "to the dotfile, which holds a key", at: ".cursor/mcp.json", target: "dotfiles/CLAUDE.md", dotfile: true, key: true, out: "CLAUDE.md"},
	} {
		t.Run(c.name, func(t *testing.T) {
			im := newImporter(t)
			home := im.Dirs.Home
			im.FollowLinks = true
			notes := "notes"
			if c.key {
				notes = "MY_API_KEY=" + testKey
			}
			md := ".claude/CLAUDE.md"
			if c.dotfile {
				md = "dotfiles/CLAUDE.md"
				link(t, home, ".claude/CLAUDE.md", filepath.Join(home, md))
			}
			write(t, home, map[string]string{md: notes, ".claude/settings.json": "{}", ".claude/skills/s/SKILL.md": "# s", ".claude/skills/s/run.sh": "echo"})
			link(t, home, c.at, filepath.Join(home, c.target))
			if c.vm {
				vmState(t, im.Dirs, "devvm-x-0123456789abcd", func(st *state.VM) error {
					st.Dir = filepath.Join(home, filepath.Dir(c.at))
					return nil
				})
			}
			if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			var has []string
			err := filepath.WalkDir(agentStore(im.Dirs, "claude"), func(_ string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					has = append(has, d.Name())
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"CLAUDE.md", "settings.json", "SKILL.md", "run.sh"} {
				if slices.Contains(has, name) == (name == c.out) {
					t.Errorf("the store has %q, want all but %q: %q", has, c.out, im.got)
				}
			}
		})
	}
}

// What makes the file that a link leads to one that can hold keys: each
// condition of keyFileReader.named apart. A VM that only has the link's
// folder takes no protection away from a file with a secret, whatever its
// name, and gives none to one without.
func TestKeyFilesOfLinks(t *testing.T) {
	unusual := `{"env": {"UNUSUAL": "hunter2 and more"}}` // Redact takes it out, though Keys doesn't tell it's a key
	big := `{"env": {"UNUSUAL": "` + strings.Repeat("x", holdsSecretMax) + `"}}`
	for _, c := range []struct {
		name, at, target, data string
		vm, md                 bool // a VM has the link's folder, CLAUDE.md links to the target too
		counts                 bool
	}{
		{name: "a setting", at: ".cursor/mcp.json", target: "dot/mcp.json", data: "{}", counts: true},
		{name: "a setting, a VM there", at: ".cursor/mcp.json", target: "dot/mcp.json", data: "{}", vm: true},
		{name: "a setting with a secret, a VM there", at: ".cursor/mcp.json", target: "dot/mcp.json", data: unusual, vm: true, counts: true},
		{name: "a big setting, a VM there", at: ".cursor/mcp.json", target: "dot/mcp.json", data: big, vm: true, counts: true},
		{name: "a big setting in another's folder", at: ".cursor/mcp.json", target: ".claude/skills/s/mcp.json", data: big},
		{name: "a big login, a VM there", at: ".codex/auth.json", target: "dot/auth.json", data: big, vm: true, counts: true},
		{name: "a big login in another's folder", at: ".codex/auth.json", target: ".claude/skills/s/mcp.json", data: big, vm: true},
		{name: "another big file", at: ".cursor/other", target: "dot/mcp.json", data: big},
		{name: "a big one under a withheld name, a VM there", at: ".config/opencode/x", target: "dot/font", data: big, vm: true},
		{name: "a setting, and CLAUDE.md", at: ".cursor/mcp.json", target: "dot/mcp.json", data: "{}", md: true},
		{name: "a setting with a secret, and CLAUDE.md", at: ".cursor/mcp.json", target: "dot/mcp.json", data: unusual, md: true, counts: true},
		{name: "another file", at: ".cursor/other", target: "dot/mcp.json", data: "{}"},
		{name: "another file, with a secret", at: ".cursor/other", target: "dot/mcp.json", data: unusual, counts: true},
		{name: "a .env", at: ".config/opencode/.env", target: "dot/env", data: "DB=hunter2\n", counts: true},
		{name: "a .env, a VM there", at: ".config/opencode/.env", target: "dot/env", data: "DB=hunter2\n", vm: true, counts: true},
		{name: "a withheld name for notes, a VM there", at: ".config/opencode/x", target: "dot/notes", data: "notes\n", vm: true},
		{name: "a login, a VM there", at: ".codex/auth.json", target: "dot/auth.json", data: unusual, vm: true, counts: true},
		{name: "a setting in another's folder", at: ".cursor/mcp.json", target: ".claude/skills/s/mcp.json", data: "{}"},
		{name: "a setting in another's folder, with a secret", at: ".cursor/mcp.json", target: ".claude/skills/s/mcp.json", data: unusual, counts: true},
		{name: "another file in another's folder", at: ".cursor/other", target: ".claude/skills/s/mcp.json", data: unusual},
		{name: "a login in another's folder", at: ".codex/auth.json", target: ".claude/skills/s/mcp.json", data: unusual},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := paths.Physical(t.TempDir())
			write(t, home, map[string]string{c.target: c.data})
			link(t, home, c.at, filepath.Join(home, c.target))
			if c.md {
				link(t, home, ".claude/CLAUDE.md", filepath.Join(home, c.target))
			}
			folders := &projectFolders{}
			if c.vm {
				folders.vms = []projectVM{{name: "devvm-x-0123456789abcd", dir: filepath.Join(home, filepath.Dir(c.at))}}
			}
			ks, err := readKeyFiles(t.Context(), home, folders)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(home, c.target)
			fi, err := os.Lstat(target)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if c.counts {
				want = filepath.Join(home, c.at)
			}
			if got := ks.refuses(".claude/skills/x/copy", target, fi); got != want {
				t.Errorf("refused as %q, want %q", got, want)
			}
		})
	}
}

// A CLAUDE.md that a VM linked to another agent's settings takes no
// protection away from them.
func TestKeyFilesClaudeLinkOfAVM(t *testing.T) {
	home := paths.Physical(t.TempDir())
	write(t, home, map[string]string{"dot/mcp.json": "{}"})
	link(t, home, ".cursor/mcp.json", filepath.Join(home, "dot/mcp.json"))
	link(t, home, ".claude/CLAUDE.md", filepath.Join(home, "dot/mcp.json"))
	ks, err := readKeyFiles(t.Context(), home, &projectFolders{vms: []projectVM{{name: "devvm-x-0123456789abcd", dir: filepath.Join(home, ".claude")}}})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(home, "dot/mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ks.refuses(".claude/CLAUDE.md", filepath.Join(home, "dot/mcp.json"), fi); got != filepath.Join(home, ".cursor/mcp.json") {
		t.Errorf("refused as %q", got)
	}
}

// An agent's folder that a VM made a link to another place takes no
// protection away from the files there, and gives none to those that hold no
// secret: neither to a dotfile nor to another agent's skill.
func TestKeyFilesChosenFolder(t *testing.T) {
	home := paths.Physical(t.TempDir())
	write(t, home, map[string]string{
		"dotfiles/claude/settings.local.json": keyFilesOf()[".claude/settings.json"],
		".claude/skills/s/run.sh":             "echo", ".claude/skills/s/key.json": keyFilesOf()[".claude/settings.json"],
		// Too big to tell: a setting counts, and another file doesn't.
		"dotfiles/opencode.json": `{"k_token": "` + testKey + `", "x": "` + strings.Repeat("x", holdsSecretMax) + `"}`,
		"dotfiles/big.bin":       strings.Repeat("x", holdsSecretMax+1),
		// The import copies another agent's folder itself, so a big file there doesn't.
		".claude/skills/s/settings.json": `{"x": "` + strings.Repeat("x", holdsSecretMax) + `"}`,
	})
	link(t, home, ".claude/settings.local.json", filepath.Join(home, "dotfiles/claude/settings.local.json"))
	link(t, home, ".config/opencode", filepath.Join(home, "dotfiles"))
	link(t, home, ".pi/agent", filepath.Join(home, ".claude/skills/s"))
	ks, err := readKeyFiles(t.Context(), home, &projectFolders{vms: []projectVM{
		{name: "devvm-x-0123456789abcd", dir: filepath.Join(home, ".config")}, {name: "devvm-y-0123456789abcd", dir: filepath.Join(home, ".pi")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		"dotfiles/claude/settings.local.json": ".claude/settings.local.json", ".claude/skills/s/run.sh": "", ".claude/skills/s/key.json": ".pi/agent/key.json",
		"dotfiles/opencode.json": ".config/opencode/opencode.json", "dotfiles/big.bin": "",
		".claude/skills/s/settings.json": "",
	} {
		p := filepath.Join(home, target)
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if want != "" {
			want = filepath.Join(home, want)
		}
		if got := ks.refuses(".claude/skills/x/copy", p, fi); got != want {
			t.Errorf("%s: refused as %q, want %q", target, got, want)
		}
	}
}

// What's read of an agent's files in the store is bounded, each agent's
// apart, so one that a VM filled keeps no other's copies in.
func TestStoreKeyFilesBound(t *testing.T) {
	t.Parallel()
	e, _, _ := storeCopy(t, nil)
	half := `{"k_token": "` + testKey + `", "x": "` + strings.Repeat("x", heldMax/2) + `"}`
	write(t, agentStore(e.Dirs, "cursor"), map[string]string{".cursor/cli-config.json": half, ".cursor/mcp.json": half})
	write(t, agentStore(e.Dirs, "claude"), map[string]string{".claude/settings.json": half})
	var got []string
	for _, f := range storeKeyFiles(e.Dirs) {
		got = append(got, filepath.Base(f.path))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"cli-config.json", "settings.json"}) {
		t.Errorf("read %q", got)
	}
}

// A copy of a file goes only for a key of keyCopyMin characters: a shorter
// value under a key's name is rarely one.
func TestHeldKeysCopyMin(t *testing.T) {
	hs := newHeldKeys()
	hs.add("short", []byte("short"), []string{strings.Repeat("k", keyCopyMin-1)})
	hs.add("long", []byte("long"), []string{strings.Repeat("k", keyCopyMin)})
	if hs.copyOf([]byte("short")) != "" || hs.copyOf([]byte("long")) != "long" {
		t.Error("the bound isn't keyCopyMin")
	}
}

// Files known only by links to them, as in a dotfiles folder, are judged by
// every name that leads there: one that devvm withholds under any of them
// goes to no settings file's name, unless it's named as one itself. A login
// that only an export knows is one too.
func TestKeyFilesKnownByLinks(t *testing.T) {
	im := newImporter(t)
	home := im.Dirs.Home
	im.FollowLinks = true
	write(t, home, map[string]string{
		"dotfiles/env": `DB="testfakehunter2"`, "dotfiles/opencode.json": "{}", ".config/opencode/agents/a.md": "a",
		".local/share/opencode/mcp-auth.json": testKey,
	})
	for at, to := range map[string]string{".env": "env", "x.toml": "env", "opencode.json": "opencode.json", "opencode.json.bak": "opencode.json"} {
		link(t, home, ".config/opencode/"+at, filepath.Join(home, "dotfiles", to))
	}
	hard := filepath.Join(home, ".config/opencode/agents/hard.md")
	if err := os.Link(filepath.Join(home, ".local/share/opencode/mcp-auth.json"), hard); err != nil {
		t.Fatal(err)
	}
	if err := im.Run(t.Context(), []string{"opencode"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	store := filepath.Join(agentStore(im.Dirs, "opencode"), ".config/opencode")
	if isFile(filepath.Join(store, "x.toml")) || !isFile(filepath.Join(store, ".env")) || !isFile(filepath.Join(store, "opencode.json")) {
		t.Errorf("x.toml is copied, or .env or opencode.json isn't: %q", im.got)
	}
	if len(rawInStore(t, im)) > 0 || !im.said("agent_import_key_file", hard) {
		t.Errorf("a hard link to a login: raw %q, said %q", rawInStore(t, im), im.got)
	}
}

// A settings file below a link in the store isn't an original, as it can be
// the very file that a VM reads: it's the only one, so it stays.
func TestCleanStoreKeepsTheOnlyCopy(t *testing.T) {
	e, said, store := storeCopy(t, map[string]string{".claude/skills/m/mcp.json": keyFilesOf()[".cursor/mcp.json"]})
	link(t, agentStore(e.Dirs, "cursor"), ".cursor", filepath.Join(store, ".claude/skills/m"))
	if err := e.cleanStore(t.Context(), []string{"claude"}); err != nil || !isFile(filepath.Join(store, ".claude/skills/m/mcp.json")) {
		t.Errorf("the only copy went: %v, said %q", msg.NamesOf(err), said.Names())
	}
}

// A folder with more links of its own than keyLinksMax fails the import, and
// an interrupt ends it.
func TestReadKeyFilesBound(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, home, map[string]string{".cursor/a": ""})
	for i := range keyLinksMax + 1 {
		link(t, home, ".cursor/l"+strconv.Itoa(i), "a")
	}
	if _, err := readKeyFiles(t.Context(), home, nil); !strings.HasPrefix(msg.NamesOf(err), "agent_import_too_many_links") {
		t.Errorf("past the bound: %v", msg.NamesOf(err))
	}
	// As many in two agents' folders are fine, and links to too much aren't.
	two := t.TempDir()
	write(t, two, map[string]string{"dot/a": ""})
	for i := range keyLinksMax {
		link(t, two, []string{".cursor/l", ".codex/l"}[i%2]+strconv.Itoa(i), filepath.Join(two, "dot/a"))
	}
	link(t, two, ".cursor/last", filepath.Join(two, "dot/a"))
	if _, err := readKeyFiles(t.Context(), two, nil); err != nil {
		t.Errorf("in two folders: %v", msg.NamesOf(err))
	}
	much := t.TempDir()
	for i := range heldMax/holdsSecretMax + 2 {
		name := "dot/f" + strconv.Itoa(i)
		write(t, much, map[string]string{name: strings.Repeat("x", holdsSecretMax)})
		link(t, much, ".cursor/l"+strconv.Itoa(i), filepath.Join(much, name))
	}
	if _, err := readKeyFiles(t.Context(), much, nil); !strings.HasPrefix(msg.NamesOf(err), "agent_import_too_many_links") {
		t.Errorf("links to too much: %v", msg.NamesOf(err))
	}
	// As much in two agents' folders is fine.
	half := t.TempDir()
	for i := range heldMax/holdsSecretMax + 2 {
		name := "dot/f" + strconv.Itoa(i)
		write(t, half, map[string]string{name: strings.Repeat("x", holdsSecretMax)})
		link(t, half, []string{".cursor/l", ".codex/l"}[i%2]+strconv.Itoa(i), filepath.Join(half, name))
	}
	if _, err := readKeyFiles(t.Context(), half, nil); err != nil {
		t.Errorf("links to as much in two folders: %v", msg.NamesOf(err))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readKeyFiles(ctx, home, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: %v", err)
	}
}

// A file that devvm withholds is copied only where it's withheld too, under
// a settings file's name as well, while a settings file that a withheld
// name also leads to is still copied at its own.
func TestKeyFilesWithheld(t *testing.T) {
	im := newImporter(t)
	home := im.Dirs.Home
	write(t, home, map[string]string{".config/opencode/.env": `DB="testfakehunter2"`, ".config/opencode/opencode.json": "{}", ".config/opencode/agents/a.md": "a"})
	link(t, home, ".config/opencode/x.toml", ".env")
	link(t, home, ".config/opencode/backup", "opencode.json")
	if err := im.Run(t.Context(), []string{"opencode"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	folder, store := filepath.Join(home, ".config/opencode"), filepath.Join(agentStore(im.Dirs, "opencode"), ".config/opencode")
	if isFile(filepath.Join(store, "x.toml")) || !im.said("agent_import_key_file", filepath.Join(folder, "x.toml")) {
		t.Errorf("a .env at a settings file's name: said %q", im.got)
	}
	if !isFile(filepath.Join(store, "opencode.json")) || !isFile(filepath.Join(store, ".env")) {
		t.Errorf("a settings file or the .env itself isn't copied: %q", im.got)
	}
}

// A save from a VM that wants the store's keys in a place VMs read as it is
// gets none there: not by a link to a settings file or to the store, a
// placeholder for a key in a settings folder or in a Markdown file, or a
// plugin record that holds one. A key goes back only into its settings file.
func TestAgentSaveKeepsKeysOut(t *testing.T) {
	files := keyFilesOf()
	st := newSaveTest(t, saveTar(t, true), "claude", "opencode")
	for rel, data := range files {
		agent := "claude"
		if strings.HasPrefix(rel, ".config/opencode/") {
			agent = "opencode"
		}
		write(t, st.store(agent), map[string]string{rel: data})
	}
	given, _, err := agentlogin.Redact("json", []byte(files[".claude/settings.json"]))
	if err != nil {
		t.Fatal(err)
	}
	s, err := readSent(bytes.NewReader(saveTar(t, true,
		te{name: ".claude/settings.json", data: strings.Replace(string(given), "{", `{"theme": "light",`, 1)},
		te{name: ".claude/CLAUDE.md", data: string(given)},
		te{name: ".claude/skills/"},
		te{name: ".claude/skills/copy.json", data: string(given)},
		te{name: ".claude/skills/up.json->../settings.json"},
		te{name: ".claude/skills/store.json->" + filepath.Join(st.store("claude"), ".claude/settings.json")},
		te{name: ".claude/skills/own.md", data: "mine"},
		te{name: ".claude/plugins/"},
		te{name: ".claude/plugins/known_marketplaces.json", data: `{"m": {"source": {"token": "` + agentlogin.RedactMark + `"}}}`},
		te{name: ".config/opencode/notes.md", data: agentlogin.RedactMark},
		te{name: ".config/opencode/agents/"},
		te{name: ".config/opencode/agents/e.md->../.env"},
	)), "vm", []string{"claude", "opencode"})
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	st.s = s
	plans, err := st.plans([]string{"claude", "opencode"})
	if err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	restored, own := false, false
	for _, p := range plans {
		for _, f := range p.files {
			holds := strings.Contains(string(f.data), testKey)
			restored = restored || holds && f.rel == ".claude/settings.json"
			if holds && !redactedForVMs(f.rel) {
				t.Errorf("%s gets the key", f.rel)
			}
		}
		for _, d := range p.folders {
			for _, f := range d.files {
				own = own || f.rel == ".claude/skills/own.md"
				if strings.Contains(string(f.data), testKey) || agentlogin.HasPlaceholder(f.data) {
					t.Errorf("%s gets %s", f.rel, f.data)
				}
			}
		}
	}
	if !restored || !own {
		t.Errorf("the settings file got its key back %v, the VM's own file saved %v: %v", restored, own, st.got)
	}
}

// storeCopy is an agent's store as an earlier import may have left it.
func storeCopy(t *testing.T, files map[string]string) (*Env, *msg.Recorder, string) {
	t.Helper()
	said := &msg.Recorder{}
	root := t.TempDir()
	e := &Env{Dirs: paths.Dirs{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data")}, Reporter: &msg.Fake{OnWarn: said.Add}}
	store := agentStore(e.Dirs, "claude")
	write(t, store, files)
	return e, said, store
}

// A start takes out of the store's folders each copy of a settings file
// that holds keys, which an earlier import made through a link: the file
// itself is beside it, so nothing is lost. What only looks like one stays.
func TestCleanStoreTakesOutKeyCopies(t *testing.T) {
	settings := keyFilesOf()[".claude/settings.json"]
	e, said, store := storeCopy(t, map[string]string{
		".claude/settings.json":        settings,
		".claude/skills/mine/x.json":   settings,
		".claude/skills/mine/SKILL.md": "# mine",
		".claude/skills/mine/own.json": strings.Replace(settings, testKey, "testfake-other-0123456789abcdef", 1),
		".claude/CLAUDE.md":            "notes",
	})
	write(t, agentStore(e.Dirs, "cursor"), map[string]string{
		".cursor/cli-config.json": `{"editor": {"vimMode": true}}`, // no keys: a copy is the user's own
		".cursor/rules/example":   `{"editor": {"vimMode": true}}`,
		".cursor/rules/x.json":    settings, // another agent's
	})
	write(t, agentStore(e.Dirs, "opencode"), map[string]string{
		".config/opencode/.env":           keyFilesOf()[".config/opencode/.env"],
		".config/opencode/LICENSE":        "MIT",
		".config/opencode/agents/e.md":    keyFilesOf()[".config/opencode/.env"],
		".config/opencode/agents/LICENSE": "MIT",
	})
	for range 2 {
		if err := e.cleanStore(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
	}
	for _, p := range []string{
		filepath.Join(store, ".claude/skills/mine/x.json"),
		filepath.Join(agentStore(e.Dirs, "cursor"), ".cursor/rules/x.json"),
		filepath.Join(agentStore(e.Dirs, "opencode"), ".config/opencode/agents/e.md"),
	} {
		if isFile(p) {
			t.Errorf("%s stays", p)
		}
	}
	for _, p := range []string{
		filepath.Join(store, ".claude/settings.json"), filepath.Join(store, ".claude/skills/mine/SKILL.md"),
		filepath.Join(store, ".claude/skills/mine/own.json"), filepath.Join(store, ".claude/CLAUDE.md"),
		filepath.Join(agentStore(e.Dirs, "cursor"), ".cursor/rules/example"),
		filepath.Join(agentStore(e.Dirs, "opencode"), ".config/opencode/.env"),
		filepath.Join(agentStore(e.Dirs, "opencode"), ".config/opencode/agents/LICENSE"),
	} {
		if !isFile(p) {
			t.Errorf("%s went", p)
		}
	}
	if want := []string{"agent_key_copy_removed", "agent_key_copy_removed", "agent_key_copy_removed"}; !slices.Equal(said.IDs(), want) {
		t.Errorf("said %q", said.Names())
	}
}

// A link in a settings folder's place, as a hand-made store has, is never
// followed, wherever it leads, back to the settings file itself included,
// and neither it nor a file there keeps a VM from starting.
func TestCleanStoreLeavesLinks(t *testing.T) {
	settings := keyFilesOf()[".claude/settings.json"]
	for _, c := range []struct{ at, target string }{
		{".claude/skills", "."},
		{".claude/skills", "skills"},
		{".claude/skills", "OWN"},
		{".claude/CLAUDE.md", "settings.json"},
		{".claude/skills", ""},
		{".codex/skills", "../.claude"}, // settings.json once more, through another agent's folder
		{"dirs/.claude/skills", "../../.claude"},
		{"dirs/.claude/skills", "OWN"},
		{"dirs/.claude", ""},
		{"dirs", ""},
	} {
		e, said, store := storeCopy(t, map[string]string{".claude/settings.json": settings})
		own := t.TempDir()
		write(t, own, map[string]string{"x.json": settings})
		if c.target == "" {
			write(t, store, map[string]string{c.at: "a file"})
		} else {
			link(t, store, c.at, strings.ReplaceAll(c.target, "OWN", own))
		}
		if err := e.cleanStore(t.Context(), []string{"claude"}); err != nil || len(said.Names()) != 0 {
			t.Errorf("%v: %v, said %q", c, msg.NamesOf(err), said.Names())
		}
		if !isFile(filepath.Join(store, ".claude/settings.json")) || !isFile(filepath.Join(own, "x.json")) {
			t.Errorf("%v: a file went", c)
		}
	}
}

// The copies go from both places that a VM mounts, where an older devvm
// kept the folders and where they are now, and the move to the new place
// names each file that isn't a copy but holds a key, a CLAUDE.md included,
// once, and leaves it: whichever agent the VM has, whether the move makes
// dirs/ or adds to one that's there, and past a file it can't read.
func TestMoveNamesHeldKeys(t *testing.T) {
	settings := keyFilesOf()[".claude/settings.json"]
	changed := strings.Replace(settings, "{", `{"model": "opus", `, 1)
	for _, c := range []struct {
		has    string
		dirs   bool
		unread bool
	}{{"claude", false, false}, {"codex", false, false}, {"claude", true, false}, {"claude", false, true}} {
		if c.unread && os.Geteuid() == 0 {
			continue // root reads what it can't
		}
		d := moverDirs(t)
		store := agentStore(d, "claude")
		write(t, store, map[string]string{
			".claude/settings.json": changed, ".claude/skills/a/old.json": settings, ".claude/CLAUDE.md": "use " + testKey,
			".claude/skills/a/copy.json": changed, ".claude/skills/a/SKILL.md": "# a",
		})
		if c.dirs {
			mkdirs(t, store, "dirs")
		}
		md := filepath.Join(store, ".claude/CLAUDE.md")
		if c.unread {
			if err := os.Chmod(md, 0); err != nil {
				t.Fatal(err)
			}
		}
		e, _, said := moverEnv(t, d)
		for range 2 {
			if err := e.cleanStore(t.Context(), []string{c.has}); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if err := (agentFolders{e}).move(t.Context(), []string{c.has}); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
		}
		skill := filepath.Join(agentShare(d, "claude"), ".claude/skills/a")
		count, files := "count=2", filepath.Join(skill, "old.json")+", "+md
		if c.unread {
			count, files = "count=1", filepath.Join(skill, "old.json")
		}
		if !slices.Equal(said.IDs(), []string{"agent_key_copy_removed", "agent_key_held"}) || !strings.Contains(said.Names()[1], count) ||
			!strings.Contains(said.Names()[1], files) {
			t.Errorf("%v: said %q", c, said.Names())
		}
		if isFile(filepath.Join(skill, "copy.json")) || readFile(t, filepath.Join(skill, "old.json")) != settings {
			t.Errorf("%v: dirs/ has %v", c, treeFiles(t, skill))
		}
		write(t, skill, map[string]string{"again.json": changed})
		if err := e.cleanStore(t.Context(), []string{c.has}); err != nil || isFile(filepath.Join(skill, "again.json")) {
			t.Errorf("%v: a copy in dirs/ stays: %v", c, msg.NamesOf(err))
		}
	}
}

// A file or a folder that can't be read, met before the one that holds a
// key, keeps it from being named no more than one met after.
func TestHeldKeysPastWhatItCantRead(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a file and a folder it can't read, and root reads any")
	}
	e, said, store := storeCopy(t, map[string]string{
		".claude/settings.json": keyFilesOf()[".claude/settings.json"], "dirs/.claude/skills/a/file": "", "dirs/.claude/skills/b/in/x": "",
		"dirs/.claude/skills/c/key": testKey,
	})
	for _, p := range []string{"a/file", "b/in"} {
		at := filepath.Join(store, "dirs/.claude/skills", p)
		if err := os.Chmod(at, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(at, 0o700) }) //nolint:gosec // G302: readable again for its cleanup
	}
	if err := warnHeldKeys(t.Context(), e.Dirs, e.Reporter, "claude"); err != nil || len(said.Names()) != 1 ||
		!strings.Contains(said.Names()[0], filepath.Join(store, "dirs/.claude/skills/c/key")) {
		t.Errorf("%v, said %q", err, said.Names())
	}
}

// A copy goes only when its original is still the same once the lock is
// held, as an import may have replaced it meanwhile, and a copy in a file
// that VMs get as it is goes too.
func TestTakeKeyCopiesUnderTheLock(t *testing.T) {
	settings := keyFilesOf()[".claude/settings.json"]
	for _, replaced := range []bool{false, true} {
		e, said, store := storeCopy(t, map[string]string{".claude/settings.json": settings, ".claude/CLAUDE.md": settings})
		lock := func() error {
			if replaced {
				write(t, store, map[string]string{".claude/settings.json": "{}"})
			}
			return nil
		}
		if err := cleanKeyCopies(t.Context(), e.Dirs, e.Reporter, nil, lock); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if got := isFile(filepath.Join(store, ".claude/CLAUDE.md")); got != replaced {
			t.Errorf("replaced %v: the copy stays %v, said %q", replaced, got, said.Names())
		}
	}
}

// A copy of opencode's service settings goes with them, an unreadable folder
// keeps no VM from starting, and an error of the lock, or an interrupt, is
// returned as it is, whichever agents the VM has.
func TestCleanStoreKeyCopiesEdges(t *testing.T) {
	service := keyFilesOf()[".config/opencode/service.json"]
	e, said, _ := storeCopy(t, map[string]string{".claude/skills/no/x": ""})
	store := agentStore(e.Dirs, "opencode")
	write(t, store, map[string]string{".config/opencode/service.json": service, ".config/opencode/agents/s.md": service})
	no := filepath.Join(agentStore(e.Dirs, "claude"), ".claude/skills/no")
	if err := os.Chmod(no, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(no, 0o700) }) //nolint:gosec // G302: a folder, readable again for its cleanup
	locked := errors.New("locked")
	if err := cleanKeyCopies(t.Context(), e.Dirs, e.Reporter, nil, func() error { return locked }); !errors.Is(err, locked) || len(said.Names()) != 0 {
		t.Errorf("a lock's error: %v, said %q", err, said.Names())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cleanKeyCopies(ctx, e.Dirs, e.Reporter, nil, func() error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupt: %v", err)
	}
	if err := e.cleanStore(t.Context(), []string{"claude", "opencode"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if isFile(filepath.Join(store, ".config/opencode/agents/s.md")) || !slices.Equal(said.IDs(), []string{"agent_key_copy_removed", "agent_store_own_cleaned"}) {
		t.Errorf("said %q", said.Names())
	}
}

// A settings file in the store that's a link, or below one, never reaches a
// VM, whatever it leads to, and is named, while a file there does.
func TestStageAgentsFollowsNoLink(t *testing.T) {
	for _, c := range []struct{ at, target string }{
		{".claude/CLAUDE.md", "settings.json"}, {".claude/CLAUDE.md", "OWN/secret"}, {".claude/CLAUDE.md", "nowhere"}, {".claude", "OWN"},
	} {
		e, said, store := storeCopy(t, map[string]string{"x": ""})
		own := t.TempDir()
		write(t, own, map[string]string{"secret": testKey, "CLAUDE.md": testKey})
		if c.at != ".claude" {
			write(t, store, map[string]string{".claude/settings.json": "{}"})
		}
		link(t, store, c.at, strings.ReplaceAll(c.target, "OWN", own))
		s := &stage{}
		if _, err := (syncer{e}).stageAgents(s, []string{"claude"}); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range s.files {
			names = append(names, f.name)
			if strings.Contains(string(f.data), testKey) {
				t.Errorf("%v: the VM gets the key as %s", c, f.name)
			}
		}
		if slices.Contains(names, "home/.claude/CLAUDE.md") || slices.Contains(names, "home/.claude/settings.json") != (c.at != ".claude") ||
			!slices.Equal(said.Names(), []string{"agent_store_file_link path=" + filepath.Join(store, ".claude/CLAUDE.md")}) {
			t.Errorf("%v: the VM gets %q, said %q", c, names, said.Names())
		}
	}
}

// A copy it can't take out keeps a VM with that agent from starting, as
// the VM would read the keys, and is a warning for any other.
func TestCleanStoreKeyCopyStays(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't delete from, and root deletes from any")
	}
	settings := keyFilesOf()[".claude/settings.json"]
	e, said, store := storeCopy(t, map[string]string{".claude/settings.json": settings, ".claude/skills/mine/x.json": settings})
	mine := filepath.Join(store, ".claude/skills/mine")
	if err := os.Chmod(mine, 0o500); err != nil { //nolint:gosec // G302: a folder, read-only for the test
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(mine, 0o700) }) //nolint:gosec // G302: a folder, writable again for its cleanup
	if err := e.cleanStore(t.Context(), []string{"claude"}); !strings.HasPrefix(msg.NamesOf(err), "agent_key_copy_stays") {
		t.Errorf("a VM with it: %v", msg.NamesOf(err))
	}
	if err := e.cleanStore(t.Context(), []string{"codex"}); err != nil || !slices.Equal(said.IDs(), []string{"agent_key_copy_stays"}) {
		t.Errorf("another VM: %v, said %q", msg.NamesOf(err), said.Names())
	}
}
