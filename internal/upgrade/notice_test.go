package upgrade_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// The daily check's record: due once a day (or never tried, or tried in
// the future), newer only for a newer release than a release's version.
func TestKnown(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		tried time.Time
		due   bool
	}{
		{time.Time{}, true},
		{now.Add(-time.Hour), false},
		{now.Add(-upgrade.CheckEvery), true},
		{now.Add(time.Hour), true},
	} {
		if got := (upgrade.Known{Tried: c.tried}).Due(now); got != c.due {
			t.Errorf("tried %v: due %v", c.tried, got)
		}
	}
	for _, c := range []struct {
		latest, newest, current string
		pre                     bool
		next                    string
	}{
		{"0.2.0", "", "0.1.0", false, "0.2.0"},
		{"0.2.0", "", "0.2.0", false, ""},
		{"0.2.0", "", "0.3.0", false, ""},
		{"", "", "0.1.0", false, ""},
		{"0.2.0", "", "", false, ""},
		{"0.2.0", "", "0.2.0-rc.1", false, "0.2.0"},
		{"0.1.0", "", "0.2.0-rc.1", false, ""},
		// An install that follows prereleases goes by the newest of all.
		{"0.1.0", "0.2.0-rc.2", "0.2.0-rc.1", true, "0.2.0-rc.2"},
		{"0.1.0", "0.2.0-rc.2", "0.1.0", true, "0.2.0-rc.2"},
		{"0.2.0", "0.2.0", "0.2.0-rc.2", true, "0.2.0"},
		{"0.2.0", "0.2.0-rc.2", "0.2.0-rc.2", true, ""},
		{"0.2.0", "", "0.1.0", true, ""},
		// One that doesn't never hears of a prerelease.
		{"0.1.0", "0.2.0-rc.2", "0.1.0", false, ""},
	} {
		k := upgrade.Known{Latest: c.latest, Newest: c.newest}
		if got := k.Next(c.current, c.pre); got != c.next {
			t.Errorf("%+v over %q (prereleases %v): %q", k, c.current, c.pre, got)
		}
	}
}

// For an install that follows prereleases, Refresh reads the releases
// feed: the newest of all, and the newest release, which a feed of
// prereleases alone leaves as it was.
func TestRefreshPrereleases(t *testing.T) {
	key := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	srv.Add("0.1.0", upgradetest.NewRelease(key, "0.1.0", nil), true)
	srv.Add("0.2.0-rc.1", upgradetest.NewRelease(key, "0.2.0-rc.1", nil), false)
	src := upgrade.NewSource(fetch.Net{}, srv.URL, nil, "")
	src.Client.Trust(srv.Roots())
	path := filepath.Join(t.TempDir(), "cache", "release.json")
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	if err := src.Refresh(t.Context(), path, now, true); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.1.0" || k.Newest != "0.2.0-rc.1" || !k.Checked.Equal(now) {
		t.Fatalf("recorded %+v", k)
	}

	only := upgradetest.NewServer(t)
	only.Add("0.3.0-rc.1", upgradetest.NewRelease(key, "0.3.0-rc.1", nil), false)
	src = upgrade.NewSource(fetch.Net{}, only.URL, nil, "")
	src.Client.Trust(only.Roots())
	if err := src.Refresh(t.Context(), path, now, true); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.1.0" || k.Newest != "0.3.0-rc.1" {
		t.Fatalf("prereleases alone: %+v", k)
	}
	if err := os.WriteFile(path, []byte(`{"newest":"v1; rm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k != (upgrade.Known{}) {
		t.Errorf("an invalid newest: %+v", k)
	}
}

// The daily check records a release only once it's published: the feed
// lists a tag as soon as it's pushed, while its release is still a
// draft, so a draft is no newest release, a prerelease's or a release's,
// and the check records the newest published one in its place.
func TestRefreshSkipsDrafts(t *testing.T) {
	key := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	srv.Add("0.1.0", upgradetest.NewRelease(key, "0.1.0", nil), true)
	srv.Add("0.2.0-rc.1", upgradetest.NewRelease(key, "0.2.0-rc.1", nil), false)
	srv.Draft("0.2.0")
	srv.Draft("0.3.0-rc.1")
	src := upgrade.NewSource(fetch.Net{}, srv.URL, nil, "")
	src.Client.Trust(srv.Roots())
	path := filepath.Join(t.TempDir(), "cache", "release.json")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if err := src.Refresh(t.Context(), path, now, true); err != nil {
		t.Fatal(err)
	}
	k := upgrade.ReadKnown(path)
	if k.Latest != "0.1.0" || k.Newest != "0.2.0-rc.1" {
		t.Fatalf("following prereleases, recorded %+v", k)
	}
	if got := k.Next("0.2.0-rc.1", true); got != "" {
		t.Errorf("0.2.0-rc.1 hears of %q", got)
	}
	if err := src.Refresh(t.Context(), path, now, false); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.1.0" || k.Next("0.1.0", false) != "" {
		t.Fatalf("not following prereleases, recorded %+v", k)
	}
}

// Refresh records the newest release and the try; offline it keeps what
// was known, records the try, and returns the error. A record devvm can't
// read is none.
func TestRefresh(t *testing.T) {
	srv := upgradetest.NewServer(t)
	srv.Add("0.2.0", upgradetest.NewRelease(upgradetest.NewSigners(), "0.2.0", nil), true)
	src := upgrade.NewSource(fetch.Net{}, srv.URL, nil, "")
	src.Client.Trust(srv.Roots())
	path := filepath.Join(t.TempDir(), "cache", "release.json")
	if k := upgrade.ReadKnown(path); k != (upgrade.Known{}) {
		t.Fatalf("no record: %+v", k)
	}
	first := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	if err := src.Refresh(t.Context(), path, first, false); err != nil {
		t.Fatal(err)
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.2.0" || !k.Checked.Equal(first) || !k.Tried.Equal(first) {
		t.Fatalf("recorded %+v", k)
	}
	offline := upgrade.NewSource(fetch.Net{}, "https://127.0.0.1:1", nil, "")
	next := first.Add(upgrade.CheckEvery)
	if err := offline.Refresh(t.Context(), path, next, false); err == nil {
		t.Fatal("offline: no error")
	}
	if err := offline.Refresh(t.Context(), path, next, true); err == nil {
		t.Fatal("offline, following prereleases: no error")
	}
	if k := upgrade.ReadKnown(path); k.Latest != "0.2.0" || !k.Checked.Equal(first) || !k.Tried.Equal(next) {
		t.Fatalf("offline: %+v", k)
	}
	for _, bad := range []string{"{", `{"latest":"v1; rm"}`, `{"latest":"0.3.0-rc.1"}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if k := upgrade.ReadKnown(path); k != (upgrade.Known{}) {
			t.Errorf("%s: %+v", bad, k)
		}
	}
}
