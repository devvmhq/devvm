// Package sshagent is SSH agent forwarding into project VMs: each VM's
// choice (off; on, the user's own agent; devvm, devvm's own), and devvm's
// own agent, which holds only the keys added to it, so a VM that forwards
// it can never use the user's others.
package sshagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// Section is the name of the SSH agent section in a VM's state.
const Section = "agent"

// InVM is a VM's SSH agent section: its choice, as asked, and what devvm
// made of it.
type InVM struct {
	Mode string `json:"mode,omitempty"` // On, Devvm or Off
	Made Made   `json:"made,omitzero"`
}

// Made is what devvm recorded of a VM's SSH agent forwarding.
type Made struct {
	// Started is the choice devvm last started it with, and that start:
	// "<mode>_<start>", the start a hash of what its backend identifies
	// it by (backend.Run's ID).
	Started string `json:"started,omitempty"`
	// Toggle is set when its backend emulates turning its forwarding on
	// or off, and it was made ready for that, which its starts rely on.
	Toggle bool `json:"toggle,omitempty"`
	// Relayed is set on every start of this devvm's that forwards an
	// agent, through its proxy's relay (paths.Dirs.AgentRelay), one with
	// no agent to relay included, so nothing gives that VM the agent's own
	// socket until its next start. Only an older devvm's start, which
	// forwarded the agent itself, lacks it.
	Relayed bool `json:"relayed,omitempty"`
}

// Of returns a VM's SSH agent section.
func Of(st *state.VM) (InVM, error) { return state.Section[InVM](st, Section) }

// Set sets a VM's SSH agent section, in st alone: inside st.Update.
func Set(st *state.VM, a InVM) error { return state.SetSection(st, Section, a) }

// SetMode sets a VM's choice, in st alone: inside st.Update.
func SetMode(st *state.VM, mode string) error {
	a, err := Of(st)
	if err != nil {
		return err
	}
	a.Mode = mode
	return Set(st, a)
}

// A VM's choices.
const (
	Off   = "off"   // no agent
	On    = "on"    // the user's own (SSH_AUTH_SOCK)
	Devvm = "devvm" // devvm's own
)

// Modes are the choices, as devvm ssh-agent takes them.
var Modes = []string{On, Devvm, Off}

// Mode is a VM's choice: off unless its state says on or devvm.
func Mode(st *state.VM) string {
	a, _ := Of(st)
	switch a.Mode {
	case On, Devvm:
		return a.Mode
	}
	return Off
}

// Forwards reports whether a VM with mode forwards an agent.
func Forwards(mode string) bool { return mode == On || mode == Devvm }

// RecordStart records that devvm started the VM with mode, start
// identifying that start ("" records none), relayed when mode forwards an
// agent (Made.Relayed): this devvm forwards one only through its proxy's
// relay.
func RecordStart(ctx context.Context, st *state.VM, mode, start string) error {
	relayed := Forwards(mode)
	started := ""
	if start != "" {
		started = mode + "_" + startHash(start)
	}
	return st.Update(ctx, func(st *state.VM) error {
		a, err := Of(st)
		if err != nil {
			return err
		}
		a.Made.Started, a.Made.Relayed = started, relayed && started != ""
		return Set(st, a)
	})
}

// Relayed reports whether the VM's current start, start, is one devvm
// recorded forwarding its agent through its proxy's relay: then the VM
// gets the relay or no agent, never the agent's own socket.
func Relayed(st *state.VM, start string) bool {
	a, _ := Of(st)
	return a.Made.Relayed && Recorded(st, start)
}

// Recorded reports whether devvm recorded the VM's current start, start:
// one it didn't, such as one started outside devvm, gets no agent but its
// proxy's relay, never the agent's own socket, as nothing says which
// agent it forwards.
func Recorded(st *state.VM, start string) bool {
	a, _ := Of(st)
	_, h, ok := strings.Cut(a.Made.Started, "_")
	return start != "" && ok && h == startHash(start)
}

