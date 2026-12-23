package gitrepo

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
)

// A Mirror is where git works for a repo a VM can write, for what
// fetches into it (devvm clone fetch, and devvm rm's and devvm clone
// off's fetches of what the VM has): a bare repo devvm makes in a folder
// of its own, outside the project, with a config devvm writes and no
// hooks, so git never opens a file of the repo itself. It has the repo's
// objects, each a regular file its objects folder has, hard-linked into
// the mirror's own folder for them (else cloned or copied), which git
// reads as an alternate object store, and the repo's refs, HEAD and
// shallow commits as devvm read them (Repo.Refs). What git adds to the
// mirror goes back into the repo only through devvm's own writes (Apply):
// each new object, its hash checked (WriteObject), then each ref that
// moved, checked to be what it was (UpdateRefs). The repo's alternates
// (objects/info/alternates), which would have git read objects outside
// it, are refused (ErrAlternates).

// ErrAlternates is NewMirror's error for a repo that reads objects from
// elsewhere (objects/info/alternates).
var ErrAlternates = errors.New("the repo reads objects from elsewhere")

// ErrRelativeParent is NewMirror's error for a folder that isn't
// absolute, which would put the mirror wherever devvm runs.
var ErrRelativeParent = errors.New("a mirror's folder must be an absolute path")

// shallowMax is the most of a shallow file devvm reads.
const shallowMax = 64 << 20

// Mirror is a repo's mirror (NewMirror).
type Mirror struct {
	// Dir is the mirror's bare repo.
	Dir    string
	repo   *Repo
	host   string // the repo's objects, linked (Dir/host/objects)
	before Refs   // the repo's refs as the mirror got them, or as Apply last made them
	// copied is the objects Apply wrote into the repo already.
	copied map[string]bool
	unlock func()
}

// NewMirror makes r's mirror in a new folder in parent, a folder of
// devvm's own on the file system the repo is on, where hard links can be
// made. Its caller closes it, which deletes it.
func NewMirror(ctx context.Context, r *Repo, parent string) (*Mirror, error) {
	if _, err := r.common.Lstat(filepath.Join("objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return nil, &FileError{Path: filepath.Join(r.Common, "objects", "info", "alternates"), Err: ErrAlternates}
	}
	if !filepath.IsAbs(parent) {
		return nil, fmt.Errorf("%s: %w", parent, ErrRelativeParent)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	sweep(parent)
	// Its lock first, held while it's used, then its folder: a folder
	// whose lock no one holds is a mirror a killed devvm left.
	dir := filepath.Join(parent, tmpName("git-"))
	unlock, ok, err := platform.TryLockFile(dir + ".lock")
	if err != nil || !ok {
		return nil, cmp.Or(err, os.ErrExist)
	}
	m := &Mirror{Dir: dir, repo: r, host: filepath.Join(dir, "host", "objects"), unlock: unlock}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, errors.Join(err, m.Close())
	}
	if err := m.make(ctx); err != nil {
		return nil, errors.Join(err, m.Close())
	}
	return m, nil
}

// sweep deletes the mirrors in parent that a devvm killed meanwhile left,
// each one whose lock no one holds.
func sweep(parent string) {
	entries, _ := os.ReadDir(parent)
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".lock")
		if !ok || !strings.HasPrefix(name, "git-") {
			continue
		}
		lock := filepath.Join(parent, e.Name())
		unlock, free, err := platform.TryLockFile(lock)
		if err != nil || !free {
			continue
		}
		_ = os.RemoveAll(filepath.Join(parent, name))
		_ = os.Remove(lock)
		unlock()
	}
}

