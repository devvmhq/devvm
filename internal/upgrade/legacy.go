package upgrade

import (
	"context"
	"fmt"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/minisign"
)

// The bridge from the old release key. devvm 0.1 and 0.2 check a release
// with that one key, packaging/minisign.pub, so for a few releases each
// release is signed by it too, and this devvm accepts its signature alone
// as well as two of the three release keys', which also lets devvm
// upgrade --to install a 0.1 or 0.2 release. The bridge ends with a
// release that deletes this file, its call in checkSums, Source.Key,
// packaging.MinisignKey and minisign.pub, DEVVM_RELEASE_KEY and its
// tests, and install.sh's own bridge.

// legacySig is the old release key's signature of SHA256SUMS, beside it.
const legacySig = sumsName + ".minisig"

// legacyComment is the trusted comment the old release key signs
// version's SHA256SUMS with, as scripts/release.sh writes it.
func legacyComment(version string) string { return "devvm " + version }

// legacyKey reads s.Key, the old release key's public half: nil when s
// has none.
func (s Source) legacyKey() (*minisign.PublicKey, error) {
	if s.Key == "" {
		return nil, nil
	}
	k, err := minisign.ParsePublicKey(s.Key)
	if err != nil {
		return nil, fmt.Errorf("the old release key: %w", err)
	}
	return &k, nil
}

// checkLegacy checks sums, version's SHA256SUMS at base, against the old
// release key's signature beside it, with its trusted comment, and says
// whether that signature downloaded.
func (s Source) checkLegacy(ctx context.Context, base, version string, sums []byte, key minisign.PublicKey) (bool, error) {
	sig, err := fetch.Get(ctx, s.Client, base+"/"+legacySig, signatureCap)
	if err != nil {
		return false, fmt.Errorf("%s: %w", legacySig, err)
	}
	if err := key.Check(sums, sig, legacyComment(version)); err != nil {
		return true, fmt.Errorf("the old release key's signature: %w", err)
	}
	return true, nil
}
