package gitrepo

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// UpdateRefs makes, moves and deletes refs as git would, loose and
// packed ones, and git reads them so after.
func TestUpdateRefs(t *testing.T) {
	dir := repo(t)
	one := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	two := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "branch", "packed", one)
	git(t, dir, "branch", "loose", one)
	git(t, dir, "pack-refs", "--all")
	git(t, dir, "update-ref", "refs/heads/loose", two)
	git(t, dir, "update-ref", "refs/heads/gone", one)
	r := openRepo(t, dir)
	err := r.UpdateRefs([]RefUpdate{
		{Name: "refs/remotes/devvm/new", New: two},
		{Name: "refs/heads/packed", Old: one, New: two},
		{Name: "refs/heads/loose", Old: two},
		{Name: "refs/heads/gone", Old: one},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
	want := "refs/heads/main " + two + "\nrefs/heads/packed " + two + "\nrefs/remotes/devvm/new " + two
	if got != want {
		t.Errorf("refs:\n%s\nwant:\n%s", got, want)
	}
	if out := git(t, dir, "fsck", "--no-dangling"); out != "" {
		t.Errorf("fsck: %s", out)
	}
}

// UpdateRefs checks each ref is what it was planned from, and refuses a
// name another ref takes, as git does, changing none of them then.
func TestUpdateRefsRefuses(t *testing.T) {
	dir := repo(t)
	one := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "update-ref", "refs/heads/a/b", one)
	r := openRepo(t, dir)
	for name, ups := range map[string][]RefUpdate{
		"moved":         {{Name: "refs/heads/main", Old: strings.Repeat("0", 40), New: one}},
		"there already": {{Name: "refs/heads/main", New: one}},
		"a folder's":    {{Name: "refs/heads/a", New: one}},
		"below a ref's": {{Name: "refs/heads/a/b/c", New: one}},
		"not a ref":     {{Name: "refs/heads/x..y", New: one}},
		"two, one moved": {
			{Name: "refs/heads/fine", New: one},
			{Name: "refs/heads/main", Old: strings.Repeat("0", 40), New: one},
		},
	} {
		before := git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
		if err := r.UpdateRefs(ups); err == nil {
			t.Errorf("%s: made", name)
		}
		if after := git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)"); after != before {
			t.Errorf("%s: refs changed:\n%s", name, after)
		}
	}
}

