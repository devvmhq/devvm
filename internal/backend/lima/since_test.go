package lima

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/vmname"
)

// undated is a use that Lima's published documentation has, or whose
// effect devvm relies on, with no release named: the tests on real Lima
// (real_test.go, contract_test.go) and e2e are what show it there.
const undated = ""

// limaSince is every limactl command, option and setting devvm gives
// Lima, as limaUses names them, with the first release whose published
// documentation (its release notes, its templates/default.yaml or its
// docs) shows it, which may be later than the release that brought it. A
// new use gets its line from there, never from what a test happens to run
// on, and one newer than minLima raises minLima. --tty is every command's,
// since 0.18.
func limaSince() map[string]string {
	return map[string]string{
		"limactl clone":                   "1.2",
		"limactl clone --cpus":            undated,
		"limactl clone --disk":            undated,
		"limactl clone --memory":          undated,
		"limactl clone --mount-none":      undated,
		"limactl clone --set":             undated,
		"limactl clone --tty":             "0.18",
		"limactl create":                  undated,
		"limactl create --cpus":           "0.17",
		"limactl create --disk":           "0.17",
		"limactl create --memory":         "0.17",
		"limactl create --mount-none":     undated,
		"limactl create --name":           undated,
		"limactl create --set":            "0.15",
		"limactl create --tty":            "0.18",
		"limactl delete":                  "0.4",
		"limactl delete -f":               "0.4",
		"limactl disk delete":             "0.14",
		"limactl disk delete --force":     "2.1",
		"limactl disk delete --tty":       "0.18",
		"limactl disk import":             "1.1",
		"limactl disk import --tty":       "0.18",
		"limactl edit":                    "0.15",
		"limactl edit --cpus":             "0.17",
		"limactl edit --disk":             "1.1",
		"limactl edit --memory":           "0.17",
		"limactl edit --set":              "0.15",
		"limactl edit --tty":              "0.18",
		"limactl list":                    undated,
		"limactl list --json":             undated,
		"limactl network list":            "1.2",
		"limactl shell":                   undated,
		"limactl shell --start":           "2.0",
		"limactl shell --workdir":         undated,
		"limactl start":                   undated,
		"limactl start --tty":             "0.18",
		"limactl stop":                    undated,
		"limactl stop --force":            "2.1",
		".additionalDisks":                "0.14",
		".additionalDisks.format":         "0.17",
		".additionalDisks.mount":          "2.3",
		".additionalDisks.name":           "0.14",
		".containerd":                     "0.9",
		".containerd.system":              "0.9",
		".containerd.user":                "0.9",
		".dns":                            undated,
		".env":                            "0.6",
		".hostResolver":                   "0.9",
		".hostResolver.enabled":           "0.9",
		".images":                         "0.9",
		".images.arch":                    "0.9",
		".images.digest":                  "0.9",
		".images.initrd":                  "1.0",
		".images.initrd.location":         "2.1",
		".images.kernel":                  "1.0",
		".images.kernel.cmdline":          "2.1",
		".images.kernel.location":         "1.0",
		".images.location":                "0.9",
		".mounts":                         "0.9",
		".mounts.9p":                      "0.10",
		".mounts.9p.cache":                "0.10",
		".mounts.location":                "0.9",
		".mounts.mountPoint":              "0.11",
		".mounts.writable":                "0.9",
		".param":                          "0.23",
		".param.internal_netplanOptional": "2.1",
		".portForwards":                   "0.9",
		".portForwards.guestIP":           "0.9",
		".portForwards.guestPortRange":    "0.9",
		".portForwards.ignore":            "0.9",
		".portForwards.proto":             "1.0", // with "any" as its value
		".propagateProxyEnv":              "0.9",
		".provision":                      "1.1", // with mode: data, as the rest of it
		".provision.content":              "1.1",
		".provision.mode":                 "1.1",
		".provision.overwrite":            "1.1",
		".provision.owner":                "1.1",
		".provision.path":                 "1.1",
		".provision.permissions":          "1.1",
		".ssh.forwardAgent":               "0.9",
		".ssh.localPort":                  "0.9",
	}
}

