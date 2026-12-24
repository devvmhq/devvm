// Package hostgit runs git on the host for devvm, hardened against what
// a project folder's repo can make it do. A VM can write the repo's .git
// when it mounts the folder, or a nested repo through a parent folder's
// mount, a VM of another Lima home can too, and a repo can come from
// anywhere, so every git command devvm runs on the host goes through
// Command or Transfer, and devvm's own changes to such a repo go
// through internal/gitrepo, never through git working in it.
//
// Command's git runs none of the programs a config names that devvm's
// commands would reach: no fsmonitor (core.fsmonitor), no hooks
// (core.hooksPath, and the hooks a config names, hook.*), no filters
// (filter.*, for git status), no diff programs (diff.external, and each
// diff driver's textconv and command), no alternates' refs command, no editor,
// pager, askpass or credential helper, and over no transport but ssh
// (protocol.allow), or https alone for Public's. Its HOME holds nothing
// (os.DevNull), and it reads no global or system config
// (GIT_CONFIG_GLOBAL, GIT_CONFIG_NOSYSTEM), so
// neither your own config nor a repo's ~/ path reaches it. It ignores the
// git variables of the environment devvm runs in (GIT_DIR, GIT_CONFIG_*
// and the rest), which would point it at another repo or config, finds
// no program in a relative PATH folder, runs in / unless it's given a
// repo (-C), never asks on the terminal (GIT_TERMINAL_PROMPT=0), fetches
// no object lazily and reaches no host over ssh unless its caller names
// the ssh (GIT_SSH_COMMAND), starts no gc or maintenance, signs nothing,
// and sees no replace refs or grafts. Each command has a time limit
// (limits.go): a read its whole run, a transfer each wait for progress.
package hostgit

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/platform"
)

// HookEvents are the events git runs hooks for (githooks(5)), and the
// names git runs in a hooks folder. Each is turned off for the hooks a
// config names for it (hook.EVENT.enabled), which git 2.56 reads; git
// 2.54, Apple's git among them, reads only hook.NAME.enabled, a hook's
// own name, so there repoOff's list of the hooks the repo's config names
// is what turns them off, and a command that skips it (readsOnly) fires
// no event.
func HookEvents() []string {
	return []string{
		"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
		"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout", "post-merge",
		"pre-push", "pre-receive", "update", "proc-receive", "post-receive", "post-update",
		"reference-transaction", "push-to-checkout", "pre-auto-gc", "post-rewrite", "sendemail-validate",
		"fsmonitor-watchman", "p4-changelist", "p4-prepare-changelist", "p4-post-changelist", "p4-pre-submit",
		"post-index-change",
	}
}

// hardened is what every host git command runs with, as config pairs,
// at the command's scope, which beats every file's: each key that can make
// git run a program, reach a host or write where devvm didn't ask. No
// signature is checked or made, so no log or reflog command runs the
// signing program a repo's config names (gpg.*program), even with
// log.showSignature on, and commit-tree signs nothing (commit.gpgSign).
// An empty credential.helper drops every helper a file names, and an
// empty core.askPass every askpass program, SSH_ASKPASS's included.
func hardened() [][2]string {
	kv := [][2]string{
		{"core.fsmonitor", "false"},
		{"core.hooksPath", os.DevNull},
		{"core.alternateRefsCommand", "true"},
		// git diff would run it, and git log --ext-diff; git runs no
		// program for an empty one, and fails where it would.
		{"diff.external", ""},
		{"core.pager", "cat"},
		{"core.editor", "false"},
		{"sequence.editor", "false"},
		{"core.askPass", ""},
		{"core.gitProxy", ""},
		{"core.sshCommand", "false"},
		{"credential.helper", ""},
		{"protocol.allow", "never"},
		{"protocol.ssh.allow", "always"},
		{"submodule.recurse", "false"},
		{"fetch.recurseSubmodules", "false"},
		{"fetch.writeCommitGraph", "false"},
		{"maintenance.auto", "false"},
		{"gc.auto", "0"},
		{"log.showSignature", "false"},
		{"commit.gpgSign", "false"},
		{"tag.gpgSign", "false"},
		{"gpg.program", "false"},
		{"gpg.ssh.program", "false"},
		{"gpg.x509.program", "false"},
		{"gpg.ssh.defaultKeyCommand", "false"},
		// command's GIT_GRAFT_FILE would make git warn on every walk.
		{"advice.graftFileDeprecated", "false"},
	}
	for _, h := range HookEvents() {
		kv = append(kv, [2]string{"hook." + h + ".enabled", "false"})
	}
	return kv
}

