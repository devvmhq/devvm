package lima

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// view is an instance as devvm reads it from limactl list --json: what
// the backend makes of it, its mounts, its additional disks (each its
// role, as its name has a random part, and whether Lima formats and
// mounts it), its ssh port, its networks, and the edits a start of each
// kind would make now (startSets), with the sandbox's home as ~.
type view struct {
	Instance backend.Instance
	Mounts   []viewMount
	Disks    []limaDisk
	SSHPort  int
	Networks int
	Starts   map[string][]string
}

type viewMount struct {
	Location           string
	Writable, AgentDir bool
}

// views returns every instance in l's Lima home as devvm reads it.
func views(t *testing.T, l *Lima) []view {
	t.Helper()
	ins, err := l.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	home := func(p string) string { return strings.Replace(p, l.Dirs.Home, "~", 1) }
	starts := map[string]backend.Confinement{
		"direct":   {Net: backend.NetDirect, Env: map[string]string{"LANG": "C.UTF-8"}},
		"proxy":    {Net: backend.NetProxy, ProxyPort: 3128, ProxyPassword: redact.NewSecret("pAss-0123_word")},
		"none":     {Net: backend.NetNone},
		"internet": {Net: backend.NetInternet},
	}
	var vs []view
	for _, in := range ins {
		v := view{Instance: in.backend(), SSHPort: in.Config.SSH.LocalPort, Networks: len(in.Config.Networks), Starts: map[string][]string{}}
		v.Instance.Project = home(v.Instance.Project)
		for i, d := range v.Instance.AgentDirs {
			v.Instance.AgentDirs[i] = home(d)
		}
		for _, m := range in.Config.Mounts {
			v.Mounts = append(v.Mounts, viewMount{Location: home(m.Location), Writable: m.writable(), AgentDir: m.agentDir()})
		}
		for _, d := range in.Config.AdditionalDisks {
			if m := slimDiskRE.FindStringSubmatch(d.Name); m != nil {
				d.Name = m[2]
			}
			v.Disks = append(v.Disks, d)
		}
		for name, c := range starts {
			v.Starts[name], _ = l.startSets(in.Config, c, 50022)
		}
		vs = append(vs, v)
	}
	return vs
}

// play runs the scenario on l, returning the instances as devvm reads
// them after each step, and limactl list --json's output after the step
// that leaves the most.
func play(t *testing.T, l *Lima, fx fixture) ([][]view, []byte) {
	t.Helper()
	var out [][]view
	var fullest []byte
	most := 0
	for _, s := range scenario(fx) {
		if err := s.do(t.Context(), l); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		vs := views(t, l)
		if len(vs) > most {
			most = len(vs)
			var err error
			if fullest, err = l.Runner.Output(l.limactl(t.Context(), "list", "--json")); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, vs)
	}
	return out, fullest
}

// goldenVar names the folder that TestLimactlStubContract writes real
// Lima's golden fixtures to, when it's set (e2e's --golden sets it
// to testdata/golden/<os>): limactl --version's output, and limactl list
// --json's with the scenario's stopped dummy instances, the sandbox's
// folders and this user's name replaced.
const goldenVar = "STUB_GOLDEN"

