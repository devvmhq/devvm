package vm

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/hostgit"
)

// cleanURL takes credentials out of an http(s) URL (a token can be the
// user's name alone, or its query), and a password out of an ssh one,
// whose user it keeps; a scp-like URL goes as it is, its user what's
// before an @ ahead of its first colon (past a bracketed host), but one
// whose path holds an @ and then a colon (user:token@host:path, which
// git reads as host user) stays; file:// URLs and paths go as they are;
// anything else stays.
func TestCleanURL(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"https://github.com/x/y.git", "https://github.com/x/y.git", true},
		{"https://ghp_TOKEN@github.com/x/y.git", "https://github.com/x/y.git", true},
		{"https://u:ghp_TOKEN@github.com/x/y.git", "https://github.com/x/y.git", true},
		{"https://github.com/x/y.git?token=ghp_TOKEN#frag", "https://github.com/x/y.git", true},
		{"HTTP://u:p@example.com:8080/r", "http://example.com:8080/r", true},
		{"ssh://git@github.com/x/y.git", "ssh://git@github.com/x/y.git", true},
		{"ssh://git:secret@github.com:22/x/y.git?a=b", "ssh://git@github.com:22/x/y.git", true},
		{"git+ssh://me@host/r", "git+ssh://me@host/r", true},
		{"git@github.com:x/y.git", "git@github.com:x/y.git", true},
		{"me:ghp_TOKEN@github.com:x/y.git", "", false},
		{"github.com:x/y.git", "github.com:x/y.git", true},
		{"host:repo@v2.git", "host:repo@v2.git", true},
		{"git@host:a@b", "git@host:a@b", true},
		{"[::1]:x/y.git", "[::1]:x/y.git", true},
		{"git@[::1]:x/y.git", "git@[::1]:x/y.git", true},
		{"file:///srv/repo.git", "file:///srv/repo.git", true},
		{"/srv/repo.git", "/srv/repo.git", true},
		{"../other", "../other", true},
		{"./a:b@c:d", "./a:b@c:d", true},
		{"git://example.com/r", "", false},
		{"ext::sh -c touch% /tmp/x", "", false},
		{"fd::3", "", false},
		{"", "", false},
	} {
		if got, ok := cleanURL(c.in); got != c.want || ok != c.ok {
			t.Errorf("cleanURL(%q) = %q, %v", c.in, got, ok)
		}
	}
}

// settingsRepo is a repo with remotes of every kind cleanURL sees, an
// insteadOf and a pushInsteadOf, a push URL that reaches a devvm VM,
// upstreams, one of a branch the seed doesn't send, a submodule's
// settings, sparse checkout's switches, one with no value, its own
// identity, settings that never go, and hooks: a pre-commit, a link, one
// too big, one that's a folder, and a file no hook is named.
func settingsRepo(t *testing.T) string {
	t.Helper()
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	for _, kv := range [][2]string{
		{"remote.origin.url", "gh:x/y.git"},
		{"url.https://u:ghp_TOKEN@github.com/.insteadOf", "gh:"},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"remote.mirror.url", "ssh://git:pw@host/r"},
		{"remote.mirror.pushurl", "https://u:ghp_PUSH@example.com/r"},
		{"remote.pi.url", "https://example.com/pi"},
		{"url.ssh://git@example.com/.pushInsteadOf", "https://example.com/"},
		{"remote.vmpush.url", "https://example.com/v"},
		{"remote.vmpush.pushurl", "devvm-web-0123456789abcd:/p"},
		{"remote.odd.url", "ext::sh -c x"},
		{"remote.odd.fetch", "+refs/heads/*:refs/remotes/odd/*"},
		{"branch.local.remote", "."},
		{"branch.gone.remote", "odd"},
		{"remote.devvm.url", "devvm-web-0123456789abcd:/p"},
		{"branch.main.remote", "origin"},
		{"branch.main.merge", "refs/heads/main"},
		{"branch.other.remote", "devvm"},
		{"branch.secret-name.remote", "origin"},
		{"branch.secret-name.merge", "refs/heads/secret-name"},
		{"submodule.lib.url", "https://u:ghp_SUB@github.com/x/lib.git"},
		{"submodule.lib.update", "!touch /tmp/x"},
		{"submodule.lib.active", "true"},
		{"core.sparseCheckout", "false"},
		{"user.name", "Repo Person"},
		{"user.email", "repo@example.com"},
		{"credential.helper", "store"},
		{"http.extraHeader", "Authorization: Bearer ghp_HEADER"},
		{"core.sshCommand", "ssh -i key"},
		{"alias.st", "status"},
		{"filter.crypt.clean", "crypt"},
	} {
		gitIn(t, dir, "config", "--add", kv[0], kv[1])
	}
	appendConfig(t, dir, "[core]\n\tsparseCheckoutCone\n")
	hooks := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil { // git's template may have none
		t.Fatal(err)
	}
	if err := exectest.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\necho ran > hook-ran\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(hooks, "pre-push")); err != nil {
		t.Fatal(err)
	}
	writeIn(t, dir, ".git/hooks/post-merge", strings.Repeat("#", hookMax+1))
	writeIn(t, dir, ".git/hooks/pre-rebase/x", "x")
	writeIn(t, dir, ".git/hooks/not-a-hook", "x")
	return dir
}

