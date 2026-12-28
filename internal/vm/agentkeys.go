package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
)

// A VM gets an agent's settings file that can hold keys only as a copy
// with them taken out (agentlogin.Redact), or not at all (withheld), while
// it reads an agent's settings folders, and its Markdown, as they are. So
// no such file may be copied to a place of the second kind. keyFiles is the
// one judge of that for what devvm agent import copies, and cleanKeyCopies
// takes out what an earlier import copied there.

// redactedForVMs reports whether what the store keeps at rel, relative to
// the home folder, reaches a VM only with its keys taken out, or not at
// all: anything else a VM reads as it is.
func redactedForVMs(rel string) bool {
	_, ok := settingsFormat(rel)
	return ok || withheld(rel)
}

// keyFile is a file of this machine's that can hold keys: rel, its path
// relative to the home folder, name, that path as a message names it, and
// path, where it is, every link resolved. link: there's a link at rel
// itself, so another path is the file's own. own: it's a login, or this
// machine's own (agents.MachineOwn), which no copy may be made of.
type keyFile struct {
	rel, name, path string
	link, own       bool
}

// keyFiles are every agent's keyFiles in a home folder, by where each is
// and by what it is (platform.DevIno), for those that are there.
type keyFiles struct {
	byPath, byID map[string][]keyFile
	all          []keyFile
}

// keyLinksMax is the most links directly in an agent's folder that
// readKeyFiles resolves, as each can lead through many more.
const keyLinksMax = 200

// keyFileReader reads the keyFiles (ks) of the home folder home. folders
// are the VMs' project folders, physical each agent's folder with every
// link resolved, by the agent's name, and chosen whether a VM could have
// chosen where that is. asIs is where each settings file that a VM gets as
// it is, such as CLAUDE.md, is, holds whether a file holds a secret
// (holdsSecret), and read the bytes that was told from, of the files of the
// agent it's at.
type keyFileReader struct {
	ks       keyFiles
	home     string
	folders  *projectFolders
	physical map[string]string
	chosen   map[string]bool
	asIs     map[string]bool
	holds    map[string]bool
	read     int64
}

// readKeyFiles returns the files in the home folder home that can hold
// keys, of every agent, as a link among one agent's settings may lead to
// another's: its settings files that a VM gets redacted or not at all, its
// login files, what's each machine's own, and any other file directly in
// its folder that no import copies, such as Claude Code's
// settings.local.json, but Markdown, lock files and the like (notSettings).
// Where one is a link, so is the file it leads to, as named says. An
// agent's folder with more entries than an import copies, or with more
// links than keyLinksMax, as a VM whose project folder holds it could make,
// fails it. folders are the VMs' project folders.
func readKeyFiles(ctx context.Context, home string, folders *projectFolders) (keyFiles, error) {
	r := &keyFileReader{
		ks: keyFiles{byPath: map[string][]keyFile{}, byID: map[string][]keyFile{}}, home: home, folders: folders,
		physical: map[string]string{}, chosen: map[string]bool{}, asIs: map[string]bool{}, holds: map[string]bool{},
	}
	for _, d := range agents.Defs {
		folder := filepath.Join(home, filepath.FromSlash(d.Folder))
		r.physical[d.Name] = paths.Physical(folder)
		if target, hops, err := linkHops(folder); err == nil {
			_, r.chosen[d.Name] = folders.chosen(folder, target, hops)
		}
		for _, f := range d.Files {
			p := filepath.Join(home, filepath.FromSlash(f.Rel))
			if redactedForVMs(f.Rel) {
				continue
			}
			target, hops, err := linkHops(p)
			if _, chosen := folders.chosen(p, target, hops); err == nil && !chosen {
				r.asIs[target] = true
			}
		}
	}
	for _, d := range agents.Defs {
		if err := r.agent(ctx, d); err != nil {
			return r.ks, err
		}
	}
	return r.ks, nil
}