// ReachOf is how a running VM whose current start is start gets its
// agent: Relay, its proxy's relay; Raw, the agent's own socket, only for a
// start an older devvm recorded without the relay; or None, for a start
// devvm didn't record, or whose choice forwards none.
func ReachOf(st *state.VM, start string) Reach {
	switch {
	case !Recorded(st, start) || !Forwards(Running(st, start)):
		return None
	case Relayed(st, start):
		return Relay
	}
	return Raw
}

// Reach is how a running VM gets its agent (ReachOf).
type Reach int

// How a running VM gets its agent.
const (
	None  Reach = iota // no agent
	Relay              // its proxy's relay
	Raw                // the agent's own socket: an older devvm's start
)

// Running is the choice a VM runs with, start identifying its current
// start ("" for none): the one devvm recorded for that start, so a change
// waits for the next; else, for a stopped VM or one something else
// started, its choice.
func Running(st *state.VM, start string) string {
	a, _ := Of(st)
	mode, h, ok := strings.Cut(a.Made.Started, "_")
	if start != "" && ok && h == startHash(start) && slices.Contains(Modes, mode) {
		return mode
	}
	return Mode(st)
}

// startHash is a start's identity as a state value holds it.
func startHash(start string) string {
	sum := sha256.Sum256([]byte(start))
	return hex.EncodeToString(sum[:16])
}

// DefaultLifetime is how long devvm's agent keeps a key added without a
// lifetime: the next launch that needs it loads it again.
const DefaultLifetime = "12h"

// Forever is the lifetime of a key the agent keeps until it ends.
const Forever = "forever"

// CheckLifetime refuses a lifetime --lifetime doesn't take: forever, or
// a duration as state.ParseDuration reads one (30m, 8h, 1d, 2w), which
// ssh-add -t takes as it is.
func CheckLifetime(s string) error {
	if s == Forever {
		return nil
	}
	_, err := state.ParseDuration(s)
	return err
}

// Mount is a host folder a project VM mounts.
type Mount struct {
	VM  vmname.VM
	Dir string
}

// Agent is devvm's own SSH agent. New sets every field; tests change them.
type Agent struct {
	Dirs paths.Dirs
	// Run runs an OpenSSH tool (ssh-add, ssh-agent) with devvm's agent as
	// its agent, and returns its output and exit code (127 when it can't
	// run). A key goes to its input, never to a file; with one, ssh-add
	// may ask for its passphrase on the terminal, and its output isn't
	// returned.
	Run func(ctx context.Context, key redact.Secret, argv ...string) (out string, code int)
	// Mounts returns the host folders project VMs mount.
	Mounts func(ctx context.Context) ([]Mount, error)
	// Getenv and LookPath find an ssh-askpass, for --confirm.
	Getenv   func(string) string
	LookPath func(string) (string, error)
	// Reporter is where the agent prints, and the run log ssh-add's
	// output goes to when it asks for a passphrase.
	msg.Reporter
	// lock is the keys' lock while this devvm holds it (lockKeys), for
	// each ssh-add to hold too.
	lock []*os.File
}

// New returns devvm's agent, whose socket is in d's data folder; mounts
// lists what project VMs mount. It prints through r.
func New(d paths.Dirs, mounts func(ctx context.Context) ([]Mount, error), r msg.Reporter) *Agent {
	sock := d.AgentSock()
	a := &Agent{Dirs: d, Mounts: mounts, Getenv: os.Getenv, LookPath: exec.LookPath, Reporter: r}
	a.Run = func(ctx context.Context, key redact.Secret, argv ...string) (string, int) {
		return run(ctx, sock, a.lock, r.LogWriter, key, argv...)
	}
	return a
}

// Socket is the agent's socket, which VMs that forward it get.
func (a *Agent) Socket() string { return a.Dirs.AgentSock() }

// askpassRequire is the variable that tells OpenSSH's tools whether to
// ask through ssh-askpass rather than on the terminal.
const askpassRequire = "SSH_ASKPASS_REQUIRE" //nolint:gosec // a variable's name, no password

