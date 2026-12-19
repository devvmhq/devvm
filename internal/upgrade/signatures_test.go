package upgrade_test

import (
	"testing"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// sigName is role's signature of SHA256SUMS.
func sigName(r minisign.Role) string { return minisign.SigName(upgradetest.Sums, r) }

// A release's SHA256SUMS checks out when two of the three release keys
// signed it, each with its own role's key and the trusted comment
// devvm-release <version>, or, while releases bridge from the old release
// key, when that key signed it with devvm <version>, as 0.1 and 0.2's
// releases are. Anything less, or anything signed for another release or
// with the other form's comment, is refused.
func TestFetchSignatures(t *testing.T) {
	s := upgradetest.NewSigners()
	other := upgradetest.NewSigners()
	release := func() upgradetest.Release { return upgradetest.NewRelease(s, "0.2.0", nil) }
	// only keeps the signatures of r that names lists, and drops the rest.
	only := func(r upgradetest.Release, names ...string) upgradetest.Release {
		for _, n := range append([]string{upgradetest.LegacySig}, sigName(minisign.CI), sigName(minisign.Cosign), sigName(minisign.Recovery)) {
			keep := false
			for _, k := range names {
				keep = keep || k == n
			}
			if !keep {
				delete(r, n)
			}
		}
		return r
	}
	sums := func(r upgradetest.Release) []byte { return r[upgradetest.Sums] }
	for _, tc := range []struct {
		name    string
		release func() upgradetest.Release
		noOld   bool // this devvm has no old release key
		want    string
	}{
		{"a release as it bridges", release, false, ""},
		{"CI's and the co-signer's alone", func() upgradetest.Release { return release().KeysOnly() }, false, ""},
		{"CI's and the recovery key's", func() upgradetest.Release {
			r := release().KeysOnly()
			delete(r, sigName(minisign.Cosign))
			r[sigName(minisign.Recovery)] = s.Keys[minisign.Recovery].Sign(sums(r), "devvm-release 0.2.0")
			return r
		}, false, ""},
		{"the co-signer's and the recovery key's", func() upgradetest.Release {
			r := release().KeysOnly()
			delete(r, sigName(minisign.CI))
			r[sigName(minisign.Recovery)] = s.Keys[minisign.Recovery].Sign(sums(r), "devvm-release 0.2.0")
			return r
		}, false, ""},
		{"a 0.1 or 0.2 release: the old key's alone", func() upgradetest.Release { return release().LegacyOnly() }, false, ""},
		{"the release keys' by other keys, the old key's good", func() upgradetest.Release {
			r := release()
			for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
				r[sigName(role)] = other.Keys[role].Sign(sums(r), "devvm-release 0.2.0")
			}
			return r
		}, false, ""},
		{"the old key's by another key, the release keys' good", func() upgradetest.Release {
			r := release()
			r[upgradetest.LegacySig] = other.Legacy.Sign(sums(r), "devvm 0.2.0")
			return r
		}, false, ""},
		{"one release key's alone", func() upgradetest.Release { return only(release(), sigName(minisign.CI)) }, false, "upgrade_bad_signature"},
		{"one release key's twice", func() upgradetest.Release {
			r := release().KeysOnly()
			r[sigName(minisign.Cosign)] = r[sigName(minisign.CI)]
			return r
		}, false, "upgrade_bad_signature"},
		{"the old key's signature as a release key's", func() upgradetest.Release {
			r := release().KeysOnly()
			r[sigName(minisign.Recovery)] = s.Legacy.Sign(sums(r), "devvm-release 0.2.0")
			delete(r, sigName(minisign.Cosign))
			return r
		}, false, "upgrade_bad_signature"},
		{"every signature for another release", func() upgradetest.Release { return s.Sign(release(), "0.3.0") }, false, "upgrade_bad_signature"},
		{"the release keys' with the old key's comment", func() upgradetest.Release {
			r := release().KeysOnly()
			for _, role := range []minisign.Role{minisign.CI, minisign.Cosign} {
				r[sigName(role)] = s.Keys[role].Sign(sums(r), "devvm 0.2.0")
			}
			return r
		}, false, "upgrade_bad_signature"},
		{"the old key's with the release keys' comment", func() upgradetest.Release {
			r := release().LegacyOnly()
			r[upgradetest.LegacySig] = s.Legacy.Sign(sums(r), "devvm-release 0.2.0")
			return r
		}, false, "upgrade_bad_signature"},
		{"SHA256SUMS changed after signing", func() upgradetest.Release {
			r := release()
			r[upgradetest.Sums] = append(r[upgradetest.Sums], "x\n"...)
			return r
		}, false, "upgrade_bad_signature"},
		{"no signatures", func() upgradetest.Release { return only(release()) }, false, "upgrade_download_failed"},
		{"the old key's alone, which this devvm has no key for", func() upgradetest.Release { return release().LegacyOnly() }, true, "upgrade_download_failed"},
		{"the release keys' alone, without the old key", func() upgradetest.Release { return release().KeysOnly() }, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := upgradetest.NewServer(t)
			srv.Add("0.2.0", tc.release(), true)
			old := s.Legacy.Public()
			if tc.noOld {
				old = ""
			}
			src := upgrade.NewSource(fetch.Net{}, srv.URL, s.Public(), old)
			src.Client.Trust(srv.Roots())
			_, err := src.Fetch(t.Context(), "0.2.0", t.TempDir())
			if got := msg.IDOf(err); got != tc.want || (tc.want == "" && err != nil) {
				t.Errorf("Fetch = %v (%s), want %q", err, got, tc.want)
			}
		})
	}
}