// appendConfig adds text to the end of the repo at dir's .git/config, as
// git config can't write it, such as a key with no value.
func appendConfig(t *testing.T, dir, text string) {
	t.Helper()
	appendGitConfig(t, filepath.Join(dir, ".git", "config"), text)
}

// appendGitConfig adds text to the end of the config file at file.
func appendGitConfig(t *testing.T, file, text string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // the test's own repo
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// configPairs are c's pairs as key=value, sorted.
func configPairs(c seedConfig) []string {
	var got []string
	for i := 0; i+1 < len(c.pairs); i += 2 {
		got = append(got, c.pairs[i]+"="+c.pairs[i+1])
	}
	slices.Sort(got)
	return got
}

// branchRefs are the seed's refs for branches, each named.
func branchRefs(names ...string) []seedRef {
	var refs []seedRef
	for _, n := range names {
		refs = append(refs, seedRef{name: "refs/heads/" + n})
	}
	return refs
}

// The settings that go: the remotes' URLs resolved and cleaned, a push
// URL where git pushes elsewhere, pushInsteadOf's too, their fetch
// specs, the upstreams of the branches the seed sends, the submodule's
// URL and switches, sparse checkout's switches, one with no value as
// true, and the repo's identity; not another VM's remote, nor a push URL
// that reaches a VM (the remote named), nor a branch's upstream on it,
// nor a branch the seed doesn't send, a URL of a kind that doesn't go
// (named), nor that remote's other settings or a branch's upstream on
// it, an update that runs a command, nor anything outside the allowlist;
// an upstream in the repo itself (".") goes. The hooks named as git's,
// regular and in bounds; the link, the folder and the big one named.
func TestReadConfig(t *testing.T) {
	dir := settingsRepo(t)
	c, err := readConfig(t.Context(), dir, branchRefs("main", "local", "gone", "other"), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := configPairs(c)
	want := []string{
		"remote.origin.url=https://github.com/x/y.git",
		"remote.origin.fetch=+refs/heads/*:refs/remotes/origin/*",
		"remote.mirror.url=ssh://git@host/r",
		"remote.mirror.pushurl=https://example.com/r",
		"remote.pi.url=https://example.com/pi",
		"remote.pi.pushurl=ssh://git@example.com/pi",
		"remote.vmpush.url=https://example.com/v",
		"branch.main.remote=origin",
		"branch.main.merge=refs/heads/main",
		"branch.local.remote=.",
		"submodule.lib.url=https://github.com/x/lib.git",
		"submodule.lib.active=true",
		"core.sparsecheckout=false",
		"core.sparsecheckoutcone=true",
		"user.name=Repo Person",
		"user.email=repo@example.com",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("pairs:\n%s", strings.Join(got, "\n"))
	}
	all := strings.Join(got, "\n")
	for _, secret := range []string{"ghp_", "pw@", "Bearer", "store", "ssh -i", "devvm-web", "crypt", "!touch", "secret-name"} {
		if strings.Contains(all, secret) {
			t.Errorf("%q went", secret)
		}
	}
	if !slices.Equal(c.urlsKept, []string{"odd"}) || !slices.Equal(c.pushKept, []string{"vmpush"}) || c.urlsUnread != nil {
		t.Errorf("urls kept %q, push kept %q, unread %q", c.urlsKept, c.pushKept, c.urlsUnread)
	}
	var hooks []string
	for _, h := range c.hooks {
		hooks = append(hooks, h.name)
	}
	if !slices.Equal(hooks, []string{"pre-commit"}) || !c.hooks[0].exec {
		t.Errorf("hooks %q", hooks)
	}
	slices.Sort(c.hooksKept)
	if !slices.Equal(c.hooksKept, []string{"post-merge", "pre-push", "pre-rebase"}) || c.hooksDirKept != "" {
		t.Errorf("hooks kept %q, folder kept %q", c.hooksKept, c.hooksDirKept)
	}
}

// The remotes' and submodules' URLs are the repo's own config's alone:
// none of a file it includes (include.path, includeIf) goes, nor its
// url.*.insteadOf or pushInsteadOf, which a VM that writes the config
// could point at another repo's config, so its URLs would reach the VM.
// Your global url.*.insteadOf and pushInsteadOf apply, as git applies
// them for you, though host git reads none of your files.
func TestReadConfigNoIncludes(t *testing.T) {
	home := t.TempDir()
	global := filepath.Join(home, ".gitconfig")
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	mine := "[url \"https://mirror.example/\"]\n\tinsteadOf = mine:\n[url \"ssh://git@push.example/\"]\n\tpushInsteadOf = https://up.example/\n"
	if err := os.WriteFile(global, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "config")
	secret := "[remote \"origin\"]\n\turl = git@github.com:secret-org/private-repo.git\n\tpushurl = https://github.com/secret-org/push.git\n" +
		"[remote \"tok\"]\n\turl = https://github.com/secret-org/thing.git\n" +
		"[url \"ssh://git@internal.corp.example:2222/\"]\n\tinsteadOf = https://example.com/up\n\tinsteadOf = sub:\n" +
		"[url \"ssh://git@internal.corp.example:2222/push/\"]\n\tpushInsteadOf = https://example.com/\n"
	if err := os.WriteFile(other, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	for _, kv := range [][2]string{
		{"remote.origin.url", "https://example.com/decoy.git"},
		{"remote.tok.url", "https://example.com/decoy2.git"},
		{"remote.up.url", "https://example.com/up/foo/bar"},
		{"remote.g.url", "mine:x/y.git"},
		{"remote.p.url", "https://up.example/r"},
		{"submodule.lib.url", "sub:lib"},
		{"include.path", other},
		{"includeIf.gitdir:/.path", other},
	} {
		gitIn(t, dir, "config", "--add", kv[0], kv[1])
	}
	c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := configPairs(c)
	want := []string{
		"remote.origin.url=https://example.com/decoy.git",
		"remote.tok.url=https://example.com/decoy2.git",
		"remote.up.url=https://example.com/up/foo/bar",
		"remote.g.url=https://mirror.example/x/y.git",
		"remote.p.url=https://up.example/r",
		"remote.p.pushurl=ssh://git@push.example/r",
		"submodule.lib.url=sub:lib",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("pairs:\n%s", strings.Join(got, "\n"))
	}
	for _, p := range got {
		if strings.Contains(p, "secret-org") || strings.Contains(p, "internal.corp") {
			t.Errorf("an included file's URL went: %s", p)
		}
	}
}

// A remote's name can hold a dot or a slash, as git's can, and a remote,
// or a rewrite, can be in the worktree's config.worktree: each goes as git
// gives it.
func TestReadConfigRemoteNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	gitIn(t, dir, "remote", "add", "my.fork", "https://example.com/fork.git")
	gitIn(t, dir, "remote", "add", "team/origin", "https://example.com/team.git")
	gitIn(t, dir, "config", "extensions.worktreeConfig", "true")
	gitIn(t, dir, "config", "--worktree", "remote.wt.url", "wt:r.git")
	gitIn(t, dir, "config", "--worktree", "url.https://wt.example/.insteadOf", "wt:")
	c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(configPairs(c), "\n")
	for _, want := range []string{
		"remote.my.fork.url=https://example.com/fork.git",
		"remote.team/origin.url=https://example.com/team.git",
		"remote.wt.url=https://wt.example/r.git",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no %s in:\n%s", want, all)
		}
	}
	if c.urlsUnread != nil {
		t.Errorf("unread %q", c.urlsUnread)
	}
}

// A config that a VM wrote can name any number of URLs, each a git to
// resolve, so the copy resolves at most remoteURLsMax, every remote's
// URLs first, as what keeps a VM's refs out needs them, then push URLs: a
// remote whose push URLs are past them doesn't go, and is named, and a
// submodule's URL past them stays, named. A URL two remotes share is
// resolved once.
func TestReadConfigURLBudget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	var b strings.Builder
	// The four remotes' URLs take three, as two share one; many's push URLs
	// take the rest, which leaves none for late's or the submodule.
	b.WriteString("[remote \"first\"]\n\turl = https://example.com/first.git\n[remote \"many\"]\n\turl = https://example.com/m.git\n")
	for i := range remoteURLsMax - 3 {
		b.WriteString("\tpushurl = https://example.com/p" + strconv.Itoa(i) + ".git\n")
	}
	b.WriteString("[remote \"over\"]\n\turl = https://example.com/first.git\n")
	b.WriteString("[remote \"late\"]\n\turl = https://example.com/late.git\n\tpushurl = https://example.com/lp.git\n")
	b.WriteString("[submodule \"s\"]\n\turl = https://example.com/s.git\n")
	appendConfig(t, dir, b.String())
	c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	all := configPairs(c)
	for _, want := range []string{
		"remote.first.url=https://example.com/first.git", "remote.many.pushurl=https://example.com/p0.git",
		"remote.over.url=https://example.com/first.git",
	} {
		if !slices.Contains(all, want) {
			t.Errorf("no %s", want)
		}
	}
	if slices.ContainsFunc(all, func(p string) bool {
		return strings.HasPrefix(p, "remote.late.") || strings.HasPrefix(p, "submodule.s.url")
	}) {
		t.Errorf("past the bound went: %q", all)
	}
	if !slices.Equal(c.urlsUnread, []string{"late"}) || !slices.Contains(c.urlsKept, "submodule.s.url") {
		t.Errorf("unread %q, kept %q", c.urlsUnread, c.urlsKept)
	}
}

