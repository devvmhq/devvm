package backend

import (
	"maps"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/shell"
)

// Exports are a build's own variables, which its scripts read where they
// download (assets/layers/devvm-fetch), and their one owner: internal/build
// fills them from the settings for every build, and each build path puts
// them before every step (Env) and has sudo keep them (On, Off). None is a
// step's argument, so none is in a key, and no image keeps any of them.
type Exports struct {
	// Mirrors is config.toml's [mirrors], each host by the mirror that
	// stands for it, as DEVVM_MIRRORS gives it: a host=address line each.
	Mirrors map[string]string
	// UbuntuMirror is config.toml's ubuntu-mirror, DEVVM_UBUNTU_MIRROR; ""
	// for none, which leaves it unset.
	UbuntuMirror string
	// UbuntuHosts is whether the build may reach Ubuntu's own hosts,
	// DEVVM_UBUNTU_HOSTS, yes or no. It's always set: every build's is
	// true (build's exportsOf), and false, the zero value, is no, so a
	// build whose exports were left unfilled lists none of Ubuntu's hosts
	// rather than all of them.
	UbuntuHosts bool
}

// sudoersExports is the file of sudo's settings that On writes, which the
// seal of a slim base's root refuses (assets/slim/build.sh).
const sudoersExports = "/etc/sudoers.d/devvm-build-exports"

// Env is the commands that export e's variables, for the start of a step's
// first line: each value quoted on one line (shell.QuoteLine), so a table of
// several entries is one word, ending in "; " and no newline, so every line
// of the script keeps its number, as the CAs' variables do (Trust's Env).
func (e Exports) Env() []byte {
	var b strings.Builder
	b.WriteString("export DEVVM_UBUNTU_HOSTS=" + map[bool]string{true: "yes", false: "no"}[e.UbuntuHosts])
	b.WriteString(" DEVVM_MIRRORS=" + shell.QuoteLine(e.lines()))
	if e.UbuntuMirror != "" {
		b.WriteString(" DEVVM_UBUNTU_MIRROR=" + shell.QuoteLine(e.UbuntuMirror))
	}
	b.WriteString("; ")
	return []byte(b.String())
}

// lines is Mirrors as DEVVM_MIRRORS holds it: host=address, a line each,
// by host.
func (e Exports) lines() string {
	var b strings.Builder
	for _, host := range slices.Sorted(maps.Keys(e.Mirrors)) {
		b.WriteString(host + "=" + e.Mirrors[host] + "\n")
	}
	return b.String()
}

// On is a root script that has sudo keep e's variables (sudoers(5)'s
// env_keep), as a step that runs devvm-fetch with sudo needs them: written
// whole, mode 440, in a folder it makes when there's none, as in
// devvm-basebuild's container, with sudo's own mode.
func (e Exports) On() Script {
	return Script{Name: "sudo-exports", Data: []byte("mkdir -p -m 750 /etc/sudoers.d && " +
		"printf '%s\\n' 'Defaults env_keep += \"DEVVM_MIRRORS DEVVM_UBUNTU_MIRROR DEVVM_UBUNTU_HOSTS\"' > " + sudoersExports + ".tmp && " +
		"chmod 440 " + sudoersExports + ".tmp && mv -f " + sudoersExports + ".tmp " + sudoersExports + "\n")}
}

// Off takes On's file out again, and its folder when On made it and nothing
// else is there, as in a root that has no sudo yet.
func (e Exports) Off() Script {
	return Script{Name: "sudo-exports", Data: []byte("rm -f " + sudoersExports + " " + sudoersExports + ".tmp && { rmdir /etc/sudoers.d 2>/dev/null || :; }\n")}
}