// agent adds the files of the agent d.
func (r *keyFileReader) agent(ctx context.Context, d agents.Def) error {
	r.read = 0
	for _, f := range d.Files {
		if redactedForVMs(f.Rel) {
			r.named(d, f.Rel, false, true)
		}
	}
	for _, l := range d.Logins {
		r.named(d, l.Rel, true, true)
	}
	for _, rel := range d.HistoryExcludes {
		r.named(d, rel, true, true)
	}
	folder := filepath.Join(r.home, filepath.FromSlash(d.Folder))
	es, err := readSome(folder, saveMaxEntries)
	if err != nil {
		return msg.AgentImportTooMuch(d.Name, folder).Because(err)
	}
	links := 0
	for _, e := range es {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel := d.Folder + "/" + e.Name()
		own := agents.MachineOwn(rel)
		listed := slices.ContainsFunc(d.Files, func(f agents.File) bool { return f.Rel == rel })
		other := fileSetting(d, e.Name()) && (redactedForVMs(rel) || !d.WholeFolder && path.Ext(rel) != ".md")
		switch {
		case e.IsDir() || listed || !own && !other:
		case e.Type().IsRegular():
			if fi, err := e.Info(); err == nil {
				r.regular(d, keyFile{rel: rel, name: filepath.Join(folder, e.Name()), path: filepath.Join(r.physical[d.Name], e.Name()), own: own}, fi)
			}
		case e.Type()&fs.ModeSymlink != 0:
			links++
			r.named(d, rel, own, own || redactedForVMs(rel))
		}
		if links > keyLinksMax || r.read > heldMax {
			return msg.AgentImportTooManyLinks(folder)
		}
	}
	return nil
}

// regular adds k, a file of the agent d with no link at its own path: where
// a VM could have chosen the agent's folder, which may then be another
// agent's, only one that holds a secret or is too big to tell.
func (r *keyFileReader) regular(d agents.Def, k keyFile, fi fs.FileInfo) {
	if r.chosen[d.Name] && strings.HasPrefix(k.rel, d.Folder+"/") && !r.tooBig(k, fi) && !r.holdsSecret(k.rel, k.path, fi) {
		return
	}
	r.ks.add(k, fi)
}

// tooBig reports whether k, a setting or a login in doubt, counts unread, as
// it's too big for holdsSecret: a wrong refusal is named, where a copy isn't.
// One that the import copies of some agent's folder itself doesn't, as it's
// judged by its own place.
func (r *keyFileReader) tooBig(k keyFile, fi fs.FileInfo) bool {
	_, setting := settingsFormat(k.rel)
	return (k.own || setting) && fi.Size() > holdsSecretMax && !r.imported(k.path)
}

// named adds the file at rel in the home folder, a link's by what it leads
// to. One that isn't there is judged by its path alone, as it may be made
// yet. A link in one agent's folder mustn't keep another's settings out, nor
// may a VM that has that folder take the protection of a settings file away.
// So where there's doubt, the file itself decides (holdsSecret): for a link
// to a file that the import copies of some agent's folder, one that isn't
// one of the agent's settings or logins (known), one that a VM could have
// put there (projectFolders.chosen), and one to what a CLAUDE.md is a link
// to. A login's link, or one that isn't known, to a file that the import
// copies never counts, as that file is judged by its own place.
func (r *keyFileReader) named(d agents.Def, rel string, own, known bool) {
	p := filepath.Join(r.home, filepath.FromSlash(rel))
	k := keyFile{rel: rel, name: p, path: paths.Physical(p), own: own}
	at, err := os.Lstat(p)
	if err != nil {
		r.ks.add(k, nil)
		return
	}
	if at.Mode()&fs.ModeSymlink == 0 {
		if at.Mode().IsRegular() {
			r.regular(d, k, at)
		}
		return
	}
	k.link = true
	target, hops, err := linkHops(p)
	if err != nil {
		r.ks.add(k, nil)
		return
	}
	fi, err := os.Lstat(target)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	k.path = target
	imported := r.imported(target)
	if imported && (own || !known) {
		return
	}
	_, chosen := r.folders.chosen(p, target, hops)
	switch {
	case !imported && known && !chosen && !r.asIs[target]: // no doubt
	case !r.tooBig(k, fi) && !r.holdsSecret(rel, target, fi):
		return
	}
	r.ks.add(k, fi)
}

// imported reports whether the file at target, a physical path, is one that
// the import copies of some agent's folder itself (listedPath), but one
// that a VM could have chosen, which the import leaves out.
func (r *keyFileReader) imported(target string) bool {
	for _, d := range agents.Defs {
		in, err := filepath.Rel(r.physical[d.Name], target)
		if err != nil || !filepath.IsLocal(in) || r.chosen[d.Name] {
			continue
		}
		if _, _, _, ok := listedPath([]string{d.Name}, d.Folder+"/"+filepath.ToSlash(in), false); ok {
			return true
		}
	}
	return false
}

