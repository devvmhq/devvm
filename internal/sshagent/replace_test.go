package sshagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/skiptest"
	"github.com/devvmhq/devvm/internal/stubtest/stubkey"
)

// wantAgent checks which keys the agent holds, in any order, and that
// agent-keys.json records the ones that are left: files maps each key
// file to its key's name. None may be unwanted.
func wantAgent(t *testing.T, what string, a *Agent, f *fakeAgent, held []string, files map[string]string) {
	t.Helper()
	got := slices.Compact(slices.Sorted(slices.Values(f.held)))
	if !slices.Equal(got, held) {
		t.Errorf("%s: the agent holds %q, want %q", what, got, held)
	}
	file, err := a.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Unwanted) != 0 || len(file.Keys) != len(files) {
		t.Errorf("%s: recorded %+v, want %v and none unwanted", what, file, files)
	}
	for _, k := range file.Keys {
		if k.Fingerprint != fp(files[k.File]) {
			t.Errorf("%s: %s is recorded as another key than %s", what, k.File, files[k.File])
		}
	}
}

// addKey adds the key named name, written to file.
func addKey(t *testing.T, a *Agent, file, name string) {
	t.Helper()
	writeKey(t, file, name)
	if err := a.Add(t.Context(), file, AddOptions{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
}

// Adding a file again whose key was replaced takes the old key out of the
// agent, once the new one is there, unless it's also recorded for another
// file. rm of a file leaves the agent a key that another file has too,
// and says that it did.
func TestReplace(t *testing.T) {
	a, f, out, tmp, _ := testAgent(t)
	k1, k2 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2")
	addKey(t, a, k1, "old")
	f.calls = nil
	addKey(t, a, k1, "new")
	wantAgent(t, "replaced", a, f, []string{"new"}, map[string]string{k1: "new"})
	if want := []string{"ssh-add -k -t 12h key:new", "ssh-add -d key:old"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}
	if want := "==> agent_holds keys=new"; !slices.Contains(out.lines, want) {
		t.Errorf("said %q, want %q", out.lines, want)
	}

	addKey(t, a, k2, "new")
	addKey(t, a, k1, "newer")
	wantAgent(t, "replaced, and shared", a, f, []string{"new", "newer"}, map[string]string{k1: "newer", k2: "new"})

	addKey(t, a, k1, "new")
	out.lines = nil
	if err := a.Remove(t.Context(), k1); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	wantAgent(t, "removed, and shared", a, f, []string{"new"}, map[string]string{k2: "new"})
	if want := []string{"==> agent_key_shared key=" + k1 + " other=" + k2}; !slices.Equal(out.lines, want) {
		t.Errorf("said %q, want %q", out.lines, want)
	}
	if err := a.Remove(t.Context(), k2); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	wantAgent(t, "the last one removed", a, f, nil, nil)
}

// A new key that can't be loaded, as its passphrase was wrong or the run
// was interrupted, costs nothing: the old one stays, recorded, and nothing
// of the new one does, though ssh-add had given it to the agent.
func TestReplaceFails(t *testing.T) {
	for what, interrupted := range map[string]bool{"a wrong passphrase": false, "Ctrl+C": true} {
		a, f, out, tmp, _ := testAgent(t)
		file := filepath.Join(tmp, "k")
		addKey(t, a, file, "old")
		ui := out.ui()
		var cleanup func(context.Context)
		ui.OnCleanup = func(c func(context.Context)) func() {
			cleanup = c
			return func() { cleanup = nil }
		}
		a.Reporter = ui
		ctx, cancel := context.WithCancel(t.Context())
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			o, code := f.run(ctx, key, argv...)
			if argv[1] == "-k" {
				if interrupted {
					ui.Interrupt = true
					cancel()
				}
				return "", 1
			}
			return o, code
		}
		writeKey(t, file, "new")
		if err := a.Add(ctx, file, AddOptions{}); err == nil {
			t.Errorf("%s: no error", what)
		}
		if interrupted != (cleanup != nil) {
			t.Fatalf("%s: left a cleanup: %v", what, cleanup != nil)
		}
		if interrupted {
			// Until it has run, no other devvm changes the file.
			if held, err := platform.LockHeld(a.Dirs.AgentKeysLock()); err != nil || !held {
				t.Errorf("before the cleanup, the keys' lock is held: %v, %v", held, err)
			}
			cleanup(t.Context())
		}
		wantAgent(t, what, a, f, []string{"old"}, map[string]string{file: "old"})
		if held, err := platform.LockHeld(a.Dirs.AgentKeysLock()); err != nil || held {
			t.Errorf("%s: the keys' lock is still held: %v, %v", what, held, err)
		}
		cancel()
	}
}

// A devvm killed at any point of an add or an rm leaves no key in the
// agent that agent-keys.json doesn't have, and loses none that worked. The
// next devvm that uses the agent, whatever for, then leaves it only
// recorded keys. The states a kill can leave are the ones around each run
// of an OpenSSH tool, as devvm writes the file only once between two.
func TestKilledAnywhere(t *testing.T) {
	ask := AddOptions{Confirm: true}
	for what, tc := range map[string]struct {
		k2, k1 *AddOptions // with which options each file is added first, if it is, both with the key old
		add    string      // the key that k1 then gets, and is added with, or "" for an rm of it
	}{
		"a first add":                       {nil, nil, "new"},
		"a replaced key":                    {nil, &AddOptions{}, "new"},
		"a shared one":                      {&AddOptions{}, &AddOptions{}, "new"},
		"a shared one with other options":   {&ask, &AddOptions{}, "new"},
		"other options":                     {nil, &ask, "old"},
		"an rm":                             {nil, &AddOptions{}, ""},
		"an rm of one of two":               {&AddOptions{}, &AddOptions{}, ""},
		"an rm of one with its own options": {&ask, &AddOptions{}, ""},
	} {
		a, f, _, tmp, _ := testAgent(t)
		a.Getenv = func(string) string { return "/askpass" }
		k1 := filepath.Join(tmp, "k1")
		for _, first := range []struct {
			file string
			as   *AddOptions
		}{{filepath.Join(tmp, "k2"), tc.k2}, {k1, tc.k1}} {
			if first.as == nil {
				continue
			}
			writeKey(t, first.file, "old")
			if err := a.Add(t.Context(), first.file, *first.as); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
		}
		change := func() error { return a.Remove(t.Context(), k1) }
		if tc.add != "" {
			writeKey(t, k1, tc.add)
			change = func() error { return a.Add(t.Context(), k1, AddOptions{}) }
		}
		var moments []moment
		look := func() {
			data, err := os.ReadFile(a.Dirs.AgentKeys())
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			moments = append(moments, moment{slices.Clone(f.held), maps.Clone(f.options), data})
		}
		f.up = true
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			look()
			defer look()
			return f.run(ctx, key, argv...)
		}
		if err := change(); err != nil {
			t.Fatalf("%s: %s", what, msg.NamesOf(err))
		}
		look()
		a.Run = f.run
		for i, m := range moments {
			for next, use := range map[string]func() error{
				"a launch": func() error { return a.Ensure(t.Context()) },
				"the list": func() error { _, err := a.KeyList(t.Context()); return err },
				"an rm":    func() error { _ = a.Remove(t.Context(), filepath.Join(tmp, "none")); return nil },
			} {
				what := fmt.Sprintf("%s, killed at %d, then %s", what, i, next)
				file := m.next(t, what, a, f, use)
				if next == "an rm" {
					continue // it loads none
				}
				for _, k := range file.Keys {
					// One that another key was written over can't be loaded again.
					if k.File != k1 && !slices.ContainsFunc(f.held, func(name string) bool { return fp(name) == k.Fingerprint }) {
						t.Errorf("%s: %s isn't loaded", what, k.File)
					}
				}
				if tc.k1 != nil && tc.add != "" && !slices.Contains(f.held, "old") && !slices.Contains(f.held, "new") {
					t.Errorf("%s: neither key works", what)
				}
			}
		}
	}
}