// Command returns git with args, to run on the host, hardened, killed
// once it has run for the read limit (limits.go). When its options before
// the subcommand name a repo (-C DIR, --git-dir), the hooks, filters and
// diff programs that repo's config names are turned off too (withRepoOff).
// A caller that adds to its environment appends to cmd.Env.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	ctx = readLimited(ctx)
	return command(ctx, withRepoOff(ctx, args), args)
}

// Output runs git with args on the host, hardened, and returns its
// standard output.
func Output(ctx context.Context, args ...string) ([]byte, error) {
	return Command(ctx, args...).Output()
}

// ConfigOf runs git config on data, a config file's contents, given on its
// standard input (--file=-), never an included file's (--no-includes),
// and returns its output: so git reads no file of the repo the data came
// from. args are git config's own after those, such as --get KEY.
func ConfigOf(ctx context.Context, data []byte, args ...string) ([]byte, error) {
	cmd := Command(ctx, append([]string{"config", "--file=-", "--no-includes"}, args...)...)
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Output()
}

// DiffFilesArgs are git diff-files' arguments with args, after where it
// runs: taking no optional locks (so it writes no index, and no
// post-index-change hook has anything to run for) and entering no
// submodule or embedded repo, whose own config could name filters that
// git would run there.
func DiffFilesArgs(args ...string) []string {
	return append([]string{"--no-optional-locks", "diff-files", "--ignore-submodules=all"}, args...)
}

// withRepoOff is hardened, and, for args whose options before the
// subcommand name a repo (-C, --git-dir), what turns off the hooks,
// filters and diff programs that repo's config names (repoOff), listed
// with those same options, so in the repo the command runs in, unless the
// command runs none whatever the config names (readsOnly), which saves
// the git that lists them.
func withRepoOff(ctx context.Context, args []string) [][2]string {
	kv := hardened()
	if g, _ := splitGlobals(args); g.repo && !readsOnly(args) {
		kv = append(kv, repoOff(ctx, g.args)...)
	}
	return kv
}

// command is git with args and the config pairs kv, given in the
// environment (GIT_CONFIG_COUNT), where a key holds any character, run
// in / (noRepo) unless args name a repo. It reaches ssh alone
// (GIT_ALLOW_PROTOCOL), whatever protocol.NAME.allow a repo's config
// sets, which would beat protocol.allow. It fetches no missing object of
// a repo that says it's a partial clone (GIT_NO_LAZY_FETCH), and its ssh
// is false, which reaches nothing, in place of a repo's core.sshCommand,
// unless the caller sets GIT_SSH_COMMAND after it; that ssh is ssh's own
// (GIT_SSH_VARIANT), whatever the repo's ssh.variant says. It sees a
// repo's objects as they are, not as its replace refs
// (GIT_NO_REPLACE_OBJECTS) or a grafts file (GIT_GRAFT_FILE) would show
// them, so what it walks, packs or looks up is the repo's real history.
// Its HOME is os.DevNull, which holds nothing and takes no file, with no
// global config (GIT_CONFIG_GLOBAL) and no system one
// (GIT_CONFIG_NOSYSTEM). ctx carries its time limit (limits.go), and the
// environment it starts from when its caller holds devvm's
// (WithEnviron).
func command(ctx context.Context, kv [][2]string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // devvm's own arguments
	env := append(environ(environOf(ctx)), "HOME="+os.DevNull, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=ssh",
		"GIT_SSH_COMMAND=false", "GIT_SSH_VARIANT=ssh", "GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE="+os.DevNull,
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(kv)))
	for i, p := range kv {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+p[0], "GIT_CONFIG_VALUE_"+n+"="+p[1])
	}
	cmd.Env = env
	cmd.Dir = noRepo
	cmd.WaitDelay = waitDelay
	platform.KeepInCleanup(ctx, cmd)
	return cmd
}

// noRepo is where a command runs that names no repo: git looks for one
// from there, and only root can make /.git.
const noRepo = "/"