// minLima is the newest release that anything devvm gives Lima came with
// (limaSince), over every use found in what it runs: the contract test's
// scenario, and a slim VM's whole life and each tier's start on each kind
// of host. So a setting that a newer Lima brings can't be used there
// without its line here, nor with a minimum that lets an older Lima
// through, which would drop it. A use is a key, not its value: a new
// value of an old key, such as another mode of a provision script, is
// for whoever uses it to look up.
func TestMinLima(t *testing.T) {
	uses := limaUses{}
	t.Run("scenario", func(t *testing.T) {
		stubtest.New(t)
		l, fx := dummyLima(t, sandboxDirs(t), uses)
		play(t, l, fx)
	})
	for _, goos := range []string{"darwin", "linux"} {
		t.Run("a slim VM on "+goos, func(t *testing.T) {
			slimLife(t, goos, uses)
		})
		t.Run("each tier's start on "+goos, func(t *testing.T) {
			startUses(t, goos, uses)
		})
	}
	if t.Failed() {
		return
	}
	newest, table := "0.0", limaSince()
	for u := range uses {
		since, ok := table[u]
		if !ok {
			t.Errorf("devvm gives Lima %s, which limaSince lacks: find the release that brought it in Lima's release notes", u)
		}
		if since != undated && older(newest, since) {
			newest = since
		}
	}
	for u := range table {
		if !uses[u] {
			t.Errorf("limaSince has %s, which devvm no longer gives Lima", u)
		}
	}
	if newest != minLima {
		t.Errorf("minLima is %s, and the newest of what devvm uses came with %s", minLima, newest)
	}
}

