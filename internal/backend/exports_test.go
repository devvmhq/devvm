package backend

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// A build's own variables reach its script whole, a table of several
// entries included, on the script's first line, so each of its lines
// keeps its number; DEVVM_UBUNTU_HOSTS is always set, and unfilled
// variables say no; ubuntu-mirror is set only when there's one.
func TestExportsEnv(t *testing.T) {
	bash := skiptest.NeedTool(t, "bash")
	for name, c := range map[string]struct {
		e    Exports
		want string
	}{
		"a table": {
			Exports{Mirrors: map[string]string{"github.com": "https://mirror.example/gh", "archive.ubuntu.com": "http://mirror.example/it's"}, UbuntuMirror: "http://ubuntu.example/u", UbuntuHosts: true},
			"yes|archive.ubuntu.com=http://mirror.example/it's\ngithub.com=https://mirror.example/gh\n|http://ubuntu.example/u|unset|2\n",
		},
		"none":       {Exports{UbuntuHosts: true}, "yes||unset|unset|2\n"},
		"unfilled":   {Exports{}, "no||unset|unset|2\n"},
		"Ubuntu off": {Exports{UbuntuMirror: "http://ubuntu.example/u"}, "no||http://ubuntu.example/u|unset|2\n"},
	} {
		script := string(c.e.Env()) + "x=1\n" +
			`printf '%s|%s|%s|%s|%s\n' "$DEVVM_UBUNTU_HOSTS" "$DEVVM_MIRRORS" "${DEVVM_UBUNTU_MIRROR-unset}" "${DEVVM_OTHER-unset}" "$LINENO"` + "\n"
		if !strings.Contains(strings.SplitN(script, "\n", 2)[0], "x=1") {
			t.Fatalf("%s: the variables have a line of their own", name)
		}
		cmd := exec.CommandContext(t.Context(), bash, "-s") //nolint:gosec // G204: this machine's bash
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.Output()
		if err != nil || string(out) != c.want {
			t.Errorf("%s: %q, %v, want %q", name, out, err, c.want)
		}
		// The variables reach a child, as devvm-fetch is one.
		cmd = exec.CommandContext(t.Context(), bash, "-s") //nolint:gosec // G204: this machine's bash
		cmd.Stdin = strings.NewReader(string(c.e.Env()) + `bash -c 'printf %s "$DEVVM_UBUNTU_HOSTS"'` + "\n")
		if out, err := cmd.Output(); err != nil || (string(out) == "yes") != c.e.UbuntuHosts {
			t.Errorf("%s: a child got %q, %v", name, out, err)
		}
	}
}

// sudo keeps the build's own variables for a step that runs as the
// build's user and calls sudo: a file of sudoers' that names all three,
// written whole with its mode, in a folder made with sudo's own mode where
// there's none, as in a container; and taken out again with that folder
// when nothing else is in it.
func TestExportsSudo(t *testing.T) {
	var e Exports
	on, off := string(e.On().Data), string(e.Off().Data)
	for _, want := range []string{
		"mkdir -p -m 750 /etc/sudoers.d &&", `Defaults env_keep += "DEVVM_MIRRORS DEVVM_UBUNTU_MIRROR DEVVM_UBUNTU_HOSTS"`,
		"> " + sudoersExports + ".tmp", "chmod 440 " + sudoersExports + ".tmp", "mv -f " + sudoersExports + ".tmp " + sudoersExports,
	} {
		if !strings.Contains(on, want) {
			t.Errorf("On has no %q:\n%s", want, on)
		}
	}
	for _, want := range []string{"rm -f " + sudoersExports + " " + sudoersExports + ".tmp", "rmdir /etc/sudoers.d 2>/dev/null"} {
		if !strings.Contains(off, want) {
			t.Errorf("Off has no %q:\n%s", want, off)
		}
	}
	if e.On().Name != "sudo-exports" || e.Off().Name != "sudo-exports" {
		t.Errorf("named %q and %q", e.On().Name, e.Off().Name)
	}
}