// A link, a FIFO or a lock in a ref's place, or on its way, never leads
// a ref's write anywhere else, and nothing waits.
func TestUpdateRefsHostile(t *testing.T) {
	dir := repo(t)
	one := git(t, dir, "rev-parse", "HEAD")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs := filepath.Join(dir, ".git", "refs")
	if err := os.Symlink(outside, filepath.Join(refs, "remotes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(refs, "heads", "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(refs, "heads", "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "heads", "held.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := openRepo(t, dir)
	if err := r.UpdateRefs([]RefUpdate{{Name: "refs/remotes/devvm/main", New: one}}); err == nil {
		t.Error("wrote through refs/remotes, a link")
	}
	if err := r.UpdateRefs([]RefUpdate{{Name: "refs/heads/held", New: one}}); err == nil {
		t.Error("wrote past another's lock")
	}
	// A link or a FIFO in a new ref's place is no ref: the ref replaces
	// it, never writing through it.
	for _, name := range []string{"link", "fifo"} {
		if err := r.UpdateRefs([]RefUpdate{{Name: "refs/heads/" + name, New: one}}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if fi, err := os.Lstat(filepath.Join(refs, "heads", name)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v, %v", name, fi, err)
		}
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "mine\n" { //nolint:gosec // the test's own
		t.Errorf("the file outside: %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("the folder outside has %d entries", len(entries))
	}
}

// WriteObject writes a loose object git reads, and refuses data whose
// hash isn't its name, and a link on the way.
func TestWriteObject(t *testing.T) {
	dir := repo(t)
	r := openRepo(t, dir)
	data := []byte("hello\n")
	oid := "ce013625030ba8dba906f756967f9e9ca394464a"
	if err := r.WriteObject(oid, "blob", int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "cat-file", "blob", oid); got != "hello" {
		t.Errorf("cat-file: %q", got)
	}
	wrong := strings.Repeat("1", 40)
	if err := r.WriteObject(wrong, "blob", int64(len(data)), bytes.NewReader(data)); !errors.Is(err, ErrObjectHash) {
		t.Errorf("a wrong name: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git", "objects", "11", wrong[2:])); err == nil {
		t.Error("wrote the object of a wrong name")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".git", "objects", "aa")); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteObject("aa"+strings.Repeat("0", 38), "blob", 1, strings.NewReader("x")); err == nil {
		t.Error("wrote through a link")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside: %v", entries)
	}
}

// AddRemote and RemoveRemote change the repo's config and refs as git
// remote add and git remote remove do.
func TestRemotes(t *testing.T) {
	ours, theirs := repo(t), repo(t)
	for _, d := range []string{ours, theirs} {
		git(t, d, "config", "branch.main.remote", "devvm")
		git(t, d, "config", "branch.main.merge", "refs/heads/main")
	}
	git(t, theirs, "remote", "add", "devvm", "vm:/p")
	r := openRepo(t, ours)
	if err := r.AddRemote(t.Context(), "devvm", "vm:/p"); err != nil {
		t.Fatal(err)
	}
	list := func(d string) []string {
		return strings.Split(git(t, d, "config", "--local", "--list"), "\n")
	}
	if got, want := list(ours), list(theirs); !slices.Equal(got, want) {
		t.Errorf("after add:\n%q\nwant:\n%q", got, want)
	}
	if urls, err := r.RemoteURLs(t.Context(), "devvm"); err != nil || !slices.Equal(urls, []string{"vm:/p"}) {
		t.Errorf("urls %q, %v", urls, err)
	}
	// Each repo's remote branch is its own commit: the two repos' commits differ when their
	// times do.
	for _, d := range []string{ours, theirs} {
		git(t, d, "update-ref", "refs/remotes/devvm/main", git(t, d, "rev-parse", "HEAD"))
		git(t, d, "symbolic-ref", "refs/remotes/devvm/HEAD", "refs/remotes/devvm/main")
	}
	git(t, theirs, "remote", "remove", "devvm")
	if err := r.RemoveRemote(t.Context(), "devvm"); err != nil {
		t.Fatal(err)
	}
	if got, want := list(ours), list(theirs); !slices.Equal(got, want) {
		t.Errorf("after remove:\n%q\nwant:\n%q", got, want)
	}
	if got := git(t, ours, "for-each-ref", "refs/remotes"); got != "" {
		t.Errorf("refs left: %s", got)
	}
	if err := r.AddRemote(t.Context(), "a.b", "vm:/p"); err == nil {
		t.Error("added a remote whose name has a dot")
	}
}

// EditConfig never writes through a config that's a link, nor waits on
// one that's a FIFO, and refuses a config another holds the lock of.
func TestEditConfigHostile(t *testing.T) {
	dir := repo(t)
	cfg := filepath.Join(dir, ".git", "config")
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("[user]\n\tname = me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, _ := filepath.EvalSymlinks(filepath.Join(dir, ".git"))
	if err := os.WriteFile(cfg+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := openRepo(t, dir)
	if err := r.AddRemote(t.Context(), "devvm", "vm:/p"); err == nil {
		t.Error("wrote past another's lock")
	}
	if err := os.Remove(cfg + ".lock"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg, cfg+".was"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, cfg); err != nil {
		t.Fatal(err)
	}
	if err := r.AddRemote(t.Context(), "devvm", "vm:/p"); err == nil {
		t.Error("edited a config that's a link")
	}
	if b, _ := os.ReadFile(outside); string(b) != "[user]\n\tname = me\n" { //nolint:gosec // the test's own
		t.Errorf("the file outside: %q", b)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRepo(t.Context(), g, g); err == nil {
		t.Error("opened a repo whose config is a FIFO")
	}
}