// gitCounter puts a git first on PATH that counts each run in a file and
// runs the real one, and returns how many runs that file has so far.
func gitCounter(t *testing.T) func() int {
	t.Helper()
	return gitsRunning(t, "")
}

// gitsRunning is gitCounter, counting only the runs whose arguments
// contain sub ("" for every one). It sets PATH, so its test can't be
// parallel.
func gitsRunning(t *testing.T, sub string) func() int {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, count := t.TempDir(), filepath.Join(t.TempDir(), "count")
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho \"x $*\" >> '"+count+"'\nexec '"+git+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		b, _ := os.ReadFile(count) //nolint:gosec // the test's own
		n := 0
		for line := range strings.Lines(string(b)) {
			if strings.HasPrefix(line, "x ") && strings.Contains(line, sub) {
				n++
			}
		}
		return n
	}
}

// A config that a VM wrote can't make a copy run for long: with more of
// the repo's url.* rules than repoRulesMax, as a VM could write thousands,
// which each git resolving a URL reads, no URL is resolved, and every
// remote is named as unread, its refs out; and the most the bounds allow,
// each remote's URL resolved once for both the plan's refs and the
// settings, stays quick. The first took over two minutes on the old code,
// which resolved every URL twice with every rule.
func TestReadConfigBounded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rules    int
		resolved bool
	}{
		{"rules past the bound", 1500, false},
		{"the most rules", repoRulesMax, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			dir := safetyRepo(t, map[string]string{"a": "a\n"})
			var b strings.Builder
			for i := range remoteURLsMax / 2 {
				n := strconv.Itoa(i)
				b.WriteString("[remote \"r" + n + "\"]\n\turl = https://example.com/" + n + "\n\tpushurl = https://example.com/p" + n + "\n")
			}
			for i := range 500 {
				b.WriteString("[submodule \"s" + strconv.Itoa(i) + "\"]\n\turl = https://example.com/s" + strconv.Itoa(i) + "\n")
			}
			// Each rule's key and value take up to 158 bytes.
			base := strings.Repeat("x", repoRulesBytes/repoRulesMax-70)
			for i := range tc.rules {
				n := strconv.Itoa(i)
				b.WriteString("[url \"https://rewrite.example/" + base[:max(0, len(base)-len(n))] + n + "/\"]\n\tinsteadOf = https://nomatch" + n + ".example/\n")
			}
			appendConfig(t, dir, b.String())
			gits := gitCounter(t)
			start := time.Now()
			s, err := planSeed(t.Context(), ".", dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			c, err := readConfig(t.Context(), dir, branchRefs("main"), s.remotes)
			if err != nil {
				t.Fatal(err)
			}
			took, n := time.Since(start), gits()
			if took > time.Minute {
				t.Errorf("took %v", took)
			}
			t.Logf("%v, %d gits", took, n)
			// Each remote's URL and push URL once, each submodule's but
			// those past the bound, and the plan's own few.
			if n > remoteURLsMax+50 {
				t.Errorf("ran %d gits", n)
			}
			if sent := slices.Contains(configPairs(c), "remote.r0.url=https://example.com/0"); sent != tc.resolved {
				t.Errorf("r0 went: %v", sent)
			}
			if !tc.resolved && (len(c.urlsUnread) != remoteURLsMax/2 || slices.ContainsFunc(s.refs, func(r refPair) bool { return strings.HasPrefix(r.src, "refs/remotes/") })) {
				t.Errorf("unread %d, refs %q", len(c.urlsUnread), s.refs)
			}
		})
	}
}