// moment is what a devvm killed at some point leaves.
type moment struct {
	held    []string
	options map[string]string
	file    []byte // agent-keys.json, nil for none
}

// next puts m back, checks that agent-keys.json has each key the agent
// holds, and that once another devvm has used the agent, the agent holds
// only recorded keys, as they're recorded. It returns what's recorded then.
func (m moment) next(t *testing.T, what string, a *Agent, f *fakeAgent, use func() error) keysFile {
	t.Helper()
	f.held, f.options = slices.Clone(m.held), maps.Clone(m.options)
	if m.file == nil {
		_ = os.Remove(a.Dirs.AgentKeys())
	} else {
		putFile(t, a.Dirs.AgentKeys(), m.file)
	}
	file, err := a.read()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range m.held {
		if !file.has(fp(k)) && !slices.Contains(file.Unwanted, fp(k)) {
			t.Errorf("%s: the agent held %s, which agent-keys.json lacks", what, k)
		}
	}
	if err := use(); err != nil {
		t.Fatalf("%s: %s", what, msg.NamesOf(err))
	}
	if file, err = a.read(); err != nil || len(file.Unwanted) != 0 {
		t.Errorf("%s: still unwanted %q, %v", what, file.Unwanted, err)
	}
	for _, k := range f.held {
		if !file.has(fp(k)) {
			t.Errorf("%s: the agent keeps %s, which isn't recorded", what, k)
		}
	}
	wantOptions(t, what, a, f)
	return file
}

