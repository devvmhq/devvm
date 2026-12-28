package upgrade

import (
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/stubtest"
)

// The install script downloads from devvm's repository unless it's told
// otherwise, and the README's command and the script's own usage get the
// script there: every other test of it gives it a server of its own.
func TestInstallCommand(t *testing.T) {
	command := "curl -fsSL " + Repo + "/releases/latest/download/install.sh | bash"
	for file, want := range map[string][]string{
		"install.sh": {"repo_url=${DEVVM_REPO_URL:-" + Repo + "}", "#   " + command},
		"README.md":  {command},
	} {
		lines := strings.Split(stubtest.RepoFile(t, file), "\n")
		for _, l := range want {
			if !slices.Contains(lines, l) {
				t.Errorf("%s has no line %q", file, l)
			}
		}
	}
}