// holdsSecretMax is the biggest file holdsSecret reads: a settings file is
// far smaller, and a font or a recording isn't.
const holdsSecretMax = 256 << 10

// envFile finds a line of a .env file, such as DB_HOST=x.
var envFile = regexp.MustCompile(`(?m)^(export )?[A-Z][A-Z0-9_]*=\S`)

// holdsSecret reports whether the file at target, which fi is and the link
// at rel leads to, holds what a VM mustn't get: what agentlogin.Redact takes
// out of it as the settings file that rel is, or by its own name when rel is
// none, and for a file that devvm withholds at rel, any variable, as it
// can't tell which is a secret. No copy can be made of one that can't be
// read. Past heldMax bytes of one agent's, it reads no more, and agent fails.
func (r *keyFileReader) holdsSecret(rel, target string, fi fs.FileInfo) bool {
	format, ok := settingsFormat(rel)
	if !ok {
		format = formatOf(target)
	}
	key := target + "\x00" + format + "\x00" + strconv.FormatBool(withheld(rel))
	if held, ok := r.holds[key]; ok {
		return held
	}
	held := false
	if fi.Size() <= holdsSecretMax && r.read <= heldMax {
		r.read += fi.Size()
		if data, err := safefile.Read(target, holdsSecretMax, safefile.Opts{}); err == nil {
			held = agentlogin.Secret(format, data) || withheld(rel) && format == "" && envFile.Match(data)
		}
	}
	r.holds[key] = held
	return held
}

// formatOf is a file's format by its name, as agentlogin names it: "" for
// one that Redact doesn't read.
func formatOf(name string) string {
	switch filepath.Ext(name) {
	case ".json", ".jsonc":
		return string(agents.JSON)
	case ".toml":
		return string(agents.TOML)
	}
	return ""
}

func (ks *keyFiles) add(k keyFile, fi fs.FileInfo) {
	ks.all = append(ks.all, k)
	ks.byPath[k.path] = append(ks.byPath[k.path], k)
	if fi == nil {
		return
	}
	if id := platform.DevIno(fi); id != "" {
		ks.byID[id] = append(ks.byID[id], k)
	}
}

// readSome returns a folder's entries: none when it can't be read, and an
// error when it has more than most, of which it reads no more. A VM whose
// project folder holds an agent's folder can put something else in its
// place, so it's opened as a folder alone (safefile.OpenRoot), and a FIFO
// there fails at once.
func readSome(dir string, most int) ([]fs.DirEntry, error) {
	r, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, nil // not there, or not the user's to read, so no link leads into it either
	}
	defer func() { _ = r.Close() }()
	es, _ := r.ReadDirN(most + 1) // what was read before an error counts
	if len(es) > most {
		return nil, errFolderTooMany
	}
	return es, nil
}

// refuses returns the file that target is, a physical path, or that fi is,
// the same file under any name, such as a hard link or another spelling on
// a volume that ignores case, when a copy of it mustn't be in the store at
// rel, relative to the home folder: "" for a copy that may. A login or
// what's this machine's own may be nowhere, and any other only where a VM
// gets it redacted or not at all. A file that devvm withholds, as it can't
// take the keys out of it, may be only where it's withheld too: it's one
// by the name it's at, or when that's none of these, as in a dotfiles
// folder, by any link to it, unless its own name is a settings file's
// (formatOf).
func (ks *keyFiles) refuses(rel, target string, fi fs.FileInfo) string {
	if ks == nil {
		return ""
	}
	found := slices.Concat(ks.byID[platform.DevIno(fi)], ks.byPath[target])
	at := slices.IndexFunc(found, func(k keyFile) bool { return !k.link && k.path == target })
	for i, k := range found {
		hidden := withheld(k.rel) && (i == at || at < 0 && formatOf(target) == "")
		if k.own || !redactedForVMs(rel) || hidden && !withheld(rel) {
			return k.name
		}
	}
	return ""
}

// keyMin is the shortest key that heldKeys looks for in other files: a
// shorter one, such as a password of a few letters, could be in any file
// by chance.
const keyMin = 16

// keyCopyMin is the shortest key that makes an exact copy of its file one to
// leave out or take out (heldKeys.copyOf): a shorter value under a key's
// name is rarely a key.
const keyCopyMin = 8

