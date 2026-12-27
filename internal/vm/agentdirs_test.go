package vm

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/state"
)

// treeFiles is what's below dir: each folder's path with a / after it, each
// file's with its content, each link's with where it leads. None for no
// folder.
func treeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.IsDir():
			out[filepath.ToSlash(rel)+"/"] = ""
		case d.Type()&fs.ModeSymlink != 0:
			out[filepath.ToSlash(rel)], err = os.Readlink(p)
		default:
			out[filepath.ToSlash(rel)] = readFile(t, p)
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// moverEnv is an Env on a fake backend over the folders d, whose warnings
// and other lines are in said.
func moverEnv(t *testing.T, d paths.Dirs) (e *Env, f *backendtest.Fake, said *msg.Recorder) {
	t.Helper()
	f = backendtest.New("fake", allNative())
	reg, err := backend.NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	said = &msg.Recorder{}
	return &Env{Dirs: d, Registry: reg, Reporter: &msg.Fake{OnWarn: said.Add, OnInfo: said.Add}}, f, said
}

func moverDirs(t *testing.T) paths.Dirs {
	t.Helper()
	root := t.TempDir()
	return paths.Dirs{Home: filepath.Join(root, "home"), Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config")}
}

// checkMovedStore moves a release's agent store, d's copy of it, as the
// first launch does, and checks each of names, the agents it has: what VMs
// mount is one folder, with every settings folder the release kept, as it
// was, and no file that's a setting or a login; the settings files are as
// they were. With no VM the old folders then go, and a second run changes
// nothing.
func checkMovedStore(t *testing.T, d paths.Dirs, names ...string) {
	t.Helper()
	before := map[string]map[string]string{}
	for _, a := range names {
		before[a] = treeFiles(t, agentStore(d, a))
	}
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), names); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	dirs, left := agentMounts(d, names)
	var want []string
	for _, a := range names {
		want = append(want, agentShare(d, a))
	}
	slices.Sort(dirs)
	slices.Sort(want)
	if !slices.Equal(dirs, want) || len(left) != 0 {
		t.Errorf("mounts %q, left out %v, want %q", dirs, left, want)
	}
	for _, a := range names {
		share := treeFiles(t, agentShare(d, a))
		checkNoSettings(t, a, share)
		for p, data := range before[a] {
			in := isFolderOf(a, p)
			if got, ok := share[p]; ok != in && !strings.HasSuffix(p, "/") || in && got != data {
				t.Errorf("%s's %s: in what VMs mount %v, want %v", a, p, ok, in)
			}
		}
	}
	// No VM's state is the fake backend's, so e reads none.
	e.Dirs.Data = filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(e.Dirs.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, e.Dirs.Data, map[string]string{"agents-moved.json": readOr(d.AgentsMoved())})
	if _, kept, err := (agentFolders{e}).retire(t.Context()); err != nil || len(kept) != 0 {
		t.Fatal(err)
	}
	after := map[string]map[string]string{}
	for _, a := range names {
		after[a] = treeFiles(t, agentStore(d, a))
		for p, data := range before[a] {
			got, ok := after[a][p]
			if in := isFolderOf(a, p); in && ok {
				t.Errorf("%s's %s is still where the release kept it", a, p)
			} else if !in && !strings.HasSuffix(p, "/") && got != data {
				t.Errorf("%s's settings file %s = %q, was %q", a, p, got, data)
			}
		}
	}
	if err := (agentFolders{e}).move(t.Context(), names); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	for _, a := range names {
		if got := treeFiles(t, agentStore(d, a)); !maps.Equal(got, after[a]) {
			t.Errorf("%s's store moved again: %v, was %v", a, got, after[a])
		}
	}
	if len(said.Names()) != 0 {
		t.Errorf("said %q", said.Names())
	}
}

// readOr is the file at p, "" for none.
func readOr(p string) string {
	b, _ := os.ReadFile(p) //nolint:gosec // the test's own sandbox
	return string(b)
}

