package minisign

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// A Role is who holds one of the three keys that sign a manifest, as the
// name of its signature's file says (SigName).
type Role string

const (
	// CI is GitHub's CI, which builds each release, or each base, and
	// signs it.
	CI Role = "ci"
	// Cosign is the co-signer, a machine of the maintainer's that builds
	// the same bytes again and signs them only when they match.
	Cosign Role = "cosign"
	// Recovery is a key the maintainer keeps offline, which signs in
	// place of a lost key, so a release signed by it and one other key
	// can bring that key's replacement.
	Recovery Role = "recovery"
)

// Roles are the three roles, in the order devvm reads their signatures.
func Roles() []Role { return []Role{CI, Cosign, Recovery} }

// need is how many of the three keys must sign a manifest: any two, so
// one stolen key signs nothing, and one lost key stops nothing.
const need = 2

// A Kind is what a manifest describes. Each kind has keys of its own,
// so a key of one kind can't sign another kind's manifest, and the kind
// is in each signature's trusted comment (Comment).
type Kind string

const (
	// Release is devvm's releases, whose manifest is SHA256SUMS.
	Release Kind = "release"
	// Base is the published base, whose manifest is its index.
	Base Kind = "base"
)

// Comment is the trusted comment that k's manifest for subject is signed
// with, devvm-<kind> <subject>, such as devvm-release 0.3.0. minisign's
// global signature covers it, so it binds the signature to its kind and
// to what it's for.
func (k Kind) Comment(subject string) string { return "devvm-" + string(k) + " " + subject }

// LegacyComment is the trusted comment the old release key signs
// version's SHA256SUMS with, devvm <version>, as devvm 0.1 and 0.2 check
// it, while releases bridge from that key.
func LegacyComment(version string) string { return "devvm " + version }

// SigName is the name of role r's signature of the file manifest, beside
// it: manifest.<role>.minisig, such as SHA256SUMS.ci.minisig.
func SigName(manifest string, r Role) string { return manifest + "." + string(r) + ".minisig" }

// KeyFile is the name of the file that holds kind k's public key for role
// r, <kind>-<role>.pub, such as release-ci.pub.
func KeyFile(k Kind, r Role) string { return string(k) + "-" + string(r) + ".pub" }

// Keys are one kind's three public keys, by role, each a key of its own.
// The zero Keys checks nothing out.
type Keys struct {
	kind Kind
	keys map[Role]PublicKey
}

// NewKeys reads kind's three public keys, by role, each as ParsePublicKey
// takes it. A role without a key, a key that isn't minisign's, a role
// that isn't one, and two roles with the same key or the same key ID are
// refused, naming the kind and the role, because two roles' signatures
// must be two signers'.
func NewKeys(kind Kind, pub map[Role]string) (Keys, error) {
	if kind == "" {
		return Keys{}, errors.New("keys of no kind")
	}
	for r := range pub {
		if !slices.Contains(Roles(), r) {
			return Keys{}, fmt.Errorf("the %s %s key: %s isn't a role", kind, r, strconv.Quote(string(r)))
		}
	}
	ks := Keys{kind: kind, keys: map[Role]PublicKey{}}
	for _, r := range Roles() {
		k, err := ParsePublicKey(pub[r])
		if err != nil {
			return Keys{}, fmt.Errorf("the %s %s key: %w", kind, r, err)
		}
		for o, ok := range ks.keys {
			if k.same(ok) {
				return Keys{}, fmt.Errorf("the %s %s key: the %s key's, or its key ID", kind, r, o)
			}
		}
		ks.keys[r] = k
	}
	return ks, nil
}

// CheckRole checks sig, role r's signature file of manifest, with r's key
// alone and the trusted comment ks's kind gives subject, exactly: one
// signer's check, for a builder that checks another's signature before it
// adds its own. Whether a manifest has enough signatures is Check's.
func (ks Keys) CheckRole(r Role, manifest, sig []byte, subject string) error {
	k, ok := ks.keys[r]
	if !ok {
		return fmt.Errorf("no %s key for %s", ks.kind, strconv.Quote(string(r)))
	}
	if err := k.Check(manifest, sig, ks.kind.Comment(subject)); err != nil {
		return fmt.Errorf("the %s %s signature: %w", ks.kind, r, err)
	}
	return nil
}

// Check checks manifest against sigs, its signature files by role, where
// a role without one has none. It checks out when two of the three
// roles' signatures do, each with its own role's key and with the trusted
// comment ks's kind gives subject (Kind.Comment), exactly. A signer
// counts once, whichever roles its signatures are in.
func (ks Keys) Check(manifest []byte, sigs map[Role][]byte, subject string) error {
	if ks.kind == "" {
		return errors.New("no keys to check a signature with")
	}
	for r := range sigs {
		if !slices.Contains(Roles(), r) {
			return fmt.Errorf("a %s signature by %s, which isn't a role", ks.kind, strconv.Quote(string(r)))
		}
	}
	var signers []PublicKey
	var errs []error
	for _, r := range Roles() {
		sig, ok := sigs[r]
		k := ks.keys[r]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("the %s %s signature: none", ks.kind, r))
		case slices.ContainsFunc(signers, k.same):
			errs = append(errs, fmt.Errorf("the %s %s signature: its key signed another role's", ks.kind, r))
		default:
			if err := k.Check(manifest, sig, ks.kind.Comment(subject)); err != nil {
				errs = append(errs, fmt.Errorf("the %s %s signature: %w", ks.kind, r, err))
				continue
			}
			signers = append(signers, k)
		}
	}
	if len(signers) < need {
		return fmt.Errorf("%d of the %s's %d signatures check out, not %d: %w", len(signers), ks.kind, len(Roles()), need, errors.Join(errs...))
	}
	return nil
}