// run runs argv with SSH_AUTH_SOCK set to sock; with a key, that's its
// input, and its output goes to log's writer. When devvm's own input is a
// terminal, ssh-add asks for the passphrase there, as it does when it has
// that input itself: with the key as its input, it would look for an
// ssh-askpass wherever DISPLAY is set. The user's own SSH_ASKPASS_REQUIRE
// stays. It runs in /, as devvm's own folder is mostly the project's, which
// a VM writes: ssh-add looks for the certificate of a key on its input at
// the relative path (stdin)-cert.pub. A run with a key holds lock too, until
// it ends: when devvm is killed while ssh-add asks for a passphrase,
// ssh-add goes on without it. ssh-agent, which stays, never gets it.
func run(ctx context.Context, sock string, lock []*os.File, log func() io.Writer, key redact.Secret, argv ...string) (string, int) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // OpenSSH's tools, with devvm's arguments
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "SSH_AUTH_SOCK=") })
	cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+sock)
	cmd.Dir = "/"
	platform.KeepInCleanup(ctx, cmd)
	// ssh-agent leaves its agent running: it gets no pipe to hold open.
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	if key.Empty() {
		cmd.Stdout = &out
	} else {
		cmd.Stdin = strings.NewReader(key.Reveal()) //nolint:forbidigo // the key ssh-add takes, through a pipe
		cmd.Stdout, cmd.Stderr = log(), log()
		cmd.ExtraFiles = lock
		cmd.Env = append(cmd.Env, askOnTerminal(os.Getenv(askpassRequire), term.IsTerminal(int(os.Stdin.Fd())))...)
	}
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return out.String(), ee.ExitCode()
	}
	// With a key, ssh-add may have ended well all the same: what its askpass
	// left running can hold its output open past WaitDelay.
	if err != nil && (key.Empty() || cmd.ProcessState == nil) {
		return out.String(), 127
	}
	return out.String(), 0
}

// askOnTerminal is what tells ssh-add, whose input is a key, to ask on the
// terminal: nothing when devvm has none, or when require, the user's
// SSH_ASKPASS_REQUIRE, says how to ask.
func askOnTerminal(require string, terminal bool) []string {
	if require != "" || !terminal {
		return nil
	}
	return []string{askpassRequire + "=never"}
}

// list returns ssh-add -l's output, for the user, and code: 0 with keys,
// 1 with none, 2 with no agent.
func (a *Agent) list(ctx context.Context) (string, int) {
	return a.Run(ctx, redact.Secret{}, "ssh-add", "-l")
}

// A heldKey is a key the agent holds.
type heldKey struct{ fingerprint, comment, public string } // public: its line in ssh-add -L

// errUnlisted is an agent whose keys ssh-add can't list.
var errUnlisted = errors.New("ssh-add can't list the agent's keys")

// held returns the keys the agent holds, none when it doesn't run. They're
// read from their public halves, as the comment comes last there: it's
// text of the key file's, printed as it is, line breaks and all, and in
// ssh-add -l's lines one can hide the key it belongs to. ssh-add exits 1
// both for an agent with no keys, which it says, and for a list it can't
// read, such as one with too much text for it: that's an error, never no
// keys.
func (a *Agent) held(ctx context.Context) ([]heldKey, error) {
	out, code := a.Run(ctx, redact.Secret{}, "ssh-add", "-L")
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case code == 2, code == 1 && strings.HasPrefix(out, "The agent has no identities."):
		return nil, nil
	case code != 0:
		return nil, msg.AgentListFailed(a.Socket()).Because(errUnlisted)
	}
	var keys []heldKey
	for l := range strings.SplitSeq(out, "\n") {
		if fp := publicFingerprint(l); fp != "" {
			keys = append(keys, heldKey{fp, strings.Join(strings.Fields(l)[2:], " "), l})
		}
	}
	return keys, nil
}

// indexHeld is where the key with this fingerprint is in keys, -1 when it
// isn't.
func indexHeld(keys []heldKey, fingerprint string) int {
	return slices.IndexFunc(keys, func(k heldKey) bool { return k.fingerprint == fingerprint })
}