// writeGolden writes real Lima's fixtures for TestGoldenShapes.
func writeGolden(t *testing.T, l *Lima, dir string, list []byte) {
	t.Helper()
	version, err := l.Runner.Output(l.limactl(t.Context(), "--version"))
	if err != nil {
		t.Fatal(err)
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"limactl-version.txt": version, "limactl-list-stopped.json": list} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(anonymous(string(data), filepath.Dir(l.Dirs.Home), me.Username)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// anonymous is a fixture without this machine's own: home is /home/me,
// the user's name me, its full name, the timezone and a VM's environment
// made up. e2e's Golden does the same to what it captures.
func anonymous(s, home, name string) string {
	s = strings.ReplaceAll(s, home, "/home/me")
	s = regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).ReplaceAllString(s, "me")
	s = regexp.MustCompile(`"comment":"[^"]*"`).ReplaceAllString(s, `"comment":"me"`)
	s = regexp.MustCompile(`"timezone":"[^"]*"`).ReplaceAllString(s, `"timezone":"UTC"`)
	return regexp.MustCompile(`"env":\{[^{}]*\}`).ReplaceAllString(s, `"env":{"NAME":"value"}`)
}

// The limactl stub is a contract with real Lima: the scenario, run on
// dummy instances through real limactl and through the stub, leaves
// every instance the same as devvm reads it, step by step (its status,
// size, mounts, agent forwarding, ssh port and networks, and the edits
// each kind of start would make).
func TestLimactlStubContract(t *testing.T) {
	skiptest.NeedTool(t, "limactl")
	var onLima, stub [][]view
	t.Run("lima", func(t *testing.T) {
		l, fx := dummyLima(t, sandboxDirs(t), realRunner{t})
		var list []byte
		onLima, list = play(t, l, fx)
		if dir := os.Getenv(goldenVar); dir != "" {
			writeGolden(t, l, dir, list)
		}
	})
	t.Run("stub", func(t *testing.T) {
		stubtest.New(t)
		l, fx := dummyLima(t, sandboxDirs(t), stubtest.ExecRunner{})
		stub, _ = play(t, l, fx)
	})
	if t.Failed() {
		return
	}
	for i, s := range scenario(fixture{}) {
		r, st := flatten(t, onLima[i]), flatten(t, stub[i])
		if onlyR, onlyS := missing(r, st), missing(st, r); len(onlyR)+len(onlyS) > 0 {
			t.Errorf("after %s, only Lima has\n\t%s\nand only the stub\n\t%s",
				s.name, strings.Join(onlyR, "\n\t"), strings.Join(onlyS, "\n\t"))
		}
	}
}

// The stub's limactl disk is a contract with real Lima's, as slim VMs use
// it: an import copies the file, keeping its mode (0444 here) on macOS,
// and as a new file of the umask's on Linux, and fails
// on a name that's there; a delete skips a disk that isn't there, and
// without --force one an instance names, exiting 0; with --force it
// deletes that one too. Both run under each common umask, whatever the
// host's is. Not parallel: the umask is the process's.
func TestLimactlStubDiskContract(t *testing.T) {
	skiptest.NeedTool(t, "limactl")
	for _, umask := range []int{0o022, 0o002, 0o077} {
		t.Run(fmt.Sprintf("umask %03o", umask), func(t *testing.T) {
			old := syscall.Umask(umask)
			t.Cleanup(func() { syscall.Umask(old) })
			diskContract(t)
		})
	}
}

// diskContract is TestLimactlStubDiskContract's, under the umask it set.
func diskContract(t *testing.T) {
	t.Helper()
	var got [2][]string
	for i, side := range []string{"lima", "stub"} {
		t.Run(side, func(t *testing.T) {
			var l *Lima
			if side == "lima" {
				l, _ = dummyLima(t, sandboxDirs(t), realRunner{t})
			} else {
				stubtest.New(t)
				l, _ = dummyLima(t, sandboxDirs(t), stubtest.ExecRunner{})
			}
			ctx := t.Context()
			yaml, err := fs.ReadFile(l.Assets, originConfig)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.createFromUbuntu(ctx, dummyBase, yaml, backend.Size{CPUs: 2, MemoryGiB: 3}, "--set", `.additionalDisks = [{"name":"named","format":false,"mount":false}]`); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(l.Dirs.Home, "src.raw")
			if err := os.WriteFile(src, make([]byte, 1<<20), 0o444); err != nil { //nolint:gosec // read-only, as devvm keeps a slim base's files
				t.Fatal(err)
			}
			d := slimDisks{l}
			run := func(args ...string) string {
				err := l.Runner.Run(ctx, msg.M{}, l.limactl(ctx, args...))
				var kept []string
				for _, n := range []string{"named", "loose"} {
					if fi, err := os.Stat(d.file(n)); err == nil {
						kept = append(kept, n+" "+fi.Mode().Perm().String())
					}
				}
				return fmt.Sprintf("%s: %v %q", strings.Join(args[:2], " "), err == nil, kept)
			}
			got[i] = []string{
				run("disk", "import", "--tty=false", "named", src),
				run("disk", "import", "--tty=false", "loose", src),
				run("disk", "import", "--tty=false", "loose", src),
				run("disk", "delete", "--tty=false", "named", "loose", "gone"),
				run("disk", "delete", "--tty=false", "--force", "named"),
			}
		})
	}
	if !slices.Equal(got[0], got[1]) {
		t.Errorf("Lima:\n%s\nthe stub:\n%s", strings.Join(got[0], "\n"), strings.Join(got[1], "\n"))
	}
}

// The stub makes networks.yaml in Lima's home when real Lima does:
// limactl create, info and list don't, and network list does, leaving one
// that's there as it is.
func TestLimactlStubNetworksContract(t *testing.T) {
	skiptest.NeedTool(t, "limactl")
	for _, side := range []string{"lima", "stub"} {
		t.Run(side, func(t *testing.T) {
			var l *Lima
			if side == "lima" {
				l, _ = dummyLima(t, sandboxDirs(t), realRunner{t})
			} else {
				stubtest.New(t)
				l, _ = dummyLima(t, sandboxDirs(t), stubtest.ExecRunner{})
			}
			yaml, err := fs.ReadFile(l.Assets, originConfig)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.createFromUbuntu(t.Context(), dummyBase, yaml, backend.Size{CPUs: 2, MemoryGiB: 3}); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) {
				if _, err := l.Runner.Output(l.limactl(t.Context(), args...)); err != nil {
					t.Fatalf("limactl %q: %v", args, err)
				}
			}
			run("info")
			run("list", "--json")
			file := filepath.Join(l.Dirs.Lima, "_config", "networks.yaml")
			if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("before network list: %v", err)
			}
			run("network", "list")
			made, err := os.ReadFile(file) //nolint:gosec // the test's own Lima home
			if err != nil {
				t.Fatal(err)
			}
			mine := append([]byte("# mine\n"), made...)
			if err := os.WriteFile(file, mine, 0o600); err != nil {
				t.Fatal(err)
			}
			run("network", "list")
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, mine) { //nolint:gosec // the test's own Lima home
				t.Errorf("network list changed it: %v\n%s", err, got)
			}
		})
	}
}

// flatten returns v as JSON's leaves, one "path = value" each.
func flatten(t *testing.T, v any) []string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(data, &tree); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(path string, x any)
	walk = func(path string, x any) {
		switch x := x.(type) {
		case map[string]any:
			for k, e := range x {
				walk(path+"."+k, e)
			}
		case []any:
			for i, e := range x {
				walk(path+"["+strconv.Itoa(i)+"]", e)
			}
		default:
			b, _ := json.Marshal(x)
			out = append(out, path+" = "+string(b))
		}
	}
	walk("", tree)
	slices.Sort(out)
	return out
}

// missing returns the lines of a that b lacks.
func missing(a, b []string) []string {
	var out []string
	for _, l := range a {
		if !slices.Contains(b, l) {
			out = append(out, l)
		}
	}
	return out
}