// make makes the mirror's repo, its objects, its config and its refs.
func (m *Mirror) make(ctx context.Context) error {
	if out, err := hostgit.Command(ctx, "init", "-q", "--bare", "--template=", "--object-format="+m.repo.format, m.Dir).CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, out)
	}
	if err := m.linkObjects(); err != nil {
		return err
	}
	if err := m.configure(ctx); err != nil {
		return err
	}
	// Its shallow commits, which bound the history git walks, and its
	// info/exclude and info/attributes, which git reads with the working
	// tree. A split index's shared index comes with the index's
	// copy, which names it (CopySharedIndex).
	shallow, err := m.repo.readFile(false, "shallow", shallowMax)
	if err != nil {
		return err
	}
	attributes, err := m.repo.readFile(false, filepath.Join("info", "attributes"), configMax)
	if err != nil {
		return err
	}
	// Only a warning reads the excludes, so one devvm can't read is none.
	exclude, _ := m.repo.Exclude()
	files := map[string][]byte{"shallow": shallow, filepath.Join("info", "exclude"): exclude, filepath.Join("info", "attributes"): attributes}
	for f, data := range files {
		if len(data) > 0 {
			if err := own(filepath.Join(m.Dir, f), data); err != nil {
				return err
			}
		}
	}
	return m.writeRefs()
}

// CopySharedIndex copies the shared index that index, the repo's own split
// index as devvm read it, names (SharedIndex) from the repo's git dir,
// through no link and at most IndexMax of it, into the mirror's, where git
// looks for it first: that one file alone, as a VM can leave any number of
// them. An index that isn't split needs none.
func (m *Mirror) CopySharedIndex(index []byte) error {
	name, err := SharedIndex(index, m.repo.newHash().Size())
	if err != nil || name == "" {
		return err
	}
	b, err := m.repo.readFile(true, name, IndexMax)
	if err != nil {
		return err
	}
	if b == nil {
		return &FileError{Path: filepath.Join(m.repo.GitDir, name), Err: os.ErrNotExist}
	}
	return own(filepath.Join(m.Dir, name), b)
}

// own writes data as path, a new file in the mirror, devvm's own folder,
// by a name of devvm's: a fixed one, or a shared index's, which
// SharedIndex makes of hex digits alone.
func own(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // a folder of the mirror's, by a name of devvm's
		return err
	}
	return os.WriteFile(path, data, 0o600) //nolint:forbidigo,gosec // the mirror's own new file, by a name of devvm's, in devvm's own folder, which no VM reaches
}

// configure sets the mirror's config: a partial clone's promisor remotes,
// by name alone, so git takes the objects the repo lacks as a partial
// clone's (and fetches none, GIT_NO_LAZY_FETCH); nothing else of the
// repo's config.
func (m *Mirror) configure(ctx context.Context) error {
	cfg, err := m.repo.Config()
	if err != nil {
		return err
	}
	set := [][2]string{{"core.logAllRefUpdates", "false"}}
	if v, _ := configGet(ctx, cfg, "extensions.partialClone"); v != "" && validRemote(v) {
		set = append(set, [2]string{"core.repositoryFormatVersion", "1"}, [2]string{"extensions.partialClone", v})
	}
	out, _ := hostgit.ConfigOf(ctx, cfg, "--null", "--get-regexp", `^remote\..*\.promisor$`)
	for rec := range strings.SplitSeq(string(out), "\x00") {
		key, value, _ := strings.Cut(rec, "\n")
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".promisor")
		if b, _ := hostgit.Bool(value); b && validRemote(name) {
			set = append(set, [2]string{"remote." + name + ".promisor", "true"})
		}
	}
	file := filepath.Join(m.Dir, "config")
	tree, err := treeKeys(ctx, cfg, m.repo)
	if err != nil {
		return err
	}
	set = append(set, tree...)
	// git init wrote what it found of the mirror's own file system, such
	// as core.ignorecase: what neither the repo nor you set goes, so git
	// takes its default, as it does in the repo.
	probed, err := treeSettings(ctx, nil, file)
	if err != nil {
		return err
	}
	for key := range probed {
		if !slices.ContainsFunc(tree, func(kv [2]string) bool { return kv[0] == key }) {
			if err := hostgit.Command(ctx, "config", "--file", file, "--unset-all", key).Run(); err != nil {
				return fmt.Errorf("git config --unset-all %s: %w", key, err)
			}
		}
	}
	for _, kv := range set {
		if err := hostgit.Command(ctx, "config", "--file", file, kv[0], kv[1]).Run(); err != nil {
			return fmt.Errorf("git config %s: %w", kv[0], err)
		}
	}
	return nil
}

