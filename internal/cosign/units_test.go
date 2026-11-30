package cosign

import (
	"os"
	"strings"
	"testing"
)

// The podman service starts with nothing of the last run's: the user's
// podman files in /dev/shm, which no folder it empties holds and which
// outlive it, its lock's among them, go first, before podman reads them.
func TestPodmanUnitStartsClean(t *testing.T) {
	data, err := os.ReadFile("../../packaging/cosign/devvm-cosign-podman.service")
	if err != nil {
		t.Fatal(err)
	}
	var pre []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if cmd, ok := strings.CutPrefix(line, "ExecStartPre="); ok {
			pre = append(pre, cmd)
		}
	}
	want := "/usr/bin/find /dev/shm -maxdepth 1 -user devvm-cosign -name libpod* -delete"
	if len(pre) == 0 || pre[0] != want {
		t.Errorf("the podman unit's first ExecStartPre is %q, want %q", pre, want)
	}
}