// isFolderOf reports whether p, as treeFiles has it, is one of the agent's
// settings folders or in one, by the registry's own lists.
func isFolderOf(agent, p string) bool {
	d := agents.Of(agent)
	p = strings.TrimSuffix(p, "/")
	if rest, ok := strings.CutPrefix(p, d.Folder+"/"); ok && d.WholeFolder {
		return strings.Contains(rest, "/")
	}
	return slices.ContainsFunc(d.Dirs, func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") })
}

// checkNoSettings checks that share, what VMs mount of the agent, has no
// settings file or login of any agent, and no file outside the agent's
// folders.
func checkNoSettings(t *testing.T, agent string, share map[string]string) {
	t.Helper()
	for _, d := range agents.Defs {
		for _, f := range d.Files {
			if _, ok := share[f.Rel]; ok {
				t.Errorf("%s's mount holds the settings file %s", agent, f.Rel)
			}
		}
		for _, l := range d.Logins {
			if _, ok := share[l.Rel]; ok {
				t.Errorf("%s's mount holds the login %s", agent, l.Rel)
			}
		}
	}
	for p := range share {
		if !strings.HasSuffix(p, "/") && !isFolderOf(agent, p) {
			t.Errorf("%s's mount holds %s, in none of its folders", agent, p)
		}
	}
}

// Every settings file, every login and anything else that isn't in one of
// an agent's settings folders has its place outside what VMs mount, and
// what is in one, inside it.
func TestStoreRel(t *testing.T) {
	for _, d := range agents.Defs {
		var out, in []string
		for _, f := range d.Files {
			out = append(out, f.Rel)
		}
		for _, l := range d.Logins {
			out = append(out, l.Rel)
		}
		out = append(out, d.History...)
		out = append(out, d.Dirs...) // a file in a folder's place
		for _, dir := range d.Dirs {
			if _, seed := agents.SeedOf(dir); !seed {
				in = append(in, dir+"/x", dir+"/x/settings.json")
			}
		}
		for _, sd := range d.Seeds {
			out = append(out, sd.Rel+"/data/p/token.json", sd.Rel+"/installed_plugins.json")
			in = append(in, sd.Rel+"/"+sd.Entries[0])
		}
		if d.WholeFolder {
			out = append(out, d.Folder+"/opencode.json", d.Folder+"/.env", d.Folder+"/service.json", d.Folder+"/node_modules/x")
			in = append(in, d.Folder+"/agents/x.md")
		}
		for _, rel := range out {
			if got := storeRel(d.Name, rel, false); got != rel {
				t.Errorf("%s: the file %s goes to %s", d.Name, rel, got)
			}
		}
		for _, rel := range in {
			if got := storeRel(d.Name, rel, false); got != "dirs/"+rel || homeRel(got) != rel {
				t.Errorf("%s: the file %s goes to %s", d.Name, rel, got)
			}
		}
		for _, dir := range d.Dirs {
			if got := storeRel(d.Name, dir, true); got != "dirs/"+dir {
				t.Errorf("%s: the folder %s goes to %s", d.Name, dir, got)
			}
		}
		if got := storeRel(d.Name, d.Folder, true); got != d.Folder {
			t.Errorf("%s: its own folder goes to %s", d.Name, got)
		}
	}
}

// What VMs mount for an agent holds its settings folders alone: with any
// other entry there, such as a settings file put there by hand, a login, a
// link or another folder, no VM mounts it, and a warning names it. A link
// on the way to it isn't followed either.
func TestAgentMountsLeaveOutStrays(t *testing.T) {
	for _, c := range []struct{ agent, at string }{
		{"claude", ".claude/settings.json"},
		{"claude", ".claude/.credentials.json"},
		{"claude", ".claude.json"},
		{"claude", ".claude/projects/p.jsonl"},
		{"codex", ".codex/auth.json"},
		{"pi", ".pi/agent/auth.json"},
		{"opencode", ".config/opencode/opencode.json"},
		{"opencode", ".config/opencode/service.json/x"},
		{"opencode", ".local/share/opencode/auth.json"},
		{"cursor", ".cursor/mcp.json"},
	} {
		e, _, said := moverEnv(t, moverDirs(t))
		share := agentShare(e.Dirs, c.agent)
		if err := os.MkdirAll(share, 0o700); err != nil {
			t.Fatal(err)
		}
		if got := (Launch{e}).AgentMounts([]string{c.agent}); !slices.Equal(got, []string{share}) {
			t.Errorf("%s: an empty one isn't mounted: %q", c.agent, got)
		}
		write(t, share, map[string]string{c.at: "testfake-secret"})
		if got := (Launch{e}).AgentMounts([]string{c.agent}); len(got) != 0 {
			t.Errorf("%s with %s: mounts %q", c.agent, c.at, got)
		}
		if !slices.Equal(said.IDs(), []string{"agent_dirs_stray"}) {
			t.Errorf("%s with %s: said %q", c.agent, c.at, said.Names())
		}
	}

	for _, at := range []string{"agents", "agents/claude", "agents/claude/dirs", "agents/claude/dirs/.claude", "agents/claude/dirs/.claude/skills"} {
		e, _, said := moverEnv(t, moverDirs(t))
		outside := t.TempDir()
		write(t, outside, map[string]string{"dirs/.claude/skills/x": "mine", ".claude/skills/x": "mine"})
		link := filepath.Join(e.Dirs.Config, filepath.FromSlash(at))
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		got := (Launch{e}).AgentMounts([]string{"claude"})
		if id := said.IDs(); len(got) != 0 || !slices.Equal(id, []string{"agent_dirs_link"}) && !slices.Equal(id, []string{"agent_dirs_stray"}) {
			t.Errorf("a link at %s: mounts %q, said %q", at, got, said.Names())
		}
	}
}

// oldStore fills d's agent store as devvm 0.2.1 kept it: Claude Code's
// settings file with a secret, its folders, a script, an empty folder, a
// link and its plugins' records among them, opencode's, and Codex's
// settings file with no folder.
func oldStore(t *testing.T, d paths.Dirs) {
	t.Helper()
	claude := agentStore(d, agents.Claude)
	write(t, claude, map[string]string{
		".claude/settings.json":                           `{"env": {"ANTHROPIC_API_KEY": "testfake-secret"}}`,
		".claude/skills/s/SKILL.md":                       "# s",
		".claude/skills/s/run.sh":                         "echo",
		".claude/commands/c.md":                           "c",
		".claude/plugins/known_marketplaces.json":         `{"m":{"installLocation":"` + claude + `/.claude/plugins/marketplaces/m"}}`,
		".claude/plugins/marketplaces/m/marketplace.json": `{}`,
	})
	if err := os.Chmod(filepath.Join(claude, ".claude/skills/s/run.sh"), 0o700); err != nil { //nolint:gosec // G302: a script, its owner's to run
		t.Fatal(err)
	}
	mkdirs(t, claude, ".claude/skills/empty")
	if err := os.Symlink("s/SKILL.md", filepath.Join(claude, ".claude/skills/link")); err != nil {
		t.Fatal(err)
	}
	write(t, agentStore(d, agents.Opencode), map[string]string{
		".config/opencode/opencode.json": `{"provider": {"x": {"options": {"apiKey": "testfake-secret"}}}}`,
		".config/opencode/agents/a.md":   "a",
	})
	write(t, agentStore(d, agents.Codex), map[string]string{".codex/config.toml": "model = 'x'"})
}

// movedShare is what VMs mount of Claude Code once oldStore is moved.
func movedShare(d paths.Dirs) map[string]string {
	return map[string]string{
		".claude/": "", ".claude/skills/": "", ".claude/skills/s/": "", ".claude/skills/empty/": "",
		".claude/skills/s/SKILL.md": "# s", ".claude/skills/s/run.sh": "echo", ".claude/skills/link": "s/SKILL.md",
		".claude/commands/": "", ".claude/commands/c.md": "c",
		".claude/plugins/": "", ".claude/plugins/marketplaces/": "", ".claude/plugins/marketplaces/m/": "",
		".claude/plugins/marketplaces/m/marketplace.json": "{}",
		".claude/plugins/known_marketplaces.json":         `{"m":{"installLocation":"` + agentShare(d, agents.Claude) + `/.claude/plugins/marketplaces/m"}}`,
	}
}

// A first launch copies every folder of a 0.2.1 store as it was, scripts'
// modes, empty folders and links included, with Claude Code's plugin
// records naming where they are now. A running VM's old mounts keep their
// folders, and only those, until it stops.
func TestMoveKeepsWhatARunningVMMounts(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	e, f, said := moverEnv(t, d)
	st := vmState(t, d, "devvm-p-00000000000000", withTools("claude"))
	skills, commands := filepath.Join(agentStore(d, "claude"), ".claude/skills"), filepath.Join(agentStore(d, "claude"), ".claude/commands")
	f.Instances[st.Name()] = backend.Instance{Name: st.Name(), Status: backend.StatusRunning, AgentDirs: []string{skills}}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got, want := treeFiles(t, agentShare(d, "claude")), movedShare(d); !maps.Equal(got, want) {
		t.Errorf("moved:\n%v, want\n%v", got, want)
	}
	if m := mode(t, filepath.Join(agentShare(d, "claude"), ".claude/skills/s/run.sh")); m != 0o700 {
		t.Errorf("the script's mode = %o", m)
	}
	gone, _, err := (agentFolders{e}).retire(t.Context())
	if err != nil || slices.Contains(gone, skills) || !slices.Contains(gone, commands) {
		t.Errorf("while it runs: deleted %q, %v", gone, err)
	}
	if readFile(t, filepath.Join(skills, "s/SKILL.md")) != "# s" || isDir(commands) {
		t.Error("the folder it mounts went, or one it doesn't stayed")
	}

	// What an import writes meanwhile is in what VMs mount now, and the old
	// folder still goes.
	write(t, agentShare(d, "claude"), map[string]string{".claude/skills/new/SKILL.md": "new"})
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	in := f.Instances[st.Name()]
	in.Status = backend.StatusStopped
	f.Instances[st.Name()] = in
	if gone, _, err := (agentFolders{e}).retire(t.Context()); err != nil || !slices.Equal(gone, []string{skills}) {
		t.Errorf("once it stopped: deleted %q, %v", gone, err)
	}
	if got := treeFiles(t, agentStore(d, "claude")); got[".claude/settings.json"] == "" || got["dirs/.claude/skills/new/SKILL.md"] != "new" || got["dirs/.claude/skills/s/SKILL.md"] != "# s" {
		t.Errorf("the store has %v", got)
	}
	if all, err := state.ReadAgentsMoved(d); err != nil || len(all["claude"].Hashes) != 0 {
		t.Errorf("recorded %v, %v", all, err)
	}
	if len(said.Names()) != 0 {
		t.Errorf("said %q", said.Names())
	}
}

// When devvm can't tell what every VM mounts, as a backend can't list or a
// state can't be read, no old folder goes.
func TestRetireKeepsWhenItCantTell(t *testing.T) {
	for _, why := range []string{"a backend that can't list", "a state that can't be read"} {
		d := moverDirs(t)
		oldStore(t, d)
		e, f, _ := moverEnv(t, d)
		st := vmState(t, d, "devvm-p-00000000000000", withTools("claude"))
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if why == "a backend that can't list" {
			f.Errs = map[string]error{"List": errors.New("no answer")}
		} else {
			write(t, filepath.Dir(st.File()), map[string]string{filepath.Base(st.File()): "not JSON"})
		}
		if gone, _, err := (agentFolders{e}).retire(t.Context()); err == nil || len(gone) != 0 {
			t.Errorf("%s: deleted %q, %v", why, gone, err)
		}
		if !isDir(filepath.Join(agentStore(d, "claude"), ".claude/skills")) {
			t.Errorf("%s: the old folder went", why)
		}
	}
}

// A kill at any step of the move, and of what deletes the old folders,
// loses nothing: from what each step leaves on disk, the next launch ends
// as one that was never killed does, with nothing left behind and nothing
// to say. At every step, what VMs mount holds no settings file, and each
// folder is whole in the old place, the new one or both.
func TestMoveSurvivesAKillAtEveryStep(t *testing.T) {
	t.Parallel()
	d := moverDirs(t)
	oldStore(t, d)
	// Opencode has its folder already, so its next run adds one.
	mkdirs(t, agentShare(d, agents.Opencode), ".config/opencode/mine")
	root := filepath.Dir(d.Config)
	var kills []string
	m := agentMove{dirs: d, Reporter: &msg.Fake{}}
	m.step = func() {
		checkNoSettings(t, "claude", treeFiles(t, agentShare(d, "claude")))
		share, old := treeFiles(t, agentShare(d, "claude")), treeFiles(t, agentStore(d, "claude"))
		if share[".claude/skills/s/SKILL.md"] != "# s" && old[".claude/skills/s/SKILL.md"] != "# s" {
			t.Errorf("step %d: a skill is in neither place", len(kills))
		}
		at := filepath.Join(t.TempDir(), "kill")
		if err := os.CopyFS(at, os.DirFS(root)); err != nil {
			t.Fatal(err)
		}
		kills = append(kills, at)
	}
	finish := func(m agentMove) {
		t.Helper()
		for _, a := range []string{"claude", "codex", "opencode"} {
			if say, err := m.run(t.Context(), a); err != nil || len(say) != 0 {
				t.Fatalf("%s: %v, said %v", a, err, say)
			}
			if _, kept, err := m.retire(t.Context(), a, func(string) bool { return false }); err != nil || len(kept) != 0 {
				t.Fatal(a, err)
			}
		}
	}
	finish(m)
	want := treeFiles(t, root)
	checkSteps := map[string]string{
		"config/agents/claude/dirs/.claude/skills/s/SKILL.md":                       "# s",
		"config/agents/opencode/dirs/.config/opencode/agents/a.md":                  "a",
		"config/agents/codex/.codex/config.toml":                                    "model = 'x'",
		"config/agents/opencode/dirs/.config/opencode/mine/":                        "",
		"config/agents/claude/dirs/.claude/skills/link":                             "s/SKILL.md",
		"config/agents/opencode/.config/opencode/opencode.json":                     `{"provider": {"x": {"options": {"apiKey": "testfake-secret"}}}}`,
		"config/agents/codex/dirs/":                                                 "",
		"config/agents/claude/dirs/.claude/plugins/marketplaces/m/":                 "",
		"config/agents/claude/dirs/.claude/commands/c.md":                           "c",
		"config/agents/claude/dirs/.claude/skills/empty/":                           "",
		"config/agents/claude/dirs/.claude/skills/s/run.sh":                         "echo",
		"config/agents/claude/.claude/settings.json":                                `{"env": {"ANTHROPIC_API_KEY": "testfake-secret"}}`,
		"config/agents/claude/dirs/.claude/plugins/marketplaces/m/marketplace.json": "{}",
	}
	for p, data := range checkSteps {
		if got, ok := want[p]; !ok || got != data {
			t.Errorf("never killed: %s = %q, %v", p, got, ok)
		}
	}
	if len(kills) < 15 {
		t.Fatalf("only %d steps", len(kills))
	}
	for i, kill := range kills {
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(root, os.DirFS(kill)); err != nil {
			t.Fatal(err)
		}
		m := agentMove{dirs: d, Reporter: &msg.Fake{}}
		for _, a := range []string{"claude", "codex", "opencode"} {
			if needed, err := m.needed(t.Context(), a); err != nil {
				t.Fatal(needed, err)
			}
		}
		finish(m)
		if got := treeFiles(t, root); !maps.Equal(got, want) {
			t.Errorf("killed at step %d, the next launch ends with\n%v, want\n%v", i, got, want)
		}
	}
}

// A user who makes dirs/ by hand, as the docs say to, loses none of the old
// folders by it: not after a first launch killed at any step, and not when
// an older devvm's import took dirs/ out while its record stayed. Those
// dirs/ lacks are copied into it, and one it has in part stays, named.
func TestMoveIntoAHandMadeDirs(t *testing.T) {
	t.Parallel()
	check := func(when string, d paths.Dirs) {
		t.Helper()
		write(t, agentShare(d, "claude"), map[string]string{".claude/skills/my-skill/SKILL.md": "by hand"})
		e, _, said := moverEnv(t, d)
		for range 2 {
			if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
				t.Fatal(when, msg.NamesOf(err))
			}
			if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil {
				t.Fatal(when, err)
			}
		}
		got := treeFiles(t, agentStore(d, "claude"))
		if got[".claude/skills/s/SKILL.md"] != "# s" || got["dirs/.claude/skills/my-skill/SKILL.md"] != "by hand" ||
			got["dirs/.claude/commands/c.md"] != "c" || got["dirs/.claude/plugins/marketplaces/m/marketplace.json"] != "{}" {
			t.Errorf("%s: the store has %v", when, got)
		}
		if !slices.Contains(said.IDs(), "agent_dirs_older") {
			t.Errorf("%s: said %q", when, said.Names())
		}
	}

	d := moverDirs(t)
	oldStore(t, d)
	root := filepath.Dir(d.Config)
	var kills []string
	m := agentMove{dirs: d, Reporter: &msg.Fake{}}
	m.step = func() {
		if isDir(agentShare(d, "claude")) {
			return // made, and nobody makes it by hand then
		}
		at := filepath.Join(t.TempDir(), "kill")
		if err := os.CopyFS(at, os.DirFS(root)); err != nil {
			t.Fatal(err)
		}
		kills = append(kills, at)
	}
	if _, err := m.run(t.Context(), "claude"); err != nil || len(kills) < 10 {
		t.Fatalf("%v, %d steps", err, len(kills))
	}
	for i, kill := range kills {
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(root, os.DirFS(kill)); err != nil {
			t.Fatal(err)
		}
		check("killed at step "+strconv.Itoa(i), d)
	}

	d = moverDirs(t)
	oldStore(t, d)
	if _, err := (agentMove{dirs: d, Reporter: &msg.Fake{}}).run(t.Context(), "claude"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(agentShare(d, "claude")); err != nil {
		t.Fatal(err)
	}
	check("taken out by an older devvm", d)
}

// A link that names the old store by its absolute path leads to the same
// folder where it is now, and any other leads where it did.
func TestMoveKeepsLinksInTheStore(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	store, skills := agentStore(d, "claude"), filepath.Join(agentStore(d, "claude"), ".claude/skills")
	for name, target := range map[string]string{
		"abs": filepath.Join(skills, "s"), "file": filepath.Join(store, ".claude/settings.json"), "away": "/srv/skill",
	} {
		if err := os.Symlink(target, filepath.Join(skills, name)); err != nil {
			t.Fatal(err)
		}
	}
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	got := treeFiles(t, filepath.Join(agentShare(d, "claude"), ".claude/skills"))
	if got["abs"] != filepath.Join(agentShare(d, "claude"), ".claude/skills/s") || got["file"] != filepath.Join(store, ".claude/settings.json") || got["away"] != "/srv/skill" {
		t.Errorf("links: %v", got)
	}
	// Found the same as its copy, as after a kill that left no record.
	if err := os.Remove(d.AgentsMoved()); err != nil {
		t.Fatal(err)
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || len(said.Names()) != 0 {
		t.Errorf("again: %v, said %q", msg.NamesOf(err), said.Names())
	}
}

// A link between two agents' old folders, or out of the store, leads to
// the same place once both have moved, however it's written, and one
// within its own folder stays as it's written.
func TestMoveKeepsLinksBetweenAgents(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	write(t, agentStore(d, "pi"), map[string]string{".pi/agent/skills/x/SKILL.md": "# x"})
	write(t, d.Config, map[string]string{"mine/SKILL.md": "mine"})
	opencode := filepath.Join(agentStore(d, "opencode"), ".config/opencode")
	write(t, opencode, map[string]string{"opencode.json": "{}", "agents/a.md": "a"})
	if err := os.Symlink("../opencode.json", filepath.Join(opencode, "agents/file")); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(agentStore(d, "claude"), ".claude/skills")
	pi := filepath.Join(agentStore(d, "pi"), ".pi/agent/skills/x")
	for name, target := range map[string]string{
		"rel": "../../../pi/.pi/agent/skills/x", "abs": pi, "out": "../../../../mine", "same": "./s",
	} {
		if err := os.Symlink(target, filepath.Join(skills, name)); err != nil {
			t.Fatal(err)
		}
	}
	e, _, said := moverEnv(t, d)
	for range 2 {
		if err := (agentFolders{e}).move(t.Context(), []string{"claude", "pi"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if isDir(skills) || isDir(pi) || len(said.Names()) != 0 {
		t.Errorf("the old folders stay, said %q", said.Names())
	}
	now := filepath.Join(agentShare(d, "claude"), ".claude/skills")
	for name, want := range map[string]string{"rel": "# x", "abs": "# x", "out": "mine", "same": "# s"} {
		if got := readFile(t, filepath.Join(now, name, "SKILL.md")); got != want {
			t.Errorf("%s leads to %q, want %q", name, got, want)
		}
	}
	if got := readFile(t, filepath.Join(agentShare(d, "opencode"), ".config/opencode/agents/file")); got != "{}" {
		t.Errorf("a link to a settings file leads to %q", got)
	}
	if got, _ := os.Readlink(filepath.Join(now, "same")); got != "./s" {
		t.Errorf("a link within its folder became %q", got)
	}
}

// A file in an old folder's place in dirs/, or above it, keeps no VM from
// starting: the old folder stays and is named, and the file keeps the
// mount out.
func TestMoveLeavesAFileInAFoldersPlace(t *testing.T) {
	for _, file := range []string{".claude/skills", ".claude"} {
		d := moverDirs(t)
		oldStore(t, d)
		write(t, agentShare(d, "claude"), map[string]string{file: "a file"})
		e, _, said := moverEnv(t, d)
		for range 2 {
			if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
				t.Fatal(file, msg.NamesOf(err))
			}
			if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil {
				t.Fatal(file, err)
			}
		}
		if readFile(t, filepath.Join(agentStore(d, "claude"), ".claude/skills/s/SKILL.md")) != "# s" || !slices.Contains(said.IDs(), "agent_dirs_older") {
			t.Errorf("%s: said %q", file, said.Names())
		}
		if readFile(t, filepath.Join(agentShare(d, "claude"), file)) != "a file" {
			t.Errorf("%s: the file changed", file)
		}
	}
}

// retire moves an old folder aside before it deletes any of it, so a kill
// leaves it whole or gone.
func TestRetireMovesAsideFirst(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	store := agentStore(d, "claude")
	m := agentMove{dirs: d, Reporter: &msg.Fake{}}
	if _, err := m.run(t.Context(), "claude"); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	want := readFile(t, filepath.Join(store, ".claude/skills/s/SKILL.md"))
	steps, whole := 0, false
	m.step = func() {
		steps++
		aside, _ := filepath.Glob(filepath.Join(store, movePrefix+"*", asideDir, "*"))
		if len(aside) != steps {
			t.Errorf("step %d: aside are %q", steps, aside)
		}
		for _, a := range aside {
			whole = whole || isFile(filepath.Join(a, "s/SKILL.md")) && readFile(t, filepath.Join(a, "s/SKILL.md")) == want
		}
	}
	gone, kept, err := m.retire(t.Context(), "claude", func(string) bool { return false })
	if err != nil || len(kept) != 0 || len(gone) != steps || steps == 0 || !whole {
		t.Errorf("gone %q, kept %v, %v; %d steps, whole %v", gone, kept, err, steps, whole)
	}
}

// A record holds through devvm's config folder being a link and its disk
// having another number since, as after a Mac restarts.
func TestRecordedThroughALink(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	if id, err := platform.FolderID(d.Config); err != nil || strings.Count(id, ":") != 2 {
		skiptest.Skip(t, skiptest.FSLacks("birth-times"), "it knows a folder on a disk numbered anew by its birth time")
	}
	to := d.Config + "-real"
	if err := os.Rename(d.Config, to); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(to, d.Config); err != nil {
		t.Fatal(err)
	}
	m := agentMove{dirs: d, Reporter: &msg.Fake{}}
	if _, err := m.run(t.Context(), "claude"); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	all, err := state.ReadAgentsMoved(d)
	if err != nil {
		t.Fatal(err)
	}
	was := all["claude"]
	_, rest, _ := strings.Cut(was.Dirs, ":")
	was.Dirs = "99999:" + rest
	if err := state.SetAgentMoved(d, "claude", was); err != nil {
		t.Fatal(err)
	}
	if got, err := m.recorded("claude"); err != nil || !maps.Equal(got, was.Hashes) {
		t.Errorf("recorded %v, %v, want %v", got, err, was.Hashes)
	}
}

// Once there's a dirs/, an old folder that can't be read keeps no VM from
// starting and no other folder from going: a launch and gc name it.
func TestRetireGoesOnPastAnUnreadFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a file or a folder it can't read, and root reads any")
	}
	d := moverDirs(t)
	oldStore(t, d)
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	skills := filepath.Join(agentStore(d, "claude"), ".claude/skills")
	if err := os.Chmod(filepath.Join(skills, "s/SKILL.md"), 0); err != nil {
		t.Fatal(err)
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || !slices.Equal(said.IDs(), []string{"agent_dirs_old_unread"}) {
		t.Errorf("a launch: %v, said %q", msg.NamesOf(err), said.Names())
	}
	p := GCPlan{agents: agentFolders{e}, exports: Exports{Dirs: d}}
	p.planAgentDirs(t.Context())
	if len(p.Warnings) != 1 || p.Warnings[0].ID() != "agent_dirs_old_unread" || len(p.AgentDirs) != 3 {
		t.Errorf("gc plans %q, warns %v", p.AgentDirs, p.Warnings)
	}
	if done, err := p.Apply(t.Context()); err != nil || done.AgentDirs != 3 || !isDir(skills) {
		t.Errorf("gc: deleted %d, %v", done.AgentDirs, err)
	}
	// Recorded or not.
	if err := os.Remove(d.AgentsMoved()); err != nil {
		t.Fatal(err)
	}
	p = GCPlan{agents: agentFolders{e}, exports: Exports{Dirs: d}}
	p.planAgentDirs(t.Context())
	if len(p.Warnings) != 1 || p.Warnings[0].ID() != "agent_dirs_old_unread" || len(p.AgentDirs) != 0 {
		t.Errorf("with no record, gc plans %q, warns %v", p.AgentDirs, p.Warnings)
	}
}

// An agent whose store can't be read keeps no other agent's old folders
// from going, and gc names it.
func TestRetireGoesOnPastAnUnreadStore(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a file or a folder it can't read, and root reads any")
	}
	d := moverDirs(t)
	oldStore(t, d)
	write(t, agentStore(d, "pi"), map[string]string{".pi/agent/skills/x/SKILL.md": "# x"})
	locked := filepath.Join(agentStore(d, "pi"), ".pi")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: a folder, readable again for its cleanup
	e, _, _ := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	p := GCPlan{agents: agentFolders{e}, exports: Exports{Dirs: d}}
	p.planAgentDirs(t.Context())
	if len(p.Warnings) != 1 || p.Warnings[0].ID() != "agent_dirs_store_unread" || len(p.AgentDirs) != 4 {
		t.Errorf("gc plans %q, warns %v", p.AgentDirs, p.Warnings)
	}
	if gone, _, err := (agentFolders{e}).retire(t.Context()); err != nil || len(gone) != 4 {
		t.Errorf("gone %q, %v", gone, err)
	}
}

// interrupting cancels the run at its first Info.
type interrupting struct {
	msg.Reporter
	cancel context.CancelFunc
}

func (r interrupting) Info(m msg.M) {
	r.cancel()
	r.Reporter.Info(m)
}

// An interrupt once an import is in place leaves the old folders recorded
// as replaced, so they go without a word.
func TestImportInterruptedOnceInPlace(t *testing.T) {
	im := newImporter(t)
	oldStore(t, im.Dirs)
	write(t, im.Dirs.Home, map[string]string{".claude/skills/mine/SKILL.md": "mine"})
	ctx, cancel := context.WithCancel(t.Context())
	im.Reporter = interrupting{im.Reporter, cancel}
	_ = im.Run(ctx, []string{"claude"}, true) // interrupted or not, the import is in place
	if ctx.Err() == nil || !isFile(filepath.Join(agentShare(im.Dirs, "claude"), ".claude/skills/mine/SKILL.md")) {
		t.Fatal("not interrupted once in place")
	}
	e, _, said := moverEnv(t, im.Dirs)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || len(said.Names()) != 0 {
		t.Errorf("then: %v, said %q", msg.NamesOf(err), said.Names())
	}
	if gone, _, err := (agentFolders{e}).retire(t.Context()); err != nil || len(gone) != 4 {
		t.Errorf("gone %q, %v", gone, err)
	}
}

// On a volume that ignores case, an import leaves an old folder that a
// running VM may mount whole, under whatever case its name has.
func TestImportLeavesOldFoldersOfAnotherCase(t *testing.T) {
	foldsCase(t)
	im := newImporter(t)
	store := agentStore(im.Dirs, "claude")
	write(t, store, map[string]string{".claude/Skills/s/SKILL.md": "old"})
	write(t, im.Dirs.Home, map[string]string{".claude/skills/mine/SKILL.md": "mine"})
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !isFile(filepath.Join(store, ".claude/Skills/s/SKILL.md")) {
		t.Error("the old folder was emptied")
	}
}

// A kill while it deletes an old folder, which is aside by then, leaves
// part of it in a move's staging folder, which the next launch takes out,
// and never reads as an old folder that changed.
func TestMoveKilledWhileDeleting(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	store := agentStore(d, "claude")
	mkdirs(t, store, movePrefix+"X/"+asideDir)
	if err := os.Rename(filepath.Join(store, ".claude/skills"), filepath.Join(store, movePrefix+"X", asideDir, "1")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(store, movePrefix+"X", asideDir, "1", "s")); err != nil {
		t.Fatal(err)
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if left, _ := filepath.Glob(filepath.Join(store, movePrefix+"*")); len(left) != 0 || len(said.Names()) != 0 {
		t.Errorf("left %q, said %q", left, said.Names())
	}
	if got := treeFiles(t, agentShare(d, "claude")); !maps.Equal(got, movedShare(d)) {
		t.Errorf("what VMs mount: %v", got)
	}
}

// What an import or a save kept, as it couldn't put the store back, holds
// settings for the user to copy, so a launch leaves it.
func TestMoveLeavesWhatAnUndoKept(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	kept := filepath.Join(agentStore(d, "claude"), stagePrefix+"X", asideDir)
	write(t, kept, map[string]string{"1": "the only copy"})
	e, _, _ := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got := readFile(t, filepath.Join(kept, "1")); got != "the only copy" {
		t.Errorf("kept = %q", got)
	}
}

// Two first launches at once take turns and end as one does.
func TestMoveTwoAtOnce(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	done, ctx := make(chan error), t.Context()
	for range 2 {
		e, _, _ := moverEnv(t, d)
		go func() {
			err := (agentFolders{e}).move(ctx, []string{"claude"})
			if err == nil {
				_, _, err = (agentFolders{e}).retire(ctx)
			}
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(msg.NamesOf(err))
		}
	}
	if got := treeFiles(t, agentShare(d, "claude")); !maps.Equal(got, movedShare(d)) {
		t.Errorf("what VMs mount: %v", got)
	}
	if left, _ := filepath.Glob(filepath.Join(d.Config, "agents", "*", ".devvm-*")); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}

// A user who goes back to devvm 0.2.1 and then comes forward again loses
// nothing that either version wrote. 0.2.1's import takes out all it
// doesn't know of the store, so the next launch starts again from what it
// wrote. Its save writes a folder beside the settings files: one that
// what VMs mount lacks is added to it, one the same as it goes, and one
// that differs stays, named, as what VMs mount does.
func TestMoveAfterGoingBack(t *testing.T) {
	d := moverDirs(t)
	oldStore(t, d)
	e, _, said := moverEnv(t, d)
	claude, share := agentStore(d, "claude"), agentShare(d, "claude")
	launch := func() {
		t.Helper()
		said.Reset()
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if _, kept, err := (agentFolders{e}).retire(t.Context()); err != nil || len(kept) != 0 {
			t.Fatal(err)
		}
	}
	launch()

	// 0.2.1's devvm agent import.
	if err := os.RemoveAll(share); err != nil {
		t.Fatal(err)
	}
	write(t, claude, map[string]string{".claude/skills/from021/SKILL.md": "021"})
	launch()
	if got := treeFiles(t, share); got[".claude/skills/from021/SKILL.md"] != "021" || len(got) != 4 || len(said.Names()) != 0 {
		t.Errorf("after its import: %v, said %q", got, said.Names())
	}

	// 0.2.1's devvm agent save: a folder it didn't find, one that's the same, one that isn't.
	write(t, claude, map[string]string{".claude/commands/c.md": "c", ".claude/skills/from021/SKILL.md": "021"})
	launch()
	if got := treeFiles(t, share); got[".claude/commands/c.md"] != "c" || isDir(filepath.Join(claude, ".claude/skills")) || isDir(filepath.Join(claude, ".claude/commands")) || len(said.Names()) != 0 {
		t.Errorf("after its save: %v, said %q", got, said.Names())
	}
	write(t, claude, map[string]string{".claude/skills/from021/SKILL.md": "newer"})
	want := []string{"agent_dirs_older dir=" + filepath.Join(share, ".claude/skills") + " old=" + filepath.Join(claude, ".claude/skills")}
	for range 2 {
		launch()
		if !slices.Equal(said.Names(), want) {
			t.Errorf("one that differs: said %q, want %q", said.Names(), want)
		}
	}
	if readFile(t, filepath.Join(claude, ".claude/skills/from021/SKILL.md")) != "newer" || readFile(t, filepath.Join(share, ".claude/skills/from021/SKILL.md")) != "021" {
		t.Error("one of the two that differ went")
	}
}

// A folder of a 0.2.1 store that's a link, or below one, which only a
// hand-made store has, isn't followed: what it leads to could be any folder
// of this machine's. A warning names it, the VM's other folders are moved,
// and nothing on either side of the link goes.
func TestMoveDoesntFollowLinks(t *testing.T) {
	for _, at := range []string{".claude/skills", ".claude"} {
		d := moverDirs(t)
		outside := t.TempDir()
		write(t, outside, map[string]string{"settings.json": "{}", "skills/x/SKILL.md": "mine", "x/SKILL.md": "mine", "id_rsa": "testfake-key"})
		link := filepath.Join(agentStore(d, "claude"), filepath.FromSlash(at))
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		e, _, said := moverEnv(t, d)
		before := treeFiles(t, outside)
		for range 2 {
			said.Reset()
			if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if _, kept, err := (agentFolders{e}).retire(t.Context()); err != nil || len(kept) != 0 {
				t.Fatal(err)
			}
			if want := []string{"agent_dirs_link link=" + link}; !slices.Equal(said.Names(), want) {
				t.Errorf("a link at %s: said %q, want %q", at, said.Names(), want)
			}
		}
		if got := treeFiles(t, agentShare(d, "claude")); len(got) != 0 {
			t.Errorf("a link at %s: copied %v", at, got)
		}
		if _, err := os.Lstat(link); err != nil || !maps.Equal(treeFiles(t, outside), before) {
			t.Errorf("a link at %s: it, or what it leads to, changed: %v", at, err)
		}
	}
}

// A folder that can't be copied fails the start of a VM with that agent,
// leaving the store as it was, and only warns for another VM.
func TestMoveFails(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a file or a folder it can't read, and root reads any")
	}
	d := moverDirs(t)
	oldStore(t, d)
	locked := filepath.Join(agentStore(d, "claude"), ".claude/skills/s/SKILL.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); msg.IDOf(err) != "agent_dirs_move_failed" {
		t.Errorf("a VM with it: %v", msg.NamesOf(err))
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"codex"}); err != nil || !slices.Equal(said.IDs(), []string{"agent_dirs_move_failed"}) {
		t.Errorf("a VM without it: %v, said %q", msg.NamesOf(err), said.Names())
	}
	if err := os.Chmod(locked, 0o600); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(agentStore(d, "claude"), ".devvm-*")); len(left) != 0 || isDir(agentShare(d, "claude")) {
		t.Errorf("left %q", left)
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || !maps.Equal(treeFiles(t, agentShare(d, "claude")), movedShare(d)) {
		t.Errorf("once it can: %v", msg.NamesOf(err))
	}
}

// An import into a 0.2.1 store puts folders where VMs mount them and
// settings files beside that, never a secret in what VMs mount, and leaves
// the old folders a running VM mounts, which then go without a word, as
// the import replaced them.
func TestImportIntoAnOldStore(t *testing.T) {
	im := newImporter(t)
	d := im.Dirs
	oldStore(t, d)
	write(t, d.Home, map[string]string{
		".claude/settings.json": `{"apiKeyHelper": "testfake-new"}`, ".claude/skills/mine/SKILL.md": "mine",
		".claude/.credentials.json": "testfake-login", ".claude.json": `{"theme": "dark"}`,
	})
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	share := treeFiles(t, agentShare(d, "claude"))
	checkNoSettings(t, "claude", share)
	want := map[string]string{".claude/": "", ".claude/skills/": "", ".claude/skills/mine/": "", ".claude/skills/mine/SKILL.md": "mine"}
	if !maps.Equal(share, want) {
		t.Errorf("what VMs mount: %v, want %v", share, want)
	}
	old := filepath.Join(agentStore(d, "claude"), ".claude")
	if readFile(t, filepath.Join(old, "settings.json")) != `{"apiKeyHelper": "testfake-new"}` || readFile(t, filepath.Join(old, "skills/s/SKILL.md")) != "# s" {
		t.Error("the settings file isn't the import's, or the old folder went under a running VM")
	}
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if gone, _, err := (agentFolders{e}).retire(t.Context()); err != nil || len(gone) != 3+1 || len(said.Names()) != 0 {
		t.Errorf("then deleted %q, %v, said %q", gone, err, said.Names())
	}
	if got := treeFiles(t, agentShare(d, "claude")); !maps.Equal(got, want) {
		t.Errorf("then what VMs mount: %v", got)
	}
}

// An old folder that changed after it was copied, while a running VM kept
// it, holds what nothing else does, so it stays once the VM stops, whatever
// changed: a file's data, or only whether its owner may run it.
func TestRetireKeepsWhatChanged(t *testing.T) {
	for _, change := range []string{"data", "mode"} {
		d := moverDirs(t)
		oldStore(t, d)
		e, _, said := moverEnv(t, d)
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		skills := filepath.Join(agentStore(d, "claude"), ".claude/skills")
		if change == "data" {
			write(t, skills, map[string]string{"s/SKILL.md": "the user's edit"})
		} else if err := os.Chmod(filepath.Join(skills, "s/run.sh"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Before and after a launch looks at it.
		for range 2 {
			if gone, _, err := (agentFolders{e}).retire(t.Context()); err != nil || slices.Contains(gone, skills) || !isFile(filepath.Join(skills, "s/SKILL.md")) {
				t.Errorf("its %s changed: deleted %q, %v", change, gone, err)
			}
			if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
		}
		if !slices.Contains(said.IDs(), "agent_dirs_older") {
			t.Errorf("its %s changed: said %q", change, said.Names())
		}
	}
}

// An old folder that its owner can't write goes like any other, and one
// that can't be deleted stays, named, while the others go and gc goes on.
func TestRetireReadOnlyFolders(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't write in, and root writes in any")
	}
	d := moverDirs(t)
	oldStore(t, d)
	e, _, _ := moverEnv(t, d)
	claude := filepath.Join(agentStore(d, "claude"), ".claude")
	if err := os.Chmod(filepath.Join(claude, "skills"), 0o500); err != nil { //nolint:gosec // G302: a folder, read-only to its owner
		t.Fatal(err)
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if gone, kept, err := (agentFolders{e}).retire(t.Context()); err != nil || len(kept) != 0 || !slices.Contains(gone, filepath.Join(claude, "skills")) || isDir(filepath.Join(claude, "skills")) {
		t.Errorf("read-only: deleted %q, kept %v, %v", gone, kept, err)
	}

	d = moverDirs(t)
	oldStore(t, d)
	e, _, _ = moverEnv(t, d)
	claude = filepath.Join(agentStore(d, "claude"), ".claude")
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	// Nothing can be taken out of .claude.
	if err := os.Chmod(claude, 0o500); err != nil { //nolint:gosec // G302: a folder, read-only to its owner
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(claude, 0o700) }) //nolint:gosec // G302: a folder, writable again for its cleanup
	p := GCPlan{agents: agentFolders{e}, exports: Exports{Dirs: d}}
	if p.planAgentDirs(t.Context()); len(p.AgentDirs) == 0 {
		t.Fatal("gc plans none")
	}
	done, err := p.Apply(t.Context())
	var ids []string
	for _, k := range done.TempKept {
		ids = append(ids, k.ID())
	}
	if err != nil || done.AgentDirs != 1 || !slices.Equal(ids, []string{"temp_kept", "temp_kept", "temp_kept"}) {
		t.Errorf("gc: deleted %d, kept %q, %v", done.AgentDirs, ids, err)
	}
	if !isDir(filepath.Join(claude, "skills")) || isDir(filepath.Join(agentStore(d, "opencode"), ".config/opencode/agents")) {
		t.Error("the folders that can't go went, or opencode's, which can, stayed")
	}
}

// A killed run's leftover that can't be taken out never keeps a VM from
// starting.
func TestMoveGoesOnPastALeftover(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't write in, and root writes in any")
	}
	d := moverDirs(t)
	oldStore(t, d)
	left := filepath.Join(agentStore(d, "claude"), movePrefix+"X", "locked")
	write(t, left, map[string]string{"f": "x"})
	if err := os.Chmod(left, 0o500); err != nil { //nolint:gosec // G302: a folder, read-only to its owner
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(left, 0o700) }) //nolint:gosec // G302: a folder, writable again for its cleanup
	e, _, said := moverEnv(t, d)
	for range 2 {
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || len(said.Names()) != 0 {
			t.Errorf("%v, said %q", msg.NamesOf(err), said.Names())
		}
	}
	if got := treeFiles(t, agentShare(d, "claude")); !maps.Equal(got, movedShare(d)) {
		t.Errorf("what VMs mount: %v", got)
	}
}

