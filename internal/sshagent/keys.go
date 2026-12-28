package sshagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// AddedKey is a key added to devvm's own agent, as agent-keys.json in
// devvm's data folder records it: its file, an absolute path, its
// fingerprint when it was added (SHA256:…), and how it's loaded.
type AddedKey struct {
	File        string `json:"file"`
	Fingerprint string `json:"fingerprint,omitempty"`
	AddOptions
}

// keysFile is agent-keys.json. Whoever changes it holds the keys' lock
// (lockKeys), and has read it since it took the lock.
type keysFile struct {
	Keys []AddedKey `json:"keys"`
	// Unwanted are the fingerprints of keys that the agent may hold other
	// than as Keys says: one being added, until it's in Keys, and one just
	// taken out of Keys, or recorded with other options, until it has left
	// the agent. It's written before the agent changes, so the next devvm
	// that gets the lock finishes what a killed one left (settle).
	Unwanted []string `json:"unwanted,omitempty"`
}

// has reports whether a key with this fingerprint is recorded.
func (f keysFile) has(fingerprint string) bool {
	return slices.ContainsFunc(f.Keys, func(k AddedKey) bool { return k.Fingerprint == fingerprint })
}

// onlyAs reports whether k's key is recorded, and with k's options for each
// file that has it, so the agent holds it with those or not at all.
func (f keysFile) onlyAs(k AddedKey) bool {
	return f.has(k.Fingerprint) && !slices.ContainsFunc(f.Keys, func(o AddedKey) bool {
		return o.Fingerprint == k.Fingerprint && (o.Confirm != k.Confirm || o.lifetime() != k.lifetime())
	})
}

// without is f without this fingerprint among the unwanted ones.
func (f keysFile) without(fingerprint string) keysFile {
	return keysFile{Keys: f.Keys, Unwanted: slices.DeleteFunc(slices.Clone(f.Unwanted), func(fp string) bool { return fp == fingerprint })}
}

// with is f with keys as its keys, when the agent has just got the key
// whose fingerprint is loaded, "" for none, as they say. Each other key
// that they replace is unwanted, but not one that another file has too with
// the same options.
func (f keysFile) with(keys []AddedKey, loaded string) keysFile {
	next := f.without(loaded)
	next.Keys = keys
	for _, k := range f.Keys {
		fp := k.Fingerprint
		if fp == "" || fp == loaded || slices.Contains(keys, k) || next.has(fp) && f.onlyAs(k) || slices.Contains(next.Unwanted, fp) {
			continue
		}
		next.Unwanted = append(next.Unwanted, fp)
	}
	return next
}

// read reads agent-keys.json. A missing file has no keys; a key devvm
// can't use (a relative path, a lifetime it doesn't take) is a
// state.CorruptError naming the file.
func (a *Agent) read() (keysFile, error) {
	path := a.Dirs.AgentKeys()
	data, err := os.ReadFile(path) //nolint:forbidigo,gosec // agent-keys.json, in devvm's config folder, at a path from paths.Dirs
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return keysFile{}, nil
	case err != nil:
		return keysFile{}, err
	}
	var f keysFile
	if err := json.Unmarshal(data, &f); err != nil {
		return keysFile{}, &state.CorruptError{Path: path, Reason: err.Error()}
	}
	for i, k := range f.Keys {
		if err := k.check(); err != nil {
			return keysFile{}, &state.CorruptError{Path: path, Reason: fmt.Sprintf("keys[%d]: %v", i, err)}
		}
	}
	return f, nil
}

// save replaces agent-keys.json with f.
func (a *Agent) save(f keysFile) error {
	for _, k := range f.Keys {
		if err := k.check(); err != nil {
			return err
		}
	}
	f.Keys = append([]AddedKey{}, f.Keys...) // none is [], never null
	data, _ := json.MarshalIndent(f, "", "  ")
	return state.WriteFile(a.Dirs.AgentKeys(), append(data, '\n'))
}

// lockKeys holds the lock of the agent's keys until unlock is called,
// waiting, under a status line, for another devvm that holds it. Whatever
// changes the agent or agent-keys.json holds it. Each ssh-add that runs
// meanwhile holds it too (run), so while one that a killed devvm left still
// asks for a passphrase, and can load its key, nobody else gets the lock.
// An interrupted devvm lets go in a cleanup, as it may end before unlock is
// called, and something that an ssh-askpass left running would keep the
// lock.
func (a *Agent) lockKeys(ctx context.Context) (unlock func(), err error) {
	path := a.Dirs.AgentKeysLock()
	if err := state.PrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, free, err := platform.LockFileInherited(ctx, path, msg.Waiting(a.Status, msg.AgentKeysWaiting()))
	if err != nil {
		return nil, err
	}
	a.lock = []*os.File{f}
	free = sync.OnceFunc(free)
	remove := a.AddCleanup(func(context.Context) { free() })
	return func() { a.lock = nil; free(); remove() }, nil
}

// whenFree calls do with the keys' lock, for what only uses the agent, such
// as a launch. Another devvm that holds the lock may be asking for a
// passphrase. So when keys may be missing, it waits only for busyWait, and
// then warns and goes on without. When none is, it doesn't wait, and says
// nothing: whoever holds the lock settles the agent.
func (a *Agent) whenFree(ctx context.Context, missing bool, do func() error) error {
	limit := time.Duration(0)
	if missing {
		limit = busyWait
	}
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	unlock, err := a.lockKeys(wait)
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		if missing {
			a.Warn(msg.AgentKeysBusy())
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	return do()
}

// settle takes the unwanted keys out of the agent, and off their list once
// the agent holds them no more. It warns about each one that the agent
// keeps, or may, when it doesn't answer in time. The caller holds the keys'
// lock.
func (a *Agent) settle(ctx context.Context) error {
	f, err := a.read()
	if err != nil || len(f.Unwanted) == 0 {
		return err
	}
	still, err := a.takeOut(ctx, f.Unwanted)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if len(still) < len(f.Unwanted) {
		if err := a.save(keysFile{Keys: f.Keys, Unwanted: still}); err != nil {
			return err
		}
	}
	for _, fp := range still {
		a.Warn(msg.AgentKeyStays(fp, a.Socket()))
	}
	return nil
}

// check refuses a key whose file isn't an absolute path, or whose lifetime
// --lifetime doesn't take.
func (k AddedKey) check() error {
	if !filepath.IsAbs(k.File) {
		return fmt.Errorf("key file %q is not an absolute path", k.File)
	}
	if k.Lifetime != "" {
		return CheckLifetime(k.Lifetime)
	}
	return nil
}

// lifetime is how long the agent keeps the key once loaded: its own, else
// DefaultLifetime.
func (k AddedKey) lifetime() string {
	if k.Lifetime != "" {
		return k.Lifetime
	}
	return DefaultLifetime
}
