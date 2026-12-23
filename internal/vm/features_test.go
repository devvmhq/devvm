package vm

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/msg"
)

// The launch's setup puts each feature's drop-in that base has into
// ~/.bashrc.d while the feature is on, and takes it out while it's off,
// when the file there is devvm's: base's copy, or the copy devvm put
// there last, so a later base's new copy replaces an old one. A file the
// user made or changed, or a link, stays, and an image with none of
// base's drop-ins (made before features were turned on and off) keeps
// the home's as it is.
func TestFeatureDropins(t *testing.T) {
	const zoxide, fzf = "eval \"$(zoxide init bash)\"\n", "eval \"$(fzf --bash)\"\n"
	base := map[string]string{"cli-tools/zoxide.sh": zoxide, "fzf/fzf.sh": fzf}
	for _, c := range []struct {
		name  string
		on    string
		base  map[string]string // the image's drop-ins; nil for none
		home  map[string]string // ~/.bashrc.d and ~/.local/state/devvm/features before
		links map[string]string // links in ~/.bashrc.d before, to files of home's
		want  map[string]string // ~/.bashrc.d after, "" for gone
		kept  map[string]string // the kept copies after, "" for gone
	}{
		{
			name: "on: put in, and kept", on: "cli-tools fzf omb", base: base,
			want: map[string]string{"zoxide.sh": zoxide, "fzf.sh": fzf},
			kept: map[string]string{"zoxide.sh": zoxide, "fzf.sh": fzf},
		},
		{
			name: "off: base's copy goes, a 0.2.1 home's among them", on: "omb", base: base,
			home: map[string]string{".bashrc.d/zoxide.sh": zoxide, ".bashrc.d/fzf.sh": fzf},
			want: map[string]string{"zoxide.sh": "", "fzf.sh": ""},
		},
		{
			name: "a name that only starts like a feature's", on: "fz cli", base: base,
			want: map[string]string{"zoxide.sh": "", "fzf.sh": ""},
		},
		{
			name: "off: one the user changed stays", on: "", base: base,
			home: map[string]string{".bashrc.d/fzf.sh": fzf + "# mine\n"},
			want: map[string]string{"fzf.sh": fzf + "# mine\n"},
		},
		{
			name: "on: the user's own of that name stays, not kept", on: "fzf", base: base,
			home: map[string]string{".bashrc.d/fzf.sh": "# mine\n"},
			want: map[string]string{"fzf.sh": "# mine\n"}, kept: map[string]string{"fzf.sh": ""},
		},
		{
			name: "a newer base: devvm's older copy is replaced while on", on: "fzf", base: base,
			home: map[string]string{".bashrc.d/fzf.sh": "# old\n", ".local/state/devvm/features/fzf.sh": "# old\n"},
			want: map[string]string{"fzf.sh": fzf}, kept: map[string]string{"fzf.sh": fzf},
		},
		{
			name: "a newer base: devvm's older copy goes while off", on: "", base: base,
			home: map[string]string{".bashrc.d/fzf.sh": "# old\n", ".local/state/devvm/features/fzf.sh": "# old\n"},
			want: map[string]string{"fzf.sh": ""}, kept: map[string]string{"fzf.sh": ""},
		},
		{
			name: "a drop-in base no longer has goes when it's devvm's", on: "cli-tools fzf old", base: base,
			home: map[string]string{
				".bashrc.d/old.sh": "# old\n", ".local/state/devvm/features/old.sh": "# old\n",
				".bashrc.d/gone.sh": "# changed\n", ".local/state/devvm/features/gone.sh": "# gone\n",
			},
			want: map[string]string{"old.sh": "", "gone.sh": "# changed\n"}, kept: map[string]string{"old.sh": "", "gone.sh": ""},
		},
		{
			name: "off: a link to an identical file stays", on: "", base: base,
			home: map[string]string{"mine/fzf.sh": fzf}, links: map[string]string{"fzf.sh": "mine/fzf.sh"},
			want: map[string]string{"fzf.sh": fzf},
		},
		{
			name: "on: a link stays", on: "fzf", base: base,
			home: map[string]string{"mine/fzf.sh": "# mine\n"}, links: map[string]string{"fzf.sh": "mine/fzf.sh"},
			want: map[string]string{"fzf.sh": "# mine\n"},
		},
		{
			name: "an image without drop-ins keeps the home's", on: "", base: nil,
			home: map[string]string{".bashrc.d/zoxide.sh": zoxide, ".bashrc.d/fzf.sh": fzf},
			want: map[string]string{"zoxide.sh": zoxide, "fzf.sh": fzf},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, from := t.TempDir(), filepath.Join(t.TempDir(), "features")
			if err := os.MkdirAll(from, 0o750); err != nil {
				t.Fatal(err)
			}
			write(t, from, c.base)
			write(t, home, c.home)
			for name, target := range c.links {
				if err := os.MkdirAll(filepath.Join(home, ".bashrc.d"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(home, target), filepath.Join(home, ".bashrc.d", name)); err != nil {
					t.Fatal(err)
				}
			}
			runDropins(t, home, c.on, from)
			for name, want := range c.want {
				if got := readOrGone(t, filepath.Join(home, ".bashrc.d", name)); got != want {
					t.Errorf("~/.bashrc.d/%s: %q, want %q", name, got, want)
				}
			}
			for name, want := range c.kept {
				if got := readOrGone(t, filepath.Join(home, ".local/state/devvm/features", name)); got != want {
					t.Errorf("the kept %s: %q, want %q", name, got, want)
				}
			}
		})
	}
}

// Every launch sends the setup the features on in VMs, as one line of
// their names in the order chosen (/etc/devvm/features): the saved
// choice, none when none are chosen, and every feature of devvm's until
// they're chosen, whichever base the VM has.
func TestStageFeatures(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ settings, want string }{
		{"", strings.Join((&build.Env{Assets: assets.FS}).Features(), " ") + "\n"},
		{`{"features": ["omb", "fzf"]}`, "omb fzf\n"},
		{`{"features": []}`, "\n"},
	} {
		e, f, _ := upEnv(t, allNative())
		if c.settings != "" {
			write(t, filepath.Dir(e.Dirs.Settings()), map[string]string{filepath.Base(e.Dirs.Settings()): c.settings})
		}
		f.LifelineFile = filepath.Join(e.Dirs.Lima, "vm", "ha.pid")
		f.ExecFunc = noDirect
		if err := (Launch{e}).Up(t.Context(), Options{Network: "open"}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if got := staged(t, f)["features"]; got != c.want {
			t.Errorf("settings %q: staged features %q, want %q", c.settings, got, c.want)
		}
	}
}

// runDropins runs sync.sh's feature_dropins in home with the features on
// and base's drop-ins in from.
func runDropins(t *testing.T, home, on, from string) {
	t.Helper()
	fn := "dropin_ours() {\n" + between(t, "guest/sync.sh", "dropin_ours() {", "}") + "\n}\n" +
		"feature_dropins() {\n" + between(t, "guest/sync.sh", "feature_dropins() {", "}") + "\n}\n"
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail\n"+fn+`feature_dropins "$1" "$2"`, "bash", on, from) //nolint:gosec // sync.sh's own function, on the test's files
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// readOrGone is path's content, or "" when there's nothing there.
func readOrGone(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // the test's own files
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Clone(string(b))
}
