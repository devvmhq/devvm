package hostgit

import (
	"os"
	"testing"

	"github.com/devvmhq/devvm/internal/leaktest"
)

// TestMain fails the tests if a goroutine of theirs outlives them.
func TestMain(m *testing.M) { leaktest.Main(m) }

// unsetenv unsets k until the test ends, where git tells an unset
// variable from one set to nothing, as for GIT_CONFIG_GLOBAL.
func unsetenv(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "")
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}
