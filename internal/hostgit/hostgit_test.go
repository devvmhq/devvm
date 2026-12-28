package hostgit

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// git runs plain git in dir, failing the test if it fails, and returns
// its output, trimmed.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := stubtest.Git(t.Context(), append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo is a new repo with a commit, git given a config and identity of
// its own.
func repo(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t",
	} {
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	return dir
}

// The tests' git works on their own repos, never on the one that a git
// running the tests names in its environment, as a hook's or git rebase
// --exec's does.
func TestRepoNotTheRunners(t *testing.T) {
	decoy := t.TempDir()
	if out, err := stubtest.Git(t.Context(), "init", "-q", decoy).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	config := filepath.Join(decoy, ".git", "config")
	was, err := os.ReadFile(config) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.bare'='true'")
	dir := repo(t)
	git(t, dir, "config", "core.fsmonitor", "/nowhere")
	if now, err := os.ReadFile(config); err != nil || string(now) != string(was) { //nolint:gosec // the test's own
		t.Errorf("the decoy's config changed:\n%s", now)
	}
	if got := git(t, dir, "config", "--file", filepath.Join(dir, ".git", "config"), "core.fsmonitor"); got != "/nowhere" {
		t.Errorf("the test's repo: core.fsmonitor %q", got)
	}
}

// Each git a cleanup runs, the one that reads the repo's config first
// included, is out of devvm's process group, so a Ctrl+C doesn't end it
// with the cleanup half done; any other is in it.
func TestInCleanup(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	seen := filepath.Join(dir, "seen")
	stub := "#!/bin/sh\nps -o pgid= -p $$ >> '" + seen + "'\n"
	if err := exectest.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for _, cleanup := range []bool{false, true} {
		ctx := t.Context()
		if cleanup {
			ctx = platform.AsCleanup(ctx)
		}
		_ = os.Remove(seen)
		if _, err := Output(ctx, "-C", dir, "remote", "remove", "devvm"); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(seen) //nolint:gosec // the test's own file
		groups := strings.Fields(string(b))
		if err != nil || len(groups) != 2 {
			t.Fatalf("git ran in the groups %q, %v, want two runs", groups, err)
		}
		for _, g := range groups {
			if own := g != strconv.Itoa(syscall.Getpgrp()); own != cleanup {
				t.Errorf("in a cleanup %v: git ran in group %s, and the test is in %d", cleanup, g, syscall.Getpgrp())
			}
		}
	}
}

// marker is a program that touches a file and passes its input through,
// and that file, which it hasn't touched yet.
func marker(t *testing.T) (prog, ran string) {
	t.Helper()
	d := t.TempDir()
	ran, prog = filepath.Join(d, "ran"), filepath.Join(d, "prog")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return prog, ran
}

// ranOnce reports whether the marker's file is there, and removes it.
func ranOnce(ran string) bool { return os.Remove(ran) == nil }

// Command's git never asks on the terminal and never runs the repo's
// fsmonitor, which a repo's config can point at any program.
func TestCommandNoFsmonitor(t *testing.T) {
	dir := repo(t)
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	cmd := Command(t.Context(), "status")
	if !slices.Contains(cmd.Env, "GIT_TERMINAL_PROMPT=0") || slices.Contains(cmd.Env, "GIT_TERMINAL_PROMPT=1") {
		t.Errorf("env %q", cmd.Env)
	}
	prog, ran := marker(t)
	git(t, dir, "config", "core.fsmonitor", prog)
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "f")
	if !ranOnce(ran) {
		t.Fatal("plain git didn't run the fsmonitor")
	}
	if out, err := Output(t.Context(), "-C", dir, "status", "--porcelain"); err != nil || string(out) != "A  f\n" {
		t.Fatalf("status %q, %v", out, err)
	}
	if ranOnce(ran) {
		t.Error("ran the repo's fsmonitor")
	}
}

// Command's git runs none of the repo's hooks: reference-transaction (any
// ref update: update-ref, fetch, remote remove) and pre-push, from .git/hooks
// or a core.hooksPath.
func TestCommandNoHooks(t *testing.T) {
	dir := repo(t)
	prog, ran := marker(t)
	hooks := filepath.Join(dir, ".git", "hooks")
	for _, h := range []string{"reference-transaction", "pre-push"} {
		if err := os.Symlink(prog, filepath.Join(hooks, h)); err != nil {
			t.Fatal(err)
		}
	}
	bare := t.TempDir()
	git(t, bare, "init", "-q", "--bare")
	git(t, dir, "update-ref", "refs/heads/plain", "HEAD")
	if !ranOnce(ran) {
		t.Fatal("plain git didn't run reference-transaction")
	}
	git(t, dir, "push", "-q", bare, "main")
	if !ranOnce(ran) {
		t.Fatal("plain git didn't run pre-push")
	}
	for _, hp := range []string{"", hooks} {
		if hp != "" {
			git(t, dir, "config", "core.hooksPath", hp)
		}
		if out, err := Command(t.Context(), "-C", dir, "update-ref", "refs/heads/hardened", "HEAD").CombinedOutput(); err != nil {
			t.Fatalf("update-ref: %v\n%s", err, out)
		}
		if ranOnce(ran) {
			t.Errorf("hooksPath %q: ran reference-transaction", hp)
		}
		// pre-push as git runs it for a push, without one.
		_ = Command(t.Context(), "-C", dir, "hook", "run", "pre-push").Run()
		if ranOnce(ran) {
			t.Errorf("hooksPath %q: ran pre-push", hp)
		}
	}
	// Over ssh only: a push to a path or a file:// URL fails.
	for _, url := range []string{bare, "file://" + bare, "ext::sh -c true"} {
		if err := Command(t.Context(), "-C", dir, "push", "-q", url, "main").Run(); err == nil {
			t.Errorf("pushed to %s", url)
		}
	}
	if ranOnce(ran) {
		t.Error("a refused push ran a hook")
	}
}

