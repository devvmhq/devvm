package project

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

// On macOS, a folder named on the data volume stops looking for parents
// at the home folder by that name too, as /Users names it.
func TestParentsFirmlinks(t *testing.T) {
	d, err := paths.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(d.Home)
	if err != nil {
		t.Fatal(err)
	}
	data := "/System/Volumes/Data" + home
	if got, want := Parents(filepath.Join(data, "app", "src"), home), []string{filepath.Join(data, "app")}; !slices.Equal(got, want) {
		t.Errorf("Parents(%s) = %q, want %q", filepath.Join(data, "app", "src"), got, want)
	}
	if got := Parents(data, home); got != nil {
		t.Errorf("Parents(%s) = %q, want none", data, got)
	}
}