// startUses adds the edits that a start on host goos makes to a VM, of
// each tier with a proxy and without (startSets): to one with none of
// Lima's settings set, and to one that the tier with the most set has;
// and on macOS what a sandboxed one asks of Lima first (networksFile).
func startUses(t *testing.T, goos string, uses limaUses) {
	t.Helper()
	l, _, _ := testLima(t, goos)
	var set config
	off := false
	set.Env, set.DNS, set.PropagateProxyEnv, set.HostResolver.Enabled = map[string]string{"A": "b"}, []string{"127.0.0.1"}, &off, &off
	for _, net := range []backend.Net{backend.NetDirect, backend.NetProxy, backend.NetNone, backend.NetInternet} {
		for _, port := range []int{0, 3128} {
			for _, have := range []config{{}, set} {
				opts, _ := l.startSets(&have, backend.Confinement{Net: net, ProxyPort: port}, 50022)
				if err := uses.read(l.limactl(t.Context(), append([]string{"edit"}, opts...)...)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if goos == "darwin" {
		l.Runner = uses
		if err := networksFile(t.Context(), l); err != nil {
			t.Fatal(err)
		}
	}
}

// needsLimaRE is where a page or the install script says which Lima
// devvm needs: in prose, or beside limactl --version in a command block,
// as one, two or three numbers.
var needsLimaRE = regexp.MustCompile(`(?:Lima |limactl --version +# )(\d+(?:\.\d+){0,2}) or newer`)

// What tells users which Lima devvm needs names minLima: the README, the
// Lima page and the install script's questions.
func TestMinLimaNamed(t *testing.T) {
	for _, f := range []string{"README.md", "install.sh", "docs/content/docs/backends/lima.md"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		named := needsLimaRE.FindAllStringSubmatch(string(b), -1)
		if len(named) == 0 {
			t.Errorf("%s doesn't say which Lima devvm needs", f)
		}
		for _, m := range named {
			if !sameVersion(m[1], minLima) {
				t.Errorf("%s says %q, and minLima is %s", f, m[0], minLima)
			}
		}
	}
}

// sameVersion reports whether a and b, each one to three numbers, name one
// version: every number matches, a missing one being 0.
func sameVersion(a, b string) bool {
	parts := func(v string) [3]string {
		p := [3]string{"0", "0", "0"}
		copy(p[:], strings.Split(v, "."))
		return p
	}
	return parts(a) == parts(b)
}

// Versions are the same by their numbers, whichever side leaves a 0 out.
func TestSameVersion(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"2.3", "2.3", true},
		{"2.3.0", "2.3", true},
		{"3", "3.0", true},
		{"3.0", "3", true},
		{"3.0.0", "3.0", true},
		{"2.3.1", "2.3", false},
		{"2", "2.3", false},
		{"2.4", "2.3", false},
		{"3.1", "3", false},
	} {
		if got := sameVersion(tc.a, tc.b); got != tc.same {
			t.Errorf("sameVersion(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}

// slimLife makes a slim VM on host goos, starts it (unconfined, as
// another system's sandbox isn't here to run: the scenario makes each
// tier's edits), runs a command in it, stops it and deletes it, then
// clones a shared tool's build VM, each limactl command going to uses.
func slimLife(t *testing.T, goos string, uses limaUses) {
	t.Helper()
	l, _ := slimStub(t, goos)
	l.Runner = uses
	ctx := t.Context()
	want := backend.Want{Project: t.TempDir(), ProjectCache: "none", Size: backend.Size{DiskGiB: 20}}
	spec := slimVMSpec(slimVMName)
	spec.Want = want
	for _, step := range []struct {
		name string
		do   func() error
	}{
		{"create", func() error { return l.CreateVM(ctx, slimKey, spec) }},
		{"start", func() error { return l.Start(ctx, slimVMName, want, backend.Confinement{}) }},
		{"exec", func() error { return l.Exec(ctx, slimVMName, []string{"true"}, backend.ExecOpts{}) }},
		{"stop", func() error { return l.Stop(ctx, slimVMName) }},
		{"stop by force", func() error { return l.stop(ctx, slimVMName, "--force") }},
		{"delete", func() error { return l.Delete(ctx, slimVMName) }},
		{"clone a tool's build VM", func() error {
			base := vmname.VM(vmname.ImagePrefix + slimKey)
			in, err := l.inspect(ctx, base)
			if err != nil {
				return err
			}
			slim, err := slimBuilds{l}.sets(ToolsVM, in, nil)
			if err != nil {
				return err
			}
			mounts, err := mountsSet([]mount{outMount(t.TempDir(), "/mnt/devvm-tools")})
			if err != nil {
				return err
			}
			args := append(toolsArgs(base, ToolsVM, mounts, backend.Size{CPUs: 2, MemoryGiB: 3}), slim...)
			return l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, args...))
		}},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
	}
}

// limaUses runs commands on the stubs, and is the set of what they give
// Lima: each limactl command ("limactl disk import"), its options
// ("limactl clone --set"), and the config's keys that a --set or a
// template on its input sets (".mounts.9p.cache"), a list's items' as the
// list's own.
type limaUses map[string]bool

func (u limaUses) Run(ctx context.Context, step msg.M, cmd *exec.Cmd) error {
	if err := u.read(cmd); err != nil {
		return err
	}
	return stubtest.ExecRunner{}.Run(ctx, step, cmd)
}

func (u limaUses) Output(cmd *exec.Cmd) ([]byte, error) {
	if err := u.read(cmd); err != nil {
		return nil, err
	}
	return cmd.Output()
}

func (u limaUses) Attach(cmd *exec.Cmd) error {
	if err := u.read(cmd); err != nil {
		return err
	}
	return cmd.Run()
}

// read adds what cmd gives Lima, an open start's under sandbox-exec's
// signalsOnly profile too (unwrapped).
func (u limaUses) read(cmd *exec.Cmd) error {
	all := unwrapped(cmd)
	if len(all) < 2 || !strings.HasSuffix(all[0], "limactl") || all[1] == "--version" {
		return nil
	}
	args := all[1:]
	name := "limactl " + args[0]
	if args[0] == "disk" || args[0] == "network" {
		name, args = name+" "+args[1], args[1:]
	}
	u[name] = true
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "-" {
			in, err := io.ReadAll(cmd.Stdin)
			if err != nil {
				return err
			}
			cmd.Stdin = bytes.NewReader(in)
			u.template(string(in))
			continue
		}
		if !strings.HasPrefix(a, "-") {
			if args[0] == "shell" {
				break // the VM's name: the rest is run in it
			}
			continue
		}
		opt, _, _ := strings.Cut(a, "=")
		u[name+" "+opt] = true
		switch opt {
		case "--set":
			i++
			if err := u.set(args[i]); err != nil {
				return err
			}
		case "--workdir":
			i++
		}
	}
	return nil
}

// set adds the keys a --set expression sets, in the forms devvm writes:
// .KEY = JSON, .KEY=JSON and del(.KEY).
func (u limaUses) set(expr string) error {
	if k, ok := strings.CutPrefix(expr, "del("); ok {
		u[strings.TrimSuffix(k, ")")] = true
		return nil
	}
	k, v, ok := strings.Cut(expr, "=")
	var value any
	if !ok || json.Unmarshal([]byte(v), &value) != nil {
		return fmt.Errorf("a --set limaUses can't read: %s", expr)
	}
	u.key(strings.TrimSpace(k), value)
	return nil
}

// key adds the key k and those in its value. A VM's environment and
// devvm's own parameter have names of devvm's, not Lima's.
func (u limaUses) key(k string, value any) {
	if strings.HasPrefix(k, ".param.devvm_") {
		k = ".param"
	}
	u[k] = true
	switch v := value.(type) {
	case map[string]any:
		if k == ".env" {
			return
		}
		for name, e := range v {
			u.key(k+"."+name, e)
		}
	case []any:
		for _, e := range v {
			if m, ok := e.(map[string]any); ok {
				u.key(k, m)
			}
		}
	}
}

// keyRE is a line of a template that has a key, after its indentation.
var keyRE = regexp.MustCompile(`^( *(?:- )?)([A-Za-z_0-9]+):`)

// template adds the keys of a template of devvm's (base.yaml, slim.yaml):
// block style, each key on a line of its own.
func (u limaUses) template(yaml string) {
	type open struct {
		indent int
		key    string
	}
	var in []open
	for line := range strings.Lines(yaml) {
		m := keyRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent := len(m[1])
		in = slices.DeleteFunc(in, func(o open) bool { return o.indent >= indent })
		parent := ""
		if len(in) > 0 {
			parent = in[len(in)-1].key
		}
		k := parent + "." + m[2]
		in = append(in, open{indent, k})
		u.key(k, nil)
	}
}
