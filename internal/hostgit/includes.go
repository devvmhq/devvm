package hostgit

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/devvmhq/devvm/internal/safefile"
)

// Your includes, which devvm follows itself for the few settings of yours
// that it gives a VM (UserConfigsIn), so git never reads a file of a repo a
// VM can write to decide an includeIf's condition: git parses each of your
// files alone, with no includes (--no-includes), and devvm puts each
// included file's settings where its include is, as git documents an
// include ("as if they had been found at the location of the include
// directive"), when devvm decides its condition is met. devvm decides only
// the conditions it can from paths it knows, never from what a VM wrote in
// the repo (decide).

const (
	// includeDepth is how deep git follows includes in includes
	// (MAX_INCLUDE_DEPTH): git stops with an error at an include deeper
	// still, and so gives none of your settings.
	includeDepth = 10
	// includeFiles is the most included files devvm reads for one lookup,
	// includeFollows the most includes it follows, and includeBytes the
	// most bytes of included files it takes in all, a file included again
	// counted each time, as git reads it again: past any of them, devvm
	// stops as git does at its depth. includeFiles also bounds the files
	// devvm looks into for the includes it doesn't follow (peek).
	includeFiles   = 100
	includeFollows = 1000
	includeBytes   = 16 << 20
	// includeMax is the most of an included file devvm reads, past which
	// it stops the walk, and userMax the most of one of your own files,
	// past which it leaves the file out.
	includeMax = 1 << 20
	userMax    = 16 << 20
)

// worktreeMajor and worktreeMinor are the first git that knows includeIf
// "worktree:", 2.56 (knowsWorktree).
const (
	worktreeMajor = 2
	worktreeMinor = 56
)

// Entry is one setting of a config file, as git config --list --null
// gives it: its key, lower case but for a subsection, and its value; a
// key with no value, such as a bare "[core] bare", has Valued false.
type Entry struct {
	Key, Value string
	Valued     bool
}

// ConfigEntries are the settings in data, a config file's contents, in
// order, as git parses them (ConfigOf), never an included file's.
func ConfigEntries(ctx context.Context, data []byte) ([]Entry, error) {
	out, err := ConfigOf(ctx, data, "--list", "--null")
	if err != nil {
		return nil, err
	}
	return parseEntries(strings.Split(string(out), "\x00")), nil
}

// parseEntries are the entries of git config --list --null's records,
// each "KEY\nVALUE", or "KEY" for one with no value.
func parseEntries(records []string) []Entry {
	var out []Entry
	for _, r := range records {
		if r == "" {
			continue
		}
		key, value, valued := strings.Cut(r, "\n")
		out = append(out, Entry{Key: key, Value: value, Valued: valued})
	}
	return out
}

// Last is key's last value in entries, as git config --get gives it
// ("" for a key with no value), and whether entries have it.
func Last(entries []Entry, key string) (string, bool) {
	e, ok := lastEntry(entries, key)
	return e.Value, ok
}

// lastEntry is key's last entry in entries, and whether entries have it.
func lastEntry(entries []Entry, key string) (Entry, bool) {
	key = canonicalKey(key)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Key == key {
			return entries[i], true
		}
	}
	return Entry{}, false
}

// BoolOf is key's last value in entries as git reads a boolean setting:
// true for one with no value; set false when entries have none, and ok
// false for a value git refuses, where it stops with an error.
func BoolOf(entries []Entry, key string) (b, set, ok bool) {
	e, set := lastEntry(entries, key)
	if !set {
		return false, false, true
	}
	if !e.Valued {
		return true, true, true
	}
	b, ok = Bool(e.Value)
	return b, true, ok
}

// canonicalKey is key as git config --list writes it: its section and its
// name lower case, a subsection between them as it is.
func canonicalKey(key string) string {
	first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.')
	if first < 0 {
		return strings.ToLower(key)
	}
	return strings.ToLower(key[:first]) + key[first:last] + strings.ToLower(key[last:])
}

// True reports whether v is a value git takes for true (Bool).
func True(v string) bool {
	b, ok := Bool(v)
	return ok && b
}

