package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/tools"
)

// Each agent's settings folders reach a VM as one mount, the store's
// agentShare of the agent, which holds them and nothing else: its settings
// files, whose copies in a VM have their secrets taken out, are beside it.
// devvm 0.2.1 and older kept the folders beside the files and mounted each
// one, so a store of theirs is copied into agentShare (agentMove) and the
// old folders go once no running VM mounts them (agentFolders.retire).

// AgentMounts returns the host folders a VM with these shared tools
// mounts: agentShare of each of its agents that devvm's store has. One it
// leaves out (agentMounts) gets a warning.
func (e Launch) AgentMounts(tools []string) []string {
	dirs, left := agentMounts(e.Dirs, tools)
	for _, m := range left {
		e.Warn(m)
	}
	return dirs
}

// agentMounts returns the folders of devvm's store a VM with these shared
// tools mounts (AgentMounts), at most one for each agent, and why it leaves
// out each other one there is: a comma in its path, on every backend, as
// Lima splits mount options on commas; a link on its path, which the mount
// would follow; or an entry that isn't one of the agent's settings folders
// (strays), as the VM would read it whole, a settings file's secrets
// included. It's the one list every mount of them comes from.
func agentMounts(d paths.Dirs, tools []string) (dirs []string, left []msg.M) {
	for _, a := range image.AgentsOf(tools) {
		share := agentShare(d, a)
		out, err := strays(d, a)
		link, linked := errors.AsType[storeLink](err)
		switch {
		case linked:
			left = append(left, msg.AgentDirsLink(link.path).Because(err))
		case errors.Is(err, fs.ErrNotExist):
			// The store has nothing of the agent.
		case err != nil:
			left = append(left, msg.AgentDirsUnread(share, err.Error()).Because(err))
		case len(out) > 0:
			left = append(left, msg.AgentDirsStray(agents.Of(a).Display, share, shownList(out)))
		case strings.Contains(share, ","):
			left = append(left, msg.AgentDirComma(share))
		default:
			dirs = append(dirs, share)
		}
	}
	return dirs, left
}

// strays returns the entries of agentShare that aren't one of the agent's
// settings folders, nor a folder on the way to one, by their paths in it:
// any file or link there, such as a settings file put there by hand, or
// another folder. What's in a settings folder is the user's, and macOS's
// .DS_Store, which holds only how Finder shows a folder, isn't one. No
// folder there is an error that matches fs.ErrNotExist.
func strays(d paths.Dirs, agent string) ([]string, error) {
	root, err := openStoreDir(d.Config, agentShare(d, agent))
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, fs.ErrNotExist
	}
	defer func() { _ = root.Close() }()
	var out []string
	var look func(dir string) error
	look = func(dir string) error {
		es, err := fs.ReadDir(root.FS(), dir) //nolint:forbidigo // the agent store, in devvm's config folder
		if err != nil {
			return err
		}
		for _, e := range es {
			p := path.Join(dir, e.Name())
			switch {
			case finderFile(e), e.IsDir() && isAgentDir(agent, p):
			case e.IsDir() && aboveAgentDir(agent, p):
				if err := look(p); err != nil {
					return err
				}
			default:
				out = append(out, p)
			}
		}
		return nil
	}
	return out, look(".")
}

// isAgentDir reports whether rel, relative to the home folder, is one of
// the agent's settings folders itself: one of its Dirs, or a WholeFolder
// agent's folder's subfolder (folderSetting).
func isAgentDir(agent, rel string) bool {
	d := agents.Of(agent)
	name, in := strings.CutPrefix(rel, d.Folder+"/")
	return slices.Contains(d.Dirs, rel) || d.WholeFolder && in && !strings.Contains(name, "/") && folderSetting(d, name)
}

// aboveAgentDir reports whether rel is a folder on the way to one of the
// agent's settings folders.
func aboveAgentDir(agent, rel string) bool {
	d := agents.Of(agent)
	return slices.ContainsFunc(d.Dirs, func(p string) bool { return strings.HasPrefix(p, rel+"/") }) ||
		d.WholeFolder && strings.HasPrefix(d.Folder+"/", rel+"/")
}

// finderFile reports whether e is macOS's .DS_Store.
func finderFile(e fs.DirEntry) bool { return e.Name() == ".DS_Store" && e.Type().IsRegular() }

