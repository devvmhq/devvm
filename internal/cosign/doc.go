// Package cosign is devvm-cosign, the co-signer of devvm's releases and
// bases: a program of its own on a Linux machine of the maintainer's,
// which rebuilds each build CI hands over and signs it only when its own
// build matches. Everything it trusts is in its own config, never read
// from GitHub or from what it builds.
//
// It imports the standard library, BurntSushi/toml for its config and
// internal/minisign alone (depguard and the structure test hold it to
// them), so it can't reach the rest of devvm's code, and nothing of
// devvm's imports it.
//
// The files:
//
//   - build.go: the rebuild (ReleaseBuild, with release.sh --tag; BaseBuilder,
//     for phase 5);
//   - config.go: config.toml (LoadConfig, ReadConfig), its keys, read from
//     systemd's credentials, and their files' modes;
//   - manifest.go: the manifests it reads from CI, SHA256SUMS and
//     base-index.json, and release versions;
//   - sshsig.go: git's SSH tag signatures, checked against the pinned
//     signers;
//   - state.go: state.json, written whole, never backwards;
//   - github.go and actions.go: every GitHub call (Client), and app.go its
//     token, a GitHub App's installation token; artifact.go, CI's
//     artifact's download and its unzip;
//   - lock_unix.go: one run at a time.
package cosign
