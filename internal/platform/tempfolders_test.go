package platform

import (
	"slices"
	"testing"
)

// The shared temporary folders start with the two given, $TMPDIR's and
// $XDG_RUNTIME_DIR's, and hold /tmp and /var/tmp on every system.
func TestTempFolders(t *testing.T) {
	got := TempFolders("/given", "/run/given")
	if len(got) < 2 || got[0] != "/given" || got[1] != "/run/given" {
		t.Fatalf("TempFolders(/given, /run/given) = %q, want both first", got)
	}
	for _, want := range []string{"/tmp", "/var/tmp"} {
		if !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want %s in it", got, want)
		}
	}
}