// updateAgentDirs says how an existing VM's agent folder mounts change to
// match the store's (agentMounts), which an agent's first import adds to,
// from in, its instance: once for a VM whose agents' folders an older devvm
// mounted one by one (oldAgentMount), else by name. Each start of a stopped
// VM mounts the store's (starter.start): a stopped VM's change as its
// launch starts it, a running one's at its next start (later), which
// bringUp offers to make now, with whatever else waits for it, in its one
// question (restartForNextStart).
func (e Launch) updateAgentDirs(st *state.VM, in backend.Instance) (later bool) {
	vm := st.Name()
	running := in.Status == backend.StatusRunning
	want := e.AgentMounts(tools.Names(st))
	added := missing(want, in.AgentDirs)
	removed := missing(in.AgentDirs, want)
	if len(added) == 0 && len(removed) == 0 {
		return false
	}
	switch {
	case len(want) > 0 && slices.ContainsFunc(removed, func(p string) bool { return oldAgentMount(e.Dirs, p) }):
		if running {
			e.Warn(msg.AgentDirsOneMountLater(vm))
		} else {
			e.Info(msg.AgentDirsOneMount(vm))
		}
	default:
		if len(added) > 0 {
			e.Warn(msg.AgentDirsAdded(shownList(added), vm))
		}
		if len(removed) > 0 {
			e.Warn(msg.AgentDirsRemoved(shownList(removed), vm))
		}
	}
	if running {
		return true
	}
	e.Info(msg.MountsUpdated(vm))
	return false
}

// oldAgentMount reports whether p, a folder a VM mounts, is an agent's
// settings folder where devvm 0.2.1 and older kept it: in the agent's
// store, beside agentShare.
func oldAgentMount(d paths.Dirs, p string) bool {
	return slices.ContainsFunc(agents.Names(), func(a string) bool {
		return paths.Within(p, agentStore(d, a)) && !paths.Within(p, agentShare(d, a))
	})
}