// A copy's repos share one budget of URLs to resolve, its submodules' and
// a workspace's other repos' included, as a VM can write each one's
// config: once an earlier repo has spent it, a later one's remotes stay,
// named, and so do their refs. One command's copies all spend its
// target's.
func TestURLBudgetShared(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	first, later := safetyRepo(t, map[string]string{"a": "a\n"}), safetyRepo(t, map[string]string{"a": "a\n"})
	appendConfig(t, first, "[remote \"a\"]\n\turl = https://example.com/a\n[remote \"b\"]\n\turl = https://example.com/b\n")
	appendConfig(t, later, "[remote \"c\"]\n\turl = https://example.com/c\n")
	gitIn(t, later, "update-ref", "refs/remotes/c/main", gitIn(t, later, "rev-parse", "HEAD"))
	tg := &target{}
	budget := tg.urlBudget()
	if tg.urlBudget() != budget {
		t.Fatal("a target's copies don't share its budget")
	}
	budget.left = 2
	s1, err := planSeed(t.Context(), ".", first, budget)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := readConfig(t.Context(), first, branchRefs("main"), s1.remotes); err != nil || len(c.urlsUnread) != 0 {
		t.Fatalf("first: unread %q, %v", c.urlsUnread, err)
	}
	s2, err := planSeed(t.Context(), ".", later, budget)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(s2.refs, func(r refPair) bool { return strings.HasPrefix(r.src, "refs/remotes/c/") }) {
		t.Errorf("later's remote's refs went: %q", s2.refs)
	}
	c, err := readConfig(t.Context(), later, branchRefs("main"), s2.remotes)
	if err != nil || !slices.Equal(c.urlsUnread, []string{"c"}) {
		t.Errorf("later: unread %q, %v", c.urlsUnread, err)
	}
}