// A key that the agent doesn't let go of is never said to be gone. After
// an add, devvm says that the old one stays, and tries again each time it
// uses the agent. An rm fails, and changes nothing.
func TestAgentKeepsKey(t *testing.T) {
	a, f, out, tmp, _ := testAgent(t)
	file := filepath.Join(tmp, "k")
	addKey(t, a, file, "old")
	f.refuses, out.lines = true, nil
	addKey(t, a, file, "new")
	stays := "devvm: agent_key_stays fingerprint=" + fp("old") + " sock=" + a.Socket()
	if !slices.Contains(out.lines, stays) {
		t.Errorf("said %q, want %q", out.lines, stays)
	}
	got, err := a.read()
	if err != nil {
		t.Fatal(err)
	}
	if !got.has(fp("new")) || !slices.Equal(got.Unwanted, []string{fp("old")}) {
		t.Errorf("recorded %+v", got)
	}
	out.lines = nil
	if err := a.Remove(t.Context(), file); msg.NamesOf(err) != "agent_unload_failed key="+file {
		t.Errorf("rm: %s", msg.NamesOf(err))
	}
	if slices.ContainsFunc(out.lines, func(l string) bool { return strings.Contains(l, "agent_key_removed") }) {
		t.Errorf("rm said %q", out.lines)
	}
	if again, err := a.read(); err != nil || !slices.Equal(again.Keys, got.Keys) || !slices.Equal(again.Unwanted, got.Unwanted) {
		t.Errorf("after rm, recorded %+v, %v, want %+v", again, err, got)
	}
	// Of two unwanted, it names only the one that the agent keeps.
	if err := a.save(keysFile{Keys: got.Keys, Unwanted: []string{fp("gone"), fp("old")}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if !slices.Equal(out.lines, []string{stays, stays}) {
		t.Errorf("a launch said %q", out.lines)
	}
	f.refuses = false
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	wantAgent(t, "a launch later", a, f, []string{"new"}, map[string]string{file: "new"})
}

// An add waits for another devvm that changes the agent's keys, under a
// status line. A launch waits only a while, and leaves that devvm's keys
// alone.
func TestAddTakesTurns(t *testing.T) {
	synctest.Test(t, addTakesTurns)
}

func addTakesTurns(t *testing.T) {
	a, f, out, tmp, _ := testAgent(t)
	file, other := filepath.Join(tmp, "k"), filepath.Join(tmp, "other")
	addKey(t, a, file, "k")
	unlock, err := platform.LockFile(t.Context(), a.Dirs.AgentKeysLock(), func() func() { return func() {} })
	if err != nil {
		t.Fatal(err)
	}
	// The other devvm has just loaded a key, and not recorded it yet.
	f.held = append(f.held, "theirs")
	if err := a.save(keysFile{Keys: readKeys(t, a), Unwanted: []string{fp("theirs")}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Ensure(t.Context()); err != nil || !slices.Contains(f.held, "theirs") {
		t.Errorf("a launch: %s, held %q", msg.NamesOf(err), f.held)
	}
	ui := out.ui()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var waited []string
	ui.OnStatus = func(m msg.M) { waited = append(waited, m.Names()); cancel() }
	a.Reporter = ui
	writeKey(t, other, "other")
	if err := a.Add(ctx, other, AddOptions{}); !errors.Is(err, context.Canceled) || !slices.Equal(waited, []string{"agent_keys_waiting"}) {
		t.Errorf("an add: %v, under %q", err, waited)
	}
	unlock()
	a.Reporter = out.ui()
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	wantAgent(t, "that devvm was killed", a, f, []string{"k"}, map[string]string{file: "k"})
}

// beside is another devvm on a's agent, which prints to out.
func beside(a *Agent, f *fakeAgent, out *said) *Agent {
	other := New(a.Dirs, a.Mounts, out.ui())
	other.Run, other.Getenv = f.run, func(string) string { return "/askpass" }
	return other
}

// slowly has a's ssh-add take a minute to load a key, as while it asks for
// the passphrase, and then end with code, without the key unless it's 0.
func slowly(a *Agent, f *fakeAgent, code int) {
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		if argv[1] == "-k" {
			time.Sleep(time.Minute)
			if code != 0 {
				return "", code
			}
		}
		return f.run(ctx, key, argv...)
	}
}

// wantOptions checks that the agent holds each key with the options it's
// recorded with, for the file added last when several have it.
func wantOptions(t *testing.T, what string, a *Agent, f *fakeAgent) {
	t.Helper()
	last := map[string]AddedKey{}
	for _, k := range readKeys(t, a) {
		last[k.Fingerprint] = k
	}
	for _, name := range f.held {
		k := last[fp(name)]
		want := ""
		if k.Confirm {
			want = "-c "
		}
		if k.lifetime() != Forever {
			want += "-t " + k.lifetime()
		}
		if got := f.options[name]; got != strings.TrimSpace(want) {
			t.Errorf("%s: the agent holds %s with %q, want %q", what, name, got, want)
		}
	}
}

// An rm, or an add with other options, waits while a launch loads the key,
// and what it says holds after that, whether the launch loads it or not.
func TestChangeDuringLaunch(t *testing.T) {
	for _, code := range []int{0, 1} {
		for _, rm := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				what := fmt.Sprintf("ssh-add exits %d, rm %v", code, rm)
				a, f, _, tmp, _ := testAgent(t)
				file := filepath.Join(tmp, "k")
				addKey(t, a, file, "k")
				f.held = nil // its lifetime ran out
				slowly(a, f, code)
				var launch sync.WaitGroup
				launch.Go(func() {
					if err := a.Ensure(t.Context()); err != nil {
						t.Errorf("%s: the launch: %s", what, msg.NamesOf(err))
					}
				})
				synctest.Wait()
				other, files := beside(a, f, &said{}), map[string]string{file: "k"}
				change := func() error { return other.Add(t.Context(), file, AddOptions{Confirm: true, Lifetime: "30m"}) }
				held := []string{"k"}
				if rm {
					change, files, held = func() error { return other.Remove(t.Context(), file) }, nil, nil
				}
				if err := change(); err != nil {
					t.Errorf("%s: %s", what, msg.NamesOf(err))
				}
				launch.Wait()
				wantAgent(t, what, a, f, held, files)
				wantOptions(t, what, a, f)
			})
		}
	}
}

