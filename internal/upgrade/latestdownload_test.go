package upgrade_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// The fake release server's releases/latest/download/NAME goes to the newest release's file, as
// GitHub's does, not to a newer prerelease's, and to nothing without a
// release.
func TestLatestDownload(t *testing.T) {
	s := upgradetest.NewServer(t)
	get := func() (int, string, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/releases/latest/download/install.sh", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Request.URL.Path, string(b)
	}
	s.Add("9.9.2-rc.1", upgradetest.Release{"install.sh": []byte("rc")}, false)
	if code, _, _ := get(); code != http.StatusNotFound {
		t.Errorf("with no newest release: %d, want 404", code)
	}
	s.Add("9.9.1", upgradetest.Release{"install.sh": []byte("newest")}, true)
	if code, path, body := get(); code != http.StatusOK || path != "/releases/download/v9.9.1/install.sh" || body != "newest" {
		t.Errorf("%d %s %q, want the newest release's file", code, path, body)
	}
}