// Where is what the conditions of your includes look at in a repo, as
// devvm knows it without reading anything a VM wrote there but the paths
// it follows within the project folder: nil for no repo, where no
// condition on a repo is met.
type Where struct {
	// Top is the folder the repo's .git is in: the project folder, or a
	// folder above it.
	Top string
	// GitDirs are the repo's git dir's paths that devvm knows, for
	// gitdir: and gitdir/i:: its .git as git names it, and, when devvm
	// could follow it within the project folder, resolved. GitDirUnknown
	// says it has one devvm doesn't know, a path a VM wrote that leads out
	// of the project folder, or one devvm couldn't read, so a pattern that
	// none of GitDirs matches is undecided.
	GitDirs       []string
	GitDirUnknown bool
	// Worktree is the repo's working tree, for worktree: and worktree/i:,
	// "" for none, and WorktreeUnknown says devvm can't tell it, as for a
	// core.worktree or a config it couldn't read.
	Worktree        string
	WorktreeUnknown bool
}

// Lookup is what UserConfigsIn found: the values of the keys looked up,
// by key, those set; the conditions of the includes it didn't follow as it
// doesn't decide them (decide), each once, in order, the first
// undecidedShown of them, and how many more there are (More), whose files
// would have set one of Keys, which then come from your other settings;
// and Unread, your config files, your own or included, that devvm didn't
// read as they're in the project folder, each once, in order, so their
// settings aren't in Values.
type Lookup struct {
	Values    map[string]string
	Undecided []string
	More      int
	Keys      []string
	Unread    []string
}

// undecidedShown is the most conditions a Lookup names.
const undecidedShown = 5

// undecided is one include UserConfigsIn didn't follow, as it doesn't
// decide its condition: the condition, the keys looked up its file may
// set, and where in the walk it is (seq).
type undecided struct {
	cond string
	keys []string
	seq  int
}

// UserConfigsIn are the values of keys, each without a subsection, such
// as user.name, in your config files as git reads them in the repo at w,
// for the project folder fence fences: the system's file, then your
// global ones, each setting over those before it, with your includes
// followed as git follows them (includes) and only the includeIf
// conditions that devvm decides are met for w (decide). One git parses
// each of your files (userConfig), and one more each file they include.
// None is set when the walk stops (includes.stopped), as git, which stops
// with an error, gives none then. devvm reads no file of yours that leads
// into the project folder that fence fences, your own or included, as the
// VM writes what's there (safefile.Fenced.ReadYours): it gives none of its
// settings, and its includes aren't followed (Lookup.Unread). So nothing a
// VM wrote reaches the walk but the paths of Where.
func UserConfigsIn(ctx context.Context, fence *safefile.Fenced, w *Where, keys ...string) Lookup {
	x := &includes{ctx: ctx, w: w, fence: fence, home: userHome(), files: map[string]included{}, peeked: map[string][]string{}, want: map[string]bool{}}
	for _, k := range keys {
		x.want[canonicalKey(k)] = true
	}
	values := map[string]string{}
	last := map[string]int{}
	files, inside := userConfig(ctx, fence)
	for _, p := range inside {
		x.unread(p)
	}
	for _, f := range files {
		x.walk(f.path, f.entries, 0, func(e Entry) {
			x.seq++
			values[e.Key] = e.Value
			last[e.Key] = x.seq
		})
	}
	out := Lookup{Values: map[string]string{}, Unread: x.inside}
	if x.stopped || fence.Spent() {
		return out
	}
	for _, k := range keys {
		if v, ok := values[canonicalKey(k)]; ok {
			out.Values[k] = v
		}
	}
	x.matter(&out, keys, last)
	return out
}

// matter puts in out the includes the walk didn't follow that matter, and
// the keys they would have set: an include matters when its file would
// have set a key after the last setting that did (last, by the walk's
// order). Each condition counts once, the first undecidedShown named and
// the rest counted (Lookup.More).
func (x *includes) matter(out *Lookup, keys []string, last map[string]int) {
	named := map[string]bool{}
	set := map[string]bool{}
	for _, u := range x.undecided {
		matters := false
		for _, k := range keys {
			if c := canonicalKey(k); slices.Contains(u.keys, c) && last[c] < u.seq {
				matters, set[k] = true, true
			}
		}
		if !matters || named[u.cond] {
			continue
		}
		named[u.cond] = true
		if len(out.Undecided) < undecidedShown {
			out.Undecided = append(out.Undecided, u.cond)
		} else {
			out.More++
		}
	}
	for _, k := range keys {
		if set[k] && !slices.Contains(out.Keys, k) {
			out.Keys = append(out.Keys, k)
		}
	}
}