// keyCuts are the lengths of a key that heldKeys compares, its first
// characters, the most that it has: so a file is read once, whatever the
// number of keys and their lengths.
func keyCuts() []int { return []int{keyMin, 20, 24, 28, 32, 48, 64} }

// heldKeys are what settings files hold, to find in files that VMs read as
// they are: the keys, each with its file's path, for a copy that has
// changed since, or a key the user put there, and what each file that has
// one holds whole, for an exact copy.
type heldKeys struct {
	pairs  [1 << 16]bool                // the first two bytes of a key
	starts map[[keyMin]byte]bool        // the first keyMin bytes of a key
	keys   map[string]string            // a key, cut as keyCuts says: its file's path
	whole  map[[sha256.Size]byte]string // a file's hash: its path
	sizes  map[int64]bool               // the sizes of whole's files
}

func newHeldKeys() *heldKeys {
	return &heldKeys{starts: map[[keyMin]byte]bool{}, keys: map[string]string{}, whole: map[[sha256.Size]byte]string{}, sizes: map[int64]bool{}}
}

// add adds the file at p, which holds data, and its keys (agentlogin.Keys).
// The first file of those that hold the same counts.
func (hs *heldKeys) add(p string, data []byte, keys []string) {
	if !slices.ContainsFunc(keys, func(k string) bool { return len(k) >= keyCopyMin }) {
		return
	}
	if sum := sha256.Sum256(data); hs.whole[sum] == "" {
		hs.whole[sum], hs.sizes[int64(len(data))] = p, true
	}
	cuts := keyCuts()
	for _, k := range keys {
		if len(k) < keyMin {
			continue
		}
		cut := k[:cuts[0]]
		for _, n := range cuts {
			if len(k) >= n {
				cut = k[:n]
			}
		}
		if hs.keys[cut] == "" {
			hs.keys[cut] = p
			hs.starts[[keyMin]byte([]byte(cut[:keyMin]))] = true
			hs.pairs[int(k[0])<<8|int(k[1])] = true
		}
	}
}

// in returns the path of a file whose key data holds too, "" for none.
func (hs *heldKeys) in(data []byte) string {
	cuts := keyCuts()
	for i := 0; i+keyMin <= len(data); i++ {
		if !hs.pairs[int(data[i])<<8|int(data[i+1])] || !hs.starts[[keyMin]byte(data[i:i+keyMin])] {
			continue
		}
		for _, n := range cuts {
			if i+n > len(data) {
				break
			}
			if p, ok := hs.keys[string(data[i:i+n])]; ok {
				return p
			}
		}
	}
	return ""
}

// copyOf returns the path of the file with keys that data is a copy of,
// byte for byte, "" for none.
func (hs *heldKeys) copyOf(data []byte) string {
	if !hs.sizes[int64(len(data))] {
		return ""
	}
	return hs.whole[sha256.Sum256(data)]
}

// heldMax is the most bytes of key files that held reads of one folder, and
// storeKeyFiles of one agent's store: many times what settings files take,
// and little enough that a VM that fills an agent's folder can't hold up an
// import or a start, nor use up what's read of another's.
const heldMax = 4 << 20

// held are the keys that ks's files hold, read of at most most bytes of
// those in each folder together: of its settings files, logins and JSON
// files, as an agent's other files, such as its history, hold what was said
// to it.
func (ks *keyFiles) held(ctx context.Context, most int64) (*heldKeys, error) {
	hs, read := newHeldKeys(), map[string]int64{}
	for _, k := range ks.all {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		format, ok := settingsFormat(k.rel)
		switch {
		case ok || withheld(k.rel):
		case path.Ext(k.rel) == ".json":
			format = string(agents.JSON)
		default:
			continue
		}
		folder := path.Dir(k.rel)
		data, err := safefile.Read(k.path, most-read[folder], safefile.Opts{})
		if err != nil {
			continue // not there, not the user's to read, or past the bound
		}
		read[folder] += int64(len(data))
		hs.add(k.name, data, agentlogin.Keys(format, data))
	}
	return hs, nil
}

// heldIn are the files that VMs read as they are and that hold a settings
// file's key, by that file's path, in the order they were found.
type heldIn struct {
	of    []string
	files map[string][]string
}

func (h *heldIn) add(of, file string) {
	if h.files == nil {
		h.files = map[string][]string{}
	}
	if h.files[of] == nil {
		h.of = append(h.of, of)
	}
	h.files[of] = append(h.files[of], file)
}

// heldShown is the most files that warn names for one settings file.
const heldShown = 5

