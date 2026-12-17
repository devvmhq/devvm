package cli

import (
	"io/fs"
	"path"
	"strings"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/proxy"
)

// A DocBlock is a part of a hand-written page that mise run cli-docs
// writes from the registries, between its markers, so the page can't go
// stale: docgen writes it, and TestReferenceIsCurrent fails on a stale one.
type DocBlock struct {
	// Page is the page's path, from the repo's root.
	Page string
	// Name names the block in its markers.
	Name string
	// From is what its marker says it's generated from.
	From string
	// Text is the block's text, between its markers, from devvm's own
	// files (assets.FS).
	Text func(own fs.FS) (string, error)
}

// Begin is the marker the block's text starts after.
func (b DocBlock) Begin() string {
	return "<!-- " + b.Name + ", generated from " + b.From + " by mise run cli-docs -->"
}

// End is the marker the block's text ends before.
func (b DocBlock) End() string { return "<!-- end of " + b.Name + " -->" }

// DocBlocks are the pages' generated blocks: the docs' Supported agents
// table, the table of what a VM gets from the agents' store, the lists of
// the agents' names, and the agents' history paths, which an export holds
// and an import allows.
func DocBlocks() []DocBlock {
	const page = "docs/content/docs/using/coding-agents.md"
	return []DocBlock{
		{Page: page, Name: "the agents' table", From: "internal/agents and the hosts in assets/shared-tools/<name>.policy", Text: agentsTable},
		{Page: page, Name: "the store's paths", From: "internal/agents", Text: storeTable},
		{Page: "README.md", Name: "the agents' names", From: "internal/agents", Text: namesList},
		{Page: "docs/content/docs/compared/docker-sandboxes.md", Name: "the agents' names", From: "internal/agents", Text: namesList},
		{Page: "docs/content/docs/contributing/tests.md", Name: "the agents' names", From: "internal/agents", Text: namesList},
		{Page: page, Name: "the agents' history", From: "internal/agents", Text: historyList},
		{Page: "docs/content/docs/internals/agents.md", Name: "the agents' history", From: "internal/agents", Text: historyList},
	}
}

// namesList is every agent's name as people know it, in the registry's
// order.
func namesList(fs.FS) (string, error) {
	var names []string
	for _, d := range agents.Defs {
		names = append(names, d.Display)
	}
	return andList(names), nil
}

// storeTable is the table of what a VM gets of each agent from devvm's
// store, a row for each agent in the registry's order: its folders,
// mounted read-only (its Dirs, a WholeFolder agent's Folder's subfolders
// and its Seeds at their links), and the files copied in on every launch
// (its Files, or a WholeFolder agent's Folder's files, and its first
// login, the one devvm agent import copies), each with its Docs' note.
func storeTable(fs.FS) (string, error) {
	var s strings.Builder
	s.WriteString("\n\n| | Mounted read-only, linked into `~` | Copied in on every launch |\n| --- | --- | --- |\n")
	for _, d := range agents.Defs {
		var mounted, copied []string
		if d.WholeFolder {
			mounted = append(mounted, "the subfolders of `~/"+d.Folder+"`")
			copied = append(copied, "the files in `~/"+d.Folder+"`")
		}
		var dirs []string
		for _, rel := range d.Dirs {
			if _, seed := agents.SeedOf(rel); !seed {
				dirs = append(dirs, rel)
			}
		}
		mounted = append(mounted, homePaths(dirs)...)
		for _, sd := range d.Seeds {
			mounted = append(mounted, "the store's `~/"+sd.Rel+"` at `~/"+sd.Link+"`")
		}
		var files []string
		for _, f := range d.Files {
			files = append(files, f.Rel)
		}
		copied = append(copied, homePaths(files)...)
		row := noted(andList(mounted), d.Docs.Mounted) + " | " + noted(andList(copied), d.Docs.Copied)
		if len(d.Logins) > 0 {
			row += ", and from the logins " + noted("`~/"+d.Logins[0].Rel+"`", d.Docs.Logins)
		}
		s.WriteString("| " + d.Name + " | " + row + " |\n")
	}
	s.WriteString("\n")
	return s.String(), nil
}

// noted is text with its note after it in parentheses, when it has one.
func noted(text, note string) string {
	if note == "" {
		return text
	}
	return text + " (" + note + ")"
}

// homePaths are paths relative to the home folder as the docs write them,
// in their order, those of one folder together in braces:
// `~/.codex/{prompts,skills}`.
func homePaths(rels []string) []string {
	var dirs []string
	names := map[string][]string{}
	for _, rel := range rels {
		dir, name := path.Split(rel)
		if names[dir] == nil {
			dirs = append(dirs, dir)
		}
		names[dir] = append(names[dir], name)
	}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if n := names[dir]; len(n) == 1 {
			out = append(out, "`~/"+dir+n[0]+"`")
		} else {
			out = append(out, "`~/"+dir+"{"+strings.Join(n, ",")+"}`")
		}
	}
	return out
}

// historyList is every agent's history paths in the VM's home, in the
// registry's order (agents.History).
func historyList(fs.FS) (string, error) {
	var paths []string
	for _, p := range agents.History() {
		paths = append(paths, "`~/"+p+"`")
	}
	return andList(paths), nil
}

// agentsTable is the Supported agents table: a row for each agent, in the
// registry's order, with the hosts its policy allows.
func agentsTable(own fs.FS) (string, error) {
	var s strings.Builder
	s.WriteString("\n\n| Name | Agent | What devvm adds | Allowlist, on the allowlist and none tiers |\n| --- | --- | --- | --- |\n")
	for _, d := range agents.Defs {
		policy, err := fs.ReadFile(own, "shared-tools/"+d.Name+".policy")
		if err != nil {
			return "", err
		}
		var hosts []string
		for _, l := range proxy.ParsePolicy(string(policy)) {
			if l.OK { // a quiet line is a host it leaves out
				hosts = append(hosts, "`"+l.Text+"`")
			}
		}
		name := d.Display
		if d.Docs.Site != "" {
			name = "[" + name + "](" + d.Docs.Site + ")"
		}
		s.WriteString("| `" + d.Name + "` | " + name + " | " + d.Docs.Adds + " | " + d.Docs.Reaches + ": " + andList(hosts) + " |\n")
	}
	s.WriteString("\n")
	return s.String(), nil
}
