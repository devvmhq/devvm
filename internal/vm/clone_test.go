package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/gitprotect"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
	"github.com/devvmhq/devvm/internal/vmssh"
)

// testGitVars give git in the test a config and identity of its own.
func testGitVars() []string {
	return []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}
}

// gitEnv sets testGitVars in the test's environment, for the git that
// what it runs runs. Like t.Setenv, it's not for a parallel test, whose
// commands take them themselves (gitIn, cloneEnv's VM).
func gitEnv(t *testing.T) {
	t.Helper()
	for _, kv := range testGitVars() {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
}

// testGit is stubtest.Git with testGitVars before the test's environment,
// which a serial test may change: every git of a test's own in this
// package that commits or merges runs through it, so none needs them in
// the test's environment (gitEnv).
func testGit(ctx context.Context, args ...string) *exec.Cmd {
	cmd := stubtest.Git(ctx, args...)
	cmd.Env = append(testGitVars(), cmd.Env...)
	return cmd
}

// gitIn runs git in dir (testGit), failing the test if it fails, and
// returns its output, trimmed.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitWith(t, nil, dir, args...)
}

// gitWith is gitIn with env after the test's environment: e's Environ, for
// a git whose ssh is cloneEnv's stub.
func gitWith(t *testing.T, env []string, dir string, args ...string) string {
	t.Helper()
	cmd := testGit(t.Context(), append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// cloneEnv is upEnv with the folder a repo with a commit on main, and a
// VM whose files are vmfs: the fake backend runs a clone's git there, and
// ssh is the ssh stub, which fetches from there too. It changes nothing of
// the test's environment: devvm's (Environ) has the stub first, and the
// VM's commands run with it and testGitVars, so a parallel test can use
// it.
func cloneEnv(t *testing.T) (e *Env, f *backendtest.Fake, vmfs string) {
	t.Helper()
	e, f, _ = upEnv(t, allNative())
	stubs := stubtest.Apart(t, "ssh")
	vmfs = stubs.Path("vmfs")
	e.Environ = append(e.Environ, stubs.Vars()...)
	gitIn(t, e.Dir, "init", "-q", "-b", "main")
	gitIn(t, e.Dir, "commit", "-q", "--allow-empty", "-m", "one")
	f.Target = backend.SSHTarget{Host: "127.0.0.1", Port: 60022, User: "u", Key: "/k"}
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		var cmd *exec.Cmd
		switch {
		case len(argv) == 3 && strings.Contains(argv[2], "ssh_host_") && o.Stdout != nil:
			_, err := io.WriteString(o.Stdout, testHostKey+"\n")
			return err
		case len(argv) == 5 && argv[2] == keepScript:
			// The mount of a clone kept on the VM's disk (keepClone), for a
			// folder in /tmp, as on Linux: vmfs is never a mount.
			return nil
		case len(argv) > 3 && argv[0] == "git" && argv[1] == "-C":
			cmd = testGit(t.Context(), append([]string{"-C", vmfs + argv[2]}, argv[3:]...)...)
			cmd.Env = append(cmd.Env, stubs.Vars()...)
		case len(argv) >= 5 && argv[0] == "sh" && argv[1] == "-c":
			// A clone's script: its first argument the project folder, in
			// vmfs, the rest relative to it. Its sync is the VM's, and
			// here it would wait for the whole machine's disks, as
			// runSeedScript's would.
			cmd = exec.CommandContext(t.Context(), "bash", append([]string{"-c", `sudo() { "$@"; }; sync() { :; }; ` + argv[2], argv[3], vmfs + argv[4]}, argv[5:]...)...) //nolint:gosec // the test's own
			// testGitVars, then the test's environment, which a test may
			// change after, then the stubs.
			cmd.Env = append(append(testGitVars(), stubtest.GitEnv(os.Environ())...), stubs.Vars()...)
		default:
			return nil
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = o.Stdin, o.Stdout, o.Stderr
		return cmd.Run()
	}
	return e, f, vmfs
}

// A --clone VM: nothing of the folder's mounted, nor .git protected; its
// clone has the host's branches with the host's checked out, marked
// seeded, and the repo a devvm remote for it. The seed goes through the
// backend's Exec alone, never git's ssh, so no url.*.insteadOf in the
// repo can send it anywhere. Opened again, it isn't copied again.
func TestUpClone(t *testing.T) {
	t.Parallel()
	e, f, vmfs := cloneEnv(t)
	gitIn(t, e.Dir, "branch", "other")
	gitIn(t, e.Dir, "config", "url.elsewhere.example:/x.insteadOf", "devvm-web-")
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	gitIn(t, e.Dir, "config", "--unset", "url.elsewhere.example:/x.insteadOf")
	vm := st.Name()
	if spec, _ := call(f, "CreateVM").Args[1].(backend.VMSpec); spec.Project != "" || spec.ProjectID != "" || spec.Tools == "" {
		t.Errorf("spec %+v", spec)
	}
	for k, want := range map[string]string{KeyMode: ModeClone, KeySeeded: "yes", KeyCloneRemote: "devvm", keyGitProtect: gitprotect.Clone} {
		if got := get(st, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := gitIn(t, e.Dir, "remote", "get-url", "devvm"); got != vm.String()+":"+e.Dir {
		t.Errorf("remote = %q", got)
	}
	clone := vmfs + e.Dir
	if got := gitIn(t, clone, "branch", "--format=%(refname:short)"); got != "main\nother" {
		t.Errorf("clone's branches %q", got)
	}
	if got := gitIn(t, clone, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Errorf("clone's HEAD %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(clone, ".git", seedMarker)); err != nil || string(b) != "done\n" { //nolint:gosec // the test's own files

		t.Errorf("marker %q, %v", b, err)
	}
	seeded := gitIn(t, clone, "rev-parse", "main")
	gitIn(t, e.Dir, "commit", "-q", "--allow-empty", "-m", "two")
	if err := (Launch{e}).Up(t.Context(), Options{Clone: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if got := gitIn(t, clone, "rev-parse", "main"); got != seeded {
		t.Errorf("copied again: main %s, was %s", got, seeded)
	}
	// The ssh stub's folder is the one vmfs is in.
	calls := strings.Join((&stubtest.Stubs{Dir: filepath.Dir(vmfs)}).Calls(t), "\n")
	if strings.Contains(calls, "git-receive-pack") || strings.Contains(calls, "elsewhere") {
		t.Errorf("pushed:\n%s", calls)
	}
}

// A --clone VM's host keys are pinned for each start whatever it
// forwards, and for a running VM without a record of its start: one
// that forwards no port, or whose listed ports are all a program's, has
// no forwarder to pin them, and a fetch that starts it, or finds it
// running, reaches it all the same.
func TestFetchPinsHostKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, ports    string
		taken, running bool
	}{
		{"forwarding none", "none", false, false},
		{"every port taken", "3000,5173", true, false},
		{"running without a record", "none", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, vmfs := cloneEnv(t)
			e.PortInUse = func(context.Context, int) bool { return tc.taken }
			vm := existingVM(t, e, Options{Network: "open", Clone: true, Ports: tc.ports}).Name()
			clone := vmfs + e.Dir
			gitIn(t, clone, "checkout", "-q", "-b", "agent/x")
			gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "from-vm")
			if tc.running {
				if err := os.Remove(e.Dirs.VM(vm).KnownHosts()); err != nil {
					t.Fatal(err)
				}
			} else if err := f.Stop(t.Context(), vm); err != nil {
				t.Fatal(err)
			}
			got, err := (Clone{e}).Fetch(t.Context())
			if err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if len(got.Repos) != 1 || !slices.Contains(got.Repos[0].Branches, "agent/x") {
				t.Errorf("fetched %+v", got)
			}
			if forwarderRuns(e, vm) {
				t.Error("a forwarder runs")
			}
		})
	}
}

// git's ssh for a --clone VM runs only receive-pack or upload-pack (which
// serves any commit asked for, as a stash entry is), on the clone, over
// ssh to the VM; anything else fails without ssh.
func TestGitSSHCommand(t *testing.T) {
	stubs := stubtest.New(t, "ssh")
	s := vmssh.SSH{VM: "devvm-web-0123456789abcd", User: "u", Key: "/k", KnownHosts: "/kh", Port: 60022}
	cmd := gitSSHCommand(s, "/p/it's")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-p", "22", "evil.example", "git-upload-pack '/elsewhere'"}, ` 127.0.0.1 git -c uploadpack.allowAnySHA1InWant=true upload-pack '/p/it'\''s'`},
		{[]string{"-o", "SendEnv=GIT_PROTOCOL", "evil.example", "git-receive-pack '/elsewhere'"}, ` 127.0.0.1 git-receive-pack '/p/it'\''s'`},
		{[]string{"evil.example", "touch /tmp/x"}, ""},
		{nil, ""},
	} {
		stubs.Reset(t)
		err := exec.CommandContext(t.Context(), "sh", append([]string{"-c", cmd + ` "$@"`, "ssh"}, c.args...)...).Run() //nolint:gosec // the test's own
		calls := strings.Join(stubs.Calls(t), "\n")
		if c.want == "" {
			if err == nil || calls != "" {
				t.Errorf("%q: ran, calls %q", c.args, calls)
			}
			continue
		}
		if !strings.HasPrefix(calls, "ssh -F none -T ") || !strings.HasSuffix(calls, c.want) || strings.Contains(calls, "evil") {
			t.Errorf("%q: calls %q", c.args, calls)
		}
	}
}

// A --clone VM of a linked worktree: its clone has only the worktree's
// branch and that branch's upstream, not the repo's other branches.
func TestUpCloneWorktree(t *testing.T) {
	t.Parallel()
	e, _, vmfs := cloneEnv(t)
	repo := filepath.Join(filepath.Dir(e.Dir), "repo")
	if err := os.Rename(e.Dir, repo); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "branch", "other")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", e.Dir)
	gitIn(t, e.Dir, "branch", "-q", "--set-upstream-to=main")
	existingVM(t, e, Options{Network: "open", Clone: true})
	clone := vmfs + e.Dir
	if got := gitIn(t, clone, "branch", "--format=%(refname:short)"); got != "feature\nmain" {
		t.Errorf("clone's branches %q", got)
	}
	if got := gitIn(t, clone, "symbolic-ref", "--short", "HEAD"); got != "feature" {
		t.Errorf("clone's HEAD %q", got)
	}
}

// rm on a --clone VM: branches with commits the repo lacks are offered
// for fetching, uncommitted changes in the clone are asked about, and
// the remote goes with the VM. A VM's answer that isn't an object name
// is never looked up.
func TestCloneRm(t *testing.T) {
	t.Parallel()
	e, f, vmfs := cloneEnv(t)
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	vm, clone := st.Name(), vmfs+e.Dir
	gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "from-vm")

	// Not fetched, then dirty and kept.
	asked := answers(t, e, false)
	if err := os.WriteFile(filepath.Join(clone, "new"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	want := []string{"fetch_before_delete prefix=saved/devvm", "delete_anyway"}
	if _, ok := f.Instances[vm]; !ok || !slices.Equal(*asked, want) {
		t.Fatalf("declined: asked %q", *asked)
	}
	if _, err := hostGit(t.Context(), e.Dir, "rev-parse", "-q", "--verify", "refs/heads/saved/devvm/main"); err == nil {
		t.Error("fetched without a yes")
	}

	// Stopped: started for the check. Fetched, then deleted.
	if err := f.Stop(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(clone, "new")); err != nil {
		t.Fatal(err)
	}
	// A remote named as the fetch's URL, whose own refspec would update
	// other branches, adds none.
	gitIn(t, e.Dir, "config", "remote."+cloneURL(vm, e.Dir)+".url", cloneURL(vm, e.Dir))
	gitIn(t, e.Dir, "config", "remote."+cloneURL(vm, e.Dir)+".fetch", "+refs/heads/*:refs/heads/planted/*")
	asked = answers(t, e, true)
	if err := (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if out := gitIn(t, e.Dir, "for-each-ref", "--format=%(refname)", "refs/heads/planted"); out != "" {
		t.Errorf("the remote's refspec fetched %q", out)
	}
	gitIn(t, e.Dir, "remote", "remove", cloneURL(vm, e.Dir))
	if _, ok := f.Instances[vm]; ok || !slices.Equal(*asked, want[:1]) {
		t.Errorf("confirmed: deleted %v, asked %q", !ok, *asked)
	}
	if got := gitIn(t, e.Dir, "log", "--format=%s", "-1", "refs/heads/saved/devvm/main"); got != "from-vm" {
		t.Errorf("fetched %q", got)
	}
	if out, err := hostGit(t.Context(), e.Dir, "remote"); err != nil || strings.Contains(out, "devvm") {
		t.Errorf("remotes %q", out)
	}
	if out := gitIn(t, e.Dir, "for-each-ref", "--format=%(refname)", "refs/remotes"); out != "" {
		t.Errorf("remote-tracking branches %q", out)
	}

	// Known commits on any ref are fetched; unknown, dangling or not
	// object names aren't.
	dangling := gitIn(t, e.Dir, "commit-tree", "-m", "dangling", gitIn(t, e.Dir, "rev-parse", "HEAD^{tree}"))
	unknown := "0123456789abcdef0123456789abcdef01234567"
	refs := []byte(unknown + " refs/heads/known\n$(touch-x) refs/heads/evil\nnot-hex\n\n" +
		gitIn(t, e.Dir, "rev-parse", "HEAD") + " refs/heads/main\n" + dangling + " refs/heads/dangling\n" +
		// A stash entry goes by its commit, so only an object name's.
		unknown + " stash@{0}\n$(x) stash@{1}\n" + unknown + " stash@{-1}\n" + dangling + " HEAD\n")
	got := unfetchedRefs(t.Context(), atRepo(e.Dir), refs)
	wantRefs := []fetchRef{
		{"known", "refs/heads/known", false},
		{"evil", "refs/heads/evil", false},
		{"", "refs/heads/", false},
		{"dangling", "refs/heads/dangling", false},
		{"stash-0", unknown, true},
		{"stash@{-1}", "refs/heads/stash@{-1}", false},
		{"HEAD", "HEAD", false},
	}
	if !slices.Equal(got, wantRefs) {
		t.Errorf("unfetched %v", got)
	}
}

// rm's check of a stopped --clone VM starts it as a launch does: network
// policy's self-check stops one that gets out directly, and the VM is
// kept.
func TestCloneRmStartsAsLaunch(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	inner, direct := f.ExecFunc, false
	f.ExecFunc = func(vm vmname.VM, argv []string, o backend.ExecOpts) error {
		if argv[0] == "curl" && !direct {
			return errors.New("curl: (7) Failed to connect")
		}
		return inner(vm, argv, o)
	}
	st := existingVM(t, e, Options{Network: "allowlist", Clone: true})
	vm := st.Name()
	if err := f.Stop(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	e.Proxy.Stop(vm)
	direct = true
	var warned msg.Recorder
	fake(e).OnWarn = warned.Add
	before := len(f.Calls())
	err := (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true})
	// What kept it from starting is said, then the way out, carrying it.
	if msg.NamesOf(err) != "clone_check_not_started command=devvm rm vm="+vm.String() {
		t.Errorf("gets out directly: %v", msg.NamesOf(err))
	}
	if !slices.Contains(warned.Names(), "net_direct_route vm="+vm.String()) {
		t.Errorf("warned %q", warned.Names())
	}
	if msg.NamesOf(errors.Unwrap(err)) != "net_direct_route vm="+vm.String() {
		t.Errorf("cause %v", errors.Unwrap(err))
	}
	// Nothing ran in it but the self-check, and the read of its host keys
	// for its port forwarder.
	for _, c := range f.Calls()[before:] {
		if c.Method != "Exec" {
			continue
		}
		if argv, _ := c.Args[1].([]string); len(argv) == 0 || argv[0] != "curl" && !slices.Equal(argv, []string{"sh", "-c", "cat /etc/ssh/ssh_host_*_key.pub"}) {
			t.Errorf("ran %q", argv)
		}
	}
	if in, ok := f.Instances[vm]; !ok || in.Status == backend.StatusRunning {
		t.Errorf("kept %v, %+v", ok, in)
	}
}

// rm on a --clone VM checks the clone's linked worktrees too: one with
// uncommitted changes is shown under its heading and asked about, one
// whose folder is gone is skipped, and the changes shown stop at
// cloneShown in all.
func TestCloneRmWorktrees(t *testing.T) {
	t.Parallel()
	e, f, vmfs := cloneEnv(t)
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	vm, clone := st.Name(), vmfs+e.Dir
	gitIn(t, clone, "worktree", "add", "-q", ".worktrees/a")
	gitIn(t, clone, "worktree", "add", "-q", ".worktrees/gone")
	gitIn(t, clone, "worktree", "lock", ".worktrees/gone")
	if err := os.RemoveAll(filepath.Join(clone, ".worktrees", "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, ".git", "info", "exclude"), []byte(".worktrees/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var said msg.Recorder
	fake(e).OnSay = said.Add
	var out bytes.Buffer
	fake(e).Out = &out

	// check runs rm, declining, and compares what it said and printed.
	check := func(want []string, wantOut string) {
		t.Helper()
		said.Reset()
		out = bytes.Buffer{}
		asked := answers(t, e, false)
		if err := (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if !slices.Equal(said.Names(), want) || out.String() != wantOut || len(*asked) != min(len(want), 1) {
			t.Errorf("said %q, printed %q, asked %q", said.Names(), out.String(), *asked)
		}
	}
	// Dirty only in a: shown under its heading, at most cloneShown.
	for i := range cloneShown + 5 {
		if err := os.WriteFile(filepath.Join(clone, ".worktrees", "a", fmt.Sprintf("f%02d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var want strings.Builder
	for i := range cloneShown {
		fmt.Fprintf(&want, "?? f%02d\n", i)
	}
	check([]string{"clone_worktree_dirty path=" + e.Dir + "/.worktrees/a"}, want.String())

	// Dirty in the clone and a: each under its heading, cloneShown in all.
	if err := os.WriteFile(filepath.Join(clone, "new"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want.Reset()
	want.WriteString("?? new\n")
	for i := range cloneShown - 1 {
		fmt.Fprintf(&want, "?? f%02d\n", i)
	}
	check([]string{"clone_dirty", "clone_worktree_dirty path=" + e.Dir + "/.worktrees/a"}, want.String())
	if _, ok := f.Instances[vm]; !ok {
		t.Fatal("deleted")
	}

	// Clean again, the gone one skipped: deleted.
	gitIn(t, clone, "worktree", "remove", "--force", ".worktrees/a")
	if err := os.Remove(filepath.Join(clone, "new")); err != nil {
		t.Fatal(err)
	}
	check(nil, "")
	if _, ok := f.Instances[vm]; ok {
		t.Error("kept")
	}
}

// rec is one of cloneState's records: its kind, its repo's index, and its
// body.
func rec(kind string, i int, body string) string {
	return fmt.Sprintf("%s %d %d\n%s", kind, i, len(body), body)
}

// The VM's answer to the clone check is untrusted: each record whole and
// of a repo asked for, each repo with its branches and status or gone,
// each worktree's path clean, relative, below the folder and once, and
// followed by its status; past cloneWorktreesMax worktrees are counted,
// not kept.
func TestParseCloneState(t *testing.T) {
	const ws = "/p/ws"
	sha := strings.Repeat("a", 40)
	good := rec("refs", 0, "abc refs/heads/main\n") + rec("status", 0, "") +
		rec("path", 0, ".worktrees/a/api") + rec("wstatus", 0, "?? x\n") +
		rec("path", 0, ".worktrees/b/api") + rec("whead", 0, sha+"\n") + rec("wstatus", 0, "") +
		rec("gone", 1, "") +
		rec("refs", 2, "") + rec("status", 2, " M y\n")
	got, err := parseCloneState([]byte(good), ws, 3)
	if err != nil {
		t.Fatal(err)
	}
	if string(got[0].refs) != "abc refs/heads/main\n" || len(got[0].trees) != 2 || got[0].trees[0].path != ws+"/.worktrees/a/api" ||
		string(got[0].trees[0].status) != "?? x\n" || got[0].trees[0].head != "" || got[0].trees[1].head != sha ||
		got[1].refs != nil || string(got[2].status) != " M y\n" {
		t.Errorf("got %+v", got)
	}
	for name, bad := range map[string]string{
		"no status":         rec("refs", 0, ""),
		"no repo":           "",
		"repo not asked":    rec("refs", 3, "") + rec("status", 3, ""),
		"twice":             rec("refs", 0, "") + rec("refs", 0, "") + rec("status", 0, ""),
		"cut":               rec("refs", 0, "") + "status 0 10\nabc",
		"bad header":        "refs zero 0\n" + rec("status", 0, ""),
		"out of the folder": rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "../x") + rec("wstatus", 0, ""),
		"absolute":          rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "/etc") + rec("wstatus", 0, ""),
		"no status of it":   rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "a") + rec("refs", 0, ""),
		"status of none":    rec("refs", 0, "") + rec("status", 0, "") + rec("wstatus", 0, ""),
		"its status failed": rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "a") + rec("wfail", 0, ""),
		"same twice":        rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "a") + rec("wstatus", 0, "") + rec("path", 0, "a") + rec("wstatus", 0, ""),
		"unknown":           rec("refs", 0, "") + rec("status", 0, "") + rec("what", 0, ""),
		"head of none":      rec("refs", 0, "") + rec("status", 0, "") + rec("whead", 0, sha),
		"head no sha":       rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "a") + rec("whead", 0, "main\n") + rec("wstatus", 0, ""),
		"head twice":        rec("refs", 0, "") + rec("status", 0, "") + rec("path", 0, "a") + rec("whead", 0, sha) + rec("whead", 0, sha) + rec("wstatus", 0, ""),
		"too many branches": rec("refs", 0, strings.Repeat("x\n", cloneRefsMax+1)) + rec("status", 0, ""),
	} {
		if _, err := parseCloneState([]byte(bad), ws, 1); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	// The branches' bound is for all the repos together.
	half := strings.Repeat("x\n", cloneRefsMax/2+1)
	if _, err := parseCloneState([]byte(rec("refs", 0, half)+rec("status", 0, "")+rec("refs", 1, half)+rec("status", 1, "")), ws, 2); err == nil {
		t.Error("too many branches in two repos: taken")
	}
	var many strings.Builder
	many.WriteString(rec("refs", 0, "") + rec("status", 0, ""))
	for i := range cloneWorktreesMax + 1 {
		many.WriteString(rec("path", 0, fmt.Sprintf("w%d", i)) + rec("wstatus", 0, ""))
	}
	if got, err := parseCloneState([]byte(many.String()), ws, 1); err != nil || len(got[0].trees) != cloneWorktreesMax || !got[0].more {
		t.Errorf("many: %v, %d kept", err, len(got[0].trees))
	}
}

// The clone check's script, run on a real clone: its branches and status,
// each linked worktree below the folder with its status, a repo whose
// folder is gone; a worktree outside the folder, and a bare one, aren't
// listed, and one outside, listed first, doesn't count towards how many
// it looks at, so it never hides one inside.
func TestCloneStateScript(t *testing.T) {
	stubtest.NoGitRepo(t) // the script runs git
	gitEnv(t)
	outside := t.TempDir()
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	api := filepath.Join(ws, "api")
	gitIn(t, ws, "init", "-q", "-b", "main", "api")
	gitIn(t, api, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, api, "worktree", "add", "-q", "-b", "out", filepath.Join(outside, "aaa"))
	gitIn(t, api, "worktree", "add", "-q", "-b", "x", filepath.Join(ws, ".worktrees", "x", "api"))
	if err := os.WriteFile(filepath.Join(ws, ".worktrees", "x", "api", "new"), []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The one outside first, as git lists them, so it would take the one
	// look the second run allows.
	if list := gitIn(t, api, "worktree", "list", "--porcelain"); strings.Index(list, "/aaa\n") > strings.Index(list, "/.worktrees/x/api\n") {
		t.Fatalf("git lists the worktree outside after the one inside:\n%s", list)
	}
	// The project folder not there, as when its copy never began: every
	// repo gone.
	if out, err := exec.CommandContext(t.Context(), "sh", "-c", cloneState, "sh", filepath.Join(ws, "nowhere"), "101", "api", "lib").Output(); err != nil { //nolint:gosec // the test's own
		t.Fatal(err)
	} else if got, err := parseCloneState(out, ws, 2); err != nil || !got[0].gone || !got[1].gone {
		t.Errorf("no folder: %+v, %v\n%s", got, err, out)
	}
	for _, limit := range []string{"101", "1"} {
		out, err := exec.CommandContext(t.Context(), "sh", "-c", cloneState, "sh", ws, limit, "api", "gone").Output() //nolint:gosec // the test's own
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseCloneState(out, ws, 2)
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		if !strings.Contains(string(got[0].refs), " refs/heads/main\n") || len(got[0].trees) != 1 ||
			got[0].trees[0].path != ws+"/.worktrees/x/api" || string(got[0].trees[0].status) != "?? new\n" || !got[1].gone {
			t.Errorf("looking at %s: got %+v\n%s", limit, got, out)
		}
		if strings.Contains(string(got[0].refs), " HEAD\n") {
			t.Errorf("a HEAD on a branch reported: %s", got[0].refs)
		}
	}
	// A detached HEAD: its commit, as HEAD, with the branches.
	gitIn(t, api, "checkout", "-q", "--detach")
	gitIn(t, api, "commit", "-q", "--allow-empty", "-m", "detached")
	out, err := exec.CommandContext(t.Context(), "sh", "-c", cloneState, "sh", ws, "101", "api").Output() //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseCloneState(out, ws, 1)
	if err != nil || !strings.HasSuffix(string(got[0].refs), gitIn(t, api, "rev-parse", "HEAD")+" HEAD\n") {
		t.Errorf("detached: %+v, %v", got, err)
	}
	if refs := unfetchedRefs(t.Context(), atRepo(api), got[0].refs); len(refs) != 0 {
		t.Errorf("the host has it: %v", refs)
	}
	state := func() repoInVM {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "sh", "-c", cloneState, "sh", ws, "101", "api").Output() //nolint:gosec // the test's own
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseCloneState(out, ws, 1)
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		return got[0]
	}
	// Detached at a branch's commit: nothing of its own, not reported.
	gitIn(t, api, "checkout", "-q", "--detach", "main")
	if g := state(); strings.Contains(string(g.refs), " HEAD\n") || g.trees[0].head != "" {
		t.Errorf("detached at main: %+v", g)
	}
	// A worktree detached at a commit of its own: its head, besides its status.
	wt := filepath.Join(ws, ".worktrees", "x", "api")
	gitIn(t, wt, "checkout", "-q", "--detach")
	gitIn(t, wt, "commit", "-q", "--allow-empty", "-m", "worktree's own")
	if g := state(); len(g.trees) != 1 || g.trees[0].head != gitIn(t, wt, "rev-parse", "HEAD") || string(g.trees[0].status) != "?? new\n" {
		t.Errorf("a worktree detached: %+v", g)
	}
}

// A clone with more worktrees than rm checks is asked about, even when
// none it checked has changes.
func TestCloneRmTooManyWorktrees(t *testing.T) {
	t.Parallel()
	e, f, _ := cloneEnv(t)
	st := existingVM(t, e, Options{Network: "open", Clone: true})
	vm := st.Name()
	// The VM lists more worktrees than devvm checks, none of them there.
	var list strings.Builder
	list.WriteString(rec("refs", 0, "") + rec("status", 0, ""))
	for i := range cloneWorktreesMax + 1 {
		list.WriteString(rec("path", 0, fmt.Sprintf("w%d", i)) + rec("wstatus", 0, ""))
	}
	inner := f.ExecFunc
	f.ExecFunc = func(name vmname.VM, argv []string, o backend.ExecOpts) error {
		if len(argv) > 2 && argv[2] == cloneState {
			_, err := o.Stdout.Write([]byte(list.String()))
			return err
		}
		return inner(name, argv, o)
	}
	var said msg.Recorder
	fake(e).OnSay = said.Add
	asked := answers(t, e, false)
	if err := (Lifecycle{e}).Rm(t.Context(), RmOptions{Force: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if _, ok := f.Instances[vm]; !ok || !slices.Equal(said.Names(), []string{"clone_worktrees_unchecked max=100"}) || !slices.Equal(*asked, []string{"delete_anyway"}) {
		t.Errorf("said %q, asked %q", said.Names(), *asked)
	}
}

// Branch names git refuses are skipped, and never asked about.
func TestFetchUnfetchedInvalid(t *testing.T) {
	e, f, _ := cloneEnv(t)
	got := printed(t, e, true)
	check := workCheck{clones: clones{e}, command: "devvm clone off", remakes: true, clone: true}
	tg := e.newTarget(project.Folder{Dir: e.Dir, Name: "devvm-web-0123456789abcd"}, nil, f)
	work := func(branches ...string) []unfetchedIn {
		refs := make([]fetchRef, len(branches))
		for i, b := range branches {
			refs[i] = fetchRef{name: b, src: "refs/heads/" + b}
		}
		return []unfetchedIn{{repo: cloneRepo{Path: ".", Remote: "devvm"}, dir: e.Dir, branches: refs}}
	}
	if err := check.fetchUnfetched(t.Context(), tg, false, work("a..b", "x y", "-x:refs/heads/main")); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	want := []string{`branch_names_invalid refs="a..b" "x y" "-x:refs/heads/main"`}
	if !slices.Equal(*got, want) {
		t.Errorf("printed %q", *got)
	}
	gitIn(t, e.Dir, "branch", "saved")
	*got = nil
	err := check.fetchUnfetched(t.Context(), tg, false, work("main"))
	if msg.NamesOf(err) != "saved_names_taken command=devvm clone off remote=devvm vm=devvm-web-0123456789abcd" || len(*got) > 0 {
		t.Errorf("no free names: %s, printed %q", msg.NamesOf(err), *got)
	}
}

// A deleted VM's branches go under saved/<remote>, else saved/<remote>-N,
// the first no branch is, is in or holds.
func TestSavedPrefix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	for _, c := range []struct{ add, want string }{
		{"", "saved/devvm"},
		{"saved/devvm/main", "saved/devvm-2"},
		{"saved/devvm-2", "saved/devvm-3"},
		{"saved/devvm-30/x", "saved/devvm-3"},
		{"saved/devvm-3/a/b", "saved/devvm-4"},
		{"saved", ""},
	} {
		if c.add != "" {
			if c.add == "saved" {
				for _, b := range strings.Fields(gitIn(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads/saved")) {
					gitIn(t, dir, "update-ref", "-d", b)
				}
			}
			gitIn(t, dir, "branch", c.add)
		}
		if got, _ := savedPrefix(t.Context(), dir, "devvm"); got != c.want {
			t.Errorf("after %s: %q, want %q", c.add, got, c.want)
		}
	}
}

// --clone needs the top of a repo, a commit and a branch.
func TestCheckCloneRepo(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(d string) string { return msg.NamesOf(checkCloneRepo(t.Context(), d)) }
	if got := check(dir); got != "clone_not_top dir="+dir {
		t.Errorf("no repo: %s", got)
	}
	gitIn(t, dir, "init", "-q", "-b", "main")
	if got := check(sub); got != "clone_not_top dir="+sub {
		t.Errorf("subfolder: %s", got)
	}
	if got := check(dir); got != "clone_no_commits" {
		t.Errorf("no commits: %s", got)
	}
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, dir, "checkout", "-q", "--detach")
	if got := check(dir); got != "" {
		t.Errorf("detached, copied as it is: %s", got)
	}
	gitIn(t, dir, "checkout", "-q", "main")
	if got := check(dir); got != "" {
		t.Errorf("a branch: %s", got)
	}
}

// --clone takes a repo of the folder's own, or a git worktree of one
// whose link git made both ways, and refuses a .git that points into
// another repo: a gitdir file to it, a worktree's gitdir file whose
// entry doesn't name this folder back, or alternates.
func TestCheckCloneRepoPointers(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, wt := filepath.Join(root, "other"), filepath.Join(root, "wt")
	gitIn(t, root, "init", "-q", "-b", "main", other)
	gitIn(t, other, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, other, "worktree", "add", "-q", "-b", "wt", wt)
	repo := func(name string) string {
		d := filepath.Join(root, name)
		gitIn(t, root, "init", "-q", "-b", "main", d)
		gitIn(t, d, "commit", "-q", "--allow-empty", "-m", "one")
		return d
	}
	gitFile := func(name, gitdir string) string {
		d := filepath.Join(root, name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return d
	}
	alt := repo("alt")
	if err := os.WriteFile(filepath.Join(alt, ".git", "objects", "info", "alternates"), []byte(other+"/.git/objects\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pointed := gitFile("pointed", filepath.Join(other, ".git"))
	forged := gitFile("forged", filepath.Join(other, ".git", "worktrees", "wt"))
	for _, c := range []struct{ dir, want string }{
		{repo("plain"), ""},
		{wt, ""},
		{pointed, "clone_git_elsewhere path=" + pointed + "/.git"},
		{forged, "clone_git_elsewhere path=" + forged + "/.git"},
		{alt, "clone_alternates path=" + alt + "/.git/objects/info/alternates"},
	} {
		if got := msg.NamesOf(checkCloneRepo(t.Context(), c.dir)); got != c.want {
			t.Errorf("%s: %q, want %q", filepath.Base(c.dir), got, c.want)
		}
	}
}

// A repo's seed sends every ref of its namespaces but a devvm VM's
// remote-tracking branches, and nothing else (refs/original, refs/stash);
// a linked worktree's, its branch and that branch's upstream (one ref,
// not its own nor a pattern), the default branch, the remote-tracking
// branches and the tags, not the repo's other branches or notes.
func TestSeedTips(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, wt := filepath.Join(root, "main"), filepath.Join(root, "wt")
	gitIn(t, root, "init", "-q", "-b", "main", main)
	gitIn(t, main, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, main, "branch", "other")
	gitIn(t, main, "tag", "t1")
	gitIn(t, main, "notes", "add", "-m", "n", "HEAD")
	gitIn(t, main, "remote", "add", "origin", "https://example.com/r.git")
	gitIn(t, main, "update-ref", "refs/remotes/origin/main", "HEAD")
	gitIn(t, main, "remote", "add", "devvm", "devvm-main-0123456789abcd:"+main)
	gitIn(t, main, "update-ref", "refs/remotes/devvm/main", "HEAD")
	gitIn(t, main, "update-ref", "refs/original/refs/heads/main", "HEAD")
	gitIn(t, main, "update-ref", "refs/stash", "HEAD")
	gitIn(t, main, "worktree", "add", "-q", "-b", "wt", wt)
	same := func(refs ...string) []refPair {
		var p []refPair
		for _, r := range refs {
			p = append(p, refPair{r, r})
		}
		return p
	}
	tips := func(dir string) []refPair {
		t.Helper()
		worktree, err := cloneSource(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := configRecords(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		refs, err := seedTips(t.Context(), dir, headOf(t.Context(), dir), worktree, newRemoteSet(t.Context(), recs, nil))
		if err != nil {
			t.Fatal(err)
		}
		return refs
	}
	if got := tips(main); !slices.Equal(got, same("refs/heads/main", "refs/heads/other", "refs/heads/wt", "refs/notes/commits", "refs/remotes/origin/main", "refs/tags/t1")) {
		t.Errorf("repo: %q", got)
	}
	published := same("refs/heads/main", "refs/remotes/origin/main", "refs/tags/t1")
	if got := tips(wt); !slices.Equal(got, append(same("refs/heads/wt"), published...)) {
		t.Errorf("worktree: %q", got)
	}
	gitIn(t, wt, "branch", "-q", "--set-upstream-to=other")
	if got := tips(wt); !slices.Equal(got, append(same("refs/heads/wt", "refs/heads/other"), published...)) {
		t.Errorf("with its upstream: %q", got)
	}
	for _, merge := range []string{"refs/heads/wt", "refs/heads/*"} {
		gitIn(t, wt, "config", "branch.wt.merge", merge)
		if got := tips(wt); !slices.Equal(got, append(same("refs/heads/wt"), published...)) {
			t.Errorf("upstream %s: %q", merge, got)
		}
	}
	// An upstream that's another VM's remote-tracking branch, or outside
	// the namespaces (refs/stash, through branch.wt.remote=.): not sent.
	for _, up := range [][2]string{{"devvm", "refs/heads/main"}, {".", "refs/stash"}} {
		gitIn(t, wt, "config", "branch.wt.remote", up[0])
		gitIn(t, wt, "config", "branch.wt.merge", up[1])
		if got := tips(wt); !slices.Equal(got, append(same("refs/heads/wt"), published...)) {
			t.Errorf("upstream %s %s: %q", up[0], up[1], got)
		}
	}
	gitIn(t, wt, "config", "--unset", "branch.wt.remote")
	gitIn(t, wt, "config", "--unset", "branch.wt.merge")
	// A detached worktree: what's published alone.
	gitIn(t, wt, "checkout", "-q", "--detach")
	if got := tips(wt); !slices.Equal(got, published) {
		t.Errorf("detached worktree: %q", got)
	}
}

// The repo's remote for the VM: devvm, devvm-<folder>, the VM's name, the
// first that's free or already the VM's.
func TestFreeRemote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	f := project.Folder{Dir: dir, Name: "devvm-web-0123456789abcd"}
	url := cloneURL(f.Name, dir)
	for _, c := range []struct {
		add  [2]string
		want string
	}{
		{want: "devvm"},
		{add: [2]string{"devvm", "https://example.com/a"}, want: "devvm-web"},
		{add: [2]string{"devvm-web", url}, want: "devvm-web"},
		{add: [2]string{"devvm-web", "https://example.com/b"}, want: f.Name.String()},
		{add: [2]string{f.Name.String(), "https://example.com/c"}, want: "error remotes_taken slug=web vm=" + f.Name.String()},
	} {
		if c.add[0] != "" {
			_, _ = hostGit(t.Context(), dir, "remote", "remove", c.add[0])
			gitIn(t, dir, "remote", "add", c.add[0], c.add[1])
		}
		got, err := freeRemote(t.Context(), f, dir)
		if err != nil {
			got = "error " + msg.NamesOf(err)
		}
		if got != c.want {
			t.Errorf("after %v: %q, want %q", c.add, got, c.want)
		}
	}
}

// The remote goes only while it's still the VM's, with its upstream
// settings and remote-tracking branches; those with commits no other ref
// has are kept as new local branches first, never over existing ones.
func TestRemoveRemote(t *testing.T) {
	t.Parallel()
	e := &Env{Dirs: paths.Dirs{Data: t.TempDir()}}
	got := printed(t, e, false)
	dir := t.TempDir()
	vm := vmname.VM("devvm-web-0123456789abcd")
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, dir, "remote", "add", "devvm", "https://example.com/mine")
	clones{e}.removeRemote(t.Context(), dir, vm, "devvm")
	gitIn(t, dir, "remote", "get-url", "devvm")
	gitIn(t, dir, "remote", "set-url", "devvm", cloneURL(vm, dir))

	// Fetched: main as the host has it, feature/x and only/y with their
	// own commits, y's under x's. saved/devvm is taken.
	one := gitIn(t, dir, "rev-parse", "HEAD")
	tree := gitIn(t, dir, "rev-parse", "HEAD^{tree}")
	x := gitIn(t, dir, "commit-tree", "-p", one, "-m", "x", tree)
	y := gitIn(t, dir, "commit-tree", "-p", x, "-m", "y", tree)
	gitIn(t, dir, "update-ref", "refs/remotes/devvm/main", one)
	gitIn(t, dir, "update-ref", "refs/remotes/devvm/feature/x", x)
	gitIn(t, dir, "update-ref", "refs/remotes/devvm/only/y", y)
	gitIn(t, dir, "symbolic-ref", "refs/remotes/devvm/HEAD", "refs/remotes/devvm/main")
	gitIn(t, dir, "config", "branch.main.remote", "devvm")
	gitIn(t, dir, "config", "branch.main.merge", "refs/heads/main")
	gitIn(t, dir, "branch", "saved/devvm/old")
	clones{e}.removeRemote(t.Context(), dir, vm, "devvm")
	if out := gitIn(t, dir, "remote"); out != "" {
		t.Errorf("remotes %q", out)
	}
	if out := gitIn(t, dir, "for-each-ref", "--format=%(objectname) %(refname)"); out != one+" refs/heads/main\n"+
		x+" refs/heads/saved/devvm-2/feature/x\n"+y+" refs/heads/saved/devvm-2/only/y\n"+one+" refs/heads/saved/devvm/old" {
		t.Errorf("refs:\n%s", out)
	}
	if out, err := hostGit(t.Context(), dir, "config", "--get-regexp", "^branch\\.main\\.remote"); err == nil {
		t.Errorf("upstream %q", out)
	}
	want := []string{`saved_branches branches="saved/devvm-2/feature/x" "saved/devvm-2/only/y"`, "removed_remote remote=devvm"}
	if !slices.Equal(*got, want) {
		t.Errorf("printed %q", *got)
	}

	// No free names: the remote and its branches stay.
	*got = nil
	gitIn(t, dir, "remote", "add", "devvm", cloneURL(vm, dir))
	gitIn(t, dir, "update-ref", "refs/remotes/devvm/z", gitIn(t, dir, "commit-tree", "-p", one, "-m", "z", tree))
	gitIn(t, dir, "branch", "-D", "saved/devvm/old", "saved/devvm-2/feature/x", "saved/devvm-2/only/y")
	gitIn(t, dir, "branch", "saved")
	clones{e}.removeRemote(t.Context(), dir, vm, "devvm")
	gitIn(t, dir, "remote", "get-url", "devvm")
	gitIn(t, dir, "rev-parse", "--verify", "refs/remotes/devvm/z")
	if !slices.Equal(*got, []string{"remote_kept remote=devvm"}) {
		t.Errorf("printed %q", *got)
	}
	clones{e}.removeRemote(t.Context(), dir, vm, "")
}