// While an add asks for a passphrase, a launch that finds every key in the
// agent doesn't wait, and one that doesn't waits a few seconds, says so and
// goes on. The next one loads what's missing.
func TestLaunchDuringAdd(t *testing.T) {
	for _, code := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			a, f, _, tmp, _ := testAgent(t)
			k1, k2 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2")
			addKey(t, a, k1, "one")
			addKey(t, a, k2, "two")
			slowly(a, f, code)
			var add sync.WaitGroup
			add.Go(func() {
				if err := a.Add(t.Context(), k1, AddOptions{}); (err != nil) != (code != 0) {
					t.Errorf("the add, whose ssh-add exits %d: %s", code, msg.NamesOf(err))
				}
			})
			synctest.Wait()
			for _, tc := range []struct {
				held []string
				wait time.Duration
				said []string
			}{
				{[]string{"one", "two"}, 0, nil},
				{[]string{"one"}, busyWait, []string{"devvm: agent_keys_busy"}},
			} {
				f.mu.Lock()
				f.held = slices.Clone(tc.held)
				f.mu.Unlock()
				var out said
				start := time.Now()
				if err := beside(a, f, &out).Ensure(t.Context()); err != nil {
					t.Fatal(msg.NamesOf(err))
				}
				f.mu.Lock()
				held := slices.Clone(f.held)
				f.mu.Unlock()
				if took := time.Since(start); took != tc.wait || !slices.Equal(out.lines, tc.said) || !slices.Equal(held, tc.held) {
					t.Errorf("a launch with %q took %v, said %q and left %q", tc.held, took, out.lines, held)
				}
			}
			add.Wait()
			if err := beside(a, f, &said{}).Ensure(t.Context()); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			wantAgent(t, "the next launch", a, f, []string{"one", "two"}, map[string]string{k1: "one", k2: "two"})
		})
	}
}

// A launch with nothing to do doesn't touch the keys' lock.
func TestLaunchTakesNoLock(t *testing.T) {
	a, _, _, tmp, _ := testAgent(t)
	addKey(t, a, filepath.Join(tmp, "k"), "k")
	if err := os.Remove(a.Dirs.AgentKeysLock()); err != nil {
		t.Fatal(err)
	}
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if _, err := os.Lstat(a.Dirs.AgentKeysLock()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the launch took the lock: %v", err)
	}
}

// While an add asks for the passphrase of a new key, a launch that lacks no
// key doesn't wait and says nothing, also when the new key is the first,
// and neither does the list. A launch that finds no agent waits.
func TestLaunchDuringNewKey(t *testing.T) {
	for _, first := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a, f, _, tmp, _ := testAgent(t)
			k1, k2 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2")
			held, files := []string{"two"}, map[string]string{k2: "two"}
			if !first {
				addKey(t, a, k1, "one")
				held, files[k1] = []string{"one", "two"}, "one"
			}
			writeKey(t, k2, "two")
			slowly(a, f, 0)
			var add sync.WaitGroup
			add.Go(func() {
				if err := a.Add(t.Context(), k2, AddOptions{}); err != nil {
					t.Errorf("first %v: the add: %s", first, msg.NamesOf(err))
				}
			})
			synctest.Wait()
			var out said
			other, start := beside(a, f, &out), time.Now()
			if err := other.Ensure(t.Context()); err != nil {
				t.Error(msg.NamesOf(err))
			}
			if _, err := other.KeyList(t.Context()); err != nil {
				t.Error(msg.NamesOf(err))
			}
			if took := time.Since(start); took != 0 || len(out.lines) != 0 {
				t.Errorf("first %v: a launch and the list took %v and said %q", first, took, out.lines)
			}
			f.mu.Lock()
			f.up = false
			f.mu.Unlock()
			if err := other.Ensure(t.Context()); err != nil {
				t.Error(msg.NamesOf(err))
			}
			if took := time.Since(start); took != busyWait || !slices.Equal(out.lines, []string{"devvm: agent_keys_busy"}) {
				t.Errorf("first %v: a launch without the agent took %v and said %q", first, took, out.lines)
			}
			f.mu.Lock()
			f.up = true
			f.mu.Unlock()
			add.Wait()
			wantAgent(t, "a new key", a, f, held, files)
		})
	}
}