// Command's git runs none of the hooks a repo's config names
// (hook.NAME.command and event), which git 2.54 and newer run.
func TestCommandNoConfigHooks(t *testing.T) {
	dir := repo(t)
	prog, ran := marker(t)
	git(t, dir, "config", "hook.mine.command", prog)
	git(t, dir, "config", "hook.mine.event", "reference-transaction")
	git(t, dir, "config", "--add", "hook.mine.event", "pre-push")
	git(t, dir, "config", "hook.other.thing.command", prog)
	git(t, dir, "config", "hook.other.thing.event", "pre-push")
	git(t, dir, "update-ref", "refs/heads/plain", "HEAD")
	if !ranOnce(ran) {
		skiptest.Skip(t, skiptest.ToolLacks("git", "config-hooks"), "it needs a git that runs the hooks a config names, as 2.54 and newer do")
	}
	if out, err := Command(t.Context(), "-C", dir, "update-ref", "refs/heads/hardened", "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v\n%s", err, out)
	}
	_ = Command(t.Context(), "-C", dir, "hook", "run", "pre-push").Run()
	if ranOnce(ran) {
		t.Error("ran a hook the repo's config names")
	}
}

// Command's git reaches only ssh, even when the repo's config allows
// another protocol by its own key (protocol.ext.allow) and rewrites the
// VM's URL to it.
func TestCommandSSHOnly(t *testing.T) {
	dir := repo(t)
	_, ran := marker(t)
	git(t, dir, "config", "protocol.ext.allow", "always")
	git(t, dir, "config", "protocol.file.allow", "always")
	git(t, dir, "config", "url.ext::sh -c touch% "+ran+"% #.insteadOf", "vm:")
	git(t, dir, "config", "url.ext::sh -c touch% "+ran+"% #.pushInsteadOf", "vm:")
	for _, args := range [][]string{{"push", "-q", "vm:/x", "HEAD"}, {"fetch", "-q", "vm:/x"}, {"fetch", "-q", t.TempDir()}} {
		out, err := Command(t.Context(), append([]string{"-C", dir}, args...)...).CombinedOutput()
		if ranOnce(ran) {
			t.Errorf("git %v ran the repo's ext:: command", args)
		}
		if err == nil {
			t.Errorf("git %v: reached a protocol that isn't ssh\n%s", args, out)
		}
	}
}

// Command's git fetches nothing for a repo that says it's a partial
// clone, so neither its core.sshCommand nor ssh runs for an object it
// lacks.
func TestCommandNoLazyFetch(t *testing.T) {
	dir := repo(t)
	_, ran := marker(t)
	// An ssh that says it ran and fails, reading nothing.
	prog := filepath.Join(t.TempDir(), "ssh")
	if err := exectest.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+ran+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{
		{"core.repositoryformatversion", "1"},
		{"extensions.partialClone", "origin"},
		{"remote.origin.url", "ssh://example.invalid/r"},
		{"remote.origin.promisor", "true"},
		{"core.sshCommand", prog},
	} {
		git(t, dir, "config", kv[0], kv[1])
	}
	missing := "0123456789abcdef0123456789abcdef01234567"
	_ = stubtest.Git(t.Context(), "-C", dir, "cat-file", "-e", missing).Run()
	if !ranOnce(ran) {
		t.Fatal("plain git didn't fetch lazily with the repo's ssh")
	}
	if err := Command(t.Context(), "-C", dir, "cat-file", "-e", missing).Run(); err == nil {
		t.Error("found a missing object")
	}
	if ranOnce(ran) {
		t.Error("ran the repo's core.sshCommand")
	}
}