// start starts the agent unless it runs (a reboot ends it), and reports
// whether it holds keys.
func (a *Agent) start(ctx context.Context) (bool, error) {
	switch _, code := a.list(ctx); code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	case 2: // it doesn't run
	default: // ssh-add ended early: an agent that runs keeps its socket
		return false, cmp.Or(ctx.Err(), error(msg.AgentStartFailed(a.Socket())))
	}
	sock := a.Socket()
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return false, err
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if _, code := a.Run(ctx, redact.Secret{}, "ssh-agent", "-a", sock); code != 0 {
		return false, msg.AgentStartFailed(sock)
	}
	return false, nil
}

// Ensure starts the agent unless it runs, and loads the keys added to it
// that it doesn't hold: after a reboot, and after a key's lifetime ran
// out. A key is loaded only while its file holds the key that was added
// (its fingerprint, pinned when it was added), and isn't in a folder a VM
// mounts; it warns about each one it doesn't load. When the agent's keys
// can't be listed, it warns and loads none, so a launch goes on with what
// the agent holds.
func (a *Agent) Ensure(ctx context.Context) error {
	err := a.ensure(ctx)
	if m, ok := errors.AsType[msg.M](err); ok && errors.Is(err, errUnlisted) {
		a.Warn(m)
		return nil
	}
	return err
}

// ensure is Ensure, but returns an agent whose keys can't be listed as an
// error.
//
// When the agent runs and already holds every recorded key, a launch
// doesn't wait for another devvm, and takes the lock only when it's free
// and there's something left to do under it.
func (a *Agent) ensure(ctx context.Context) error {
	f, err := a.read()
	if err != nil {
		return err
	}
	held, err := a.held(ctx)
	missing := err != nil || slices.ContainsFunc(f.Keys, func(k AddedKey) bool { return indexHeld(held, k.Fingerprint) < 0 })
	if len(f.Keys) == 0 {
		_, code := a.list(ctx)
		missing = code != 0 && code != 1 // the agent itself
	} else if !missing && len(f.Unwanted) == 0 {
		return nil
	}
	return a.whenFree(ctx, missing, func() error { return a.loadAll(ctx) })
}

// loadAll is ensure for a caller that holds the keys' lock.
func (a *Agent) loadAll(ctx context.Context) error {
	if err := a.settle(ctx); err != nil {
		return err
	}
	hasKeys, err := a.start(ctx)
	if err != nil {
		return err
	}
	f, err := a.read()
	if err != nil {
		return err
	}
	if len(f.Keys) == 0 {
		if !hasKeys {
			a.Warn(msg.AgentNoKeys())
		}
		return nil
	}
	held, err := a.held(ctx)
	if err != nil {
		return err
	}
	tried := map[string]bool{}
	for _, k := range f.Keys {
		if !strings.HasPrefix(k.Fingerprint, "SHA256:") {
			a.Warn(msg.AgentKeyUnpinned(k.File))
			continue
		}
		if tried[k.Fingerprint] || indexHeld(held, k.Fingerprint) >= 0 {
			continue
		}
		tried[k.Fingerprint] = true
		if err := a.reload(ctx, f, k.Fingerprint); err != nil {
			return err
		}
	}
	return nil
}

// reload loads the key with this fingerprint again as f records it. When
// several files have it, the one added last decides its options, and the
// others count only when that one can't be loaded. It warns about each file
// that it doesn't load, such as one in a folder a VM mounts. The caller
// holds the keys' lock.
func (a *Agent) reload(ctx context.Context, f keysFile, fingerprint string) error {
	for _, k := range slices.Backward(f.Keys) {
		if k.Fingerprint != fingerprint {
			continue
		}
		vm, err := a.mountedBy(ctx, k.File)
		if err != nil {
			return err
		}
		if vm != "" {
			a.Warn(msg.AgentKeyMounted(k.File, vm))
			continue
		}
		_, err = a.load(ctx, k)
		m, warn := errors.AsType[msg.M](err)
		if !warn {
			return err
		}
		a.Warn(m)
	}
	return nil
}

// maxKey is how long a key file may be: a key of OpenSSH's largest kind,
// RSA with 16,384 bits, takes less than a quarter of it.
const maxKey = 64 << 10

// dropWait is how long devvm waits, once it has loaded a key or failed to,
// for the agent to let go of another: it answers nobody while it asks
// whether a key may be used.
const dropWait = 5 * time.Second

