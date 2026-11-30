package upgrade

import (
	"context"
	"errors"
	"fmt"

	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
)

// sumsName is a release's manifest, which its signatures sign: the
// checksums of its archives and its install.sh.
const sumsName = "SHA256SUMS"

// keys reads s's keys: the release keys (nil when s has none) and the old
// release key (nil when s has none). A key that isn't one, and no key at
// all, fail with UpgradeNoKey, before anything is downloaded.
func (s Source) keys() (*minisign.Keys, *minisign.PublicKey, error) {
	var keys *minisign.Keys
	if len(s.Keys) > 0 {
		ks, err := minisign.NewKeys(minisign.Release, s.Keys)
		if err != nil {
			return nil, nil, msg.UpgradeNoKey().Because(err)
		}
		keys = &ks
	}
	old, err := s.legacyKey()
	if err != nil {
		return nil, nil, msg.UpgradeNoKey().Because(err)
	}
	if keys == nil && old == nil {
		return nil, nil, msg.UpgradeNoKey()
	}
	return keys, old, nil
}

// checkSums checks sums, version's SHA256SUMS at base: it checks out when
// two of the three release keys signed it, each in its own role's file
// beside it (minisign.SigName), with the trusted comment devvm-release
// <version>, or, while releases bridge from the old release key, when
// that key signed it (checkLegacy). When neither does, the failure is a
// bad signature, or a failed download when no signature downloaded.
func (s Source) checkSums(ctx context.Context, base, version string, sums []byte, keys *minisign.Keys, old *minisign.PublicKey) error {
	var errs []error
	downloaded := 0
	if keys != nil {
		sigs := map[minisign.Role][]byte{}
		for _, r := range minisign.Roles() {
			name := minisign.SigName(sumsName, r)
			sig, err := fetch.Get(ctx, s.Client, base+"/"+name, signatureCap)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				continue
			}
			sigs[r] = sig
		}
		downloaded += len(sigs)
		err := keys.Check(sums, sigs, version)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	if old != nil {
		got, err := s.checkLegacy(ctx, base, version, sums, *old)
		if err == nil {
			return nil
		}
		if got {
			downloaded++
		}
		errs = append(errs, err)
	}
	if downloaded == 0 {
		return msg.UpgradeDownloadFailed(sumsName+"'s signatures", version).Because(errors.Join(errs...))
	}
	return msg.UpgradeBadSignature(version).Because(errors.Join(errs...))
}