// configFile is one of your config files and its own settings, in order.
type configFile struct {
	path    string
	entries []Entry
}

// includes is one lookup's walk through your config files and what they
// include.
type includes struct {
	ctx   context.Context //nolint:containedctx // one lookup's, which each git it runs takes
	w     *Where
	fence *safefile.Fenced
	// home is your home folder (userHome), for ~/.
	home string
	// want are the keys looked up, as git config --list writes them:
	// what's kept of an included file, with its includes.
	want map[string]bool
	// files are the included files read, by path, with what's kept of
	// each, and peeked those devvm looked into for an include it doesn't
	// follow, with the keys each may set.
	files  map[string]included
	peeked map[string][]string
	// resolved and seen are the paths resolved for patterns (resolve)
	// and looked at for git's depth (there), each once.
	resolved map[string]string
	seen     map[string]bool
	// follows and bytes count the includes followed and the bytes of
	// included files they took; stopped is set once one is past its cap,
	// an include goes deeper than git's or has no path git can expand, an
	// included file doesn't parse or can't be read but for being missing
	// or not a regular file, or the lookup's context ends.
	follows int
	bytes   int64
	stopped bool
	// seq counts the settings visited and the includes not followed, in
	// the walk's order, and undecided are those includes.
	seq       int
	undecided []undecided
	// inside are your files that lead into the project folder, which
	// devvm doesn't read (Lookup.Unread), each once, in order.
	inside []string
	// wild is the steps the lookup's matches took (wildmatch).
	wild int
	// version is the git's, once read (versioned), {0, 0} when unread.
	version   [2]int
	versioned bool
}

// unread notes p, a file of yours that leads into the project folder, as
// one devvm didn't read.
func (x *includes) unread(p string) {
	if !slices.Contains(x.inside, p) { // at most includeFiles of them and your own
		x.inside = append(x.inside, p)
	}
}

// walk gives visit each setting of the file at file, entries, in order,
// with each include whose condition is met (decide) followed where it
// is, depth includes deep, and each whose condition devvm doesn't decide
// noted (skip).
func (x *includes) walk(file string, entries []Entry, depth int, visit func(Entry)) {
	for _, e := range entries {
		// Past the fence's lookups, devvm can't tell what git would read,
		// so it stops as git does at an error.
		if x.stopped || x.ctx.Err() != nil || x.fence.Spent() {
			x.stopped = true
			return
		}
		cond, ok := includeCond(e.Key)
		if !ok {
			visit(e)
			continue
		}
		if cond != "" {
			switch x.decide(cond, file) {
			case condUnmet:
				continue
			case condUndecided:
				x.skip(cond, e, file, depth)
				continue
			case condMet:
			}
		}
		// git stops with an error at an include with no path, or one it
		// can't expand, where devvm can't tell what git would read.
		path, ok := includePath(e.Value, file, x.home)
		if x.follows++; !e.Valued || !ok || x.follows > includeFollows || depth >= includeDepth && x.there(path) {
			x.stopped = true
			return
		}
		inc, ok := x.load(path)
		if !ok {
			continue
		}
		x.walk(path, inc.entries, depth+1, visit)
	}
}

// there reports whether anything is at path, or devvm can't tell, as git
// looks before it checks an include's depth: a file deeper than git goes
// stops git if it's there, whatever it is.
func (x *includes) there(path string) bool {
	if t, ok := x.seen[path]; ok {
		return t
	}
	_, _, err := x.fence.Stat(path, false)
	t := !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
	if x.seen == nil {
		x.seen = map[string]bool{}
	}
	x.seen[path] = t
	return t
}

// includeCond is an include's condition, "" for include.path, and whether
// key is an include at all.
func includeCond(key string) (string, bool) {
	if key == "include.path" {
		return "", true
	}
	rest, ok := strings.CutPrefix(key, "includeif.")
	if !ok {
		return "", false
	}
	cond, ok := strings.CutSuffix(rest, ".path")
	return cond, ok && cond != ""
}