// treeKeys are the settings that change how git reads the working tree
// and the index, which the mirror's git reads for the copy into a VM
// (treeSettings), each by its name as git writes it, lower case, as git in
// the repo would take them: yours (hostgit.UserSettings), then the repo's
// own config's, cfg, over them, then its worktree's config.worktree's with
// extensions.worktreeConfig. No file's includes are read.
func treeKeys(ctx context.Context, cfg []byte, r *Repo) ([][2]string, error) {
	values := hostgit.UserSettings(ctx, treeSettingsRe)
	repo, err := treeSettings(ctx, cfg, "-")
	if err != nil {
		return nil, err
	}
	maps.Copy(values, repo)
	if v, _ := configGet(ctx, cfg, "extensions.worktreeConfig"); v != "" {
		if b, _ := hostgit.Bool(v); b {
			wt, err := r.readFile(true, "config.worktree", configMax)
			if err != nil {
				return nil, err
			}
			more, err := treeSettings(ctx, wt, "-")
			if err != nil {
				return nil, err
			}
			maps.Copy(values, more)
		}
	}
	out := make([][2]string, 0, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		out = append(out, [2]string{key, values[key]})
	}
	return out, nil
}

// treeSettingsRe matches the settings treeKeys carries, and none that runs
// a program: line endings (core.autocrlf, core.eol, core.safecrlf), what a
// file's stat says (core.filemode, core.symlinks, core.ignorecase,
// core.precomposeUnicode, core.trustctime, core.checkStat) and a sparse
// checkout's (core.sparseCheckout, core.sparseCheckoutCone, index.sparse,
// sparse.expectFilesOutsideOfPatterns).
const treeSettingsRe = `^(core\.(autocrlf|eol|safecrlf|filemode|symlinks|ignorecase|precomposeunicode|trustctime|checkstat|sparsecheckout|sparsecheckoutcone)|index\.sparse|sparse\.expectfilesoutsideofpatterns)$`

// treeSettings are the settings treeSettingsRe matches in a config, data
// read from stdin when file is "-", else the file of devvm's own, with one
// git config (hostgit.Settings).
func treeSettings(ctx context.Context, data []byte, file string) (map[string]string, error) {
	cmd := hostgit.Command(ctx, "config", "--file="+file, "--no-includes", "--get-regexp", treeSettingsRe)
	if file == "-" {
		cmd.Stdin = bytes.NewReader(data)
	}
	out, err := cmd.Output()
	if exitCode(err) == 1 { // none set
		return map[string]string{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("git config --get-regexp: %w", err)
	}
	return hostgit.Settings(out), nil
}

// validRemote reports whether name is a remote's name git takes, as
// devvm passes it on: a ref's part, no dot.
func validRemote(name string) bool {
	return name != "" && !strings.Contains(name, ".") && RefName("refs/remotes/"+name)
}

// linkObjects links each of the repo's object files into the mirror's
// folder for them (objectFiles), a folder at a time.
func (m *Mirror) linkObjects() error {
	objects, err := within(m.repo.common, "objects", false)
	if err != nil {
		return err
	}
	defer func() { _ = objects.Close() }()
	files, err := objectFiles(objects)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.host, 0o700); err != nil {
		return err
	}
	dst, err := os.OpenRoot(m.host) //nolint:forbidigo // the mirror's own folder, which no VM reaches
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	byDir := map[string][]string{}
	for _, f := range files {
		d, name := path.Split(f)
		byDir[strings.TrimSuffix(d, "/")] = append(byDir[strings.TrimSuffix(d, "/")], name)
	}
	for _, d := range slices.Sorted(maps.Keys(byDir)) {
		if err := linkDir(objects, dst, d, byDir[d]); err != nil {
			return err
		}
	}
	return nil
}