// What one read of the settings from a plan resolves is the plan's too,
// while the repo's rules are the same: a remote added since the plan, read
// again as a copy tried again reads it, spends the budget once.
func TestReadConfigAgainSpendsOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	appendConfig(t, dir, "[remote \"a\"]\n\turl = https://example.com/a\n")
	tg := &target{}
	s, err := planSeed(t.Context(), ".", dir, tg.urlBudget())
	if err != nil {
		t.Fatal(err)
	}
	left := tg.urls.left
	appendConfig(t, dir, "[remote \"b\"]\n\turl = https://example.com/b\n")
	for i := range 3 {
		c, err := readConfig(t.Context(), dir, branchRefs("main"), s.remotes)
		if err != nil || !slices.Contains(configPairs(c), "remote.b.url=https://example.com/b") {
			t.Fatalf("read %d: %q, %v", i+1, configPairs(c), err)
		}
		if tg.urls.left != left-1 {
			t.Errorf("read %d: %d left, want %d", i+1, tg.urls.left, left-1)
		}
	}
}

// What keeps a VM's refs out and what sends the remotes' URLs read the
// same remotes, by git's names: a remote named with a dot or a slash, or
// in config.worktree, whose URL reaches a devvm VM, sends neither its
// refs nor its URL.
func TestVMRemotesNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	head := gitIn(t, dir, "rev-parse", "HEAD")
	appendConfig(t, dir, "[extensions]\n\tworktreeConfig = true\n[remote \"vm.dot\"]\n\turl = devvm-web-0123456789abcd:/p\n"+
		"[remote \"team/vm\"]\n\turl = vmhost:/p\n[url \"devvm-web-0123456789abcd:\"]\n\tinsteadOf = vmhost:\n[remote \"origin\"]\n\turl = https://example.com/o\n")
	if err := os.WriteFile(filepath.Join(dir, ".git", "config.worktree"), []byte("[remote \"vmwt\"]\n\turl = devvm-web-0123456789abcd:/p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"vm.dot", "team/vm", "vmwt", "origin"} {
		gitIn(t, dir, "update-ref", "refs/remotes/"+r+"/main", head)
	}
	s, err := planSeed(t.Context(), ".", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var remoteRefs []string
	for _, r := range s.refs {
		if strings.HasPrefix(r.src, "refs/remotes/") {
			remoteRefs = append(remoteRefs, r.src)
		}
	}
	if !slices.Equal(remoteRefs, []string{"refs/remotes/origin/main"}) {
		t.Errorf("the remotes' refs that go: %q", remoteRefs)
	}
	c, err := readConfig(t.Context(), dir, branchRefs("main"), s.remotes)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range configPairs(c) {
		if strings.HasPrefix(p, "remote.") && !strings.HasPrefix(p, "remote.origin.") {
			t.Errorf("went: %s", p)
		}
	}
	if vms := vmRemotes(t.Context(), dir, nil); len(vms) != 3 {
		t.Errorf("vmRemotes: %q", vms)
	}
}

// An empty url or pushurl clears that remote's list so far, as git's docs
// say and git does, so a config.worktree, or a later line, can replace
// what came before: the copy sends what git would use.
func TestReadConfigURLReset(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "none"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	appendConfig(t, dir, "[remote \"o\"]\n\turl = https://example.com/old\n\turl = \"\"\n\turl = https://example.com/new\n"+
		"[remote \"p\"]\n\turl = https://example.com/u\n\tpushurl = https://example.com/old\n\tpushurl = \"\"\n"+
		"[remote \"q\"]\n\turl = https://example.com/a\n\turl = \"\"\n")
	c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range configPairs(c) {
		if strings.HasPrefix(p, "remote.") {
			got = append(got, p)
		}
	}
	want := []string{"remote.o.url=https://example.com/new", "remote.p.url=https://example.com/u"}
	if !slices.Equal(got, want) || !slices.Equal(c.urlsUnread, []string{"q"}) {
		t.Errorf("got %q, unread %q", got, c.urlsUnread)
	}
	// As git itself has them.
	for name, w := range map[string][2]string{"o": {"https://example.com/new", "https://example.com/new"}, "p": {"https://example.com/u", "https://example.com/u"}} {
		if f, p := gitIn(t, dir, "remote", "get-url", "--all", name), gitIn(t, dir, "remote", "get-url", "--push", "--all", name); f != w[0] || p != w[1] {
			t.Errorf("git's %s: %q, push %q", name, f, p)
		}
	}
}

// A remote whose URLs git can't give doesn't go, and is named.
func TestReadConfigUnread(t *testing.T) {
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	appendConfig(t, dir, "[remote \"w\"]\n\turl\n")
	c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.urlsUnread, []string{"w"}) || slices.ContainsFunc(c.pairs, func(p string) bool { return strings.HasPrefix(p, "remote.w") }) {
		t.Errorf("unread %q, pairs %q", c.urlsUnread, c.pairs)
	}
}

