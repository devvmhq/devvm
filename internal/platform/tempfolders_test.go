package platform

import (
	"slices"
	"testing"
)

// The system's temporary folders start with the one given, $TMPDIR's, and
// hold /tmp and /var/tmp on every system.
func TestTempFolders(t *testing.T) {
	got := TempFolders("/given")
	if len(got) == 0 || got[0] != "/given" {
		t.Fatalf("TempFolders(/given) = %q, want /given first", got)
	}
	for _, want := range []string{"/tmp", "/var/tmp"} {
		if !slices.Contains(got, want) {
			t.Errorf("TempFolders = %q, want %s in it", got, want)
		}
	}
}