// A new VM made by the first launch on an old store gets the agent's one
// mount as it's made, so its start needs no edit, and a VM made again
// leaves out of its home each folder linked there, opencode's included. The
// store is cleaned before its folders are moved, so a copy of a settings
// file with a key goes without being called a file that holds one.
func TestNewVMOnAnOldStore(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	oldStore(t, e.Dirs)
	key := keyFilesOf()[".cursor/mcp.json"]
	write(t, agentStore(e.Dirs, "cursor"), map[string]string{".cursor/mcp.json": key, ".cursor/rules/copy.json": key})
	var said []string
	fake(e).OnWarn = func(m msg.M) { said = append(said, m.ID()) }
	defer func() {
		if !slices.Contains(said, "agent_key_copy_removed") || slices.Contains(said, "agent_key_held") {
			t.Errorf("said %q", said)
		}
	}()
	existingVM(t, e, Options{Network: "open", Toolchains: &[]string{}, Agents: &[]string{"claude", "opencode"}})
	made := slices.IndexFunc(f.Calls(), func(c backendtest.Call) bool { return c.Method == "CreateVM" })
	if made < 0 {
		t.Fatal("no VM made")
	}
	want := []string{agentShare(e.Dirs, "claude"), agentShare(e.Dirs, "opencode")}
	if spec, _ := f.Calls()[made].Args[1].(backend.VMSpec); !slices.Equal(spec.AgentDirs, want) {
		t.Errorf("made with %q, want %q", spec.AgentDirs, want)
	}
	if skips := homeSkips(e.Dirs, []string{"opencode"}); !slices.Contains(skips, ".config/opencode/agents") || !slices.Contains(skips, ".config/opencode/opencode.json") {
		t.Errorf("a VM made again leaves out %q", skips)
	}
}