// A devvm killed while it adds a key again with other options leaves the
// agent with either. A wrong passphrase in the next add tells nothing of
// them, so the key leaves the agent, and the next launch loads it as it's
// recorded.
func TestReaddAfterKill(t *testing.T) {
	a, f, _, tmp, _ := testAgent(t)
	a.Getenv = func(string) string { return "/askpass" }
	file := filepath.Join(tmp, "k")
	writeKey(t, file, "k")
	if err := a.Add(t.Context(), file, AddOptions{Confirm: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if err := a.save(keysFile{Keys: readKeys(t, a), Unwanted: []string{fp("k")}}); err != nil {
		t.Fatal(err)
	}
	f.options["k"] = "-t " + DefaultLifetime
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		if argv[1] == "-k" {
			return "", 1
		}
		return f.run(ctx, key, argv...)
	}
	if err := a.Add(t.Context(), file, AddOptions{}); err == nil {
		t.Error("a wrong passphrase: no error")
	}
	wantAgent(t, "a wrong passphrase", a, f, nil, map[string]string{file: "k"})
	a.Run = f.run
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	wantAgent(t, "the next launch", a, f, []string{"k"}, map[string]string{file: "k"})
	wantOptions(t, "the next launch", a, f)
}

// An older devvm, which takes no lock, loads and records a key while this
// one adds another again with other options. The add keeps that key and its
// record, whether its own key loads or not.
func TestOlderDevvmMeanwhile(t *testing.T) {
	for _, code := range []int{0, 1} {
		a, f, _, tmp, _ := testAgent(t)
		a.Getenv = func(string) string { return "/askpass" }
		k1, k2 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2")
		writeKey(t, k1, "one")
		if err := a.Add(t.Context(), k1, AddOptions{Confirm: true}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		writeKey(t, k2, "two")
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			if argv[1] != "-k" {
				return f.run(ctx, key, argv...)
			}
			if _, code := f.run(ctx, redact.NewSecret(string(stubkey.Private("two"))), "ssh-add", "-k", "-t", DefaultLifetime, "-"); code != 0 {
				t.Fatalf("the older devvm's ssh-add: %d", code)
			}
			// It writes the file without the list that it doesn't know.
			if err := a.save(keysFile{Keys: append(readKeys(t, a), AddedKey{File: k2, Fingerprint: fp("two")})}); err != nil {
				t.Fatal(err)
			}
			if code != 0 {
				return "", code
			}
			return f.run(ctx, key, argv...)
		}
		what := fmt.Sprintf("ssh-add exits %d", code)
		if err := a.Add(t.Context(), k1, AddOptions{}); (err != nil) != (code != 0) {
			t.Errorf("%s: %s", what, msg.NamesOf(err))
		}
		wantAgent(t, what, a, f, []string{"one", "two"}, map[string]string{k1: "one", k2: "two"})
		wantOptions(t, what, a, f)
	}
}

// askpass has OpenSSH ask through a script that runs body.
func askpass(t *testing.T, body string) {
	t.Helper()
	ask := filepath.Join(t.TempDir(), "askpass")
	if err := exectest.WriteFile(ask, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_ASKPASS", ask)
	t.Setenv("SSH_ASKPASS_REQUIRE", "force")
}

// A key that ssh-add loaded is recorded as it was loaded, also when
// something that the askpass left running keeps ssh-add's output open, so
// the agent never uses a key without asking that's recorded with --confirm.
func TestAskpassKeepsOutput(t *testing.T) {
	a, tmp := opensshAgent(t)
	file := filepath.Join(tmp, "k")
	keygen(t, "-q", "-t", "ed25519", "-N", "secret", "-f", file)
	askpass(t, "echo secret")
	a.Getenv = os.Getenv
	if err := a.Add(t.Context(), file, AddOptions{Confirm: true}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	askpass(t, "sleep 3 >/dev/null </dev/null 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- &\necho secret")
	if err := a.Add(t.Context(), file, AddOptions{}); err != nil {
		t.Error(msg.NamesOf(err))
	}
	if keys := readKeys(t, a); len(keys) != 1 || keys[0].Confirm {
		t.Errorf("recorded %+v", keys)
	}
	askpass(t, "exit 1") // so a key with --confirm can't sign
	if _, code := a.Run(t.Context(), redact.Secret{}, "ssh-add", "-T", file+".pub"); code != 0 {
		t.Error("the agent still asks before it uses the key")
	}
}

// Once an add has ended, nothing holds the keys' lock, also when the
// askpass's window outlives the ssh-add that opened it.
func TestAskpassOutlivesAdd(t *testing.T) {
	a, tmp := opensshAgent(t)
	file, asking := filepath.Join(tmp, "k"), filepath.Join(tmp, "asking")
	keygen(t, "-q", "-t", "ed25519", "-N", "secret", "-f", file)
	askpass(t, ": >'"+asking+"'\nexec sleep 5")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	added := make(chan error, 1)
	go func() { added <- a.Add(ctx, file, AddOptions{}) }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(asking); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ssh-add never asked")
		}
	}
	cancel()
	if err := <-added; !errors.Is(err, context.Canceled) {
		t.Errorf("the add: %v", err)
	}
	if locked, err := platform.LockHeld(a.Dirs.AgentKeysLock()); err != nil || locked {
		t.Errorf("after the add, the keys' lock is held: %v, %v", locked, err)
	}
}

// An add with other options that fails or is interrupted leaves the key as
// it's recorded: as it was, when ssh-add didn't load it, and otherwise
// taken out of the agent until the next launch.
func TestOptionsNotRecorded(t *testing.T) {
	for how, stays := range map[string]bool{
		"a wrong passphrase": true, "a signal": false, "Ctrl+C": false, "not written": false,
	} {
		a, f, out, tmp, _ := testAgent(t)
		a.Getenv = func(string) string { return "/askpass" }
		file := filepath.Join(tmp, "k")
		writeKey(t, file, "k")
		if err := a.Add(t.Context(), file, AddOptions{Confirm: true}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		ui := out.ui()
		var cleanup func(context.Context)
		ui.OnCleanup = func(c func(context.Context)) func() {
			cleanup = c
			return func() { cleanup = nil }
		}
		a.Reporter = ui
		ctx, cancel := context.WithCancel(t.Context())
		mode := func(m os.FileMode) {
			t.Helper()
			if err := os.Chmod(a.Dirs.Data, m); err != nil {
				t.Fatal(err)
			}
		}
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			if argv[1] != "-k" {
				return f.run(ctx, key, argv...)
			}
			if how == "a wrong passphrase" {
				return "", 1
			}
			o, code := f.run(ctx, key, argv...)
			switch how {
			case "a signal":
				return "", -1
			case "Ctrl+C":
				ui.Interrupt = true
				cancel()
			case "not written":
				if os.Geteuid() == 0 {
					return "", -1 // root writes in any folder
				}
				mode(0o500)
			}
			return o, code
		}
		if err := a.Add(ctx, file, AddOptions{}); err == nil {
			t.Errorf("%s: no error", how)
		}
		if cleanup != nil {
			cleanup(t.Context())
		}
		mode(0o700)
		if held := slices.Contains(f.held, "k"); held != stays {
			t.Errorf("%s: held %v, want %v", how, held, stays)
		}
		if err := beside(a, f, &said{}).Ensure(t.Context()); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		wantAgent(t, how, a, f, []string{"k"}, map[string]string{file: "k"})
		wantOptions(t, how, a, f)
		cancel()
	}
}

// Two files with the same key are loaded once, with the options of the one
// added last. When that one goes, by an rm or with a new key, the agent
// holds the key with the other one's options from then on, and when those
// are the same, or another key is added, it isn't loaded again, which could
// ask for its passphrase.
func TestSharedOptions(t *testing.T) {
	for what, first := range map[string]AddOptions{
		"the same options": {},
		"a confirm":        {Confirm: true},
		"a lifetime":       {Lifetime: "30m"},
	} {
		for _, rm := range []bool{true, false} {
			a, f, _, tmp, _ := testAgent(t)
			a.Getenv = func(string) string { return "/askpass" }
			// changes are how often the key was loaded or taken out since the last call.
			changes := func() int {
				n := len(slices.DeleteFunc(slices.Clone(f.calls), func(c string) bool { return !strings.HasSuffix(c, " key:k") }))
				f.calls = nil
				return n
			}
			k1, k2, k3 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2"), filepath.Join(tmp, "k3")
			writeKey(t, k1, "k")
			if err := a.Add(t.Context(), k1, first); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			addKey(t, a, k2, "k")
			wantOptions(t, what+", both", a, f)
			f.held = nil // its lifetime ran out
			changes()
			if err := a.Ensure(t.Context()); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if n := changes(); n != 1 {
				t.Errorf("%s: a launch loaded the key %d times", what, n)
			}
			wantOptions(t, what+", a launch", a, f)
			addKey(t, a, k3, "third")
			if n := changes(); n != 0 {
				t.Errorf("%s: another key's add changed it %d times", what, n)
			}
			want, files := []string{"k", "third"}, map[string]string{k1: "k", k3: "third"}
			if rm {
				if err := a.Remove(t.Context(), k2); err != nil {
					t.Fatal(msg.NamesOf(err))
				}
			} else {
				addKey(t, a, k2, "other")
				want, files[k2] = []string{"k", "other", "third"}, "other"
			}
			if n := changes(); (n == 0) != (first == AddOptions{}) {
				t.Errorf("%s, rm %v: changed the key %d times", what, rm, n)
			}
			wantAgent(t, what+", one", a, f, want, files)
			wantOptions(t, what+", one", a, f)
		}
	}
}

// Devvms that find no agent at once, as after a reboot, start one.
func TestStartTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f, _, tmp, _ := testAgent(t)
		k1, k2 := filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2")
		addKey(t, a, k1, "one")
		writeKey(t, k2, "two")
		f.up, f.held, f.calls = false, nil, nil
		slow := func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			o, code := f.run(ctx, key, argv...)
			time.Sleep(time.Millisecond)
			return o, code
		}
		var all sync.WaitGroup
		for i := range 4 {
			all.Go(func() {
				var out said
				other := beside(a, f, &out)
				other.Run = slow
				use := func() error { return other.Ensure(t.Context()) }
				if i == 0 {
					use = func() error { return other.Add(t.Context(), k2, AddOptions{}) }
				}
				if err := use(); err != nil {
					t.Errorf("%d: %s", i, msg.NamesOf(err))
				}
			})
		}
		all.Wait()
		starts := slices.DeleteFunc(slices.Clone(f.calls), func(c string) bool { return !strings.HasPrefix(c, "ssh-agent") })
		if len(starts) != 1 {
			t.Errorf("started %d agents", len(starts))
		}
		wantAgent(t, "after a reboot", a, f, []string{"one", "two"}, map[string]string{k1: "one", k2: "two"})
	})
}