// linkDir links names, files in the folder d of objects, the repo's, into
// the same folder of dst, the mirror's: each opened first, through no
// link, and checked to be a regular file, then hard-linked by name and
// kept only when the link is that very file; else, as across file
// systems, cloned or copied from what was opened (platform.CloneFileIn).
// One that's gone or isn't a regular file is left out.
func linkDir(objects *safefile.Root, dst *os.Root, d string, names []string) error {
	src, err := objects.OpenDir(d)
	if err != nil {
		return nil // swapped meanwhile: none of its files are the repo's
	}
	defer func() { _ = src.Close() }()
	srcFD, err := src.Dir()
	if err != nil {
		return err
	}
	defer func() { _ = srcFD.Close() }()
	if err := dst.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dstFD, err := dst.Open(d) //nolint:forbidigo // the mirror's own folder, for linkat
	if err != nil {
		return err
	}
	defer func() { _ = dstFD.Close() }()
	for _, name := range names {
		f, err := src.Open(name, safefile.Opts{})
		if err != nil {
			continue // gone, or no longer a regular file
		}
		err = linkOne(srcFD, dstFD, dst, d, name, f)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// linkOne links name, the regular file f opened in srcFD, into dstFD, the
// folder d of dst, or clones or copies f there when the link fails or
// isn't f.
func linkOne(srcFD, dstFD *os.File, dst *os.Root, d, name string, f *safefile.File) error {
	rel := filepath.Join(d, name)
	if err := platform.LinkAt(srcFD, name, dstFD, name); err == nil {
		if fi, err := dst.Lstat(rel); err == nil && fi.Mode().IsRegular() && os.SameFile(fi, f.Info) {
			return nil
		}
		_ = dst.Remove(rel)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return platform.CloneFileIn(dst, rel, f.File, 0o444)
}

// writeRefs writes the repo's refs into the mirror, as devvm read them:
// its direct refs as packed-refs, its symbolic ones each a file, and its
// HEAD.
func (m *Mirror) writeRefs() error {
	refs, err := m.repo.Refs()
	if err != nil {
		return err
	}
	m.before = refs
	var packed strings.Builder
	for _, name := range slices.Sorted(maps.Keys(refs.Direct)) {
		packed.WriteString(refs.Direct[name] + " " + name + "\n")
	}
	if err := own(filepath.Join(m.Dir, "packed-refs"), []byte(packed.String())); err != nil {
		return err
	}
	for name, target := range refs.Symbolic {
		if err := own(filepath.Join(m.Dir, filepath.FromSlash(name)), []byte("ref: "+target+"\n")); err != nil {
			return err
		}
	}
	symref, oid, err := m.repo.Head()
	if err != nil {
		return err
	}
	head := oid + "\n"
	if symref != "" {
		head = "ref: " + symref + "\n"
	}
	return os.WriteFile(filepath.Join(m.Dir, "HEAD"), []byte(head), 0o600) //nolint:forbidigo // the mirror's own HEAD, in devvm's own folder
}

// Close deletes the mirror: its own files, and its links to the repo's,
// never the repo's own; then its lock.
func (m *Mirror) Close() error {
	err := os.RemoveAll(m.Dir)
	if err == nil {
		_ = os.Remove(m.Dir + ".lock")
	}
	m.unlock()
	m.unlock = func() {} // closed once: a cleanup may close it again
	return err
}

// env is what git in the mirror runs with: the repo's objects as an
// alternate store.
func (m *Mirror) env() string {
	alt := m.host
	if strings.ContainsAny(alt, `:"\`) { // git splits the list on colons, and unquotes an entry in quotes
		alt = strconv.Quote(alt)
	}
	return "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alt
}

// Command is hostgit's Command run in the mirror, with args, the repo's
// objects its alternate.
func (m *Mirror) Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := hostgit.Command(ctx, append([]string{"-C", m.Dir}, args...)...)
	cmd.Env = append(cmd.Env, m.env())
	return cmd
}

// Transfer is hostgit's Transfer run in the mirror, as Command is.
func (m *Mirror) Transfer(ctx context.Context, args ...string) (*exec.Cmd, *hostgit.Progress) {
	cmd, p := hostgit.Transfer(ctx, append([]string{"-C", m.Dir}, args...)...)
	cmd.Env = append(cmd.Env, m.env())
	return cmd, p
}

// Apply brings what git added to the mirror into the repo, devvm writing
// it: first each object the mirror has of its own that the repo lacks,
// as a loose object whose hash is checked (WriteObject); then each ref
// that's new, moved or gone since the mirror was made, each checked to
// be what the mirror started from (UpdateRefs).
//
// It may be called again, as each step of a command that fetches lands
// what it brought: each time, it brings only what's new since the last.
func (m *Mirror) Apply(ctx context.Context) error {
	missing, err := m.missing(ctx)
	if err != nil {
		return err
	}
	if err := m.copyObjects(ctx, missing); err != nil {
		return err
	}
	if m.copied == nil {
		m.copied = map[string]bool{}
	}
	for _, oid := range missing {
		m.copied[oid] = true
	}
	return m.applyRefs(ctx)
}

// missing is the objects the mirror has of its own (git cat-file
// --batch-all-objects, without the alternate) that the repo's objects,
// as linked, lack.
func (m *Mirror) missing(ctx context.Context) ([]string, error) {
	own, err := hostgit.Output(ctx, "-C", m.Dir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	if err != nil || len(own) == 0 {
		return nil, err
	}
	check := hostgit.Command(ctx, "-C", m.Dir, "cat-file", "--batch-check=%(objectname)")
	check.Env = append(check.Env, "GIT_OBJECT_DIRECTORY="+m.host)
	check.Stdin = strings.NewReader(string(own))
	out, err := check.Output()
	if err != nil {
		return nil, err
	}
	var missing []string
	for line := range strings.Lines(string(out)) {
		if oid, ok := strings.CutSuffix(strings.TrimSpace(line), " missing"); ok && oidPattern.MatchString(oid) && !m.copied[oid] {
			missing = append(missing, oid)
		}
	}
	return missing, nil
}

// copyObjects writes the objects oids from the mirror into the repo, each
// read through git cat-file --batch, as it comes.
func (m *Mirror) copyObjects(ctx context.Context, oids []string) error {
	if len(oids) == 0 {
		return nil
	}
	cat, p := hostgit.Transfer(ctx, "-C", m.Dir, "cat-file", "--batch")
	cat.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	out, err := cat.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cat.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(p.Reader(out))
	rerr := m.readBatch(r, len(oids))
	_, _ = io.Copy(io.Discard, r)
	if err := cat.Wait(); rerr == nil {
		rerr = err
	}
	return rerr
}

// readBatch reads n objects of git cat-file --batch's output from r, each
// written into the repo.
func (m *Mirror) readBatch(r *bufio.Reader, n int) error {
	for range n {
		head, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		f := strings.Fields(head)
		if len(f) != 3 {
			return fmt.Errorf("git cat-file: %q: %w", head, ErrObjectHash)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return err
		}
		if err := m.repo.WriteObject(f[0], f[1], size, r); err != nil {
			return err
		}
		if _, err := r.ReadByte(); err != nil { // git's newline after the data
			return err
		}
	}
	return nil
}

// applyRefs makes the repo's refs what the mirror's are, for each one
// that changed since it was made, read by devvm from the mirror's own
// files as from the repo's (Repo.Refs).
func (m *Mirror) applyRefs(ctx context.Context) error {
	self, err := OpenRepo(ctx, m.Dir, m.Dir)
	if err != nil {
		return err
	}
	after, err := self.Refs()
	_ = self.Close()
	if err != nil {
		return err
	}
	var ups []RefUpdate
	for _, name := range slices.Sorted(maps.Keys(after.Direct)) {
		if oid := after.Direct[name]; m.before.Direct[name] != oid {
			ups = append(ups, RefUpdate{Name: name, Old: m.before.Direct[name], New: oid})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.before.Direct)) {
		if _, ok := after.Direct[name]; !ok {
			ups = append(ups, RefUpdate{Name: name, Old: m.before.Direct[name]})
		}
	}
	if len(ups) == 0 {
		return nil
	}
	if err := m.repo.UpdateRefs(ups); err != nil {
		return err
	}
	m.before.Direct = after.Direct
	return nil
}