// In the VM: the settings set, the pre-commit hook, which runs; a try
// again changes nothing the VM set since.
func TestSeedConfig(t *testing.T) {
	t.Parallel()
	dir := settingsRepo(t)
	vm := seedOK(t, dir)
	if got := gitIn(t, vm, "remote", "get-url", "origin"); got != "https://github.com/x/y.git" {
		t.Errorf("origin %q", got)
	}
	if got := gitIn(t, vm, "config", "user.name"); got != "Repo Person" {
		t.Errorf("user.name %q", got)
	}
	local := gitIn(t, vm, "config", "--local", "--list")
	for _, never := range []string{"ghp_", "credential", "extraheader", "sshcommand", "alias", "filter.crypt", "insteadof", "remote.devvm", "remote.odd"} {
		if strings.Contains(strings.ToLower(local), strings.ToLower(never)) {
			t.Errorf("%q in the VM's config:\n%s", never, local)
		}
	}
	// The only filter is git-lfs's, which the copy sets in the clone where
	// the VM has git-lfs (here, wherever the tests' PATH has it), never
	// one of this machine's.
	for line := range strings.Lines(strings.ToLower(local)) {
		if strings.HasPrefix(line, "filter.") && !strings.HasPrefix(line, "filter.lfs.") {
			t.Errorf("a filter of this machine's in the VM's config: %s", line)
		}
	}
	gitIn(t, vm, "commit", "-q", "--allow-empty", "-m", "hooked")
	if _, err := os.Stat(filepath.Join(vm, "hook-ran")); err != nil {
		t.Error("the pre-commit hook didn't run in the VM")
	}
	if _, err := os.Lstat(filepath.Join(vm, ".git", "hooks", "pre-push")); err == nil {
		t.Error("the linked hook is in the VM")
	}
}

// The core.hooksPath git uses here, the last one: inside the repo, the
// setting alone goes, no hook file; .git/hooks is the hooks folder, whose
// hooks go; one outside the repo, through ~ or %(prefix), or that an
// included file or your global config sets, is named, and no hook goes.
func TestReadConfigHooksPath(t *testing.T) {
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	writeIn(t, dir, ".githooks/pre-commit", "#!/bin/sh\n")
	writeIn(t, dir, ".git/hooks/commit-msg", "#!/bin/sh\n")
	for _, c := range []struct {
		values      []string
		sent, kept  string
		folderHooks bool
	}{
		{[]string{".githooks"}, ".githooks", "", false},
		{[]string{"./.githooks/"}, "./.githooks/", "", false},
		{[]string{".git/hooks"}, "", "", true},
		{[]string{"/etc/hooks"}, "", "/etc/hooks", false},
		{[]string{"~/hooks"}, "", "~/hooks", false},
		{[]string{"../out"}, "", "../out", false},
		{[]string{"%(prefix)/hooks"}, "", "%(prefix)/hooks", false},
		{[]string{".githooks", "/etc/hooks"}, "", "/etc/hooks", false},
		{[]string{"/etc/hooks", ".githooks"}, ".githooks", "", false},
	} {
		_, _ = plainGit(t, dir, "config", "--unset-all", "core.hooksPath")
		for _, v := range c.values {
			gitIn(t, dir, "config", "--add", "core.hooksPath", v)
		}
		got, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
		if err != nil {
			t.Fatal(err)
		}
		sent := ""
		if i := slices.Index(got.pairs, "core.hookspath"); i >= 0 {
			sent = got.pairs[i+1]
		}
		if sent != c.sent || got.hooksPathKept != c.kept || (len(got.hooks) == 1 && got.hooks[0].name == "commit-msg") != c.folderHooks || len(got.hooks) > 1 {
			t.Errorf("%q: sent %q, kept %q, hooks %v", c.values, sent, got.hooksPathKept, got.hooks)
		}
	}
	_, _ = plainGit(t, dir, "config", "--unset-all", "core.hooksPath")
	writeIn(t, dir, ".git/inc", "[core]\n\thooksPath = .githooks\n")
	gitIn(t, dir, "config", "include.path", "inc")
	if c, err := readConfig(t.Context(), dir, branchRefs("main"), nil); err != nil || c.hooksPathKept != ".githooks" || len(c.hooks) != 0 || slices.Contains(c.pairs, "core.hookspath") {
		t.Errorf("an included core.hooksPath: %+v, %v", c, err)
	}
	// The repo's own, then an include after it, which wins, as in git.
	gitIn(t, dir, "config", "--unset", "include.path")
	gitIn(t, dir, "config", "core.hooksPath", ".githooks")
	writeIn(t, dir, ".git/inc", "[core]\n\thooksPath = /etc/later\n")
	gitIn(t, dir, "config", "include.path", "inc")
	if c, err := readConfig(t.Context(), dir, branchRefs("main"), nil); err != nil || c.hooksPathKept != "/etc/later" || slices.Contains(c.pairs, "core.hookspath") {
		t.Errorf("an include after the repo's own: %+v, %v", c, err)
	}
	_, _ = plainGit(t, dir, "config", "--unset-all", "core.hooksPath")
	gitIn(t, dir, "config", "--unset", "include.path")
	global := filepath.Join(t.TempDir(), "gitconfig")
	writeIn(t, filepath.Dir(global), "gitconfig", "[core]\n\thooksPath = /opt/hooks\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if c, err := readConfig(t.Context(), dir, branchRefs("main"), nil); err != nil || c.hooksPathKept != "/opt/hooks" || len(c.hooks) != 0 {
		t.Errorf("a global core.hooksPath: %+v, %v", c, err)
	}
}