// When the agent doesn't answer in time, an add warns about the key it
// replaced, not about those that left long ago.
func TestAgentDoesNotAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f, out, tmp, _ := testAgent(t)
		file, gone := filepath.Join(tmp, "k"), filepath.Join(tmp, "gone")
		addKey(t, a, gone, "gone")
		if err := a.Remove(t.Context(), gone); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		addKey(t, a, file, "old")
		out.lines = nil
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			if _, bounded := ctx.Deadline(); bounded {
				<-ctx.Done()
				return "", -1
			}
			return f.run(ctx, key, argv...)
		}
		addKey(t, a, file, "new")
		var warned []string
		for _, l := range out.lines {
			if strings.Contains(l, "agent_key_stays") {
				warned = append(warned, l)
			}
		}
		if want := []string{"devvm: agent_key_stays fingerprint=" + fp("old") + " sock=" + a.Socket()}; !slices.Equal(warned, want) {
			t.Errorf("warned %q, want %q", warned, want)
		}
	})
}

// Launches, and rms with an add after each, at once, with OpenSSH's own
// tools: every add succeeds, and the agent ends with the recorded keys and
// no others, each with the options that the file added last has.
func TestAnyMix(t *testing.T) {
	refuse := filepath.Join(t.TempDir(), "askpass")
	if err := exectest.WriteFile(refuse, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_ASKPASS", refuse) // so a key with --confirm can't sign
	t.Setenv("SSH_ASKPASS_REQUIRE", "force")
	a, tmp := opensshAgent(t)
	for _, name := range []string{"one", "two"} {
		putFile(t, filepath.Join(tmp, name+".pub"), []byte(stubkey.Public(name)+"\n"))
	}
	files := []string{filepath.Join(tmp, "k1"), filepath.Join(tmp, "k2"), filepath.Join(tmp, "k3")}
	for i, file := range files {
		addKey(t, a, file, []string{"one", "two", "two"}[i])
	}
	for round := range 12 {
		if _, code := a.Run(t.Context(), redact.Secret{}, "ssh-add", "-D"); code != 0 {
			t.Fatalf("ssh-add -D: %d", code)
		}
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() {
				other := New(a.Dirs, a.Mounts, &msg.Fake{})
				other.Run = a.Run
				if i < 3 {
					if err := other.Ensure(t.Context()); err != nil {
						t.Errorf("a launch: %s", msg.NamesOf(err))
					}
					return
				}
				file := files[(round+i)%len(files)]
				if err := other.Remove(t.Context(), file); err != nil {
					t.Errorf("an rm: %s", msg.NamesOf(err))
				}
				if err := other.Add(t.Context(), file, AddOptions{Confirm: (round/2+i)%2 == 0}); err != nil {
					t.Errorf("an add: %s", msg.NamesOf(err))
				}
			})
		}
		wg.Wait()
		confirms := map[string]bool{}
		for _, k := range readKeys(t, a) {
			confirms[k.Fingerprint] = k.Confirm
		}
		for _, name := range []string{"one", "two"} {
			_, code := a.Run(t.Context(), redact.Secret{}, "ssh-add", "-T", filepath.Join(tmp, name+".pub"))
			if asks := code != 0; asks != confirms[fp(name)] {
				t.Errorf("round %d: the agent asks before it uses %s: %v, want %v", round, name, asks, !asks)
			}
		}
		file, err := a.read()
		if err != nil {
			t.Fatal(err)
		}
		keys, err := a.held(t.Context())
		if err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		for _, k := range file.Keys {
			if indexHeld(keys, k.Fingerprint) < 0 {
				t.Errorf("round %d: %s isn't loaded", round, k.File)
			}
		}
		if len(keys) != 2 {
			t.Errorf("round %d: the agent holds %d keys, want 2", round, len(keys))
		}
	}
}