// busyWait is how long a launch waits for another devvm that changes the
// agent's keys (whenFree).
const busyWait = 5 * time.Second

// errNotLoaded is an ssh-add that ended by itself without giving the agent
// its key, such as after a wrong passphrase.
var errNotLoaded = errors.New("ssh-add didn't load the key")

// load loads k's file into the agent with its options, if it's still the
// key with k's fingerprint (any key, with none), and returns its
// fingerprint. The file is read once, into memory, and ssh-add gets the
// key that was checked on its input, and nothing else the file holds
// (readKey): the path may be a name a VM can change (a link to the user's
// main key), or lead to a file a VM wrote. The key is never copied to
// disk, where an interrupted or killed devvm would leave it.
func (a *Agent) load(ctx context.Context, k AddedKey) (string, error) {
	return a.loadNew(ctx, k, func(string) error { return nil })
}

// loadNew is load, which gives loading the key's fingerprint before the
// agent gets the key. An error from loading loads nothing. Any later error
// but errNotLoaded may still have given the agent the key.
func (a *Agent) loadNew(ctx context.Context, k AddedKey, loading func(fingerprint string) error) (string, error) {
	file, pinned := k.File, k.Fingerprint
	data, err := safefile.Read(file, maxKey, safefile.Opts{Follow: true})
	if err != nil {
		return "", msg.AgentLoadFailed(file).Because(err)
	}
	key, err := readKey(redact.NewSecret(string(data)))
	switch {
	case errors.Is(err, errEncrypted):
		return "", msg.AgentKeyNoFingerprint(file)
	case err != nil:
		return "", msg.AgentKeyUnread(file).Because(err)
	case pinned != "" && key.fingerprint != pinned:
		return "", msg.AgentKeyChanged(file)
	}
	// -k: the key alone, no certificate that ssh-add finds beside it.
	argv := []string{"ssh-add", "-k"}
	if k.Confirm {
		argv = append(argv, "-c")
	}
	if life := k.lifetime(); life != Forever {
		argv = append(argv, "-t", life)
	}
	before, err := a.held(ctx)
	if err != nil {
		return "", err
	}
	if err := loading(key.fingerprint); err != nil {
		return "", err
	}
	if key.locked {
		a.Note(msg.AgentKeyPassphrase(file)) // ssh-add's own question names only its input
	}
	switch _, code := a.Run(ctx, key.file, append(argv, "-")...); {
	case code == 0:
	case ctx.Err() != nil:
		return "", ctx.Err()
	case code < 0: // a signal ended it
		return "", msg.AgentLoadFailed(file)
	default:
		return "", msg.AgentLoadFailed(file).Because(errNotLoaded)
	}
	if err := a.checkLoaded(ctx, file, key, before); err != nil {
		return "", err
	}
	return key.fingerprint, nil
}

// mountedBy returns a project VM that mounts a folder holding the file key
// names in the end (a link to a key in a project folder is as readable
// there), or "": both by their physical paths (paths.Physical), and by
// identity (paths.In), so a folder named in another case on a volume that
// ignores it still holds the key.
func (a *Agent) mountedBy(ctx context.Context, key string) (vmname.VM, error) {
	file := paths.Physical(key)
	ms, err := a.Mounts(ctx)
	if err != nil {
		return "", err
	}
	for _, m := range ms {
		if paths.In(file, paths.Physical(m.Dir)) {
			return m.VM, nil
		}
	}
	return "", nil
}

// AddOptions are how devvm ssh-agent add loads a key.
type AddOptions struct {
	Confirm  bool   `json:"confirm,omitempty"`  // the agent asks before each use, through ssh-askpass
	Lifetime string `json:"lifetime,omitempty"` // how long it keeps the key: DefaultLifetime when "", or Forever
}