// In a linked worktree, whose .git is a file, a relative .git/hooks
// names no folder, so git there runs no hook: none goes, nor the setting.
func TestReadConfigHooksPathWorktree(t *testing.T) {
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	writeIn(t, dir, ".git/hooks/commit-msg", "#!/bin/sh\n")
	wt := filepath.Join(filepath.Dir(dir), "wt")
	gitIn(t, dir, "worktree", "add", "-q", "-b", "wt", wt)
	gitIn(t, dir, "config", "core.hooksPath", ".git/hooks")
	c, err := readConfig(t.Context(), wt, branchRefs("wt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.hooks) != 0 || c.hooksPathKept != "" || slices.Contains(c.pairs, "core.hookspath") {
		t.Errorf("hooks %v, kept %q, pairs %q", c.hooks, c.hooksPathKept, c.pairs)
	}
	if c, err := readConfig(t.Context(), dir, branchRefs("main"), nil); err != nil || len(c.hooks) != 1 {
		t.Errorf("the main worktree: hooks %v, %v", c.hooks, err)
	}
}

// The settings go in once: a try again with the marker there keeps a key
// the VM changed since, and one without it too, but gives one the VM lacks
// the host's value again.
func TestSeedConfigRetry(t *testing.T) {
	t.Parallel()
	dir := settingsRepo(t)
	vm := seedOK(t, dir)
	if _, err := os.Stat(filepath.Join(vm, ".git", seedConfigMarker)); err != nil {
		t.Fatalf("no marker: %v", err)
	}
	gitIn(t, vm, "config", "user.name", "VM Person")
	again := func() {
		t.Helper()
		s, err := planSeed(t.Context(), ".", dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		data, err := readSeedState(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		var tb bytes.Buffer
		if err := data.writeTar(&tb); err != nil {
			t.Fatal(err)
		}
		writeIn(t, filepath.Join(vm, ".git"), seedMarker, "pending\n")
		// As a seed cut short leaves it: only its end takes this file.
		writeIn(t, filepath.Join(vm, ".git"), "devvm-seeded-refs", "")
		if _, err := runSeedScript(t, seedStage, &tb, vm, "1"); err != nil {
			t.Fatalf("stage: %v", err)
		}
		pack := hostgit.Command(t.Context(), "-C", dir, "pack-objects", "--revs", "--stdout", "-q")
		pack.Stdin = strings.NewReader(data.tips())
		p, err := pack.Output()
		if err != nil {
			t.Fatalf("pack: %v", err)
		}
		if out, err := runSeedScript(t, seedApply, bytes.NewReader(p), vm, "1"); err != nil {
			t.Fatalf("apply: %v (%q)", err, out)
		}
	}
	again()
	if got := gitIn(t, vm, "config", "user.name"); got != "VM Person" {
		t.Errorf("with the marker: user.name %q", got)
	}
	if err := os.Remove(filepath.Join(vm, ".git", seedConfigMarker)); err != nil {
		t.Fatal(err)
	}
	again()
	if got := gitIn(t, vm, "config", "--get-all", "user.name"); got != "VM Person" {
		t.Errorf("without the marker: user.name %q", got)
	}
	gitIn(t, vm, "config", "--unset", "user.name")
	if err := os.Remove(filepath.Join(vm, ".git", seedConfigMarker)); err != nil {
		t.Fatal(err)
	}
	again()
	if got := gitIn(t, vm, "config", "--get-all", "user.name"); got != "Repo Person" {
		t.Errorf("without the marker or a value: user.name %q", got)
	}
}

// A hooks folder that's missing or a link sends no hook, and is named.
func TestReadConfigHooksFolder(t *testing.T) {
	for _, how := range []string{"missing", "link"} {
		t.Run(how, func(t *testing.T) {
			dir := safetyRepo(t, map[string]string{"a": "a\n"})
			hooks := filepath.Join(dir, ".git", "hooks")
			if err := os.RemoveAll(hooks); err != nil {
				t.Fatal(err)
			}
			if how == "link" {
				other := t.TempDir()
				writeIn(t, other, "pre-commit", "#!/bin/sh\n")
				if err := os.Symlink(other, hooks); err != nil {
					t.Fatal(err)
				}
			}
			c, err := readConfig(t.Context(), dir, branchRefs("main"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(c.hooksDirKept, filepath.Join(".git", "hooks")) || len(c.hooks) != 0 {
				t.Errorf("folder kept %q, hooks %v", c.hooksDirKept, c.hooks)
			}
		})
	}
}

// husky's layouts, v8's core.hooksPath .husky, whose _ folder git
// ignores, and v9's .husky/_, which git ignores: the VM's clone gets the
// setting, the tracked files, and neither the ignored folder nor the git
// dir's hooks, which git here doesn't run.
func TestSeedConfigHusky(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, hooksPath, ignored string }{
		{"v8", ".husky", ".husky/_/husky.sh"},
		{"v9", ".husky/_", ".husky/_/pre-commit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := safetyRepo(t, map[string]string{".husky/pre-commit": "npx lint-staged\n"})
			writeIn(t, dir, ".husky/_/.gitignore", "*\n")
			writeIn(t, dir, c.ignored, "#!/bin/sh\n")
			writeIn(t, dir, ".git/hooks/pre-commit", "#!/bin/sh\nexit 1\n")
			gitIn(t, dir, "config", "core.hooksPath", c.hooksPath)
			vm := seedOK(t, dir)
			if got := gitIn(t, vm, "config", "core.hooksPath"); got != c.hooksPath {
				t.Errorf("core.hooksPath %q", got)
			}
			for _, p := range []string{".husky/_", ".git/hooks/pre-commit"} {
				if _, err := os.Lstat(filepath.Join(vm, p)); err == nil {
					t.Errorf("%s is in the VM", p)
				}
			}
			if _, err := os.Stat(filepath.Join(vm, ".husky", "pre-commit")); err != nil {
				t.Errorf("the tracked .husky/pre-commit: %v", err)
			}
		})
	}
}

// A sparse checkout, whose switches git sparse-checkout writes to the
// worktree's config.worktree, is one in the VM too, in the main worktree
// and in a linked one.
func TestSeedConfigSparse(t *testing.T) {
	t.Parallel()
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "main", true: "linked"}[linked], func(t *testing.T) {
			dir := safetyRepo(t, map[string]string{"a/f": "a\n", "b/f": "b\n"})
			if linked {
				wt := filepath.Join(filepath.Dir(dir), "wt")
				gitIn(t, dir, "worktree", "add", "-q", "-b", "wt", wt)
				dir = wt
			}
			gitIn(t, dir, "sparse-checkout", "set", "a")
			vm := seedOK(t, dir)
			if got := gitIn(t, vm, "config", "--bool", "core.sparseCheckout"); got != "true" {
				t.Errorf("core.sparseCheckout %q", got)
			}
			if got := gitIn(t, vm, "sparse-checkout", "list"); got != "a" {
				t.Errorf("sparse-checkout list %q", got)
			}
			if _, err := os.Lstat(filepath.Join(vm, "b", "f")); err == nil {
				t.Error("b/f, outside the sparse checkout, is in the VM")
			}
			if got := gitIn(t, vm, "status", "--porcelain"); got != "" {
				t.Errorf("status:\n%s", got)
			}
		})
	}
}

// The seed's git runs no hook: with a core.hooksPath whose
// reference-transaction hook fails, as the VM's own config could have,
// the seed still sets the refs.
func TestSeedRunsNoHook(t *testing.T) {
	dir := safetyRepo(t, map[string]string{"a": "a\n"})
	hooks := t.TempDir()
	if err := exectest.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	writeIn(t, filepath.Dir(global), "gitconfig", "[core]\n\thooksPath = "+hooks+"\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	vm := seedOK(t, dir)
	if got := gitIn(t, vm, "rev-parse", "HEAD"); got != gitIn(t, dir, "rev-parse", "HEAD") {
		t.Errorf("HEAD %q", got)
	}
}