// Launches that load the same keys at once, with OpenSSH's own tools, all
// end with every key loaded, and nothing to say.
func TestLaunchesAtOnce(t *testing.T) {
	a, tmp := opensshAgent(t)
	for _, name := range []string{"k1", "k2", "k3"} {
		addKey(t, a, filepath.Join(tmp, name), name)
	}
	for range 10 {
		if _, code := a.Run(t.Context(), redact.Secret{}, "ssh-add", "-D"); code != 0 {
			t.Fatalf("ssh-add -D: %d", code)
		}
		var wg sync.WaitGroup
		said := make([]said, 3)
		for i := range said {
			wg.Go(func() {
				other := New(a.Dirs, a.Mounts, said[i].ui())
				other.Run = a.Run
				if err := other.Ensure(t.Context()); err != nil {
					t.Error(msg.NamesOf(err))
				}
			})
		}
		wg.Wait()
		keys, err := a.held(t.Context())
		if err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		if len(keys) != 3 || len(slices.Concat(said[0].lines, said[1].lines, said[2].lines)) != 0 {
			t.Fatalf("the agent holds %d keys, want 3, and the launches said %+v", len(keys), said)
		}
	}
}

// An ssh-add that a killed devvm left at its question holds the keys' lock,
// so nobody takes its key for one that's gone. Once it has loaded the key,
// the next devvm that uses the agent takes it out.
func TestOrphanLoads(t *testing.T) {
	const name = "DEVVM_TEST_ORPHAN" // set for the add that's killed, which runs in dir
	if os.Getenv(name) != "" {
		a, _, _, _, _ := testAgent(t)
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		a.Dirs.Data = filepath.Join(dir, "data")
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			return run(ctx, filepath.Join(dir, "s"), a.lock, func() io.Writer { return io.Discard }, key, argv...)
		}
		_ = a.Add(t.Context(), filepath.Join(dir, "k"), AddOptions{})
		return
	}
	a, _, _, _, _ := testAgent(t)
	dir, err := os.MkdirTemp("/tmp", "dva.") // a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	a.Dirs.Data = filepath.Join(dir, "data")
	sock := filepath.Join(dir, "s")
	startAgent(t, sock)
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		return run(ctx, sock, a.lock, func() io.Writer { return io.Discard }, key, argv...)
	}
	keygen(t, "-q", "-t", "ed25519", "-N", "secret", "-f", filepath.Join(dir, "k"))
	asking, answer, ask := filepath.Join(dir, "asking"), filepath.Join(dir, "answer"), filepath.Join(dir, "askpass")
	script := "#!/bin/sh\n: > " + asking + "\ni=0\nwhile [ ! -e " + answer + " ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done\necho secret\n"
	if err := exectest.WriteFile(ask, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	add := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOrphanLoads$") //nolint:gosec // this test itself
	add.Dir, add.Env = dir, append(os.Environ(), name+"=1", "TMPDIR="+dir, "SSH_ASKPASS="+ask, "SSH_ASKPASS_REQUIRE=force")
	if err := add.Start(); err != nil {
		t.Fatal(err)
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for range 600 {
			if ok() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("waited in vain for %s", what)
	}
	held := func() int {
		t.Helper()
		keys, err := a.held(t.Context())
		if err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		return len(keys)
	}
	until("the question", func() bool { _, err := os.Stat(asking); return err == nil })
	_ = add.Process.Kill()
	_ = add.Wait()
	if locked, err := platform.LockHeld(a.Dirs.AgentKeysLock()); err != nil || !locked {
		t.Errorf("while ssh-add asks, the keys' lock is held: %v, %v", locked, err)
	}
	putFile(t, answer, nil)
	until("the key", func() bool { return held() == 1 })
	if err := a.Ensure(t.Context()); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if n := held(); n != 0 {
		t.Errorf("the agent still holds %d keys", n)
	}
}

// When agent-keys.json can't be written, the agent gets no key that isn't
// in it: before ssh-add runs, the add fails without running it, and after,
// the new key is taken out again. The old one works either way.
func TestKeysFileNotWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		skiptest.Skip(t, skiptest.Root(), "it needs a folder it can't write in, and root writes in any")
	}
	for _, at := range []string{"-L", "-k"} { // the list, just before the first write, and the load
		a, f, _, tmp, _ := testAgent(t)
		file := filepath.Join(tmp, "k")
		addKey(t, a, file, "old")
		mode := func(m os.FileMode) {
			t.Helper()
			if err := os.Chmod(a.Dirs.Data, m); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { mode(0o700) })
		f.calls = nil
		a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
			if argv[1] == at {
				mode(0o500)
			}
			return f.run(ctx, key, argv...)
		}
		writeKey(t, file, "new")
		if err := a.Add(t.Context(), file, AddOptions{}); !errors.Is(err, os.ErrPermission) {
			t.Errorf("not written at %s: %v", at, err)
		}
		if loaded := slices.Contains(f.calls, "ssh-add -k -t 12h key:new"); loaded != (at == "-k") || !slices.Equal(f.held, []string{"old"}) {
			t.Errorf("not written at %s: calls %q, held %q", at, f.calls, f.held)
		}
		mode(0o700)
		a.Run = f.run
		if err := a.Ensure(t.Context()); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		wantAgent(t, "not written at "+at, a, f, []string{"old"}, map[string]string{file: "old"})
	}
}

