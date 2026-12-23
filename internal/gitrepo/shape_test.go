package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// RefName takes what git check-ref-format takes as a ref's full name, and
// refuses the rest.
func TestRefName(t *testing.T) {
	for name, want := range map[string]bool{
		"refs/heads/main": true, "refs/remotes/devvm/agent/x": true, "refs/heads/a-b_c.d": true,
		"HEAD": false, "refs/heads/": false, "refs//x": false, "refs/heads/.x": false, "refs/heads/x.lock": false,
		"refs/heads/a..b": false, "refs/heads/a@{b": false, "refs/heads/a b": false, "refs/heads/a~b": false,
		"refs/heads/a\x01": false, "refs/heads/x.": false, "refs/heads/*": false, "refs/heads/a:b": false,
	} {
		if got := RefName(name); got != want {
			t.Errorf("RefName(%q) = %v, want %v", name, got, want)
		}
	}
	for name, want := range map[string]bool{"devvm": true, "devvm-web": true, "a.b": false, "a/b": false, "": false} {
		if got := RemoteName(name); got != want {
			t.Errorf("RemoteName(%q) = %v, want %v", name, got, want)
		}
	}
}

// A repo's HEAD is read as the ref it names or the commit it's detached
// at; anything else is refused, naming the file.
func TestHead(t *testing.T) {
	dir := repo(t)
	r := openRepo(t, dir)
	if sym, oid, err := r.Head(); err != nil || sym != "refs/heads/main" || oid != "" {
		t.Errorf("on main: %q %q %v", sym, oid, err)
	}
	git(t, dir, "checkout", "-q", "--detach")
	head := git(t, dir, "rev-parse", "HEAD")
	if sym, oid, err := r.Head(); err != nil || sym != "" || oid != head {
		t.Errorf("detached: %q %q %v", sym, oid, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("junk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Head(); err == nil {
		t.Error("read junk as HEAD")
	}
}

// OpenRepo refuses a repo whose refs are a reftable, and one whose config
// is a link out of the repo's folder, each a FileError naming the file;
// a config linked to a file in the repo's folder is read through the
// link, as git reads it.
func TestOpenRepoRefuses(t *testing.T) {
	dir := repo(t)
	g, err := filepath.EvalSymlinks(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(g, "config")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(append([]byte{}, b...), "[extensions]\n\trefStorage = reftable\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = OpenRepo(t.Context(), g, g)
	if fe, ok := errors.AsType[*FileError](err); !ok || !errors.Is(err, ErrReftable) || fe.Path != g || !strings.Contains(err.Error(), g) {
		t.Errorf("a reftable: %v", err)
	}
	inside := filepath.Join(filepath.Dir(g), "gitconfig")
	if err := os.WriteFile(inside, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../gitconfig", cfg); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRepo(t.Context(), g, g)
	if err != nil {
		t.Fatalf("a config linked inside: %v", err)
	}
	if got, err := r.Config(); err != nil || !bytes.Equal(got, b) {
		t.Errorf("read through the link: %q, %v", got, err)
	}
	_ = r.Close()
	outside := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(outside, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, cfg); err != nil {
		t.Fatal(err)
	}
	_, err = OpenRepo(t.Context(), g, g)
	if fe, ok := errors.AsType[*FileError](err); !ok || !errors.Is(err, ErrOutside) || fe.Path != cfg {
		t.Errorf("a config linked out: %v", err)
	}
	for _, p := range []string{filepath.Join(g, "nowhere"), filepath.Join(g, "HEAD")} {
		if _, err := Dir(p); err == nil {
			t.Errorf("Dir(%s) opened", p)
		}
	}
}

// The remotes the repo's config has, and a remote removed that its config
// no longer names, whose refs still go.
func TestRemotesListed(t *testing.T) {
	dir := repo(t)
	git(t, dir, "remote", "add", "b", "x:/b")
	git(t, dir, "remote", "add", "a", "x:/a")
	git(t, dir, "config", "remote.a.url", "x:/a2", "--add")
	r := openRepo(t, dir)
	if got, err := r.AllRemoteURLs(t.Context()); err != nil || !slices.Equal(got["a"], []string{"x:/a", "x:/a2"}) || !slices.Equal(got["b"], []string{"x:/b"}) || len(got) != 2 {
		t.Errorf("remotes %q, %v", got, err)
	}
	if got, err := r.RemoteURLs(t.Context(), "a"); err != nil || !slices.Equal(got, []string{"x:/a", "x:/a2"}) {
		t.Errorf("a's urls %q, %v", got, err)
	}
	for _, name := range []string{"none", "a.b"} {
		if got, err := r.RemoteURLs(t.Context(), name); err != nil || got != nil {
			t.Errorf("%s's urls %q, %v", name, got, err)
		}
	}
	git(t, dir, "update-ref", "refs/remotes/gone/main", "HEAD")
	if err := r.RemoveRemote(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "for-each-ref", "refs/remotes/gone"); got != "" {
		t.Errorf("left %s", got)
	}
	if err := r.RemoveRemote(t.Context(), "a.b"); err == nil {
		t.Error("removed a remote whose name has a dot")
	}
	empty := openRepo(t, repo(t))
	if got, err := empty.AllRemoteURLs(t.Context()); err != nil || got != nil {
		t.Errorf("no remotes: %q, %v", got, err)
	}
}

// A SHA-256 repo's object is written by its own hash, and one the repo
// has already stays as it is, its data read past; a type git doesn't have
// is refused.
func TestWriteObjectFormats(t *testing.T) {
	_ = repo(t) // the test's git identity and config
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--object-format=sha256", "-b", "main")
	r := openRepo(t, dir)
	data := []byte("hello\n")
	in := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		t.Fatal(err)
	}
	blob := git(t, dir, "hash-object", in)
	if err := r.WriteObject(blob, "blob", int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "cat-file", "blob", blob); got != "hello" {
		t.Errorf("cat-file %q", got)
	}
	rest := bytes.NewReader(append(append([]byte{}, data...), "after"...))
	if err := r.WriteObject(blob, "blob", int64(len(data)), rest); err != nil {
		t.Fatal(err)
	}
	if left, _ := rest.ReadByte(); left != 'a' {
		t.Errorf("read past it to %q", left)
	}
	if err := r.WriteObject(blob, "file", 1, strings.NewReader("x")); !errors.Is(err, ErrObjectHash) {
		t.Errorf("a type git doesn't have: %v", err)
	}
	if err := r.WriteObject(blob[:40], "blob", 1, strings.NewReader("x")); !errors.Is(err, ErrObjectHash) {
		t.Errorf("a SHA-1 name in a SHA-256 repo: %v", err)
	}
}

// The mirror has the settings for how git reads the repo's working tree
// and index, yours under the repo's and its worktree's config.worktree
// over them, a key with no value as true, and none that git init found of
// the mirror's own folder that neither sets, nor any other of the repo's
// settings.
func TestMirrorTreeSettings(t *testing.T) {
	dir := repo(t)
	mine := "[core]\n\tautocrlf = true\n\ttrustctime = false\n[filter \"y\"]\n\tclean = cat\n"
	global := filepath.Join(t.TempDir(), "global")
	if err := os.WriteFile(global, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	for _, key := range []string{"core.ignorecase", "core.precomposeunicode", "core.filemode"} {
		_ = stubtest.Git(t.Context(), "-C", dir, "config", "--unset-all", key).Run()
	}
	git(t, dir, "config", "core.autocrlf", "input")
	git(t, dir, "config", "core.eol", "crlf")
	git(t, dir, "config", "extensions.worktreeConfig", "true")
	git(t, dir, "config", "filter.x.clean", "cat")
	cfg := filepath.Join(dir, ".git", "config")
	b, err := os.ReadFile(cfg) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, append(b, "[core]\n\tsymlinks\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "config", "--worktree", "core.eol", "lf")
	git(t, dir, "config", "--worktree", "sparse.expectFilesOutsideOfPatterns", "true")
	m, err := NewMirror(t.Context(), openRepo(t, dir), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	got := map[string]string{}
	out := git(t, m.Dir, "config", "--file", filepath.Join(m.Dir, "config"), "--get-regexp", treeSettingsRe)
	for line := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		got[k] = v
	}
	want := map[string]string{
		"core.autocrlf": "input", "core.eol": "lf", "core.symlinks": "true", "core.trustctime": "false",
		"sparse.expectfilesoutsideofpatterns": "true",
	}
	if !maps.Equal(got, want) {
		t.Errorf("settings %v, want %v", got, want)
	}
	if out, err := stubtest.Git(t.Context(), "config", "--file", filepath.Join(m.Dir, "config"), "filter.x.clean").Output(); err == nil {
		t.Errorf("the repo's filter: %s", out)
	}
}

// A config's edit holds git's lock from before it reads the config until
// it's renamed into place, so no git config meanwhile is lost: git's own
// write fails while devvm edits, and the edit starts from what's there
// once it holds the lock. A deleted ref's packed-refs is rewritten under
// its own lock in the same way.
func TestRewriteLocksFirst(t *testing.T) {
	dir := repo(t)
	r := openRepo(t, dir)
	err := r.EditConfig(t.Context(), func(ctx context.Context, file string) error {
		if _, err := os.Lstat(filepath.Join(dir, ".git", "config.lock")); err != nil {
			t.Errorf("no lock while editing: %v", err)
		}
		if out, err := stubtest.Git(ctx, "-C", dir, "config", "user.thing", "mine").CombinedOutput(); err == nil {
			t.Errorf("git wrote the config while devvm held its lock: %s", out)
		}
		return hostgit.Command(ctx, "config", "--file", file, "e2e.k", "v").Run()
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "config", "e2e.k"); got != "v" {
		t.Errorf("e2e.k %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git", "config.lock")); err == nil {
		t.Error("the lock stayed")
	}
	git(t, dir, "branch", "gone")
	git(t, dir, "pack-refs", "--all")
	head := git(t, dir, "rev-parse", "HEAD")
	if err := r.UpdateRefs([]RefUpdate{{Name: "refs/heads/gone", Old: head}}); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
		t.Errorf("refs %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git", "packed-refs.lock")); err == nil {
		t.Error("packed-refs' lock stayed")
	}
}

// A split index names its shared index, from which a gitlink is read too,
// and a mirror gets that one shared index alone, never another the git
// dir holds, and only when the index's copy asks for it; an entry the
// split index replaces, which has no path of its own, isn't listed.
func TestSharedIndex(t *testing.T) {
	dir := repo(t)
	head := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+head+",s")
	git(t, dir, "update-index", "--split-index")
	git(t, dir, "update-index", "--cacheinfo", "160000,"+head+",s")
	g := filepath.Join(dir, ".git")
	decoy := "sharedindex." + strings.Repeat("0", 40)
	if err := os.WriteFile(filepath.Join(g, decoy), []byte("not an index"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(g, "index")) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	name, err := SharedIndex(data, 20)
	if err != nil || !strings.HasPrefix(name, "sharedindex.") {
		t.Fatalf("shared %q, %v", name, err)
	}
	if own, err := IndexEntries(data, 20); err != nil || slices.ContainsFunc(own, func(e IndexEntry) bool { return e.Path == "" }) {
		t.Errorf("split entries %v, %v", own, err)
	}
	m, err := NewMirror(t.Context(), openRepo(t, dir), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	for _, n := range []string{name, decoy} {
		if _, err := os.Lstat(filepath.Join(m.Dir, n)); err == nil {
			t.Errorf("the mirror has %s before the index's copy", n)
		}
	}
	if err := m.CopySharedIndex(data); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(m.Dir, decoy)); err == nil {
		t.Error("the mirror has a shared index that the index doesn't name")
	}
	shared, err := os.ReadFile(filepath.Join(m.Dir, name)) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	entries, err := IndexEntries(shared, 20)
	if err != nil || !slices.ContainsFunc(entries, func(e IndexEntry) bool { return e.Mode == Gitlink && e.Path == "s" }) {
		t.Errorf("shared entries %v, %v", entries, err)
	}
	git(t, dir, "update-index", "--no-split-index")
	plain, _ := os.ReadFile(filepath.Join(dir, ".git", "index")) //nolint:gosec // the test's own
	if name, err := SharedIndex(plain, 20); err != nil || name != "" {
		t.Errorf("unsplit: %q, %v", name, err)
	}
	if err := m.CopySharedIndex(plain); err != nil {
		t.Errorf("unsplit: %v", err)
	}
	if err := os.Remove(filepath.Join(g, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := m.CopySharedIndex(data); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a shared index gone: %v", err)
	}
}

// The files a repo's objects folder holds that git reads as objects, and
// none of what else a VM could leave there.
func TestObjectFile(t *testing.T) {
	for _, c := range []struct {
		dir, name string
		want      bool
	}{
		{"ab", strings.Repeat("c", 38), true},
		{"ab", strings.Repeat("c", 62), true},
		{"ab", "tmp_obj_x", false},
		{"ab", strings.Repeat("C", 38), false},
		{"pack", "pack-1.pack", true},
		{"pack", "pack-1.idx", true},
		{"pack", "pack-1.promisor", true},
		{"pack", "pack-1.keep", false},
		{"pack", ".pack", false},
		{"pack", "x.idx", false},
	} {
		if got := objectFile(c.dir, c.name); got != c.want {
			t.Errorf("objectFile(%s, %s) = %v", c.dir, c.name, got)
		}
	}
}

// A mirror's repo has the repo's partial clone's promisor remotes, by name
// alone, its shallow commits and its info/exclude; a folder of mirrors
// with a colon in its path is named to git in quotes; and a mirror a
// killed devvm left, whose lock no one holds, goes at the next one's
// start, while one in use stays.
func TestMirrorShape(t *testing.T) {
	dir := repo(t)
	git(t, dir, "config", "remote.origin.url", "https://example.com/r")
	git(t, dir, "config", "remote.origin.promisor", "true")
	git(t, dir, "config", "remote.bad.name.promisor", "true")
	git(t, dir, "config", "core.repositoryFormatVersion", "1")
	git(t, dir, "config", "extensions.partialClone", "origin")
	g := filepath.Join(dir, ".git")
	head := git(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(g, "shallow"), []byte(head+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g, "info", "exclude"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(t.TempDir(), "a:b")
	if err := os.MkdirAll(filepath.Join(parent, "git-left"), 0o700); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(parent, "git-held")
	if err := os.MkdirAll(held, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := platform.TryLockFile(held + ".lock")
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer unlock()
	if err := os.WriteFile(filepath.Join(parent, "git-left.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewMirror(t.Context(), openRepo(t, dir), parent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(parent, "git-left")); err == nil {
		t.Error("a mirror left behind stayed")
	}
	if _, err := os.Stat(held); err != nil {
		t.Error("a mirror in use went")
	}
	cfg := git(t, m.Dir, "config", "--list")
	for _, want := range []string{"extensions.partialclone=origin", "remote.origin.promisor=true"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %s:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "remote.origin.url") || strings.Contains(cfg, "bad.name") {
		t.Errorf("config has more of the repo's:\n%s", cfg)
	}
	for f, want := range map[string]string{"shallow": head + "\n", filepath.Join("info", "exclude"): "*.log\n"} {
		if b, err := os.ReadFile(filepath.Join(m.Dir, f)); err != nil || string(b) != want { //nolint:gosec // the test's own
			t.Errorf("%s: %q, %v", f, b, err)
		}
	}
	if got := m.env(); !strings.HasPrefix(got, `GIT_ALTERNATE_OBJECT_DIRECTORIES="`) {
		t.Errorf("env %s", got)
	}
	if got, err := m.Command(t.Context(), "rev-parse", "HEAD").Output(); err != nil || strings.TrimSpace(string(got)) != head {
		t.Errorf("rev-parse in the mirror: %q, %v", got, err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Errorf("closed again: %v", err)
	}
	if _, err := NewMirror(t.Context(), openRepo(t, dir), "relative"); !errors.Is(err, ErrRelativeParent) {
		t.Errorf("a relative folder: %v", err)
	}
	if err := os.WriteFile(filepath.Join(g, "objects", "info", "alternates"), []byte("/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewMirror(t.Context(), openRepo(t, dir), parent); !errors.Is(err, ErrAlternates) {
		t.Errorf("alternates: %v", err)
	}
}