// includePath is the file an include's value names, read from the file
// at from: ~ and ~/ in your home folder (HOME), and a relative path
// relative to from's folder, as git takes them. false for a path git
// can't expand, nothing or ~/ with no home, where it stops with an error,
// and one devvm can't name as git would: ~NAME/, another user's home,
// which git looks up in the system's user database, and %(prefix)/, git's
// own install folder.
func includePath(v, from, home string) (string, bool) {
	switch {
	case v == "", strings.HasPrefix(v, "%(prefix)/"):
		return "", false
	case v == "~" || strings.HasPrefix(v, "~/"):
		if home == "" {
			return "", false
		}
		return home + v[1:], true
	case strings.HasPrefix(v, "~"):
		return "", false
	case filepath.IsAbs(v):
		return v, true
	}
	// The folder as from names it, not cleaned, so a .. after a link goes
	// where the system takes it, as git's open does.
	return from[:strings.LastIndexByte(from, filepath.Separator)+1] + v, true
}

// load is the settings of the included file at path that the walk needs
// (keep), read by devvm through the fence (safefile.Fenced.ReadYours): a
// link followed as git follows one, only a regular file, without waiting
// on a FIFO, and never one that leads into the project folder, and given
// to git on its standard input (ConfigEntries); false for one that isn't
// there, which git skips too, and one devvm doesn't read as git would,
// such as a FIFO or one in the project folder (unread). One that doesn't
// parse, can't be read otherwise, or is past includeFiles or includeBytes
// stops the walk (stopped), as git stops with an error at one it can't
// read. Each time a file is included, its size counts against
// includeBytes, as git reads it again each time.
func (x *includes) load(path string) (included, bool) {
	f, ok := x.files[path]
	if !ok {
		f = x.read(path)
		x.files[path] = f
		if len(x.files) > includeFiles {
			x.stopped = true
		}
	}
	if x.bytes += f.size; x.bytes > includeBytes {
		x.stopped = true
	}
	if x.stopped || f.entries == nil {
		return included{}, false
	}
	return f, true
}

// included is what devvm read of an included file: the settings the walk
// needs, nil for one that gives none, and its size.
type included struct {
	entries []Entry
	size    int64
}

// read reads the included file at path for load, setting stopped for
// one that stops the walk, and noting one in the project folder (unread).
func (x *includes) read(path string) included {
	data, err := x.fence.ReadYours(path, includeMax)
	switch {
	case errors.Is(err, safefile.ErrInside):
		x.unread(path)
		return included{}
	case errors.Is(err, safefile.ErrNotRegular):
		// git stops with an error at a folder, and waits on a FIFO, which
		// devvm can't do as git would, so skips.
		if fi, _, serr := x.fence.Stat(path, false); serr == nil && fi.IsDir() {
			x.stopped = true
		}
		return included{}
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return included{}
	case err != nil:
		x.stopped = true
		return included{}
	}
	entries, err := ConfigEntries(x.ctx, data)
	if err != nil {
		x.stopped = true
		return included{}
	}
	kept := []Entry{}
	for _, e := range entries {
		if x.keep(e.Key) {
			kept = append(kept, e)
		}
	}
	return included{entries: kept, size: int64(len(data))}
}

// keep reports whether the walk needs an included file's setting key: a
// key looked up, or an include.
func (x *includes) keep(key string) bool {
	_, include := includeCond(key)
	return x.want[key] || include
}

// skip notes the include e, of the file at file, depth includes deep,
// whose condition cond devvm doesn't decide, and so doesn't follow, with
// the keys looked up that its file may set (peek).
func (x *includes) skip(cond string, e Entry, file string, depth int) {
	x.seq++
	path, ok := includePath(e.Value, file, x.home)
	keys := x.allWanted()
	if e.Valued && ok {
		keys = x.peek(path, depth+1)
	}
	if len(keys) > 0 {
		x.undecided = append(x.undecided, undecided{cond: cond, keys: keys, seq: x.seq})
	}
}

