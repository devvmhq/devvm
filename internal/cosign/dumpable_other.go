//go:build !linux

package cosign

// undumpable does nothing: the co-signer runs on Linux, and elsewhere only
// its tests run.
func undumpable() error { return nil }