// repoOff is the config pairs that turn off every hook, filter driver and
// diff driver's program that the config of the repo the git options at
// name names: hook.NAME.enabled false; filter.NAME's clean, smudge and
// process emptied and required false, as git status would run a filter on
// a file whose stat changed; and diff.NAME's textconv and command emptied,
// as a patch or a pickaxe search would run them. git runs no program for
// an empty textconv or command: it fails where it would have run one
// ("cannot run"). One it can't list is none git sees either.
func repoOff(ctx context.Context, at []string) [][2]string {
	args := append(slices.Clone(at), "config", "--name-only", "--get-regexp", `^(filter|hook|diff)\.`)
	out, _ := command(ctx, hardened(), args).Output()
	var kv [][2]string
	seen := map[string]bool{}
	for _, key := range strings.Split(string(out), "\n") {
		section, name, ok := split(key)
		if !ok || seen[section+"."+name] {
			continue
		}
		seen[section+"."+name] = true
		switch section {
		case "hook":
			kv = append(kv, [2]string{"hook." + name + ".enabled", "false"})
		case "filter":
			for _, k := range []string{"clean", "smudge", "process"} {
				kv = append(kv, [2]string{"filter." + name + "." + k, ""})
			}
			kv = append(kv, [2]string{"filter." + name + ".required", "false"})
		case "diff":
			kv = append(kv, [2]string{"diff." + name + ".textconv", ""}, [2]string{"diff." + name + ".command", ""})
		}
	}
	return kv
}

// split splits a SECTION.NAME.KEY key into its section and NAME, which
// may hold dots.
func split(key string) (section, name string, ok bool) {
	section, rest, found := strings.Cut(key, ".")
	i := strings.LastIndex(rest, ".")
	if !found || i <= 0 {
		return "", "", false
	}
	return section, rest[:i], true
}

// Bool is a boolean as git reads one, in its config or its environment:
// true, yes and on in any case, or a whole number other than 0, are true;
// false, no, off, 0 and "" are false. ok is false for any other value,
// which git refuses, so each caller decides what that means for it.
func Bool(v string) (b, ok bool) {
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true, true
	case "", "false", "no", "off":
		return false, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return false, false
	}
	return n != 0, true
}

// Settings are git config --get-regexp's output, out: each key's last
// value, and a key with none, which git reads as true, as "true".
func Settings(out []byte) map[string]string {
	values := map[string]string{}
	for line := range strings.Lines(string(out)) {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\n"), " ")
		if !ok {
			value = "true"
		}
		values[key] = value
	}
	return values
}

// environKey is the key of the environment a context gives host git
// (WithEnviron).
type environKey struct{}

// WithEnviron is ctx with env, devvm's environment as its caller holds
// it (os.Environ but in a test), the one that the git commands made with
// it run in, as environ leaves it, in place of this process's own: so the
// ssh of a fetch from a VM (GIT_SSH_COMMAND) is the one the caller's PATH
// finds, in its environment. A nil env is none given.
func WithEnviron(ctx context.Context, env []string) context.Context {
	return context.WithValue(ctx, environKey{}, env)
}

// environOf is the environment ctx gives host git (WithEnviron), else
// this process's own.
func environOf(ctx context.Context) []string {
	if env, _ := ctx.Value(environKey{}).([]string); env != nil {
		return env
	}
	return os.Environ()
}

// environ is env without git's own variables (GIT_*), which would point
// git at another repo, worktree, index, object store or config, or at
// other programs, whatever devvm runs in (a hook, a rebase's exec);
// without HOME and XDG_CONFIG_HOME, which command sets, as git reads your
// config, attributes and ignores from them; without SSH_ASKPASS's, which
// would have ssh run a program; and with only absolute folders in PATH,
// as git looks programs up (ssh among them) from the repo's folder.
func environ(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "GIT_"), k == "HOME", k == "XDG_CONFIG_HOME", strings.HasPrefix(k, "SSH_ASKPASS"):
		case k == "PATH":
			var abs []string
			for _, d := range filepath.SplitList(strings.TrimPrefix(kv, "PATH=")) {
				if filepath.IsAbs(d) {
					abs = append(abs, d)
				}
			}
			out = append(out, "PATH="+strings.Join(abs, string(os.PathListSeparator)))
		default:
			out = append(out, kv)
		}
	}
	return out
}