// A devvm built without the release keys, as one from before they were
// made is, checks the old release key's signature alone: a release as it
// bridges passes on that signature, and one whose old key's signature is
// missing, another key's or another release's is refused, however many of
// the release keys signed it.
func TestFetchWithoutReleaseKeys(t *testing.T) {
	s := upgradetest.NewSigners()
	other := upgradetest.NewSigners()
	release := func() upgradetest.Release { return upgradetest.NewRelease(s, "0.2.0", nil) }
	for _, tc := range []struct {
		name    string
		release func() upgradetest.Release
		want    string
	}{
		{"a release as it bridges", release, ""},
		{"a 0.1 or 0.2 release: the old key's alone", func() upgradetest.Release { return release().LegacyOnly() }, ""},
		{"the release keys' alone", func() upgradetest.Release { return release().KeysOnly() }, "upgrade_download_failed"},
		{"the release keys' with another old key's", func() upgradetest.Release {
			r := release()
			r[upgradetest.LegacySig] = other.Legacy.Sign(r[upgradetest.Sums], "devvm 0.2.0")
			return r
		}, "upgrade_bad_signature"},
		{"the release keys' with the old key's for another release", func() upgradetest.Release {
			r := release()
			r[upgradetest.LegacySig] = s.Legacy.Sign(r[upgradetest.Sums], "devvm 0.3.0")
			return r
		}, "upgrade_bad_signature"},
		{"the release keys' with the old key's in the release keys' form", func() upgradetest.Release {
			r := release()
			r[upgradetest.LegacySig] = s.Legacy.Sign(r[upgradetest.Sums], "devvm-release 0.2.0")
			return r
		}, "upgrade_bad_signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := upgradetest.NewServer(t)
			srv.Add("0.2.0", tc.release(), true)
			src := upgrade.NewSource(fetch.Net{}, srv.URL, map[minisign.Role]string{}, s.Legacy.Public())
			src.Client.Trust(srv.Roots())
			_, err := src.Fetch(t.Context(), "0.2.0", t.TempDir())
			if got := msg.IDOf(err); got != tc.want || (tc.want == "" && err != nil) {
				t.Errorf("Fetch = %v (%s), want %q", err, got, tc.want)
			}
		})
	}
}

// devvm upgrade needs keys it can read: none at all, a release key that
// isn't minisign's, one missing, the same key in two roles, or an old
// release key that isn't minisign's is no key.
func TestFetchNeedsKeys(t *testing.T) {
	s := upgradetest.NewSigners()
	srv := upgradetest.NewServer(t)
	srv.Add("0.2.0", upgradetest.NewRelease(s, "0.2.0", nil), true)
	broken := func(edit func(map[minisign.Role]string)) map[minisign.Role]string {
		pub := s.Public()
		edit(pub)
		return pub
	}
	for _, tc := range []struct {
		name string
		keys map[minisign.Role]string
		old  string
	}{
		{"no keys", nil, ""},
		{"a release key that isn't one", broken(func(p map[minisign.Role]string) { p[minisign.CI] = "nope" }), s.Legacy.Public()},
		{"a release key missing", broken(func(p map[minisign.Role]string) { delete(p, minisign.Recovery) }), s.Legacy.Public()},
		{"one key in two roles", broken(func(p map[minisign.Role]string) { p[minisign.Cosign] = p[minisign.CI] }), s.Legacy.Public()},
		{"an old release key that isn't one", s.Public(), "nope"},
	} {
		src := upgrade.NewSource(fetch.Net{}, srv.URL, tc.keys, tc.old)
		src.Client.Trust(srv.Roots())
		if _, err := src.Fetch(t.Context(), "0.2.0", t.TempDir()); msg.IDOf(err) != "upgrade_no_key" {
			t.Errorf("%s: Fetch = %v", tc.name, err)
		}
	}
}