// An import over an old store whose folders hold a copy of a settings file
// with a key takes it out before it records them, so the next start, which
// finds nothing to take out, finds them as recorded, and they go.
func TestImportOverAnOldKeyCopy(t *testing.T) {
	im := newImporter(t)
	d := im.Dirs
	oldStore(t, d)
	settings := keyFilesOf()[".claude/settings.json"]
	write(t, agentStore(d, "claude"), map[string]string{".claude/settings.json": settings, ".claude/skills/m/x.json": settings})
	write(t, d.Home, map[string]string{".claude/settings.json": settings, ".claude/skills/s/SKILL.md": "changed at home"})
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	e, _, said := moverEnv(t, d)
	for range 2 {
		if err := e.cleanStore(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(said.Names()) != 0 || isDir(filepath.Join(agentStore(d, "claude"), ".claude/skills")) {
		t.Errorf("said %q, or the old folder stays", said.Names())
	}
	if !slices.ContainsFunc(im.got, func(s string) bool { return strings.HasPrefix(s, "agent_key_copy_removed ") }) {
		t.Errorf("the import didn't name the copy: %q", im.got)
	}
}

// An import replaces all the store has of the agent, so an old folder that
// differed from what VMs mount goes after it, without a word, and one that
// can't be read doesn't fail it.
func TestImportReplacesWhatDiffers(t *testing.T) {
	im := newImporter(t)
	d := im.Dirs
	oldStore(t, d)
	e, _, said := moverEnv(t, d)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	old := filepath.Join(agentStore(d, "claude"), ".claude")
	write(t, old, map[string]string{"skills/s/SKILL.md": "differs"})
	write(t, d.Home, map[string]string{".claude/skills/mine/SKILL.md": "mine"})
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || len(said.Names()) != 0 {
		t.Errorf("then: %v, said %q", msg.NamesOf(err), said.Names())
	}
	if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil || isDir(filepath.Join(old, "skills")) {
		t.Errorf("the old folder stays: %v", err)
	}

	if os.Geteuid() == 0 {
		return // root reads what it can't
	}
	for _, folder := range []string{"skills", "commands"} { // the old unread one's, and another
		importOverUnread(t, folder)
	}
}

// importOverUnread imports a home folder with only ~/.claude/<folder> over
// an old store whose skills can't be read. The next launch starts, naming
// them, and no launch brings back a folder that the import took out, then
// or once it can be read.
func importOverUnread(t *testing.T, folder string) {
	t.Helper()
	im := newImporter(t)
	oldStore(t, im.Dirs)
	locked := filepath.Join(agentStore(im.Dirs, "claude"), ".claude/skills/s/SKILL.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	write(t, im.Dirs.Home, map[string]string{".claude/" + folder + "/mine/SKILL.md": "mine"})
	if err := im.Run(t.Context(), []string{"claude"}, true); err != nil {
		t.Errorf("%s over a file it can't read: %v", folder, msg.NamesOf(err))
	}
	e, _, said := moverEnv(t, im.Dirs)
	if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil || !slices.Equal(said.IDs(), []string{"agent_dirs_old_unread"}) {
		t.Errorf("%s, then: %v, said %q", folder, msg.NamesOf(err), said.Names())
	}
	if err := os.Chmod(locked, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := (agentFolders{e}).move(t.Context(), []string{"claude"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if _, _, err := (agentFolders{e}).retire(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Contains(said.IDs(), "agent_dirs_older") || readFile(t, locked) != "# s" {
		t.Errorf("%s: once it can be read, said %q", folder, said.Names())
	}
	at := ".claude/" + folder + "/"
	want := map[string]string{".claude/": "", at: "", at + "mine/": "", at + "mine/SKILL.md": "mine"}
	if got := treeFiles(t, agentShare(im.Dirs, "claude")); !maps.Equal(got, want) {
		t.Errorf("%s: what VMs mount: %v, want %v", folder, got, want)
	}
}

// A VM still running on an older devvm's mounts links its folders to where
// they were, which a save takes for the store's own, as it does links to
// where they are now.
func TestSaveKnowsBothLinks(t *testing.T) {
	for _, in := range []string{"", "dirs"} {
		st := newSaveTest(t, saveTar(t, true), "claude")
		at := filepath.Join(st.store("claude"), in, ".claude/skills")
		st.s.entries = map[string]*sentEntry{".claude/skills": {kind: 'l', link: at, agent: "claude", top: ".claude/skills", folder: true}}
		if p, err := st.plan("claude"); err != nil || p.changed() || len(st.got) != 0 {
			t.Errorf("a link to %s: %+v, %v, said %q", at, p, err, st.got)
		}
	}
}

// The registry's folders, files and logins can't overlap in a way that
// puts a file VMs don't get in a folder they mount.
func TestRegistryFoldersHoldNoFiles(t *testing.T) {
	for _, d := range agents.Defs {
		for _, other := range agents.Defs {
			var files []string
			for _, f := range other.Files {
				files = append(files, f.Rel)
			}
			for _, l := range other.Logins {
				files = append(files, l.Rel)
			}
			for _, f := range files {
				for _, dir := range d.Dirs {
					if strings.HasPrefix(f, dir+"/") {
						t.Errorf("%s's folder %s holds %s's %s", d.Name, dir, other.Name, f)
					}
				}
				if d.WholeFolder && strings.HasPrefix(path.Dir(f), d.Folder+"/") {
					t.Errorf("%s's folder %s holds %s's %s", d.Name, d.Folder, other.Name, f)
				}
			}
		}
	}
}