// missing returns what of a isn't in b.
func missing(a, b []string) []string {
	var out []string
	for _, s := range a {
		if !slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}

// agentMove moves the settings folders that an older devvm, or the user by
// hand, put beside an agent's settings files into agentShare. It copies
// them, never renames them: a running VM mounts each old folder by the path
// it had at its start, and macOS's vz refuses a folder renamed under it.
//
// A kill at any step leaves each folder whole in the old place, the new one
// or both. A copy is written into a staging folder of the agent's store
// (storeStage), which no VM mounts, and reaches agentShare in one rename.
// The store's record (state.AgentsMoved) has what each old folder held when
// it was copied, so devvm deletes one only while it still holds that: a
// folder changed since, as by a user who went back to 0.2.1, stays.
//
// Its caller holds the store's lock (lockStore) for all but needed and
// retirable.
type agentMove struct {
	dirs paths.Dirs
	msg.Reporter
	// step, when set, runs after each change on disk, where a test looks at
	// what a kill there leaves.
	step func()
}

// logLine writes line to r's run log.
func logLine(r msg.Reporter, line string) { _, _ = io.WriteString(r.LogWriter(), "devvm: "+line+"\n") }

func (m agentMove) changed() {
	if m.step != nil {
		m.step()
	}
}

// oldDirs are the agent's settings folders beside its settings files: those
// there (rels), relative to the home folder, and each link on the way to
// one (links), which devvm doesn't follow, as it could lead to any folder
// of this machine's.
type oldDirs struct{ rels, links []string }

func (m agentMove) old(agent string) (oldDirs, error) {
	var o oldDirs
	config, store := m.dirs.Config, agentStore(m.dirs, agent)
	at, err := filepath.Rel(config, store)
	if err != nil {
		return o, err
	}
	lstat := func(p string) (fs.FileInfo, error) { return os.Lstat(filepath.Join(config, p)) }
	for _, rel := range agentDirs(store, agent) {
		fi, err := walkStore(config, filepath.Join(at, filepath.FromSlash(rel)), lstat, nil)
		if l, ok := errors.AsType[storeLink](err); ok {
			if !slices.Contains(o.links, l.path) {
				o.links = append(o.links, l.path)
			}
			continue
		} else if err != nil {
			return o, err
		}
		if fi != nil {
			o.rels = append(o.rels, rel)
		}
	}
	return o, nil
}

// needed reports whether run has anything to do for the agent: its store
// has settings but no agentShare, folders beside them that aren't recorded
// as copied, or what a killed move left.
func (m agentMove) needed(ctx context.Context, agent string) (bool, error) {
	o, err := m.old(agent)
	if err != nil || len(o.links) > 0 || m.has(agent, func(name string) bool { return strings.HasPrefix(name, movePrefix) }) {
		return true, err
	}
	if _, err := os.Lstat(agentShare(m.dirs, agent)); errors.Is(err, fs.ErrNotExist) {
		return m.hasSettings(agent), nil
	} else if err != nil {
		return false, err
	}
	gone, err := m.goneOf(agent, o.rels)
	if err != nil || len(gone) > 0 {
		return true, err
	}
	done, _, err := m.retirable(ctx, agent)
	return len(done) < len(o.rels), err
}

// recorded returns what each of the agent's old folders held when it was
// copied into agentShare as it is now: none when the record is of another
// one, as when an older devvm's import took that out and the user made
// one by hand, which doesn't have the copies.
func (m agentMove) recorded(agent string) (map[string]string, error) {
	all, err := state.ReadAgentsMoved(m.dirs)
	was := all[agent]
	if err != nil || len(was.Hashes) == 0 {
		return nil, err
	}
	// By its real path: devvm's config folder can be a link, through which
	// SameFolder takes no folder on a disk that macOS numbered anew.
	share, err := filepath.EvalSymlinks(agentShare(m.dirs, agent))
	if err != nil {
		return nil, nil //nolint:nilerr // none is there
	}
	id, err := platform.FolderID(share)
	if err != nil || !platform.SameFolder(share, was.Dirs, share, id) {
		return nil, nil //nolint:nilerr // one that can't be told from another
	}
	return was.Hashes, nil
}

// setRecorded records hashes as what the old folders held when they were
// copied into agentShare as it is now.
func (m agentMove) setRecorded(agent string, hashes map[string]string) error {
	id, err := platform.FolderID(agentShare(m.dirs, agent))
	if err != nil {
		return err
	}
	return state.SetAgentMoved(m.dirs, agent, state.AgentMoved{Dirs: id, Hashes: hashes})
}

// goneOf returns the agent's recorded folders that aren't among rels, its
// old folders: a kill after retire took one out leaves its hash, which a
// folder an older devvm writes there later mustn't match.
func (m agentMove) goneOf(agent string, rels []string) ([]string, error) {
	all, err := state.ReadAgentsMoved(m.dirs)
	var gone []string
	for rel := range all[agent].Hashes {
		if !slices.Contains(rels, rel) {
			gone = append(gone, rel)
		}
	}
	return gone, err
}

// hasSettings reports whether the agent's store has anything but what a
// killed import, save or move left.
func (m agentMove) hasSettings(agent string) bool {
	return m.has(agent, func(name string) bool { return !staging(name) })
}

// has reports whether the agent's store has an entry whose name is one.
func (m agentMove) has(agent string, is func(name string) bool) bool {
	es, _ := os.ReadDir(agentStore(m.dirs, agent))
	return slices.ContainsFunc(es, func(e fs.DirEntry) bool { return is(e.Name()) })
}

// movePrefix starts the name of a move's staging folder in an agent's
// store, as stagePrefix does an import's or a save's. The next start takes
// out what a killed move left, which is only ever a copy of an old folder,
// or one that was going.
const movePrefix = ".devvm-move-"

// stage makes a staging folder for a move of the agent's folders.
func (m agentMove) stage(agent string) (*storeStage, error) {
	return newStage(m.Reporter, m.dirs.Config, agentStore(m.dirs, agent), agent, movePrefix)
}

// run makes the agent's agentShare, with a copy of each old folder, when
// its store has settings and no agentShare yet. Once there's one, it adds
// each old folder it lacks, as one the user just made there. It returns
// what the user should know: a link it didn't follow, and an old folder
// changed since it was copied, which it leaves as it is, as agentShare's is
// the one VMs get.
func (m agentMove) run(ctx context.Context, agent string) ([]msg.M, error) {
	store, share := agentStore(m.dirs, agent), agentShare(m.dirs, agent)
	// Only a move's own: one an import or a save kept, as it couldn't put
	// the store back, holds settings for the user to copy.
	if err := sweepStages(m.dirs.Config, store, movePrefix); err != nil {
		if _, linked := errors.AsType[storeLink](err); linked {
			return nil, err
		}
		// It holds only copies, or folders that were going, so it never
		// keeps a VM from starting.
		logLine(m, "taking out what a killed run left in "+store+": "+err.Error())
	}
	if !m.hasSettings(agent) {
		return nil, nil
	}
	o, err := m.old(agent)
	if err != nil {
		return nil, err
	}
	var say []msg.M
	for _, l := range o.links {
		say = append(say, msg.AgentDirsLink(l))
	}
	root, err := openStoreDir(m.dirs.Config, share)
	if err != nil {
		return say, err
	}
	if root == nil {
		if err := m.first(ctx, agent, o.rels); err != nil {
			return say, err
		}
		return say, sayHeldKeys(ctx, m, agent)
	}
	_ = root.Close()
	gone, err := m.goneOf(agent, o.rels)
	if err != nil {
		return say, err
	}
	if err := m.forget(agent, gone); err != nil {
		return say, err
	}
	was, err := m.recorded(agent)
	if err != nil {
		return say, err
	}
	moved := false
	for _, rel := range o.rels {
		// agentShare is whole without it, so it keeps no VM from starting.
		now, err := m.hash(ctx, agent, rel)
		if ctx.Err() != nil {
			return say, ctx.Err()
		} else if err != nil {
			say = append(say, m.unread(agent, rel, err))
			continue
		}
		held, known := was[rel]
		if now == held {
			continue
		}
		copied, err := m.later(ctx, agent, rel, now, known && held == unreadHash)
		if err != nil {
			return say, err
		}
		moved = moved || copied
		if !copied {
			at := filepath.FromSlash(rel)
			say = append(say, msg.AgentDirsOlder(filepath.Join(share, at), filepath.Join(store, at)))
		}
	}
	if moved {
		return say, sayHeldKeys(ctx, m, agent)
	}
	return say, nil
}

// sayHeldKeys is warnHeldKeys once m has copied the agent's folders: said
// whichever agents the VM has, as no later run copies them again. Only an
// interrupt is an error, as what it can't read keeps no VM from starting.
func sayHeldKeys(ctx context.Context, m agentMove, agent string) error {
	err := warnHeldKeys(ctx, m.dirs, m, agent)
	if err != nil && ctx.Err() == nil {
		logLine(m, "looking for keys in "+agentStore(m.dirs, agent)+": "+err.Error())
	}
	return ctx.Err()
}

// unread is the message for the old folder rel, which couldn't be read for
// err once there was an agentShare.
func (m agentMove) unread(agent, rel string, err error) msg.M {
	return msg.AgentDirsOldUnread(filepath.Join(agentStore(m.dirs, agent), filepath.FromSlash(rel)), err.Error()).Because(err)
}

// first makes agentShare with a copy of each of rels, all in one rename, so
// one that devvm made is always whole. What they held is recorded after it,
// never before: a record with no copy would let retire delete the only one
// of each. A kill between the two leaves each folder and its copy the same,
// which the next run finds (later).
func (m agentMove) first(ctx context.Context, agent string, rels []string) error {
	s, err := m.stage(agent)
	if err != nil {
		return err
	}
	defer s.discard()
	staged := path.Join(s.tmp, paths.AgentDirsName)
	if err := s.root.MkdirAll(staged, 0o700); err != nil {
		return err
	}
	hashes := map[string]string{}
	for _, rel := range rels {
		if hashes[rel], err = m.hash(ctx, agent, rel); err != nil {
			return err
		}
		if err := m.copy(ctx, s, agent, rel); err != nil {
			return err
		}
	}
	m.changed()
	if err := s.place(func() error { return s.root.Rename(staged, paths.AgentDirsName) }); err != nil {
		return err
	}
	m.changed()
	defer m.changed()
	return m.setRecorded(agent, hashes)
}

// later sees to the old folder rel, which holds now and isn't recorded so,
// once there's an agentShare, and reports whether agentShare has it all:
// copied now as agentShare lacks it, or the same as agentShare's. One that
// an import replaced (replaced) isn't copied, and nor is one with a file in
// its place in agentShare, which agentMounts names. It records a folder
// only once it's in agentShare, as first does.
func (m agentMove) later(ctx context.Context, agent, rel, now string, replaced bool) (bool, error) {
	at := filepath.Join(agentShare(m.dirs, agent), filepath.FromSlash(rel))
	have, err := openStoreDir(m.dirs.Config, at)
	if err != nil {
		return false, err
	}
	if have == nil {
		if _, err := os.Lstat(at); replaced || err == nil || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		// Recorded only once it's added: a record without a copy would let
		// retire delete the only one.
		if err := m.add(ctx, agent, rel); err != nil {
			return false, err
		}
		return true, m.record(agent, rel, now)
	}
	defer func() { _ = have.Close() }()
	root, err := m.open(agent, rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	want, err := treeHash(ctx, root, rel, m.edit(agent, rel))
	if err != nil {
		return false, err
	}
	got, err := treeHash(ctx, have, rel, moved{})
	if err != nil || got != want {
		return false, err
	}
	return true, m.record(agent, rel, now)
}

// add puts a copy of the old folder rel into agentShare, which lacks it.
func (m agentMove) add(ctx context.Context, agent, rel string) error {
	s, err := m.stage(agent)
	if err != nil {
		return err
	}
	defer s.discard()
	if err := m.copy(ctx, s, agent, rel); err != nil {
		return err
	}
	defer m.changed()
	return s.place(func() error {
		to := path.Join(paths.AgentDirsName, rel)
		if err := s.root.MkdirAll(path.Dir(to), 0o700); err != nil {
			return err
		}
		return s.root.Rename(path.Join(s.tmp, to), to)
	})
}

// record sets what the old folder rel is recorded as holding.
func (m agentMove) record(agent, rel, hash string) error {
	was, err := m.recorded(agent)
	if err != nil {
		return err
	}
	hashes := map[string]string{rel: hash}
	for r, h := range was {
		if r != rel {
			hashes[r] = h
		}
	}
	return m.setRecorded(agent, hashes)
}

// replaced records every old folder of the agent as it is now, so each goes
// once no running VM mounts it, as an import, which replaces all that the
// store has of the agent, says. One it can't read stays, recorded as
// unreadHash, so each launch names it (run) and none copies it into
// agentShare once it can be read.
func (m agentMove) replaced(ctx context.Context, agent string) error {
	o, err := m.old(agent)
	if err != nil {
		return err
	}
	var errs []error
	for _, rel := range o.rels {
		hash, err := m.hash(ctx, agent, rel)
		if err != nil {
			hash = unreadHash
		}
		errs = append(errs, err, m.record(agent, rel, hash))
	}
	return errors.Join(errs...)
}

// unreadHash is recorded for an old folder that couldn't be read: no
// folder's treeHash, so retire never deletes it.
const unreadHash = ""

// open opens the old folder rel as a root, through devvm's config folder
// (openStoreDir).
func (m agentMove) open(agent, rel string) (*os.Root, error) {
	root, err := openStoreDir(m.dirs.Config, filepath.Join(agentStore(m.dirs, agent), filepath.FromSlash(rel)))
	if err == nil && root == nil {
		err = errors.New(rel + " changed while devvm read it")
	}
	return root, err
}

// hash is what the old folder rel holds (treeHash).
func (m agentMove) hash(ctx context.Context, agent, rel string) (string, error) {
	root, err := m.open(agent, rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	h, err := treeHash(ctx, root, rel, moved{})
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", filepath.Join(agentStore(m.dirs, agent), filepath.FromSlash(rel)), err)
	}
	return h, nil
}

// moved is how an old folder's entries that name the store's folders by
// path read in agentShare. Its zero value changes nothing.
type moved struct {
	// file is a file's data, at in below the folder, for one at its top: nil
	// for a folder whose files are all copied as they are.
	file func(in string, data []byte) []byte
	// link is where the link at in below the folder leads, which leads to
	// target in the old one: nil for as it does.
	link func(in, target string) string
}

// edit is how the old folder rel's entries read in agentShare, with the
// store's folders named where VMs mount them now: Claude Code's plugin
// records (claudePlugins), and a link that would lead elsewhere from
// agentShare, or into an old folder of any agent's, as only a hand-made
// store has (movedLink).
func (m agentMove) edit(agent, rel string) moved {
	store, share := agentStore(m.dirs, agent), agentShare(m.dirs, agent)
	e := moved{link: func(in, target string) string {
		at := path.Join(rel, path.Dir(in))
		return movedLink(m.dirs, filepath.Join(store, filepath.FromSlash(at)), filepath.Join(share, filepath.FromSlash(at)), target)
	}}
	if _, seed := agents.SeedOf(rel); seed {
		folder := agents.Of(agent).Folder
		e.file = func(in string, data []byte) []byte {
			return claudePlugins(agent, strings.TrimPrefix(rel, folder+"/")+"/"+in, data, filepath.Join(store, folder), filepath.Join(share, folder))
		}
	}
	return e
}

// movedLink is where a link in the folder was, which leads to target,
// leads once it's in the folder now: to the same place, or to where
// agentShare has it when that's in an agent's old folder, and as it's
// written when that still leads there.
func movedLink(d paths.Dirs, was, now, target string) string {
	to, from := target, target
	if !filepath.IsAbs(target) {
		to, from = filepath.Join(was, target), filepath.Join(now, target)
	}
	to = filepath.Clean(to)
	for _, a := range agents.Names() {
		store := agentStore(d, a)
		in, err := filepath.Rel(store, to)
		if err != nil || !filepath.IsLocal(in) {
			continue
		}
		in = filepath.ToSlash(in)
		// A settings file stays, though opencode's could be a folder by its name.
		if !slices.Contains(agentFiles(store, a), in) {
			to = filepath.Join(store, filepath.FromSlash(storeRel(a, in, true)))
		}
		break
	}
	if filepath.Clean(from) == to {
		return target
	}
	if !filepath.IsAbs(target) {
		if rel, err := filepath.Rel(now, to); err == nil {
			return rel
		}
	}
	return to
}

// target is where the link at p in root leads, as e has it.
func (e moved) target(root *os.Root, p string) (string, error) {
	target, err := root.Readlink(p)
	if err == nil && e.link != nil {
		target = e.link(p, target)
	}
	return target, err
}

// copy copies the old folder rel into s's staging folder, at its path in
// agentShare: each file a clone where the file system makes one
// (platform.CloneFileIn), with its owner's execute bit and no other user's
// write, and each link as a link.
func (m agentMove) copy(ctx context.Context, s *storeStage, agent, rel string) error {
	root, err := m.open(agent, rel)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	to := path.Join(s.tmp, paths.AgentDirsName, rel)
	if err := s.root.MkdirAll(to, 0o700); err != nil {
		return err
	}
	edit := m.edit(agent, rel)
	return eachEntry(ctx, root, rel, func(p string, fi fs.FileInfo) error {
		m.changed()
		at := path.Join(to, p)
		switch {
		case fi.IsDir():
			return s.root.Mkdir(at, 0o700)
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := edit.target(root, p)
			if err != nil {
				return err
			}
			return s.root.Symlink(target, at)
		}
		mode := fi.Mode().Perm()&0o755 | 0o600
		f, err := root.Open(p) //nolint:forbidigo // the agent store, in devvm's config folder
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if edit.file == nil || strings.Contains(p, "/") {
			return platform.CloneFileIn(s.root, at, f, mode)
		}
		data, err := readStoreOpen(f)
		if err != nil {
			return err
		}
		return state.WriteFileIn(s.root, at, edit.file(p, data), mode)
	})
}

// readStoreOpen reads f, an open file of the store, whole.
func readStoreOpen(f *os.File) ([]byte, error) {
	sf, err := safefile.Checked(f, safefile.Opts{})
	if err != nil {
		return nil, err
	}
	return sf.ReadAll(storeFileMax)
}

// treeHash is a hash of what's in root, the agents' settings folder rel:
// each folder, file and link by its path, each file's data and whether its
// owner may run it, and where each link leads, as edit has them. Times and
// other modes aren't in it, so a copy's is the same.
func treeHash(ctx context.Context, root *os.Root, rel string, edit moved) (string, error) {
	h := sha256.New()
	err := eachEntry(ctx, root, rel, func(p string, fi fs.FileInfo) error {
		switch {
		case fi.IsDir():
			_, err := fmt.Fprintf(h, "dir %q\n", p)
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := edit.target(root, p)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(h, "link %q %q\n", p, target)
			return err
		}
		f, err := root.Open(p) //nolint:forbidigo // the agent store, in devvm's config folder
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		sum := sha256.New()
		if edit.file == nil || strings.Contains(p, "/") {
			_, err = io.Copy(sum, f)
		} else if data, rerr := readStoreOpen(f); rerr == nil {
			_, err = sum.Write(edit.file(p, data))
		} else {
			err = rerr
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(h, "file %q %t %x\n", p, fi.Mode()&0o100 != 0, sum.Sum(nil))
		return err
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// eachEntry calls fn for each folder, file and link in root, the agents'
// settings folder rel, a folder before what's in it, in an order of their
// names: but what is each machine's own (agents.MachineOwn), which no VM
// gets, macOS's .DS_Store, and sockets and the like. It ends with ctx.
func eachEntry(ctx context.Context, root *os.Root, rel string, fn func(p string, fi fs.FileInfo) error) error {
	store := root.FS() //nolint:forbidigo // the agent store, in devvm's config folder
	return fs.WalkDir(store, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case p == ".":
			return nil
		case agents.MachineOwn(rel + "/" + p):
			return skipEntry(d)
		case finderFile(d), !d.IsDir() && !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0:
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return fn(p, fi)
	})
}

// retirable returns the agent's old folders that agentShare has and that
// still hold what they did when they were copied, and why it can't tell of
// each one it can't read (unread), which stays.
func (m agentMove) retirable(ctx context.Context, agent string) (rels []string, unread []msg.M, err error) {
	was, err := m.recorded(agent)
	if err != nil {
		return nil, nil, err
	}
	o, err := m.old(agent)
	if err != nil {
		return nil, nil, err
	}
	for _, rel := range o.rels {
		hash, err := m.hash(ctx, agent, rel)
		switch {
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		case err != nil:
			unread = append(unread, m.unread(agent, rel, err))
		case hash == was[rel]:
			rels = append(rels, rel)
		}
	}
	return rels, unread, nil
}

// retire deletes each of the agent's old folders that's retirable and that
// no VM mounts, and returns their paths: renamed into a staging folder
// first, so a kill leaves it whole or gone, never part of it, which would
// read as changed. The folders above it go once they're empty. One it can't
// delete stays, in kept with why, and the others go.
func (m agentMove) retire(ctx context.Context, agent string, mounted func(dir string) bool) (gone []string, kept []msg.M, err error) {
	store := agentStore(m.dirs, agent)
	rels, _, err := m.retirable(ctx, agent)
	rels = slices.DeleteFunc(rels, func(rel string) bool { return mounted(filepath.Join(store, filepath.FromSlash(rel))) })
	if err != nil || len(rels) == 0 {
		return nil, nil, err
	}
	s, err := m.stage(agent)
	if err != nil {
		return nil, nil, err
	}
	defer s.discard()
	if err := s.root.MkdirAll(path.Join(s.tmp, asideDir), 0o700); err != nil {
		return nil, nil, err
	}
	var went []string
	for _, rel := range rels {
		at := filepath.Join(store, filepath.FromSlash(rel))
		err := m.deletable(ctx, agent, rel)
		if err == nil {
			err = s.place(func() error { return s.moveAside(rel) })
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return gone, kept, errors.Join(context.Canceled, m.forget(agent, went))
		}
		if err != nil {
			kept = append(kept, msg.TempKept(at, err.Error()).Because(err))
			continue
		}
		m.changed()
		gone, went = append(gone, at), append(went, rel)
		for p := path.Dir(rel); p != "."; p = path.Dir(p) {
			if s.root.Remove(p) != nil {
				break // it still holds something
			}
		}
	}
	return gone, kept, m.forget(agent, went)
}

// deletable makes the old folder rel one that can be moved and deleted: it
// gives the user back each folder, itself included, that they took their
// own write or search from, and takes off macOS's locks
// (platform.Unlock), as agentShare has all it holds.
func (m agentMove) deletable(ctx context.Context, agent, rel string) error {
	root, err := m.open(agent, rel)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	free := func(p string, fi fs.FileInfo) error {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		f, err := root.Open(p) //nolint:forbidigo // the agent store, in devvm's config folder
		if err != nil {
			return err
		}
		err = platform.Unlock(f)
		_ = f.Close() // only read
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o700 == 0o700 {
			return err
		}
		return root.Chmod(p, fi.Mode().Perm()|0o700)
	}
	fi, err := root.Stat(".")
	if err != nil {
		return err
	}
	if err := free(".", fi); err != nil {
		return err
	}
	return eachEntry(ctx, root, rel, free)
}

// forget takes rels out of the agent's record, as they're gone.
func (m agentMove) forget(agent string, rels []string) error {
	all, err := state.ReadAgentsMoved(m.dirs)
	if err != nil {
		return err
	}
	left := state.AgentMoved{Dirs: all[agent].Dirs, Hashes: map[string]string{}}
	for r, h := range all[agent].Hashes {
		if !slices.Contains(rels, r) {
			left.Hashes[r] = h
		}
	}
	return state.SetAgentMoved(m.dirs, agent, left)
}

// agentFolders is what a run does to every agent's folders in devvm's
// agent store: moving those an older devvm kept (move), and deleting them
// once nothing mounts them (retire).
type agentFolders struct{ *Env }

// mover is the agentMove of one agent's.
func (e agentFolders) mover() agentMove { return agentMove{dirs: e.Dirs, Reporter: e.Reporter} }

// move moves the settings folders of every agent that an older
// devvm left beside its settings files into agentShare (agentMove), holding
// the store's lock once there's any to move. Every start takes this step
// before the VM's mounts are read, and so does the making of a new VM, so a
// VM only ever mounts agentShare. What an agent of the VM's (has) should know
// is a warning. A failure fails the start of a VM with that agent, which
// would start without its folders, and is a warning for any other; a link
// on the way to agentShare is agentMounts' to say.
func (e agentFolders) move(ctx context.Context, has []string) error {
	m := e.mover()
	failed := func(agent string, err error) error {
		if _, linked := errors.AsType[storeLink](err); err == nil || linked {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f := msg.AgentDirsMoveFailed(agents.Of(agent).Display, agentShare(e.Dirs, agent), err.Error()).Because(err)
		if slices.Contains(has, agent) {
			return f
		}
		e.Warn(f)
		return nil
	}
	var todo []string
	for _, a := range agents.Names() {
		needed, err := m.needed(ctx, a)
		if err := failed(a, err); err != nil {
			return err
		}
		if needed && err == nil {
			todo = append(todo, a)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	unlock, err := lockStore(ctx, e.Dirs, e.Reporter)
	if err != nil {
		return err
	}
	defer unlock()
	defer e.Status(msg.AgentDirsMoving())()
	for _, a := range todo {
		say, err := m.run(ctx, a)
		for _, w := range say {
			if slices.Contains(has, a) {
				e.Warn(w)
			}
		}
		if err := failed(a, err); err != nil {
			return err
		}
	}
	return nil
}

// unused returns the old agents' folders that can go, by agent:
// agentMove's retirable ones that no VM mounts (mounted). It asks the
// backends only once there's one. A VM whose mounts devvm can't tell, as
// its backend can't list or its state can't be read, may mount any, so then
// none can go. One it can't read stays, with why in unread, whatever else
// fails.
func (e agentFolders) unused(ctx context.Context) (u unusedDirs, err error) {
	m := e.mover()
	var has []string // the agents with old folders
	for _, a := range agents.Names() {
		o, err := m.old(a)
		if err != nil {
			u.unread = append(u.unread, msg.AgentDirsStoreUnread(agentStore(e.Dirs, a), err.Error()).Because(err))
		}
		if len(o.rels) > 0 && err == nil {
			has = append(has, a)
		}
	}
	if len(has) == 0 {
		return u, nil
	}
	defer e.Status(msg.AgentDirsChecking())()
	dirs := map[string][]string{}
	for _, a := range has {
		rels, unread, err := m.retirable(ctx, a)
		if err != nil {
			return u, err
		}
		u.unread = append(u.unread, unread...)
		for _, rel := range rels {
			dirs[a] = append(dirs[a], filepath.Join(agentStore(e.Dirs, a), filepath.FromSlash(rel)))
		}
	}
	if len(dirs) == 0 {
		return u, nil
	}
	inv, err := ReadInventory(ctx, e.Dirs, e.Registry, UsedBackends)
	if err != nil {
		return u, err
	}
	if err := errors.Join(inv.unreadable(), inv.Err()); err != nil {
		return u, err
	}
	u.mounted = inv.agentDirsMounted()
	for a := range dirs {
		if dirs[a] = slices.DeleteFunc(dirs[a], u.mounted); len(dirs[a]) == 0 {
			delete(dirs, a)
		}
	}
	u.dirs = dirs
	return u, nil
}

// unusedDirs is what agentFolders.unused found: the old folders that can
// go, by agent, whether a VM mounts one, and why it can't tell of each one
// it couldn't read.
type unusedDirs struct {
	dirs    map[string][]string
	mounted func(dir string) bool
	unread  []msg.M
}

// agentDirsMounted returns whether a VM that isn't stopped mounts a folder
// as one of its agents' (Instance.AgentDirs): its mounts are those of its
// start, as only a start changes them, before the VM runs.
func (inv *Inventory) agentDirsMounted() func(dir string) bool {
	var dirs []string
	for _, ins := range inv.Lists {
		for _, in := range ins {
			if in.Status != backend.StatusStopped {
				dirs = append(dirs, in.AgentDirs...)
			}
		}
	}
	return func(dir string) bool { return slices.Contains(dirs, dir) }
}

// retire deletes the old agents' folders that can go
// (unused), holding the store's lock, and returns their paths. A
// stopped VM that still has them in its config is no reason to keep them:
// its next start sets its mounts before it boots (starter.start).
func (e agentFolders) retire(ctx context.Context) (gone []string, kept []msg.M, err error) {
	u, err := e.unused(ctx)
	if err != nil || len(u.dirs) == 0 {
		return nil, nil, err
	}
	unlock, err := lockStore(ctx, e.Dirs, e.Reporter)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	m := e.mover()
	for _, a := range agents.Names() {
		if len(u.dirs[a]) == 0 {
			continue
		}
		g, k, err := m.retire(ctx, a, u.mounted)
		gone, kept = append(gone, g...), append(kept, k...)
		if err != nil {
			return gone, kept, err
		}
	}
	return gone, kept, nil
}

// started is retire after a start, whose VM runs whatever it does: a
// failure goes to the run log, as the next start or devvm gc tries again,
// and gc warns of each folder that can't go.
func (e agentFolders) started(ctx context.Context) {
	gone, kept, err := e.retire(ctx)
	if len(gone) > 0 {
		logLine(e, "deleted the old agent folders "+shownList(gone))
	}
	for _, k := range kept {
		logLine(e, k.Names())
	}
	if err != nil {
		logLine(e, "deleting the old agent folders: "+err.Error())
	}
}