// warn warns r of the files, once for each settings file (agent_key_held):
// it names paths, never a key.
func (h *heldIn) warn(r msg.Reporter) {
	for _, of := range h.of {
		files := h.files[of]
		r.Warn(msg.AgentKeyHeld(len(files), shownList(files[:min(len(files), heldShown)]), of))
	}
}

// storeKeyFile is a file of an agent's store that holds keys: where it is,
// what it holds, and the keys (agentlogin.Keys).
type storeKeyFile struct {
	path string
	data []byte
	keys []string
}

// storeKeyFiles returns the files of every agent's store that hold keys
// and that a VM gets redacted or not at all, with what's each machine's own
// there, which an import of devvm 0.1.0 copied and cleanFolderOwn takes
// out. One devvm can't read, or past heldMax bytes of an agent's, it can't
// compare. One below a link, as only a hand-made store has, isn't the
// store's.
func storeKeyFiles(d paths.Dirs) []storeKeyFile {
	var found []storeKeyFile
	for _, a := range agents.Names() {
		store, most := agentStore(d, a), int64(heldMax)
		def := agents.Of(a)
		rels := agentFiles(store, a)
		if def.WholeFolder {
			for _, e := range readDir(filepath.Join(store, filepath.FromSlash(def.Folder))) {
				if rel := def.Folder + "/" + e.Name(); e.Type().IsRegular() && agents.MachineOwn(rel) {
					rels = append(rels, rel)
				}
			}
		}
		for _, rel := range rels {
			own := agents.MachineOwn(rel)
			if !own && !redactedForVMs(rel) || !inStore(d.Config, store, rel) {
				continue
			}
			p := filepath.Join(store, filepath.FromSlash(rel))
			data, err := safefile.Read(p, most, safefile.Opts{})
			if err != nil {
				continue
			}
			most -= int64(len(data))
			format, _ := settingsFormat(rel)
			if keys := agentlogin.Keys(format, data); len(keys) > 0 {
				found = append(found, storeKeyFile{p, data, keys})
			}
		}
	}
	return found
}

// errStoreLock is an error of the lock that a clean-up waited for, or of
// its context, which says nothing of the store.
type errStoreLock struct{ error }

func (e errStoreLock) Unwrap() error { return e.error }

// takeKeyCopies takes out of agent a's store each file a VM reads as it is
// that is byte for byte a file of a store's that holds keys (keys), and
// warns r of each (agent_key_copy_removed): an import of devvm 0.2.1 or
// older made such copies through links, keys included. The file it's a copy
// of stays, so nothing the user has is lost, and one that differs, which
// could be the user's own, is left. It calls lock before the first. What
// you can't read is left, as no VM can read it.
func takeKeyCopies(ctx context.Context, d paths.Dirs, r msg.Reporter, a string, keys *heldKeys, lock func() error) error {
	store := agentStore(d, a)
	root, err := openStoreDir(d.Config, store)
	if err != nil || root == nil {
		return nil // a link on the way to the store is the user's own, and cleanStore names it where it matters
	}
	defer func() { _ = root.Close() }()
	// read is what's at p, nil for what isn't there or isn't the user's to read.
	read := func(p string) ([]byte, error) {
		data, err := fs.ReadFile(root.FS(), p) //nolint:forbidigo // the agent store, in devvm's config folder
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	visit := func(p string, e fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return errStoreLock{ctx.Err()}
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission):
			return nil
		case err != nil || !e.Type().IsRegular():
			return err
		}
		fi, err := e.Info()
		if err != nil || !keys.sizes[fi.Size()] {
			return err
		}
		data, err := read(p)
		if err != nil {
			return err
		}
		of, at := keys.copyOf(data), filepath.Join(store, filepath.FromSlash(p))
		if of == "" {
			return nil
		}
		if err := lock(); err != nil {
			return errStoreLock{err}
		}
		// Both again under the lock: an import may have replaced either since.
		if data, err = read(p); err != nil {
			return err
		}
		now, err := readStoreFile(of)
		if same := err == nil && now != nil && bytes.Equal(now, data); !same {
			return nil
		}
		if err := root.Remove(filepath.FromSlash(p)); err != nil {
			return err
		}
		r.Warn(msg.AgentKeyCopyRemoved(at, of))
		return nil
	}
	for _, rel := range readAsIs(store, a) {
		if !inStore(d.Config, store, rel) {
			continue
		}
		if err := fs.WalkDir(root.FS(), rel, visit); err != nil { //nolint:forbidigo // the agent store, in devvm's config folder
			return err
		}
	}
	return nil
}

