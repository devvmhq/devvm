//go:build unix

package gitrepo

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/safefile"
)

// idPut writes each file below dir, by its path, a FIFO for "|fifo" and a
// link for "->TARGET".
func idPut(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		switch {
		case data == "|fifo":
			err = syscall.Mkfifo(p, 0o600)
		case strings.HasPrefix(data, "->"):
			err = os.Symlink(data[2:], p)
		default:
			err = os.WriteFile(p, []byte(data), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// identityCase is one of TestIdentity's repos: its files (idPut), the
// folder below it the project folder is, "" for itself, the values and
// Where that Identity gives, P in a path the repo's folder, whether it
// read the config, and noWhere for no repo.
type identityCase struct {
	name    string
	files   map[string]string
	below   string
	values  map[string]string
	read    bool
	where   hostgit.Where
	noWhere bool
}

// identityCases are TestIdentity's repos, cfg a config with a name and an
// email, out a folder outside every project folder.
func identityCases(cfg, out string) []identityCase {
	both := map[string]string{"user.name": "n", "user.email": "e@x"}
	none := map[string]string{}
	dotGit := []string{"P/.git"}
	plain := hostgit.Where{GitDirs: dotGit, Worktree: "P"}
	noTree := hostgit.Where{GitDirs: dotGit, WorktreeUnknown: true}
	outside := hostgit.Where{GitDirs: dotGit, GitDirUnknown: true, WorktreeUnknown: true}
	wtOn := "[extensions]\n\tworktreeConfig\n"
	return []identityCase{
		{"a .git folder", map[string]string{".git/config": cfg}, "", both, true, plain, false},
		{"a folder below", map[string]string{".git/config": cfg, "src/x": ""}, "src", both, true, plain, false},
		{"config.worktree over it", map[string]string{".git/config": cfg + wtOn, ".git/config.worktree": "[user]\n\temail = wt@x\n"}, "", map[string]string{"user.name": "n", "user.email": "wt@x"}, true, plain, false},
		{"config.worktree off", map[string]string{".git/config": cfg, ".git/config.worktree": "[user]\n\temail = wt@x\n"}, "", both, true, plain, false},
		{"config.worktree a FIFO", map[string]string{".git/config": cfg + wtOn, ".git/config.worktree": "|fifo"}, "", both, true, plain, false},
		{"an include not followed", map[string]string{".git/config": "[include]\n\tpath = " + filepath.Join(out, "config") + "\n"}, "", none, true, plain, false},
		{"no config", map[string]string{".git/HEAD": ""}, "", none, true, plain, false},
		{"core.bare", map[string]string{".git/config": "[core]\n\tbare\n"}, "", none, true, hostgit.Where{GitDirs: dotGit}, false},
		{"core.bare false", map[string]string{".git/config": "[core]\n\tbare = false\n"}, "", none, true, plain, false},
		{"core.bare not a boolean", map[string]string{".git/config": "[core]\n\tbare = maybe\n"}, "", none, true, noTree, false},
		{"core.worktree", map[string]string{".git/config": "[core]\n\tworktree = " + out + "\n"}, "", none, true, noTree, false},
		{"a link in the folder", map[string]string{"store/g/config": cfg, ".git": "->store/g"}, "", both, true, hostgit.Where{GitDirs: []string{"P/.git", "P/store/g"}, Worktree: "P"}, false},
		{"a .git file in the folder", map[string]string{"store/g/config": cfg, ".git": "gitdir: store/g\r\n"}, "", both, true, hostgit.Where{GitDirs: []string{"P/store/g"}, Worktree: "P"}, false},
		{"a commondir in the folder", map[string]string{
			"common/config": cfg + wtOn + "[core]\n\tbare = true\n", "admin/commondir": "../common\n",
			"admin/config.worktree": "[user]\n\tname = wt\n", ".git": "gitdir: admin\n",
		}, "", map[string]string{"user.name": "wt", "user.email": "e@x"}, true, hostgit.Where{GitDirs: []string{"P/admin"}, Worktree: "P"}, false},
		{"a link out", map[string]string{".git": "->" + out}, "", none, false, outside, false},
		{"a .git file out", map[string]string{".git": "gitdir: " + out + "\n"}, "", none, false, outside, false},
		{"a .git file with no gitdir:", map[string]string{".git": "nonsense\n"}, "", none, false, outside, false},
		{"a .git FIFO", map[string]string{".git": "|fifo"}, "", none, false, outside, false},
		{"a commondir out", map[string]string{".git/config": cfg, ".git/commondir": out + "\n"}, "", none, false, noTree, false},
		{"an empty commondir", map[string]string{".git/config": cfg, ".git/commondir": "\n"}, "", none, false, noTree, false},
		{"a commondir FIFO", map[string]string{".git/config": cfg, ".git/commondir": "|fifo"}, "", none, false, noTree, false},
		{"a config FIFO", map[string]string{".git/config": "|fifo"}, "", none, false, noTree, false},
		{"a config link in the folder", map[string]string{"cfg": cfg, ".git/config": "->../cfg"}, "", none, false, noTree, false},
		{"a config that doesn't parse", map[string]string{".git/config": "[x\n"}, "", none, false, noTree, false},
		{"no .git", map[string]string{"x": ""}, "", none, false, hostgit.Where{}, true},
	}
}

// Identity reads the repo's own keys from its config and, with
// extensions.worktreeConfig, its git dir's config.worktree, through no
// link, and gives what the conditions look at: the git dir as git names it
// and resolved, followed only within the project folder, the working tree
// unless a core.bare or core.worktree says otherwise; a git dir, common
// dir or config it can't follow or read gives no values and leaves a path
// unknown, with nothing outside the folder looked up. With no .git from
// the folder up, there's no repo.
func TestIdentity(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", root)
	out := filepath.Join(root, "out")
	idPut(t, out, map[string]string{"config": "[user]\n\temail = out@x\n", "HEAD": "ref: refs/heads/main\n"})
	for n, c := range identityCases("[user]\n\tname = n\n\temail = e@x\n", out) {
		p := filepath.Join(root, "w", strings.Repeat("p", n+1))
		idPut(t, p, c.files)
		dir := p
		if c.below != "" {
			dir = filepath.Join(p, c.below)
		}
		fence := safefile.OpenFenced(dir)
		var traced []string
		fence.Trace = func(_, path string) { traced = append(traced, path) }
		values, read, where := Identity(t.Context(), fence, dir, "user.name", "user.email")
		_ = fence.Close()
		if !maps.Equal(values, c.values) || read != c.read {
			t.Errorf("%s: values %v, read %v; want %v, read %v", c.name, values, read, c.values, c.read)
		}
		want := c.where
		want.GitDirs = slices.Clone(want.GitDirs)
		for i := range want.GitDirs {
			want.GitDirs[i] = strings.Replace(want.GitDirs[i], "P", p, 1)
		}
		if want.Worktree == "P" {
			want.Worktree = p
		}
		switch {
		case c.noWhere && where != nil:
			t.Errorf("%s: %+v, want no repo", c.name, where)
		case !c.noWhere && (where == nil || !slices.Equal(where.GitDirs, want.GitDirs) || where.GitDirUnknown != want.GitDirUnknown ||
			where.Worktree != want.Worktree || where.WorktreeUnknown != want.WorktreeUnknown):
			t.Errorf("%s: %+v, want %+v", c.name, where, want)
		}
		for _, path := range traced {
			if strings.HasPrefix(path, out) {
				t.Errorf("%s: looked up %s", c.name, path)
			}
		}
	}
}
