package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
)

// One run makes each service once, however many commands and services
// ask for it, and the services share it: the VM environment's registry
// and tools are the run's, and so are the builder's.
func TestAppMakesEachServiceOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DEVVM_LIMA_HOME", t.TempDir())
	u, _, _ := testUI()
	a := newApp(u)
	for range 3 {
		if _, err := a.builder(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.vmEnv(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.registry(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.tools(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.secrets(); err != nil {
			t.Fatal(err)
		}
		if _, err := a.dirs(); err != nil {
			t.Fatal(err)
		}
		a.host()
	}
	for name, n := range map[string]int{
		"dirs": a.folders.n, "overrides": a.overrides.n, "secrets": a.store.n, "registry": a.reg.n,
		"tools": a.tl.n, "vm env": a.vm.n, "builder": a.b.n,
	} {
		if n != 1 {
			t.Errorf("%s made %d times, want once", name, n)
		}
	}
	env, _ := a.vmEnv()
	reg, _ := a.registry()
	tl, _ := a.tools()
	b, _ := a.builder()
	if env.Registry != reg || env.Tools != tl || b.Tools != tl {
		t.Error("a service isn't the run's")
	}
}

// The run log names a mirror no download used once, though both a shell's
// start and the run's end ask for it, as when that shell can't start.
func TestNoteMirrorsOnce(t *testing.T) {
	data := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	n, err := fetch.NewNet(map[string]string{"githib.com": "https://mirror.example"}, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.Get(t.Context(), fetch.NewClient(n, time.Minute, fetch.HTTPSOnly), "https://127.0.0.1:1/x", 1); err == nil {
		t.Fatal("a closed port answered")
	}
	u, _, _ := testUI()
	a := newApp(u)
	if _, err := a.netv.get(func() (fetch.Net, error) { return n, nil }); err != nil {
		t.Fatal(err)
	}
	a.noteMirrors()
	a.noteMirrors()
	logs, _ := filepath.Glob(filepath.Join(data, "devvm", "logs", "runs", "*.log"))
	if len(logs) != 1 {
		t.Fatalf("run logs: %q", logs)
	}
	b, err := os.ReadFile(logs[0])
	if err != nil || strings.Count(string(b), "no download used the mirror for githib.com\n") != 1 {
		t.Errorf("the run log: %q, %v", b, err)
	}
}

// A service that fails to be made fails for the rest of the run, without
// being made again.
func TestAppKeepsAFailure(t *testing.T) {
	var m made[int]
	calls := 0
	fail := errors.New("no")
	for range 2 {
		if _, err := m.get(func() (int, error) { calls++; return 0, fail }); !errors.Is(err, fail) {
			t.Errorf("err = %v", err)
		}
	}
	if calls != 1 || m.n != 1 {
		t.Errorf("made %d times", calls)
	}
}
