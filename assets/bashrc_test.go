package assets

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// base.sh's ~/.bashrc reads oh-my-bash's settings (~/.bashrc.omb) while
// the omb feature is on in the VM, as /etc/devvm/features says, and the
// system's own (~/.bashrc.system) otherwise, then the drop-ins in
// ~/.bashrc.d, in an interactive shell only, and whatever was appended
// to it either way. Until a launch has written the file, omb is on, and a
// name that only starts or ends like omb's is another feature.
func TestBashrcPicksSettings(t *testing.T) {
	rc := heredoc(t, "  cat > ~/.bashrc <<'RC'", "RC")
	for _, c := range []struct {
		name     string
		features *string // nil: no file
		omb      bool    // ~/.bashrc.omb there
		want     string
	}{
		{"no file yet", nil, true, "omb drop appended"},
		{"omb on", ptr("cli-tools fzf omb\n"), true, "omb drop appended"},
		{"omb alone, no newline", ptr("omb"), true, "omb drop appended"},
		{"omb off", ptr("cli-tools fzf\n"), true, "system drop appended"},
		{"none on", ptr("\n"), true, "system drop appended"},
		{"an empty file", ptr(""), true, "system drop appended"},
		{"names like omb's", ptr("om omb2 xomb\n"), true, "system drop appended"},
		{"a line with glob characters", ptr("* [omb] ?mb\n"), true, "system drop appended"},
		{"omb on but not installed", ptr("omb\n"), false, "system drop appended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, features := bashrcHome(t, rc, c.omb)
			if c.features != nil {
				must(t, os.WriteFile(features, []byte(*c.features), 0o600))
			}
			if got := bashrcRun(t, home, "-i", `echo "$WHICH $DROP $APPENDED"`); got != c.want {
				t.Errorf("an interactive shell: %q, want %q", got, c.want)
			}
		})
	}
	// A shell that isn't interactive, as ssh runs a command, reads the
	// settings, which return at once on their own, but no drop-in, and
	// nothing after ~/.bashrc's own return, as Ubuntu's ~/.bashrc does.
	home, _ := bashrcHome(t, rc, true)
	if got := bashrcRun(t, home, "", `. ~/.bashrc; echo "$WHICH $DROP $APPENDED"`); got != "omb" {
		t.Errorf("a shell that isn't interactive: %q, want %q", got, "omb")
	}
	// It runs under set -u, which a user's own settings may turn on.
	if got := bashrcRun(t, home, "", `set -u; . ~/.bashrc; echo "$WHICH"`); got != "omb" {
		t.Errorf("under set -u: %q", got)
	}
	// With omb off and the system's settings, Ubuntu's, there: no drop-in,
	// as Ubuntu's ~/.bashrc returned before them.
	home, features := bashrcHome(t, rc, true)
	must(t, os.WriteFile(features, []byte("fzf\n"), 0o600))
	if got := bashrcRun(t, home, "", `. ~/.bashrc; echo "$WHICH $DROP $APPENDED"`); got != "system" {
		t.Errorf("not interactive, the system's settings: %q, want %q", got, "system")
	}
	// With no settings of the system's own, as on Alpine, whose ~/.bashrc
	// was only the loader: the drop-ins too, as before.
	must(t, os.WriteFile(filepath.Join(home, ".bashrc.system"), nil, 0o600))
	if got := bashrcRun(t, home, "", `. ~/.bashrc; echo "$WHICH $DROP $APPENDED"`); got != "drop appended" {
		t.Errorf("not interactive, no settings of the system's own: %q, want %q", got, "drop appended")
	}
}

// bashrcHome is a home folder for base.sh's ~/.bashrc, rc, with a line
// appended to it, a drop-in, the system's settings and, with omb,
// oh-my-bash's, each saying which it is, and where rc reads the features
// on in the VM, a file of the test's own in place of /etc/devvm/features.
func bashrcHome(t *testing.T, rc string, omb bool) (home, features string) {
	t.Helper()
	home = t.TempDir()
	features = filepath.Join(t.TempDir(), "features")
	rc = strings.ReplaceAll(rc, "/etc/devvm/features", features)
	must(t, os.MkdirAll(filepath.Join(home, ".bashrc.d"), 0o750))
	files := map[string]string{
		".bashrc":        rc + "\nexport APPENDED=appended\n",
		".bashrc.system": "export WHICH=system\ncase $- in *i*) ;; *) return ;; esac\n",
		".bashrc.d/a.sh": "export DROP=drop\n",
	}
	if omb {
		files[".bashrc.omb"] = "export WHICH=omb\ncase $- in *i*) ;; *) return ;; esac\n"
	}
	for name, body := range files {
		must(t, os.WriteFile(filepath.Join(home, name), []byte(body), 0o600))
	}
	return home, features
}

// bashrcRun is what bash, with home as its HOME and flags ("-i" or ""),
// prints for script, trimmed: an interactive shell reads ~/.bashrc itself.
func bashrcRun(t *testing.T, home, flags, script string) string {
	t.Helper()
	args := []string{"--norc", "-c", script}
	if flags == "-i" {
		args = []string{"--rcfile", filepath.Join(home, ".bashrc"), "-i", "-c", script}
	}
	cmd := exec.CommandContext(t.Context(), "bash", args...) //nolint:gosec // base.sh's own ~/.bashrc, on the test's files
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TERM=dumb"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func ptr(s string) *string { return &s }