// Command's git runs none of the signing programs a repo's config names,
// which a log of a signed commit runs with log.showSignature on.
func TestCommandNoSignaturePrograms(t *testing.T) {
	dir := repo(t)
	prog, ran := marker(t)
	tree := git(t, dir, "rev-parse", "HEAD^{tree}")
	signed := "tree " + tree + "\nauthor t <t@t> 1 +0000\ncommitter t <t@t> 1 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n x\n -----END PGP SIGNATURE-----\n\nsigned\n"
	cmd := stubtest.Git(t.Context(), "-C", dir, "hash-object", "-t", "commit", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(signed)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	for _, k := range []string{"gpg.program", "gpg.ssh.program", "gpg.x509.program"} {
		git(t, dir, "config", k, prog)
	}
	git(t, dir, "config", "log.showSignature", "true")
	git(t, dir, "log", "-1", sha)
	if !ranOnce(ran) {
		t.Fatal("plain git didn't run gpg.program")
	}
	if out, err := Output(t.Context(), "-C", dir, "log", "-1", "--format=%s", sha); err != nil || strings.TrimSpace(string(out)) != "signed" {
		t.Fatalf("log %q, %v", out, err)
	}
	if ranOnce(ran) {
		t.Error("ran the repo's gpg.program")
	}
}

// Command's git sees a repo's real objects and history: not a replace
// ref's object in place of the one it replaces, nor the parents a grafts
// file gives a commit.
func TestCommandRealHistory(t *testing.T) {
	dir := repo(t)
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	head := git(t, dir, "rev-parse", "HEAD")
	one := git(t, dir, "rev-parse", "HEAD~")
	git(t, dir, "replace", one, head)
	git(t, dir, "config", "advice.graftFileDeprecated", "false")
	if err := os.WriteFile(filepath.Join(dir, ".git", "info", "grafts"), []byte(head+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "log", "--format=%s", "-1", one); got != "two" {
		t.Fatalf("plain git: replace ref unused: %q", got)
	}
	if got := git(t, dir, "rev-list", "--count", head); got != "1" {
		t.Fatalf("plain git: grafts unused: %q", got)
	}
	if out, _ := Output(t.Context(), "-C", dir, "log", "--format=%s", "-1", one); strings.TrimSpace(string(out)) != "one" {
		t.Errorf("log of the replaced commit: %q", out)
	}
	if out, _ := Output(t.Context(), "-C", dir, "rev-list", "--count", head); strings.TrimSpace(string(out)) != "2" {
		t.Errorf("rev-list --count with grafts: %q", out)
	}
	// And no hint about grafts, in a repo with none either.
	plain := repo(t)
	if out, err := Command(t.Context(), "-C", plain, "log", "--format=%s").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "one" {
		t.Errorf("log: %q, %v", out, err)
	}
}

// Command's git ignores the git variables of devvm's environment, such
// as a GIT_DIR naming another repo.
func TestCommandIgnoresGitEnv(t *testing.T) {
	dir, other := repo(t), repo(t)
	resolved := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }
	vars := []string{"GIT_DIR=" + filepath.Join(other, ".git"), "GIT_WORK_TREE=" + other}
	plain := stubtest.Git(t.Context(), "-C", dir, "rev-parse", "--absolute-git-dir")
	plain.Env = append(plain.Env, vars...) // stubtest.Git's own environment leaves them out
	if out, err := plain.Output(); err != nil || resolved(strings.TrimSpace(string(out))) != resolved(filepath.Join(other, ".git")) {
		t.Fatalf("plain git: %s, %v", out, err)
	}
	for _, kv := range vars {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	out, err := Output(t.Context(), "-C", dir, "rev-parse", "--absolute-git-dir")
	if got := strings.TrimSpace(string(out)); err != nil || resolved(got) != resolved(filepath.Join(dir, ".git")) {
		t.Errorf("rev-parse %q, %v", got, err)
	}
	// And relative PATH folders, which git would look in from the repo,
	// your HOME and XDG_CONFIG_HOME, whose config git would read, and
	// SSH_ASKPASS's, which would have ssh run a program.
	env := environ([]string{
		"GIT_DIR=x", "GIT_CONFIG_COUNT=1", "HOME=/h", "XDG_CONFIG_HOME=/x", "SSH_ASKPASS=/a",
		"SSH_ASKPASS_REQUIRE=force", "LANG=C", "PATH=/p:.:node_modules/.bin::/q",
	})
	if !slices.Equal(env, []string{"LANG=C", "PATH=/p:/q"}) {
		t.Errorf("environ = %q", env)
	}
}

// A context's environment (WithEnviron) is what host git starts from, in
// place of devvm's process's, and environ leaves out the same variables
// of it; one made without runs in the process's own.
func TestCommandWithEnviron(t *testing.T) {
	t.Setenv("DEVVM_HOSTGIT_TEST", "the process's")
	given := []string{"PATH=/given:rel", "DEVVM_HOSTGIT_GIVEN=its own", "GIT_DIR=/elsewhere", "HOME=/h"}
	got := Command(WithEnviron(t.Context(), given), "version").Env
	if !slices.Contains(got, "PATH=/given") || !slices.Contains(got, "DEVVM_HOSTGIT_GIVEN=its own") ||
		slices.Contains(got, "DEVVM_HOSTGIT_TEST=the process's") || slices.Contains(got, "GIT_DIR=/elsewhere") || slices.Contains(got, "HOME=/h") {
		t.Errorf("with an environment, git's is %q", got)
	}
	cmd, _ := Transfer(WithEnviron(t.Context(), given), "version")
	if !slices.Contains(cmd.Env, "DEVVM_HOSTGIT_GIVEN=its own") || slices.Contains(cmd.Env, "DEVVM_HOSTGIT_TEST=the process's") {
		t.Errorf("a transfer's is %q", cmd.Env)
	}
	if got := Command(t.Context(), "version").Env; !slices.Contains(got, "DEVVM_HOSTGIT_TEST=the process's") {
		t.Errorf("without one, git's is %q", got)
	}
}

// UserConfigsIn reads your config as git does at a repo: the system's
// file, then your global one over it, your includes followed where they
// are, ~/ as your home, relative to the file they're in, an includeIf met
// only when devvm decides its condition is, from the repo's facts it's
// given (Where), never reading the repo; with no repo, only your includes
// whose conditions need none. A value after an include beats the include's.
func TestUserConfigsIn(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	system := filepath.Join(home, "system")
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	unsetenv(t, "GIT_CONFIG_NOSYSTEM")
	global := "[user]\n\tname = me\n[includeIf \"gitdir:/r/\"]\n\tpath = ~/work\n" +
		"[includeIf \"onbranch:main\"]\n\tpath = inc/branch\n[include]\n\tpath = ~/always\n" +
		"[includeIf \"hasconfig:remote.*.url:https://w.example/**\"]\n\tpath = ~/remote\n[user]\n\tsigningKey = after\n"
	for f, data := range map[string]string{
		".gitconfig": global, "work": "[user]\n\temail = me@work\n", "inc/branch": "[user]\n\tsigningKey = mine\n[include]\n\tpath = more\n",
		"inc/more": "[user]\n\tlocation = more\n", "always": "[user]\n\tuseConfigOnly = true\n", "remote": "[user]\n\tremote = yes\n",
		"system": "[user]\n\temail = sys@x\n\tname = sys\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, f), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keys := []string{"user.name", "user.email", "user.signingKey", "user.useConfigOnly", "user.location", "user.remote"}
	in := &Where{GitDirs: []string{"/r/.git"}}
	want := map[string]string{
		"user.name": "me", "user.email": "me@work", "user.signingKey": "after", "user.useConfigOnly": "true",
	}
	got := UserConfigsIn(t.Context(), nil, in, keys...)
	if !maps.Equal(got.Values, want) {
		t.Errorf("in the repo: %v", got.Values)
	}
	// onbranch: and hasconfig: are never met in a repo: their files would
	// have set user.location and user.remote, and user.signingKey, which
	// a value after them sets.
	if !slices.Equal(got.Undecided, []string{"onbranch:main", "hasconfig:remote.*.url:https://w.example/**"}) ||
		!slices.Equal(got.Keys, []string{"user.location", "user.remote"}) {
		t.Errorf("in the repo: undecided %q, keys %q", got.Undecided, got.Keys)
	}
	none := UserConfigsIn(t.Context(), nil, nil, keys...)
	if !maps.Equal(none.Values, map[string]string{
		"user.name": "me", "user.email": "sys@x", "user.signingKey": "after", "user.useConfigOnly": "true",
	}) || none.Undecided != nil {
		t.Errorf("with no repo: %v, undecided %q", none.Values, none.Undecided)
	}
	if got, _ := UserConfig(t.Context(), "user.name"); got != "me" {
		t.Errorf("UserConfig user.name: %q", got)
	}
}

// An include of yours that a VM made a FIFO, or a link to one, is read
// without waiting, and gives nothing, as one that isn't there; git parses
// only what devvm read, so it waits on none either.
func TestUserConfigsInFIFO(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	fifo := filepath.Join(home, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fifo, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	mine := "[user]\n\tname = me\n[include]\n\tpath = ~/fifo\n[include]\n\tpath = ~/link\n[include]\n\tpath = ~/none\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]string, 1)
	go func() { done <- UserConfigsIn(t.Context(), nil, nil, "user.name", "user.email").Values }()
	select {
	case got := <-done:
		if !maps.Equal(got, map[string]string{"user.name": "me"}) {
			t.Errorf("got %v", got)
		}
	case <-time.After(time.Minute):
		t.Fatal("it waited")
	}
}

// A command in a repo that runs no hook or filter whatever its config
// names skips repoOff's listing; one that writes a ref, reads a file
// through a filter or a textconv, or that readsOnly doesn't know, doesn't.
func TestReadsOnly(t *testing.T) {
	for args, want := range map[string]bool{
		"config --get user.name":                              true,
		"config --local --no-includes --null --list":          true,
		"config --includes --show-scope --null --get-all a.b": true,
		"config a.b c":            false,
		"config --unset a.b":      false,
		"config --edit":           false,
		"rev-parse --verify HEAD": true,
		"rev-parse --path-format=absolute --absolute-git-dir":     true,
		"--no-optional-locks for-each-ref refs":                   true,
		"for-each-ref --format=%(refname) refs/heads":             true,
		"-c a.b=c ls-files -s -z":                                 true,
		"ls-files -v -z":                                          true,
		"ls-files -t -z":                                          true,
		"ls-files --deleted":                                      true,
		"ls-files --eol":                                          true,
		"ls-files -m":                                             false,
		"ls-files --modified -z":                                  false,
		"ls-files -t -m":                                          false,
		"ls-files -f":                                             false,
		"ls-files --recurse-submodules":                           false,
		"ls-files --with-tree=HEAD":                               false,
		"symbolic-ref -q HEAD":                                    true,
		"symbolic-ref HEAD refs/heads/x":                          false,
		"symbolic-ref -d refs/heads/sym":                          false,
		"symbolic-ref --delete refs/heads/sym":                    false,
		"symbolic-ref -m why HEAD":                                false,
		"cat-file --batch-check":                                  true,
		"cat-file --batch-check=%(objectname) %(objecttype)":      true,
		"cat-file -e HEAD":                                        true,
		"cat-file blob HEAD:f":                                    true,
		"cat-file -p HEAD:f":                                      true,
		"cat-file --filters HEAD:f":                               false,
		"cat-file --textconv HEAD:f":                              false,
		"cat-file --batch --filters":                              false,
		"cat-file --batch-command":                                false,
		"reflog":                                                  true,
		"reflog show refs/stash":                                  true,
		"reflog show --format=%H %gs refs/stash --":               true,
		"reflog -p":                                               false,
		"reflog show -p HEAD":                                     false,
		"reflog show --stat HEAD":                                 false,
		"reflog expire --all":                                     false,
		"reflog delete HEAD@{0}":                                  false,
		"reflog HEAD":                                             false,
		"log -1 --format=%B HEAD":                                 true,
		"log -n1 --format=%B HEAD":                                true,
		"log -p -1":                                               false,
		"log -G y -1":                                             false,
		"log --stat -1":                                           false,
		"log --ext-diff -1":                                       false,
		"diff-tree -r -z --name-only --no-renames a b":            true,
		"diff-tree -p a b":                                        false,
		"diff-tree -r --textconv a b":                             false,
		"rev-list -n1 --stdin":                                    true,
		"rev-list -n1 a --not --exclude=refs/remotes/x/* --all":   true,
		"rev-list --objects --missing=allow-promisor --stdin":     true,
		"rev-list --objects --filter=blob:none HEAD":              false,
		"rev-list -G y HEAD":                                      false,
		"ls-tree -r -z --format=%(objectname) %(path) HEAD":       true,
		"remote get-url origin":                                   true,
		"remote get-url --push --all -- origin":                   true,
		"remote add x y":                                          false,
		"remote":                                                  false,
		"ls-remote --get-url -- x":                                true,
		"ls-remote origin":                                        false,
		"status --porcelain":                                      false,
		"diff-files --name-only":                                  false,
		"--work-tree=/x update-index --refresh":                   false,
		"check-attr filter -- f":                                  false,
		"":                                                        false,
		"--no-optional-locks":                                     false,
		"commit -m x":                                             false,
		"check-ignore --no-index --stdin":                         true,
		"--work-tree /x check-ignore --no-index --stdin -z":       true,
		"--work-tree=/x check-ignore --no-index --stdin -z":       true,
		"-c core.excludesFile=/x check-ignore --no-index --stdin": true,
		"merge-base --is-ancestor a b":                            true,
		"merge-base --fork-point main":                            true,
		"var GIT_EDITOR":                                          true,
		// Each global option that takes a value, taken as one, so its
		// value isn't the subcommand.
		"-C ls-files ls-files -m":                  false,
		"--git-dir ls-files ls-files -m":           false,
		"--namespace config config a.b c":          false,
		"--git-dir=/x/.git rev-parse HEAD":         true,
		"-C /x --git-dir /x/.git rev-parse HEAD":   true,
		"--exec-path=/x rev-parse HEAD":            false,
		"--unknown rev-parse HEAD":                 false,
		"-- rev-parse HEAD":                        false,
		"show-ref --heads":                         true,
		"pack-objects --revs --stdout --progress":  true,
		"pack-objects --revs pack/x":               false,
		"pack-objects --stdout --filter=blob:none": false,
		"push origin":                              false,
	} {
		if got := readsOnly(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

// UserSettings reads the keys a pattern matches from your files, your
// global value over the system's, a key with no value as true, and no
// included file.
func TestUserSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "")
	write := func(name, data string) string {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write(".gitconfig", "[e2e]\n\ta = global\n\tb\n\tother = x\n[include]\n\tpath = ~/inc\n")
	write("inc", "[e2e]\n\tc = included\n")
	t.Setenv("GIT_CONFIG_SYSTEM", write("system", "[e2e]\n\ta = system\n\td = system\n"))
	got := UserSettings(t.Context(), `^e2e\.[abcd]$`)
	want := map[string]string{"e2e.a": "global", "e2e.b": "true", "e2e.d": "system"}
	if !maps.Equal(got, want) {
		t.Errorf("settings %v, want %v", got, want)
	}
	// GIT_CONFIG_GLOBAL or GIT_CONFIG_SYSTEM that names no file leaves its
	// scope with none, as for git, rather than the default file.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	if got := UserSettings(t.Context(), `^e2e\.[abcd]$`); !maps.Equal(got, map[string]string{"e2e.a": "system", "e2e.d": "system"}) {
		t.Errorf("with no global config: %v", got)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if got := UserSettings(t.Context(), `^e2e\.[abcd]$`); len(got) != 0 {
		t.Errorf("with neither: %v", got)
	}
}

// ResolvedURLs resolves a remote's URL with the repo's url.*.insteadOf
// and yours, as git remote get-url does.
func TestResolvedURLs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	mine := "[url \"ssh://mine/\"]\n\tinsteadOf = me:\n[url \"ssh://h/?a=b&\"]\n\tinsteadOf = eq:\n[url \"ssh://global/\"]\n\tinsteadOf = both:\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	// The system's rewrite of a prefix your global file rewrites too is
	// git's, as git reads the system's first.
	system := filepath.Join(home, "system")
	if err := os.WriteFile(system, []byte("[url \"ssh://system/\"]\n\tinsteadOf = both:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	unsetenv(t, "GIT_CONFIG_NOSYSTEM")
	cfg := []byte("[url \"ssh://elsewhere/\"]\n\tinsteadOf = vm:\n")
	// A URL in a key can hold "=", which -c KEY=VALUE would split there.
	got := ResolvedURLs(t.Context(), cfg, []string{"vm:/p", "me:/q", "other:/r", "eq:x", "both:z"})
	if want := []string{"ssh://elsewhere//p", "ssh://mine//q", "other:/r", "ssh://h/?a=b&x", "ssh://system/z"}; !slices.Equal(got, want) {
		t.Errorf("resolved %q, want %q", got, want)
	}
}

// A Resolver gives the URLs git fetches from and pushes to for each
// remote, as git remote get-url --all and --push --all do in the repo,
// from the repo's url.*.insteadOf and pushInsteadOf and your global ones:
// push URLs with insteadOf applied; else the URLs a pushInsteadOf
// rewrites, by it alone and those alone; else the URLs, insteadOf applied.
// A URL that starts as a Resolver marks a rewrite (marked) is no rewrite.
func TestResolverPushURLs(t *testing.T) {
	dir := repo(t)
	home := t.TempDir()
	global := filepath.Join(home, ".gitconfig")
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	mine := "[url \"ssh://mine-push/\"]\n\tpushInsteadOf = https://mine/\n[url \"ssh://mine/\"]\n\tinsteadOf = me:\n"
	if err := os.WriteFile(global, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	remotes := map[string][2][]string{
		"mixed":  {{"https://a/1", "https://b/2"}, nil},
		"none":   {{"https://b/3", "me:4"}, nil},
		"push":   {{"https://a/5"}, {"https://b/6", "me:7"}},
		"yours":  {{"https://mine/8"}, nil},
		"marked": {{"\x01https://a/9"}, nil},
	}
	for name, r := range remotes {
		for _, u := range r[0] {
			git(t, dir, "config", "--add", "remote."+name+".url", u)
		}
		for _, u := range r[1] {
			git(t, dir, "config", "--add", "remote."+name+".pushurl", u)
		}
	}
	git(t, dir, "config", "url.ssh://P/.pushInsteadOf", "https://a/")
	git(t, dir, "config", "url.ssh://F/.insteadOf", "https://b/")
	res := NewResolver(t.Context(), [][2]string{
		{"url.ssh://P/.pushinsteadof", "https://a/"}, {"url.ssh://F/.insteadof", "https://b/"}, {"remote.x.url", "https://a/"},
	})
	// The test's git reads no global file: it's given yours as its own
	// settings, which rewrite other prefixes than the repo's.
	mineArgs := []string{"-c", "url.ssh://mine-push/.pushInsteadOf=https://mine/", "-c", "url.ssh://mine/.insteadOf=me:"}
	for name, r := range remotes {
		fetched := res.URLs(t.Context(), r[0])
		want := strings.Split(git(t, dir, append(mineArgs, "remote", "get-url", "--all", name)...), "\n")
		if !slices.Equal(fetched, want) {
			t.Errorf("%s's urls: %q, want %q", name, fetched, want)
		}
		got := res.PushURLs(t.Context(), r[0], fetched, r[1])
		want = strings.Split(git(t, dir, append(mineArgs, "remote", "get-url", "--push", "--all", name)...), "\n")
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	// With no pushInsteadOf, push URLs are the URLs, with no git run.
	if got := NewResolver(t.Context(), nil).PushURLs(t.Context(), []string{"https://a/1"}, []string{"x"}, nil); !slices.Equal(got, []string{"x"}) {
		t.Errorf("no rules: %q", got)
	}
}

// Command's git reads none of your config, global or system, and its
// HOME holds nothing, so a repo's ~/ path reaches none of your files.
func TestCommandNoUserConfig(t *testing.T) {
	dir := repo(t)
	home := t.TempDir()
	prog, ran := marker(t)
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\tfsmonitor = "+prog+"\n[e2e]\n\tk = home\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "inc"), []byte("[e2e]\n\tinc = yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	git(t, dir, "config", "include.path", "~/inc")
	if got := git(t, dir, "config", "e2e.inc"); got != "yes" {
		t.Fatalf("plain git with HOME: %q", got)
	}
	if out, err := Output(t.Context(), "-C", dir, "config", "e2e.k"); err == nil {
		t.Errorf("read your global config: %q", out)
	}
	if out, err := Output(t.Context(), "-C", dir, "config", "e2e.inc"); err == nil {
		t.Errorf("read a ~/ include from your home: %q", out)
	}
	if _, err := Output(t.Context(), "-C", dir, "status"); err != nil {
		t.Fatal(err)
	}
	if ranOnce(ran) {
		t.Error("ran your global config's fsmonitor")
	}
	cmd := Command(t.Context(), "config", "--list")
	for _, want := range []string{"HOME=" + os.DevNull, "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	if cmd.Dir != "/" {
		t.Errorf("runs in %q, want /", cmd.Dir)
	}
}

// Host git runs none of the repo's filter drivers on a file whose stat
// changed, whatever its name or kind, a required one included, and finds
// the file unchanged.
func TestNoFilters(t *testing.T) {
	for _, c := range []struct{ name, kind, required string }{
		{"x", "clean", ""}, {"a.b", "process", ""}, {"lfs", "clean", "true"}, {"a=b", "clean", ""}, {"Up", "clean", ""},
	} {
		t.Run(c.name+"."+c.kind, func(t *testing.T) {
			dir := repo(t)
			prog, ran := marker(t)
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("f filter="+c.name+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-q", "-m", "two")
			git(t, dir, "config", "filter."+c.name+"."+c.kind, prog)
			if c.required != "" {
				git(t, dir, "config", "filter."+c.name+".required", c.required)
			}
			touch := func(n int64) {
				at := time.Unix(1_600_000_000+n, 0) // a new mtime: git hashes it again
				if err := os.Chtimes(filepath.Join(dir, "f"), at, at); err != nil {
					t.Fatal(err)
				}
			}
			touch(1)
			_ = stubtest.Git(t.Context(), "-C", dir, "status", "--porcelain").Run()
			if !ranOnce(ran) {
				t.Fatal("plain git status didn't run the filter")
			}
			touch(2)
			// A refresh hashes the file again, as git status does.
			if out, err := Output(t.Context(), "-C", dir, "update-index", "-q", "--refresh"); err != nil || len(out) != 0 {
				t.Errorf("update-index --refresh %q, %v", out, err)
			}
			if ranOnce(ran) {
				t.Error("ran the repo's filter")
			}
		})
	}
}

// Host git runs no filter, textconv, diff program or hook that a repo's
// config names, for a command that reads (readsOnly) or one that only
// looks like it: ls-files -m and reflog -p, which plain git runs a filter
// and a textconv for, symbolic-ref -d, which deletes a ref, and a patch,
// a pickaxe search and an external diff, whether -C or --git-dir names
// the repo.
func TestReadsNoPrograms(t *testing.T) {
	dir := repo(t)
	prog, ran := marker(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("f filter=x diff=y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, data := range []string{"x\n", "y\n"} {
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "add", ".")
		git(t, dir, "commit", "-q", "-m", strconv.Itoa(i))
	}
	for k, v := range map[string]string{
		"filter.x.clean": prog, "diff.y.textconv": prog, "diff.y.command": prog, "diff.external": prog,
		"hook.mine.command": prog,
	} {
		git(t, dir, "config", k, v)
	}
	git(t, dir, "config", "hook.mine.event", "reference-transaction")
	git(t, dir, "config", "--add", "hook.mine.event", "post-index-change")
	n := int64(0)
	touch := func() {
		n++
		at := time.Unix(1_600_000_000+n, 0) // a new mtime: git hashes it again
		if err := os.Chtimes(filepath.Join(dir, "f"), at, at); err != nil {
			t.Fatal(err)
		}
	}
	cmds := []string{
		"ls-files -m", "ls-files --modified -z", "ls-files -t -m", "ls-files -t -z", "ls-files --deleted", "ls-files --eol",
		"reflog -p", "reflog show -p HEAD", "reflog show HEAD", "log -p -1", "log -G y -1 --format=%H",
		"log --ext-diff -p -1", "diff HEAD~1 HEAD", "cat-file -p HEAD:f", "symbolic-ref -d refs/heads/sym",
	}
	for _, plain := range []string{"ls-files -m", "reflog -p", "log -p -1", "log --ext-diff -p -1"} {
		touch()
		_ = stubtest.Git(t.Context(), append([]string{"-C", dir}, strings.Fields(plain)...)...).Run()
		if !ranOnce(ran) {
			t.Fatalf("plain git %s ran nothing", plain)
		}
	}
	for _, at := range [][]string{{"-C", dir}, {"--git-dir", filepath.Join(dir, ".git"), "--work-tree", dir}} {
		for _, c := range cmds {
			git(t, dir, "symbolic-ref", "refs/heads/sym", "refs/heads/main")
			_ = ranOnce(ran)
			touch()
			_, _ = Command(t.Context(), append(slices.Clone(at), strings.Fields(c)...)...).CombinedOutput()
			if ranOnce(ran) {
				t.Errorf("%s %s: ran a program the repo's config names", at[0], c)
			}
		}
	}
}

// git diff-files with DiffFilesArgs doesn't enter a submodule, whose own
// config names filters of its own.
func TestDiffFilesNoSubmodules(t *testing.T) {
	dir, sub := repo(t), repo(t)
	prog, ran := marker(t)
	if err := os.WriteFile(filepath.Join(sub, ".gitattributes"), []byte("f filter=s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-q", "-m", "two")
	git(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "s")
	git(t, dir, "commit", "-q", "-m", "sub")
	git(t, filepath.Join(dir, "s"), "config", "filter.s.clean", prog)
	at := time.Unix(1_600_000_001, 0)
	touch := func() {
		if err := os.Chtimes(filepath.Join(dir, "s", "f"), at, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	touch()
	_ = stubtest.Git(t.Context(), "-C", dir, "status", "--porcelain").Run()
	if !ranOnce(ran) {
		t.Fatal("plain git status didn't run the submodule's filter")
	}
	touch()
	if out, err := Command(t.Context(), append([]string{"-C", dir}, DiffFilesArgs("--name-only")...)...).Output(); err != nil || len(out) != 0 {
		t.Errorf("diff-files %q, %v", out, err)
	}
	if ranOnce(ran) {
		t.Error("ran the submodule's filter")
	}
}

// Bool reads a boolean as git's documentation gives them, which
// strconv.ParseBool reads otherwise ("yes", "on"), and says when a value
// isn't one.
func TestBool(t *testing.T) {
	for v, want := range map[string][2]bool{
		"true": {true, true}, "Yes": {true, true}, "ON": {true, true}, "1": {true, true}, "2": {true, true}, "-1": {true, true},
		"false": {false, true}, "No": {false, true}, "off": {false, true}, "0": {false, true}, "": {false, true},
		"maybe": {false, false}, "0x1": {false, false}, "1.5": {false, false},
	} {
		if b, ok := Bool(v); b != want[0] || ok != want[1] {
			t.Errorf("Bool(%q) = %v, %v, want %v", v, b, ok, want)
		}
	}
}

// Your config files are those git reads for you, in its order, the
// system's first, however your environment picks them: both global files,
// ~/.gitconfig last; GIT_CONFIG_GLOBAL's or GIT_CONFIG_SYSTEM's file, or
// none for one set to nothing, /dev/null or a missing file; no system
// config with GIT_CONFIG_NOSYSTEM, and none at all with a value of it git
// refuses.
func TestUserFiles(t *testing.T) {
	home := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("[e2e]\n\tk = "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dot, xdg, mine, sys := write(".gitconfig"), write(".config/git/config"), write("mine"), write("sys")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unset := func(k string) { unsetenv(t, k) }
	missing := filepath.Join(home, "none")
	for _, c := range []struct {
		global, system, nosystem *string
		want                     []string
	}{
		{nil, &sys, nil, []string{sys, xdg, dot}},
		{&mine, &sys, nil, []string{sys, mine}},
		{new(""), &sys, nil, []string{sys}},
		{new(os.DevNull), &sys, nil, []string{sys}},
		{&missing, &sys, nil, []string{sys}},
		{&mine, new(""), nil, []string{mine}},
		{&mine, new(os.DevNull), nil, []string{mine}},
		{&mine, &sys, new("1"), []string{mine}},
		{&mine, &sys, new("maybe"), nil},
	} {
		for k, v := range map[string]*string{"GIT_CONFIG_GLOBAL": c.global, "GIT_CONFIG_SYSTEM": c.system, "GIT_CONFIG_NOSYSTEM": c.nosystem} {
			if v == nil {
				unset(k)
			} else {
				t.Setenv(k, *v)
			}
		}
		if got := userFiles(t.Context(), nil); !slices.Equal(got, c.want) {
			show := func(p *string) string {
				if p == nil {
					return "unset"
				}
				return strconv.Quote(*p)
			}
			t.Errorf("GIT_CONFIG_GLOBAL %s, GIT_CONFIG_SYSTEM %s, GIT_CONFIG_NOSYSTEM %s: files %q, want %q",
				show(c.global), show(c.system), show(c.nosystem), got, c.want)
		}
	}
	// A value comes from the first that has it: ~/.gitconfig's here.
	unset("GIT_CONFIG_GLOBAL")
	unset("GIT_CONFIG_NOSYSTEM")
	if v, _ := UserConfig(t.Context(), "e2e.k"); v != ".gitconfig" {
		t.Errorf("e2e.k %q", v)
	}
}

// UserConfig reads the global file GIT_CONFIG_GLOBAL names, then the
// system's, which GIT_CONFIG_NOSYSTEM leaves out; else ~/.gitconfig.
func TestUserConfig(t *testing.T) {
	skiptest.NeedTool(t, "git")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	write := func(name, data string) string {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write(".gitconfig", "[e2e]\n\tk = home\n")
	global := write("global", "[e2e]\n\tk = global\n")
	system := write("system", "[e2e]\n\ts = system\n")
	unsetenv(t, "GIT_CONFIG_GLOBAL") // the caller's own, such as a gate's, isn't the default
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if v, ok := UserConfig(t.Context(), "e2e.k"); !ok || v != "home" {
		t.Errorf("default: %q %v", v, ok)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if v, _ := UserConfig(t.Context(), "e2e.k"); v != "global" {
		t.Errorf("GIT_CONFIG_GLOBAL: %q", v)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	if _, ok := UserConfig(t.Context(), "e2e.s"); ok {
		t.Error("read the system's with GIT_CONFIG_NOSYSTEM")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "")
	if v, _ := UserConfig(t.Context(), "e2e.s"); v != "system" {
		t.Errorf("GIT_CONFIG_SYSTEM: %q", v)
	}
}