// Add loads a key into the agent, started first unless it runs, and
// records it with its fingerprint and options, replacing what was recorded
// for it, so it's loaded again when it's needed (replace). A key in a
// folder a VM mounts is refused: that VM could read it.
func (a *Agent) Add(ctx context.Context, file string, o AddOptions) error {
	if fi, err := os.Stat(file); err != nil || !fi.Mode().IsRegular() {
		return msg.AgentKeyNotFound(file)
	}
	key, err := recordedPath(file)
	if err != nil {
		return err
	}
	if o.Confirm && a.Getenv("SSH_ASKPASS") == "" {
		if _, err := a.LookPath("ssh-askpass"); err != nil {
			return msg.AgentConfirmNeedsAskpass()
		}
	}
	if o.Lifetime != "" {
		if err := CheckLifetime(o.Lifetime); err != nil {
			return err
		}
	}
	vm, err := a.mountedBy(ctx, key)
	if err != nil {
		return err
	}
	if vm != "" {
		return msg.AgentKeyMounted(key, vm)
	}
	if err := a.replace(ctx, AddedKey{File: key, AddOptions: o}); err != nil {
		return err
	}
	loaded, err := a.held(ctx)
	if err != nil {
		return err
	}
	comments := make([]string, 0, len(loaded))
	for _, k := range loaded {
		comments = append(comments, k.comment)
	}
	a.Info(msg.AgentHolds(strings.Join(comments, " ")))
	a.Note(msg.AgentHoldsNote())
	return nil
}

// replace loads k's file into the agent, started first unless it runs, and
// records it in place of what was recorded for the file. The key that was
// recorded before leaves the agent only once the new one is there and
// recorded, so one that can't be loaded costs nothing. A key is in
// agent-keys.json before the agent gets it, as an unwanted one until it's
// recorded, so a devvm killed at any point leaves none that the next one
// doesn't know of. One that's recorded with other options is on both lists
// meanwhile, as nothing tells which ones the agent holds it with: unless
// ssh-add ended by itself without loading it, it leaves the agent when the
// add fails, and the next launch loads it as it's recorded.
func (a *Agent) replace(ctx context.Context, k AddedKey) (err error) {
	unlock, err := a.lockKeys(ctx)
	if err != nil {
		return err
	}
	unrecorded := "" // the key ssh-add may have loaded, until it's recorded
	finish := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, dropWait)
		defer cancel()
		var err error
		if unrecorded != "" { // also when agent-keys.json can't be read any more
			_, err = a.takeOut(ctx, []string{unrecorded})
		}
		return cmp.Or(a.settle(ctx), err)
	}
	remove := a.AddCleanup(func(ctx context.Context) {
		if a.Interrupted() {
			_ = finish(ctx)
			unlock()
		}
	})
	var shared []string // the keys that leave the agent for their options alone
	defer func() {
		if a.Interrupted() {
			return // the cleanup finishes, holding the lock
		}
		err = cmp.Or(err, finish(context.WithoutCancel(ctx)))
		if err == nil {
			err = reloadShared(ctx, a, shared)
		}
		remove()
		unlock()
	}()
	if _, err := a.start(ctx); err != nil {
		return err
	}
	f, err := a.read()
	if err != nil {
		return err
	}
	k.Fingerprint, err = a.loadNew(ctx, k, func(fingerprint string) error {
		if f.onlyAs(AddedKey{Fingerprint: fingerprint, AddOptions: k.AddOptions}) {
			return nil
		}
		unrecorded = fingerprint
		if slices.Contains(f.Unwanted, fingerprint) {
			return nil
		}
		return a.save(keysFile{Keys: f.Keys, Unwanted: append(slices.Clone(f.Unwanted), fingerprint)})
	})
	marked := unrecorded != "" && !slices.Contains(f.Unwanted, unrecorded)
	now, readErr := a.read() // an older devvm, which takes no lock, may have changed it
	if errors.Is(err, errNotLoaded) && readErr == nil && marked && now.has(unrecorded) {
		// The agent holds it as before, or not at all.
		readErr = a.save(now.without(unrecorded))
		unrecorded = ""
	}
	if err = cmp.Or(readErr, err); err != nil {
		return err
	}
	f = now
	next := f.with(append(slices.DeleteFunc(slices.Clone(f.Keys), func(o AddedKey) bool { return o.File == k.File }), k), k.Fingerprint)
	if err := a.save(next); err != nil {
		return err
	}
	unrecorded = ""
	shared = slices.DeleteFunc(slices.Clone(next.Unwanted), func(fp string) bool { return !next.has(fp) })
	return nil
}