// peek is the keys looked up that the file at path, which an include
// devvm doesn't follow names, depth includes deep, may set: those it
// sets, and those any file it includes may, whatever the include's
// condition. It's all of them where devvm can't tell: past includeFiles
// files looked into or git's depth, at an include whose path git can't
// expand, for a file it can't read or parse, and for one in the project
// folder, which devvm doesn't read (safefile.Fenced.ReadYours); but none
// for one that isn't there or isn't a regular file, which git can't read
// either. It reads each file as load does, and nothing it finds stops the
// walk.
func (x *includes) peek(path string, depth int) []string {
	if keys, ok := x.peeked[path]; ok {
		return keys
	}
	if len(x.peeked) >= includeFiles || depth > includeDepth {
		return x.allWanted()
	}
	x.peeked[path] = nil // an include of itself sets nothing more
	keys := x.peekFile(path, depth)
	x.peeked[path] = keys
	return keys
}

// peekFile is peek of the file at path, read.
func (x *includes) peekFile(path string, depth int) []string {
	data, err := x.fence.ReadYours(path, includeMax)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, safefile.ErrNotRegular):
		return nil
	case err != nil:
		return x.allWanted()
	}
	entries, err := ConfigEntries(x.ctx, data)
	if err != nil {
		return x.allWanted()
	}
	var keys []string
	add := func(ks ...string) {
		for _, k := range ks {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	for _, e := range entries {
		if _, include := includeCond(e.Key); include {
			p, ok := includePath(e.Value, path, x.home)
			if !e.Valued || !ok {
				return x.allWanted()
			}
			add(x.peek(p, depth+1)...)
			continue
		}
		if x.want[e.Key] {
			add(e.Key)
		}
	}
	return keys
}

// allWanted is every key looked up, as git config --list writes it.
func (x *includes) allWanted() []string {
	var keys []string
	for k := range x.want {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// verdict is what devvm decides of an includeIf condition.
type verdict int

const (
	condUnmet     verdict = iota // not met, as git would decide it too
	condMet                      // met, as git would decide it too
	condUndecided                // not decided, so not followed (skip)
)

// decide decides the includeIf condition c, of the file at file, from
// what devvm knows of the repo without reading what a VM wrote there
// (Where), as git documents each (git-config(1), Conditional includes):
// gitdir: and gitdir/i: against the git dir's paths devvm knows, and
// worktree: and worktree/i: against its working tree, on a git that knows
// them; each undecided where a path git would match is one devvm doesn't
// know, and for a pattern devvm can't make as git would. onbranch: and
// hasconfig:remote.*.url: are never met, as git decides them from a
// repo's HEAD, refs and remotes, which a VM writes: in a repo, they're
// undecided. A condition git doesn't know isn't met, as git meets it
// nowhere, and with no repo, none on a repo is.
func (x *includes) decide(c, file string) verdict {
	for _, k := range []struct {
		prefix   string
		worktree bool
		icase    bool
	}{
		{"gitdir:", false, false},
		{"gitdir/i:", false, true},
		{"worktree:", true, false},
		{"worktree/i:", true, true},
	} {
		if pat, ok := strings.CutPrefix(c, k.prefix); ok {
			if x.w == nil || k.worktree && !x.knowsWorktree() {
				return condUnmet
			}
			paths, unknown := x.w.GitDirs, x.w.GitDirUnknown
			if k.worktree {
				paths, unknown = []string{x.w.Worktree}, x.w.WorktreeUnknown
			}
			return x.matchPaths(pat, file, k.icase, paths, unknown)
		}
	}
	if strings.HasPrefix(c, "onbranch:") || strings.HasPrefix(c, "hasconfig:remote.*.url:") {
		if x.w == nil {
			return condUnmet
		}
		return condUndecided
	}
	return condUnmet
}

// matchPaths decides a gitdir: or worktree: pattern pat, of the file at
// file, against paths (pathPattern, pathMatch): met when one matches;
// else undecided when unknown, as a path git would match is one devvm
// doesn't know, for a pattern devvm can't make as git would, and for a
// match past the lookup's steps (wildSteps); else unmet.
func (x *includes) matchPaths(pat, file string, icase bool, paths []string, unknown bool) verdict {
	p, prefix, ok := x.pathPattern(pat, file)
	if !ok {
		return condUndecided
	}
	for _, dir := range paths {
		if dir == "" {
			continue
		}
		match, decided := pathMatch(p, prefix, dir, icase, &x.wild)
		if match {
			return condMet
		}
		unknown = unknown || !decided
	}
	if unknown {
		return condUndecided
	}
	return condUnmet
}

// knowsWorktree reports whether this git knows includeIf "worktree:"
// (worktreeMajor, worktreeMinor), from git version, run once.
func (x *includes) knowsWorktree() bool {
	if !x.versioned {
		x.versioned = true
		x.version = gitVersion(x.ctx)
	}
	v := x.version
	return v[0] > worktreeMajor || v[0] == worktreeMajor && v[1] >= worktreeMinor
}

// gitVersion is this git's major and minor version, as git version gives
// it, {0, 0} when it gives none.
func gitVersion(ctx context.Context) [2]int {
	out, err := Output(ctx, "version")
	if err != nil {
		return [2]int{}
	}
	return parseVersion(string(out))
}

// parseVersion is git version's output's major and minor version, {0, 0}
// when it gives none.
func parseVersion(out string) [2]int {
	rest, ok := strings.CutPrefix(strings.TrimSpace(out), "git version ")
	if !ok {
		return [2]int{}
	}
	parts := strings.SplitN(rest, ".", 3)
	if len(parts) < 2 {
		return [2]int{}
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	if err1 != nil || err2 != nil {
		return [2]int{}
	}
	return [2]int{major, minor}
}

// pathPattern is the glob that git makes of a gitdir: or worktree:
// condition's pattern pat, in the file at file, and how many of its first
// bytes match literally: ~/ is your home folder, resolved; ./ is file's
// folder, resolved, matched literally; any other relative pattern starts
// with **/; and a trailing / matches everything below it. Each is
// resolved through the fence (safefile.Fenced.Resolve). false for one
// devvm can't make as git would: ~NAME/ or %(prefix)/ (includePath), or a
// home or a file it can't resolve.
func (x *includes) pathPattern(pat, file string) (string, int, bool) {
	switch {
	case strings.HasPrefix(pat, "%(prefix)/"):
		return "", 0, false
	case pat == "~" || strings.HasPrefix(pat, "~/"):
		if x.home != "" {
			resolved, ok := x.resolve(x.home)
			if !ok {
				return "", 0, false
			}
			pat = resolved + pat[1:]
		}
	case strings.HasPrefix(pat, "~"):
		return "", 0, false
	}
	prefix := 0
	if strings.HasPrefix(pat, "./") {
		resolved, ok := x.resolve(file)
		if !ok {
			return "", 0, false
		}
		dir := filepath.Dir(resolved)
		pat = dir + pat[1:]
		prefix = len(dir) + 1
	} else if !filepath.IsAbs(pat) {
		pat = "**/" + pat
	}
	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	return pat, prefix, true
}

// GitdirQuoted is dir as it's written in a config file's
// [includeIf "gitdir:DIR/"] so the condition matches dir and what's below
// it alone: each character git's patterns take for a glob's (\ [ ] * ?)
// escaped with a backslash, then each backslash and " escaped again, as a
// quoted subsection takes them.
func GitdirQuoted(dir string) string {
	var b strings.Builder
	for i := range len(dir) {
		c := dir[i]
		if strings.IndexByte(`\[]*?`, c) >= 0 {
			b.WriteString(`\\`) // the glob's escape, written in quotes
		}
		if c == '\\' || c == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// resolve is p resolved through the fence (safefile.Fenced.Resolve), and
// false for one it can't resolve, each path resolved once a lookup, as
// a file's conditions name its folder again and again.
func (x *includes) resolve(p string) (string, bool) {
	if r, ok := x.resolved[p]; ok {
		return r, r != ""
	}
	r, err := x.fence.Resolve(p, false)
	if err != nil {
		r = ""
	}
	if x.resolved == nil {
		x.resolved = map[string]string{}
	}
	x.resolved[p] = r
	return r, r != ""
}

// pathMatch reports whether path matches the glob p, its first prefix
// bytes compared literally, as git matches a gitdir: condition, and
// whether it could tell within the lookup's steps, spent (wildmatch).
func pathMatch(p string, prefix int, path string, icase bool, spent *int) (match, decided bool) {
	if prefix > 0 {
		if len(path) < prefix {
			return false, true
		}
		for i := range prefix {
			a, b := p[i], path[i]
			if icase {
				a, b = lower(a), lower(b)
			}
			if a != b {
				return false, true
			}
		}
	}
	return wildmatch(p[prefix:], path[prefix:], icase, spent)
}
