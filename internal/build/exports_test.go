package build

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/paths"
)

// Every build gets its own variables from the settings: [mirrors],
// ubuntu-mirror, and Ubuntu's own hosts allowed; a table that can't be
// read fails the build before anything is made, as it would download
// through it.
func TestBuildExports(t *testing.T) {
	st := newSlimTest(t)
	table := map[string]string{"github.com": "https://mirror.example/github", "archive.ubuntu.com": "http://mirror.example/ubuntu"}
	n, err := fetch.NewNet(table, strings.ToLower)
	if err != nil {
		t.Fatal(err)
	}
	st.b.Net = n
	write(t, st.b.Dirs.ConfigFile(), "ubuntu-mirror = \"https://ubuntu.example/ubuntu\"\n")
	if err := st.build(t); err != nil {
		t.Fatal(err)
	}
	got := lastSpec(t, st.f).Exports
	if !maps.Equal(got.Mirrors, table) || got.UbuntuMirror != "https://ubuntu.example/ubuntu" || !got.UbuntuHosts {
		t.Errorf("the build's variables: %+v", got)
	}
	broken := errors.New("broken")
	st.b.Net = fetch.BrokenNet(broken)
	if _, err := exportsOf(st.b); !errors.Is(err, broken) {
		t.Errorf("a table that can't be read: %v", err)
	}
}

// devvm-basebuild's builds, whose Env has the zero Net and no config,
// reach Ubuntu's hosts and no mirror, as what's published comes from
// upstream.
func TestBaseBuildExports(t *testing.T) {
	got, err := exportsOf(&Env{Dirs: paths.Dirs{Data: t.TempDir(), Config: t.TempDir()}, NoShares: true})
	if err != nil || got.Mirrors != nil || got.UbuntuMirror != "" || !got.UbuntuHosts {
		t.Errorf("%+v, %v", got, err)
	}
	if want := (backend.Exports{UbuntuHosts: true}); string(got.Env()) != string(want.Env()) {
		t.Errorf("its variables: %s", got.Env())
	}
}