// reloadShared loads again, as they're recorded, the keys with these
// fingerprints, which just left the agent as a file that had them with
// other options is gone. One that the agent kept is left alone. The caller
// holds the keys' lock.
func reloadShared(ctx context.Context, a *Agent, fingerprints []string) error {
	f, err := a.read()
	if err != nil {
		return err
	}
	for _, fp := range fingerprints {
		if slices.Contains(f.Unwanted, fp) {
			continue
		}
		if err := a.reload(ctx, f, fp); err != nil {
			return err
		}
	}
	return nil
}

// recordedPath is the path the agent's keys file records for file: made
// absolute, its folder's links resolved (paths.PhysicalParent).
func recordedPath(file string) (string, error) {
	key, err := filepath.Abs(file)
	if err != nil {
		return "", err
	}
	return paths.PhysicalParent(key), nil
}

// Remove takes a key added to the agent out of the keys file, so it isn't
// loaded again, and out of the agent, when it runs and holds it. One that's
// also recorded for another file stays, or is loaded again when that file
// has other options. When the agent keeps it, it's recorded again as it
// was. The key file itself, wherever it is, isn't touched, and needn't
// still exist. A key that isn't recorded is refused.
func (a *Agent) Remove(ctx context.Context, file string) error {
	key, err := recordedPath(file)
	if err != nil {
		return err
	}
	unlock, err := a.lockKeys(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := a.settle(ctx); err != nil {
		return err
	}
	f, err := a.read()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(f.Keys, func(k AddedKey) bool { return k.File == key })
	if i < 0 {
		return msg.AgentKeyNotRecorded(file)
	}
	k := f.Keys[i]
	next := f.with(slices.Delete(slices.Clone(f.Keys), i, i+1), "")
	if err := a.save(next); err != nil {
		return err
	}
	if slices.Contains(next.Unwanted, k.Fingerprint) {
		if err := unload(ctx, a, k); err != nil {
			if saveErr := a.save(f); saveErr != nil {
				return saveErr
			}
			return err
		}
		next = next.without(k.Fingerprint)
		if err := a.save(next); err != nil {
			return err
		}
		if next.has(k.Fingerprint) {
			if err := a.reload(ctx, next, k.Fingerprint); err != nil {
				return err
			}
		}
	}
	if j := slices.IndexFunc(next.Keys, func(o AddedKey) bool { return k.Fingerprint != "" && o.Fingerprint == k.Fingerprint }); j >= 0 {
		a.Info(msg.AgentKeyShared(key, next.Keys[j].File))
		return nil
	}
	a.Info(msg.AgentKeyRemoved(key))
	return nil
}

// unload deletes k from the agent if the agent holds it. The key's own
// file isn't read, as it may have changed or be gone.
func unload(ctx context.Context, a *Agent, k AddedKey) error {
	still, err := a.takeOut(ctx, []string{k.Fingerprint})
	if err != nil {
		return err
	}
	if len(still) > 0 {
		return msg.AgentUnloadFailed(k.File)
	}
	return nil
}

// takeOut deletes from the agent the keys it holds with these
// fingerprints, found among the public keys it lists: ssh-add -d gets each
// one on its input. It returns the fingerprints of those that the agent
// still holds then, or all of them, with an error, when it can't tell.
func (a *Agent) takeOut(ctx context.Context, fingerprints []string) (still []string, err error) {
	keys, err := a.held(ctx)
	if err != nil {
		return fingerprints, err
	}
	dropped := true
	for _, k := range keys {
		if slices.Contains(fingerprints, k.fingerprint) {
			dropped = a.drop(ctx, k.public) && dropped
		}
	}
	if dropped {
		return nil, nil
	}
	if keys, err = a.held(ctx); err != nil { // an agent that ended holds none
		return fingerprints, err
	}
	return slices.DeleteFunc(slices.Clone(fingerprints), func(fp string) bool { return indexHeld(keys, fp) < 0 }), nil
}

// drop deletes from the agent the key whose public half's line is public,
// and reports whether it did.
func (a *Agent) drop(ctx context.Context, public string) bool {
	_, code := a.Run(ctx, redact.NewSecret(public+"\n"), "ssh-add", "-d", "-")
	return code == 0
}

// checkLoaded checks that the agent, which held before, now lists key,
// just loaded from file, by the fingerprint that devvm records: unload
// finds it by that alone. When it doesn't, whatever else is new in the
// agent is taken out again, but not a key that's recorded, which an older
// devvm, as it takes no lock, may have added meanwhile. When the agent held
// key before, that it's listed says nothing of this load, so there it fails
// on anything else that's new, and key stays. Elsewhere, something else
// that's new isn't this load's: the user may have added it to the agent's
// socket.
func (a *Agent) checkLoaded(ctx context.Context, file string, key sshKey, before []heldKey) error {
	failed := msg.AgentLoadFailed(file)
	after, err := a.held(ctx)
	if errors.Is(err, errUnlisted) { // key's comment, when the list can be read without it
		a.drop(ctx, key.public)
		failed = msg.AgentKeyUnlisted(file)
		after, err = a.held(ctx)
	}
	if err != nil {
		return err
	}
	f, err := a.read()
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(slices.Clone(after), func(k heldKey) bool {
		return k.fingerprint == key.fingerprint || indexHeld(before, k.fingerprint) >= 0 || f.has(k.fingerprint)
	})
	again := indexHeld(before, key.fingerprint) >= 0
	if indexHeld(after, key.fingerprint) >= 0 && (!again || len(others) == 0) {
		return nil
	}
	for _, k := range others {
		a.drop(ctx, k.public)
	}
	return failed
}

// Keys writes to w the keys the agent holds, as ssh-add -l lists them,
// loading those it lacks first, then each key added to it: its file, its
// fingerprint and how it's loaded. With none added, it writes nothing and
// doesn't start the agent.
func (a *Agent) Keys(ctx context.Context, w io.Writer) error {
	keys, err := a.KeyList(ctx)
	if err != nil || len(keys) == 0 {
		return err
	}
	out, _ := a.list(ctx)
	if _, err := io.WriteString(w, msg.Printable(out)); err != nil { // comments are a key file's text
		return err
	}
	for _, k := range keys {
		line := k.File + ": " + k.Fingerprint
		if k.Confirm {
			line += " confirm"
		}
		if _, err := io.WriteString(w, line+" lifetime="+k.Lifetime+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// ListedKey is a key added to devvm's own agent, as devvm ssh-agent
// --json lists it.
type ListedKey struct {
	File        string // the key file
	Fingerprint string // its fingerprint when added, "" if unknown
	Confirm     bool   // the agent asks before each use
	Lifetime    string // how long the agent keeps it once loaded: 12h, forever
	Loaded      bool   // the agent holds it now
}

// KeyList returns the keys added to the agent, loading those it lacks
// first, each with whether the agent holds it. With none added, it
// returns none and doesn't start the agent.
func (a *Agent) KeyList(ctx context.Context) ([]ListedKey, error) {
	f, err := a.read()
	if err != nil {
		return nil, err
	}
	switch {
	case len(f.Keys) > 0:
	case len(f.Unwanted) > 0:
		return nil, a.whenFree(ctx, false, func() error { return a.settle(ctx) })
	default:
		return nil, nil
	}
	if err := a.ensure(ctx); err != nil {
		return nil, err
	}
	loaded, err := a.held(ctx)
	if err != nil {
		return nil, err
	}
	if f, err = a.read(); err != nil { // another devvm may have changed it meanwhile
		return nil, err
	}
	listed := make([]ListedKey, 0, len(f.Keys))
	for _, k := range f.Keys {
		listed = append(listed, ListedKey{
			File: k.File, Fingerprint: k.Fingerprint, Confirm: k.Confirm, Lifetime: k.lifetime(),
			Loaded: indexHeld(loaded, k.Fingerprint) >= 0,
		})
	}
	return listed, nil
}