// inStore reports whether rel, a folder or a file of the store, is there
// with no link on its path below devvm's config folder, itself included. A
// link there, as only a hand-made store has, leads to the user's own
// folder, or back into the store, so it's never followed.
func inStore(config, store, rel string) bool {
	dir, err := openStoreDir(config, filepath.Join(store, filepath.FromSlash(path.Dir(rel))))
	if err != nil || dir == nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	fi, err := dir.Lstat(path.Base(rel))
	return err == nil && (fi.IsDir() || fi.Mode().IsRegular())
}

// readAsIs are the folders and files of agent's store (store) that a VM
// reads as they are, relative to it: its settings folders and files
// (sharedAsIs), and its folders where an older devvm kept them, which a VM
// running since then still mounts.
func readAsIs(store, agent string) []string {
	return append(agentDirs(store, agent), sharedAsIs(store, agent)...)
}

// sharedAsIs are the folders in the agentShare of agent's store (store), and
// the files of the store that a VM gets as they are, relative to it.
func sharedAsIs(store, agent string) []string {
	var rels []string
	for _, rel := range agentDirs(filepath.Join(store, paths.AgentDirsName), agent) {
		rels = append(rels, path.Join(paths.AgentDirsName, rel))
	}
	for _, rel := range agentFiles(store, agent) {
		if !redactedForVMs(rel) {
			rels = append(rels, rel)
		}
	}
	return rels
}

// warnHeldKeys warns r of the files of agent a's store that VMs read as
// they are (sharedAsIs) and that hold a key of a settings file in a store
// (heldIn.warn): a copy that an earlier import made through a link, and
// that or whose settings file has changed since, or a file of the user's
// own. It can't tell which, so it leaves them. The move calls it when it has
// copied folders, not every start, as it reads every file there. What you
// can't read, no VM can, and it warns of what it found whatever ends it.
func warnHeldKeys(ctx context.Context, d paths.Dirs, r msg.Reporter, a string) error {
	files := storeKeyFiles(d)
	store := agentStore(d, a)
	root, err := openStoreDir(d.Config, store)
	if err != nil || root == nil || len(files) == 0 {
		return err
	}
	defer func() { _ = root.Close() }()
	keys := newHeldKeys()
	for _, f := range files {
		keys.add(f.path, f.data, f.keys)
	}
	var held heldIn
	defer func() { held.warn(r) }()
	for _, rel := range sharedAsIs(store, a) {
		if !inStore(d.Config, store, rel) {
			continue
		}
		err := fs.WalkDir(root.FS(), rel, func(p string, e fs.DirEntry, err error) error { //nolint:forbidigo // the agent store, in devvm's config folder
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.Is(err, fs.ErrPermission):
				return nil
			case err != nil || !e.Type().IsRegular():
				return err
			}
			data, err := fs.ReadFile(root.FS(), p) //nolint:forbidigo // the agent store, in devvm's config folder
			if errors.Is(err, fs.ErrPermission) {
				return nil
			} else if err != nil {
				return err
			}
			if of := keys.in(data); of != "" {
				held.add(of, filepath.Join(store, filepath.FromSlash(p)))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// cleanKeyCopies takes the copies of files that hold keys out of every
// agent's store (takeKeyCopies). One it can't take out fails the start of a
// VM with that agent (has), which would read the keys, and is a warning of
// r for any other VM (agent_key_copy_stays). A store without keys isn't
// searched.
func cleanKeyCopies(ctx context.Context, d paths.Dirs, r msg.Reporter, has []string, lock func() error) error {
	files := storeKeyFiles(d)
	if len(files) == 0 {
		return nil
	}
	keys := newHeldKeys()
	for _, f := range files {
		keys.add(f.path, f.data, f.keys)
	}
	for _, a := range agents.Names() {
		err := takeKeyCopies(ctx, d, r, a, keys, lock)
		if err == nil {
			continue
		}
		if l, ok := errors.AsType[errStoreLock](err); ok {
			return l.error
		}
		m := msg.AgentKeyCopyStays(agents.Of(a).Display, agentStore(d, a), err.Error()).Because(err)
		if slices.Contains(has, a) {
			return m
		}
		r.Warn(m)
	}
	return nil
}