// An agent-keys.json that devvm can't read, or a lock it can't take, fails
// what uses the agent and changes nothing in it.
func TestKeysUnusable(t *testing.T) {
	for what, spoil := range map[string]func(a *Agent) error{
		"a file that isn't JSON": func(a *Agent) error { return os.WriteFile(a.Dirs.AgentKeys(), []byte("not JSON"), 0o600) },
		"a file that's a folder": func(a *Agent) error {
			return errors.Join(os.Remove(a.Dirs.AgentKeys()), os.Mkdir(a.Dirs.AgentKeys(), 0o700))
		},
		"a lock that's a folder": func(a *Agent) error {
			return errors.Join(a.save(keysFile{Unwanted: []string{fp("k")}}), os.Remove(a.Dirs.AgentKeysLock()), os.Mkdir(a.Dirs.AgentKeysLock(), 0o700))
		},
	} {
		a, f, out, tmp, _ := testAgent(t)
		file := filepath.Join(tmp, "k")
		addKey(t, a, file, "k")
		if err := spoil(a); err != nil {
			t.Fatal(err)
		}
		f.calls, out.lines = nil, nil
		_, listErr := a.KeyList(t.Context())
		for use, err := range map[string]error{
			"an add": a.Add(t.Context(), file, AddOptions{}), "an rm": a.Remove(t.Context(), file),
			"a launch": a.Ensure(t.Context()), "the list": listErr,
		} {
			if err == nil {
				t.Errorf("%s: %s: no error", what, use)
			}
		}
		if len(f.calls) != 0 || len(out.lines) != 0 || !slices.Equal(f.held, []string{"k"}) {
			t.Errorf("%s: calls %q, said %q, held %q", what, f.calls, out.lines, f.held)
		}
	}
}

// The same with OpenSSH's own ssh-agent and ssh-add: a new key whose
// passphrase nobody gives leaves the old one as it was, a new one that
// loads takes its place, and a key two files have stays until the second
// one goes.
func TestReplaceRealAgent(t *testing.T) {
	a, tmp := opensshAgent(t)
	file, other := filepath.Join(tmp, "k"), filepath.Join(tmp, "other")
	refuse := filepath.Join(t.TempDir(), "askpass")
	if err := exectest.WriteFile(refuse, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_ASKPASS", refuse)
	t.Setenv("SSH_ASKPASS_REQUIRE", "force")
	newKey := func(passphrase string) string {
		t.Helper()
		for _, f := range []string{file, file + ".pub"} {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		keygen(t, "-q", "-t", "ed25519", "-N", passphrase, "-f", file)
		return keygenSays(t, file)
	}
	holds := func(what string, want ...string) {
		t.Helper()
		keys, err := a.held(t.Context())
		if err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		var got []string
		for _, k := range keys {
			got = append(got, k.fingerprint)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the agent holds %q, want %q", what, got, want)
		}
	}
	add := func(file string) {
		t.Helper()
		if err := a.Add(t.Context(), file, AddOptions{Lifetime: Forever}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
	}
	first := newKey("")
	add(file)
	holds("added", first)
	newKey("secret")
	if err := a.Add(t.Context(), file, AddOptions{}); msg.NamesOf(err) != "agent_load_failed key="+file {
		t.Errorf("no passphrase: %s", msg.NamesOf(err))
	}
	holds("no passphrase", first)
	second := newKey("")
	add(file)
	holds("replaced", second)
	if err := os.Link(file, other); err != nil {
		t.Fatal(err)
	}
	add(other)
	if err := a.Remove(t.Context(), file); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	holds("one of two removed", second)
	if err := a.Remove(t.Context(), other); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	holds("both removed")
}
