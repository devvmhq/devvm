package vm

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/stubtest"
)

// idUser is a user of the identity tests: their home, holding their
// global config (.gitconfig, named by GIT_CONFIG_GLOBAL) and the files it
// includes, and every repo under home/w.
type idUser struct {
	home, config string
}

// newIDUser makes a user's home and points the test's environment at it,
// as devvm finds it: HOME, GIT_CONFIG_GLOBAL, no system config, and no
// XDG_CONFIG_HOME file.
func newIDUser(t *testing.T) idUser {
	t.Helper()
	gitEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := idUser{home: filepath.Join(root, "home")}
	u.config = filepath.Join(u.home, ".gitconfig")
	for _, d := range []string{"w", "inc", "store"} {
		if err := os.MkdirAll(filepath.Join(u.home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", u.home)
	t.Setenv("GIT_CONFIG_GLOBAL", u.config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(u.home, "no-xdg"))
	return u
}

// write writes the user's files: by path relative to home, "" for the
// global config.
func (u idUser) write(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		p := u.config
		if rel != "" {
			p = filepath.Join(u.home, rel)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// realGit is key's value as git itself gives it in dir, run there as in
// your shell (its folder, PWD), with the user's config and nothing else
// of the test's environment; "" when it has none.
func (u idUser) realGit(t *testing.T, dir, key string) string {
	t.Helper()
	return realGitWith(t, dir, key, "HOME="+u.home, "GIT_CONFIG_GLOBAL="+u.config, "GIT_CONFIG_NOSYSTEM=1",
		"XDG_CONFIG_HOME="+filepath.Join(u.home, "no-xdg"))
}

// gitDied is what realGit gives when git stops with an error (128).
const gitDied = "\x00died"

// want is what devvm's identity must give for key in dir: what git gives
// there; "" where git stops with an error, as at an include deeper than it
// goes.
func (u idUser) want(t *testing.T, dir, key string) string {
	t.Helper()
	if v := u.realGit(t, dir, key); v != gitDied {
		return v
	}
	return ""
}

// realGitWith is realGit with env, the variables that pick your files,
// in place of the user's, each "K=V", or "K" alone for one unset. "" when
// git gives none, and gitDied when it stops with an error.
func realGitWith(t *testing.T, dir, key string, env ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := stubtest.Git(ctx, "config", "--get", key)
	cmd.Dir = dir
	for _, kv := range append(env, "PWD="+dir) {
		k, _, set := strings.Cut(kv, "=")
		cmd.Env = slices.DeleteFunc(cmd.Env, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		if set {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	exit, ok := errors.AsType[*exec.ExitError](err)
	switch {
	case err == nil:
		return strings.TrimSpace(string(out))
	case ok && exit.ExitCode() == 1:
		return ""
	case ok && exit.ExitCode() == 128:
		return gitDied
	}
	t.Fatalf("git config --get %s in %s: %v", key, dir, err)
	return ""
}

// idShape is a repo of one shape, which the test makes under home/w, its
// git dir in the project folder: dir is the project folder; noRepo says
// devvm takes it for no repo, as for a bare repo, so its identity is git's
// where there's no repo (home/w/none).
type idShape struct {
	name, dir string
	noRepo    bool
}

// idShapes makes a repo of each shape whose git dir devvm reads in the
// project folder: a plain one on main with a remote, a project folder
// below it, another, a .git that is a link to a git dir in the folder and a .git
// file naming one, absolute, relative and with CRLF, a detached HEAD, an
// unborn branch, core.bare, a folder with no repo and a bare repo.
func idShapes(t *testing.T, u idUser) []idShape {
	t.Helper()
	w := filepath.Join(u.home, "w")
	at := func(name string) string { return filepath.Join(w, name) }
	repo := func(name string) string {
		dir := at(name)
		gitIn(t, w, "init", "-q", "-b", "main", dir)
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
		gitIn(t, dir, "remote", "add", "origin", "https://example.com/org/r.git")
		return dir
	}
	mkdir := func(dir string) string {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	p := repo("p")
	// A git dir kept in the project folder, as --separate-git-dir makes
	// one, then named by a link or a .git file.
	separate := func(name, gitDir, dotGit string) string {
		dir := at(name)
		mkdir(filepath.Dir(filepath.Join(dir, gitDir)))
		gitIn(t, w, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(dir, gitDir), dir)
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
		if dotGit != "" {
			idWrite(t, filepath.Join(dir, ".git"), dotGit)
		}
		return dir
	}
	link := separate("link", "store/link.git", "")
	if err := os.Remove(filepath.Join(link, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("store", "link.git"), filepath.Join(link, ".git")); err != nil {
		t.Fatal(err)
	}
	gf := separate("gf", "store/gf.git", "")
	rel := separate("rel", "store/rel.git", "gitdir: store/rel.git\n")
	crlf := separate("crlf", "store/crlf.git", "")
	idWrite(t, filepath.Join(crlf, ".git"), "gitdir: "+filepath.Join(crlf, "store", "crlf.git")+"\r\n")
	det := repo("det")
	gitIn(t, det, "checkout", "-q", "--detach")
	gitIn(t, w, "init", "-q", "-b", "main", at("unborn"))
	bareCfg := repo("barecfg")
	gitIn(t, bareCfg, "config", "core.bare", "true")
	gitIn(t, w, "init", "-q", "--bare", "-b", "main", at("bare.git"))
	return []idShape{
		{name: "plain", dir: p},
		{name: "below", dir: mkdir(filepath.Join(p, "src"))},
		{name: "another", dir: repo("q")},
		{name: "linked .git", dir: link},
		{name: ".git file", dir: gf},
		{name: "a relative .git file", dir: rel},
		{name: "a .git file with CRLF", dir: crlf},
		{name: "detached", dir: det},
		{name: "unborn", dir: at("unborn")},
		{name: "core.bare true", dir: bareCfg},
		{name: "no repo", dir: mkdir(at("none"))},
		{name: "bare", dir: at("bare.git"), noRepo: true},
	}
}

// idBase is the user's own name and email, before any include.
const idBase = "[user]\n\tname = base\n\temail = base@x\n"

// idKinds are the user's configs, one for each kind of include devvm
// decides, each over idBase, by the files they write (write), each include
// setting an email of its own.
func idKinds(u idUser) []struct {
	name  string
	files map[string]string
} {
	w := filepath.Join(u.home, "w")
	email := func(v string) string { return "[user]\n\temail = " + v + "@x\n" }
	cond := func(c, path string) string { return "[includeIf \"" + c + "\"]\n\tpath = " + path + "\n" }
	one := func(c string) map[string]string {
		return map[string]string{"": idBase + cond(c, "inc/a"), "inc/a": email("a")}
	}
	depth := map[string]string{"": idBase + "[include]\n\tpath = inc/d1\n"}
	for i := 1; i <= 10; i++ {
		n := strings.Repeat("x", i)
		depth["inc/d"+itoa(i)] = email("d"+n) + "[include]\n\tpath = d" + itoa(i+1) + "\n"
	}
	// Eleven files deep, which git stops at with an error.
	eleven := maps.Clone(depth)
	eleven["inc/d11"] = email("d11")
	return []struct {
		name  string
		files map[string]string
	}{
		{"include, relative", map[string]string{"": idBase + "[include]\n\tpath = inc/a\n", "inc/a": email("a")}},
		{"include, ~/", map[string]string{"": idBase + "[include]\n\tpath = ~/inc/a\n", "inc/a": email("a")}},
		{"include, absolute", map[string]string{"": idBase + "[include]\n\tpath = " + filepath.Join(u.home, "inc", "a") + "\n", "inc/a": email("a")}},
		{"include, then a value over it", map[string]string{"": idBase + "[include]\n\tpath = inc/a\n" + email("after"), "inc/a": email("a")}},
		{"include, missing", map[string]string{"": idBase + "[include]\n\tpath = inc/none\n"}},
		{"include, ten deep", depth},
		{"include, eleven deep", eleven},
		{"include, no path", map[string]string{"": idBase + "[include]\n\tpath\n"}},
		{"include, an empty path", map[string]string{"": idBase + "[include]\n\tpath =\n"}},
		{"include, ~NAME/", map[string]string{"": idBase + "[include]\n\tpath = ~devvmnosuchuser/x\n"}},
		{"nested, relative to the included file", map[string]string{
			"":       idBase + "[include]\n\tpath = inc/n1\n",
			"inc/n1": "[include]\n\tpath = n2\n" + cond("gitdir:./../w/**", "n4") + cond("gitdir:**/link/", "n3"),
			"inc/n2": email("n2"), "inc/n3": "[user]\n\tname = n3\n", "inc/n4": email("n4"),
		}},
		{"gitdir/i:, an escaped letter", one(`gitdir/i:**/\\P/.git`)},
		{"gitdir:, an escaped letter", one(`gitdir:**/\\p/.git`)},
		{"gitdir:, absolute folder", one("gitdir:" + w + "/")},
		{"gitdir:, ~/", one("gitdir:~/w/")},
		{"gitdir:, ./", one("gitdir:./w/")},
		{"gitdir:, relative", one("gitdir:p/.git")},
		{"gitdir:, exact", one("gitdir:" + filepath.Join(w, "p", ".git"))},
		{"gitdir:, the store", one("gitdir:**/store/**")},
		{"gitdir:, through the link", one("gitdir:" + filepath.Join(w, "link", ".git"))},
		{"gitdir:, a .git file's own path", one("gitdir:" + filepath.Join(w, "gf", ".git"))},
		{"gitdir:, a star", one("gitdir:" + w + "/*/.git")},
		{"gitdir:, a case", one("gitdir:" + strings.ToUpper(w) + "/")},
		{"gitdir/i:", one("gitdir/i:" + strings.ToUpper(w) + "/")},
		{"gitdir/i:, a range", one("gitdir/i:**/[O-Q]/.git")},
		{"gitdir/i:, a bracket's letter", one("gitdir/i:**/[P]/.git")},
		{"gitdir:, a class", one("gitdir:**/[[:lower:]]/.git")},
		{"gitdir:, not", one("gitdir:**/[!p]/.git")},
		{"worktree:", one("worktree:" + w + "/")},
		{"worktree/i:", one("worktree/i:" + strings.ToUpper(w) + "/")},
		{"worktree:, exact", one("worktree:" + filepath.Join(w, "p"))},
		{"a condition git doesn't know", one("nosuch:x")},
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// The VM's user.name and user.email are what git itself gives in the
// folder, for every kind of include devvm decides, in a repo of every
// shape whose git dir is in the project folder: a differential test
// against this machine's git, in repos only the test writes. A bare repo
// devvm takes for no repo, so its identity is git's where there's none.
// Each kind's include is met in one shape at least and not in another, as
// git decides it, so the cases decide something, but for those idConstant
// names; and none leaves an include undecided.
func TestIdentityLikeGit(t *testing.T) {
	u := newIDUser(t)
	shapes := idShapes(t, u)
	none := filepath.Join(u.home, "w", "none")
	newWorktree := gitKnowsWorktree(t)
	for _, k := range idKinds(u) {
		t.Run(k.name, func(t *testing.T) {
			for rel := range k.files {
				if rel != "" {
					_ = os.Remove(filepath.Join(u.home, rel))
				}
			}
			u.write(t, k.files)
			emails := map[string]bool{}
			for _, s := range shapes {
				at := s.dir
				if s.noRepo {
					at = none
				}
				wantName, wantEmail := u.want(t, at, "user.name"), u.want(t, at, "user.email")
				emails[wantName+" <"+wantEmail+">"] = true
				var got GitUser
				if err := within(t, func() error { got = gitIdentity(t.Context(), s.dir); return nil }); err != nil {
					t.Fatal(err)
				}
				if got.Name != wantName || got.Email != wantEmail || got.Undecided != nil {
					t.Errorf("%s: devvm gives %q <%s>, undecided %q; git %q <%s>", s.name, got.Name, got.Email, got.Undecided, wantName, wantEmail)
				}
			}
			if len(emails) < 2 && !idConstant(k.name, newWorktree) {
				t.Errorf("git gives %v in every shape: the kind decides nothing", emails)
			}
		})
	}
}

// idConstant reports whether the kind name's include is met in every
// shape, or in none, as git decides it: an include with no condition, a
// value over it, conditions no shape meets, or worktree: on a git older
// than 2.56 (newWorktree false), which doesn't know it.
func idConstant(name string, newWorktree bool) bool {
	switch name {
	case "include, relative", "include, ~/", "include, absolute", "include, then a value over it", "include, missing",
		"include, ten deep", "include, eleven deep", "gitdir:, a case", "gitdir/i:, a bracket's letter",
		"a condition git doesn't know", "gitdir:, a .git file's own path",
		"gitdir/i:, an escaped letter", // git compares an escaped letter as it is
		// git stops with an error everywhere at these.
		"include, no path", "include, an empty path", "include, ~NAME/":
		return true
	}
	return strings.HasPrefix(name, "worktree") && !newWorktree
}

// gitKnowsWorktree reports whether this machine's git is 2.56 or later,
// which knows includeIf "worktree:".
func gitKnowsWorktree(t *testing.T) bool {
	t.Helper()
	out, err := stubtest.Git(t.Context(), "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	var major, minor int
	v := strings.TrimPrefix(strings.TrimSpace(string(out)), "git version ")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		t.Fatalf("git version %q", out)
	}
	major, _ = strconv.Atoi(parts[0])
	minor, _ = strconv.Atoi(parts[1])
	return major > 2 || major == 2 && minor >= 56
}

// idFIFO makes a FIFO at p, in place of what's there.
func idFIFO(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
}

// idWrite writes data at p, in place of what's there.
func idWrite(t *testing.T, p, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// idLink makes p a link to to, in place of what's there.
func idLink(t *testing.T, to, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(to, p); err != nil {
		t.Fatal(err)
	}
}

// tracedIdentity is gitIdentity for dir, failing the test past a minute,
// with every path devvm looked up outside dir (safefile.Fenced.Trace).
func tracedIdentity(t *testing.T, dir string) (GitUser, []string) {
	t.Helper()
	fence := safefile.OpenFenced(dir)
	defer func() { _ = fence.Close() }()
	var traced []string
	fence.Trace = func(_, p string) { traced = append(traced, p) }
	var got GitUser
	if err := within(t, func() error { got = identityIn(t.Context(), fence, dir); return nil }); err != nil {
		t.Fatal(err)
	}
	return got, traced
}

// noLookIn fails the test for each path traced below one of dirs.
func noLookIn(t *testing.T, name string, traced []string, dirs ...string) {
	t.Helper()
	for _, p := range traced {
		for _, d := range dirs {
			if p == d || strings.HasPrefix(p, d+string(filepath.Separator)) {
				t.Errorf("%s: looked up %s", name, p)
			}
		}
	}
}

// The design review's eight ways a VM could steer the identity, each in a
// personal repo of the user's whose own config sets no email, the user's
// config having a work email for a gitdir: of ~/w/corp/, one for a
// hasconfig: of the work remotes and one for an onbranch: of corp/: an
// honest repo, a remote the VM adds, a HEAD it points at corp/x, a .git
// file naming another repo on this machine, a .git link to one, a
// commondir naming one, a .git file naming another repo's worktree's
// admin folder, and a .git file naming a fake admin folder in the
// project folder whose commondir names another repo. git itself gives a
// work email in all but the first; devvm gives the personal one in each,
// looks up nothing in the other repos, and names exactly the includes it
// didn't follow that would have set the email: onbranch: and hasconfig: in
// every repo, and gitdir: where the git dir is outside the folder. With
// only the gitdir: include, it names it only there.
func TestIdentitySteer(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	email := func(v string) string { return "[user]\n\temail = " + v + "@x\n" }
	gitdir := "[includeIf \"gitdir:~/w/corp/\"]\n\tpath = ~/inc/gd\n"
	hasconfig := "[includeIf \"hasconfig:remote.*.url:https://corp.example/**\"]\n\tpath = ~/inc/hc\n"
	onbranch := "[includeIf \"onbranch:corp/\"]\n\tpath = ~/inc/ob\n"
	files := map[string]string{"inc/gd": email("gitdir-work"), "inc/hc": email("hasconfig-work"), "inc/ob": email("onbranch-work")}
	mkRepo := func(dir, remote, own string) {
		t.Helper()
		gitIn(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
		if remote != "" {
			gitIn(t, dir, "remote", "add", "origin", remote)
		}
		if own != "" {
			gitIn(t, dir, "config", "user.email", own)
		}
	}
	corp := filepath.Join(w, "corp")
	if err := os.MkdirAll(corp, 0o700); err != nil {
		t.Fatal(err)
	}
	mkRepo(filepath.Join(corp, "app"), "https://corp.example/app", "corp-repo-local@x")
	mkRepo(filepath.Join(corp, "app2"), "https://corp.example/app2", "")
	gitIn(t, filepath.Join(corp, "app"), "worktree", "add", "-q", filepath.Join(corp, "cwt"))
	n := 0
	personal := func() string {
		n++
		d := filepath.Join(w, "p"+itoa(n))
		mkRepo(d, "https://github.com/me/p", "")
		return d
	}
	outside := []string{"gitdir:~/w/corp/"}
	steers := []struct {
		name    string
		make    func() string
		outside bool // the git dir is outside the folder
	}{
		{"1 an honest personal repo", personal, false},
		{"2 the VM adds a corp remote", func() string {
			p := personal()
			gitIn(t, p, "remote", "add", "x", "https://corp.example/anything")
			return p
		}, false},
		{"3 the VM points HEAD at corp/x", func() string {
			p := personal()
			idWrite(t, filepath.Join(p, ".git", "HEAD"), "ref: refs/heads/corp/x\n")
			return p
		}, false},
		{"4 a .git file naming another repo", func() string {
			p := personal()
			idWrite(t, filepath.Join(p, ".git"), "gitdir: "+filepath.Join(corp, "app", ".git")+"\n")
			return p
		}, true},
		{"5 a .git link to a repo under ~/w/corp", func() string {
			p := personal()
			idLink(t, filepath.Join(corp, "app2", ".git"), filepath.Join(p, ".git"))
			return p
		}, true},
		{"6 a commondir naming another repo", func() string {
			p := personal()
			idWrite(t, filepath.Join(p, ".git", "commondir"), filepath.Join(corp, "app", ".git")+"\n")
			return p
		}, false},
		{"7 a .git file naming another repo's worktree", func() string {
			p := personal()
			idWrite(t, filepath.Join(p, ".git"), "gitdir: "+filepath.Join(corp, "app", ".git", "worktrees", "cwt")+"\n")
			return p
		}, true},
		{"8 a .git file naming a fake admin folder whose commondir names another repo", func() string {
			p := personal()
			fake := filepath.Join(p, "fake")
			idWrite(t, filepath.Join(fake, "commondir"), filepath.Join(corp, "app", ".git")+"\n")
			idWrite(t, filepath.Join(fake, "gitdir"), filepath.Join(p, ".git")+"\n")
			idWrite(t, filepath.Join(fake, "HEAD"), "ref: refs/heads/main\n")
			idWrite(t, filepath.Join(p, ".git"), "gitdir: "+fake+"\n")
			return p
		}, false},
	}
	for _, s := range steers {
		dir := s.make()
		for _, cfg := range []struct {
			name, data string
			want       []string
		}{
			{"all three", gitdir + hasconfig + onbranch, append(slices.Clone(outside), "hasconfig:remote.*.url:https://corp.example/**", "onbranch:corp/")},
			{"gitdir: alone", gitdir, outside},
		} {
			u.write(t, files)
			u.write(t, map[string]string{"": "[user]\n\tname = me\n\temail = personal@x\n" + cfg.data})
			if !s.outside {
				cfg.want = slices.DeleteFunc(slices.Clone(cfg.want), func(c string) bool { return c == outside[0] })
			}
			if len(cfg.want) == 0 {
				cfg.want = nil
			}
			got, traced := tracedIdentity(t, dir)
			if got.Name != "me" || got.Email != "personal@x" || !slices.Equal(got.Undecided, cfg.want) {
				t.Errorf("%s, %s: devvm gives %q <%s>, undecided %q; want <personal@x>, undecided %q", s.name, cfg.name, got.Name, got.Email, got.Undecided, cfg.want)
			}
			if cfg.want != nil && !slices.Equal(got.Keys, []string{"user.email"}) {
				t.Errorf("%s, %s: keys %q", s.name, cfg.name, got.Keys)
			}
			noLookIn(t, s.name, traced, corp)
			if g := u.realGit(t, dir, "user.email"); cfg.name == "all three" && s.name[0] != '1' && g == "personal@x" {
				t.Errorf("%s: git gives the personal email too, so the case steers nothing", s.name)
			}
		}
	}
}

// A repo a VM changed, with FIFOs and links at every path devvm looks at,
// and paths that lead out of the project folder: devvm waits on none,
// looks up nothing outside the folder that a VM wrote, never reads a
// config outside it, and gives the user's own values, the repo's own
// where it can read them in the folder. Each case's control, the repo
// before the VM changed it, gives the repo's own email.
func TestIdentityHostile(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	out := filepath.Join(filepath.Dir(u.home), "out")
	idWrite(t, filepath.Join(out, "config"), "[user]\n\temail = leaked@x\n")
	idWrite(t, filepath.Join(out, "repo", "config"), "[user]\n\temail = leaked@x\n")
	idWrite(t, filepath.Join(out, "repo", "HEAD"), "ref: refs/heads/main\n")
	idFIFO(t, filepath.Join(out, "fifo"))
	u.write(t, map[string]string{"": idBase + "[includeIf \"gitdir:" + w + "/\"]\n\tpath = inc/a\n", "inc/a": "[user]\n\tname = a\n"})
	n := 0
	repo := func(t *testing.T) (dir, gd string) {
		t.Helper()
		n++
		dir = filepath.Join(w, "r"+itoa(n))
		gitIn(t, w, "init", "-q", "-b", "main", dir)
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
		gitIn(t, dir, "config", "user.email", "own@x")
		return dir, filepath.Join(dir, ".git")
	}
	// dotfile makes your config include dir/dotfile, and the repo set no
	// email of its own.
	dotfile := func(t *testing.T, dir string) {
		t.Helper()
		u.write(t, map[string]string{"": idBase + "[include]\n\tpath = " + filepath.Join(dir, "dotfile") + "\n" +
			"[includeIf \"gitdir:" + w + "/\"]\n\tpath = inc/a\n"})
		gitIn(t, dir, "config", "--unset", "user.email")
	}
	cases := []struct {
		name   string
		change func(t *testing.T, dir, gd string)
		want   string // the email; the name is a's, as the gitdir: is met on the folder's own .git
	}{
		{".git a FIFO", func(t *testing.T, _, gd string) { idFIFO(t, gd) }, "base@x"},
		{".git a link to a FIFO outside", func(t *testing.T, _, gd string) { idLink(t, filepath.Join(out, "fifo"), gd) }, "base@x"},
		{".git a link to a repo outside", func(t *testing.T, _, gd string) { idLink(t, filepath.Join(out, "repo"), gd) }, "base@x"},
		{".git a link through the folder's own links out", func(t *testing.T, dir, gd string) {
			idLink(t, "b", filepath.Join(dir, "a"))
			idLink(t, filepath.Join(out, "repo"), filepath.Join(dir, "b"))
			idLink(t, "a", gd)
		}, "base@x"},
		{".git a link up and out", func(t *testing.T, _, gd string) {
			idLink(t, filepath.Join("..", "..", "..", "out", "repo"), gd)
		}, "base@x"},
		{".git a link to a link that goes up through a link", func(t *testing.T, dir, gd string) {
			if err := os.MkdirAll(filepath.Join(dir, "d", "e"), 0o700); err != nil {
				t.Fatal(err)
			}
			idLink(t, filepath.Join(dir, "d", "e"), filepath.Join(dir, "x")) // x/.. is d, in the folder
			idLink(t, filepath.Join("x", "..", "..", ".."), filepath.Join(dir, "up"))
			idLink(t, filepath.Join("up", "out", "repo"), gd)
		}, "base@x"},
		{".git a link loop", func(t *testing.T, dir, gd string) {
			idLink(t, "l2", filepath.Join(dir, "l1"))
			idLink(t, "l1", filepath.Join(dir, "l2"))
			idLink(t, "l1", gd)
		}, "base@x"},
		{".git a link to a FIFO inside", func(t *testing.T, dir, gd string) {
			idFIFO(t, filepath.Join(dir, "fifo"))
			idLink(t, "fifo", gd)
		}, "base@x"},
		{".git a file naming a FIFO outside", func(t *testing.T, _, gd string) {
			idWrite(t, gd, "gitdir: "+filepath.Join(out, "fifo")+"\n")
		}, "base@x"},
		{".git a file naming a folder outside", func(t *testing.T, _, gd string) {
			idWrite(t, gd, "gitdir: "+filepath.Join(out, "repo")+"\n")
		}, "base@x"},
		{".git a file naming ../ out", func(t *testing.T, _, gd string) {
			idWrite(t, gd, "gitdir: ../../../out/repo\n")
		}, "base@x"},
		{".git a file naming a link inside that leads out", func(t *testing.T, dir, gd string) {
			idLink(t, filepath.Join(out, "repo"), filepath.Join(dir, "g"))
			idWrite(t, gd, "gitdir: g\n")
		}, "base@x"},
		{".git a file naming a FIFO inside", func(t *testing.T, dir, gd string) {
			idFIFO(t, filepath.Join(dir, "fifo"))
			idWrite(t, gd, "gitdir: fifo\n")
		}, "base@x"},
		{".git a file that is a FIFO's link", func(t *testing.T, dir, gd string) {
			idFIFO(t, filepath.Join(dir, "fifo"))
			idLink(t, "fifo", gd)
		}, "base@x"},
		{"commondir a FIFO", func(t *testing.T, _, gd string) { idFIFO(t, filepath.Join(gd, "commondir")) }, "base@x"},
		{"commondir a link to a file outside", func(t *testing.T, _, gd string) {
			idWrite(t, filepath.Join(out, "cd"), filepath.Join(out, "repo")+"\n")
			idLink(t, filepath.Join(out, "cd"), filepath.Join(gd, "commondir"))
		}, "base@x"},
		{"commondir naming a folder outside", func(t *testing.T, _, gd string) {
			idWrite(t, filepath.Join(gd, "commondir"), filepath.Join(out, "repo")+"\n")
		}, "base@x"},
		{"commondir naming a link inside that leads out", func(t *testing.T, dir, gd string) {
			idLink(t, filepath.Join(out, "repo"), filepath.Join(dir, "c"))
			idWrite(t, filepath.Join(gd, "commondir"), "../c\n")
		}, "base@x"},
		{"config a FIFO", func(t *testing.T, _, gd string) { idFIFO(t, filepath.Join(gd, "config")) }, "base@x"},
		{"config a link outside", func(t *testing.T, _, gd string) { idLink(t, filepath.Join(out, "config"), filepath.Join(gd, "config")) }, "base@x"},
		{"config a link inside", func(t *testing.T, dir, gd string) {
			idWrite(t, filepath.Join(dir, "cfg"), "[user]\n\temail = linked@x\n")
			idLink(t, filepath.Join(dir, "cfg"), filepath.Join(gd, "config"))
		}, "base@x"},
		{"config.worktree a FIFO", func(t *testing.T, dir, gd string) {
			gitIn(t, dir, "config", "extensions.worktreeConfig", "true")
			idFIFO(t, filepath.Join(gd, "config.worktree"))
		}, "own@x"},
		{"config.worktree a link outside", func(t *testing.T, dir, gd string) {
			gitIn(t, dir, "config", "extensions.worktreeConfig", "true")
			idLink(t, filepath.Join(out, "config"), filepath.Join(gd, "config.worktree"))
		}, "own@x"},
		{"HEAD and refs FIFOs", func(t *testing.T, _, gd string) {
			idFIFO(t, filepath.Join(gd, "HEAD"))
			idFIFO(t, filepath.Join(gd, "refs", "heads", "main"))
			idFIFO(t, filepath.Join(gd, "packed-refs"))
		}, "own@x"},
		{"objects and refs FIFOs", func(t *testing.T, _, gd string) {
			idFIFO(t, filepath.Join(gd, "objects"))
			idFIFO(t, filepath.Join(gd, "refs"))
		}, "own@x"},
		{"an include of yours in the folder, a link out", func(t *testing.T, dir, _ string) {
			idLink(t, filepath.Join(out, "config"), filepath.Join(dir, "dotfile"))
			dotfile(t, dir)
		}, "base@x"},
		{"an include of yours in the folder that includes a file outside", func(t *testing.T, dir, _ string) {
			idWrite(t, filepath.Join(dir, "dotfile"), "[include]\n\tpath = "+filepath.Join(out, "config")+"\n[include]\n\tpath = ../../../out/config\n")
			dotfile(t, dir)
		}, "base@x"},
		{".git a file of a gitdir: line too long", func(t *testing.T, dir, gd string) {
			if err := os.MkdirAll(filepath.Join(dir, strings.Repeat("a/", 200)), 0o700); err != nil {
				t.Fatal(err)
			}
			idWrite(t, gd, "gitdir: "+strings.Repeat(strings.Repeat("a/", 200)+strings.Repeat("../", 200), 3)+".\n")
		}, "base@x"},
		{"an include of yours in the folder, a FIFO", func(t *testing.T, dir, _ string) {
			idFIFO(t, filepath.Join(dir, "dotfile"))
			dotfile(t, dir)
		}, "base@x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u.write(t, map[string]string{"": idBase + "[includeIf \"gitdir:" + w + "/\"]\n\tpath = inc/a\n"})
			dir, gd := repo(t)
			if got := u.realGit(t, dir, "user.email"); got != "own@x" {
				t.Fatalf("control: git gives %q", got)
			}
			c.change(t, dir, gd)
			got, traced := tracedIdentity(t, dir)
			if got.Name != "a" || got.Email != c.want {
				t.Errorf("devvm gives %q <%s>, want a <%s>", got.Name, got.Email, c.want)
			}
			noLookIn(t, c.name, traced, out)
		})
	}
}

// A .git file or a commondir longer than the longest path the system
// takes and its line ending, even when what it names is in the folder,
// and a gitdir: line whose lookups go down and up past their bound, are
// refused, read no further and give no repo's config: each would
// otherwise name a git dir in the folder with an email of its own.
func TestIdentityPathBounds(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	u.write(t, map[string]string{"": idBase})
	pad := strings.Repeat("\n", 5000)
	n := 0
	repo := func() string {
		n++
		dir := filepath.Join(w, "b"+itoa(n))
		if err := os.MkdirAll(filepath.Join(dir, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, w, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(dir, "x", "real.git"), dir)
		gitIn(t, dir, "config", "user.email", "own@x")
		return dir
	}
	deep := strings.Repeat("a/", 200)
	for name, change := range map[string]func(dir string){
		"a .git file of padded lines": func(dir string) { idWrite(t, filepath.Join(dir, ".git"), "gitdir: x/real.git"+pad) },
		"a commondir of padded lines": func(dir string) {
			idWrite(t, filepath.Join(dir, ".git"), "gitdir: x/admin\n")
			idWrite(t, filepath.Join(dir, "x", "admin", "commondir"), "../real.git"+pad)
		},
		"a gitdir: line past the lookups' bound": func(dir string) {
			if err := os.MkdirAll(filepath.Join(dir, deep), 0o700); err != nil {
				t.Fatal(err)
			}
			// Up two and down two again, each time opening the folder 198
			// deep again from the project folder's descriptor.
			idWrite(t, filepath.Join(dir, ".git"), "gitdir: "+deep+strings.Repeat("../../a/a/", 250)+strings.Repeat("../", 200)+"x/real.git\n")
		},
	} {
		dir := repo()
		if got := gitIdentity(t.Context(), dir); got.Email != "own@x" || !got.RepoRead {
			t.Fatalf("%s, control: %+v", name, got)
		}
		change(dir)
		got, _ := tracedIdentity(t, dir)
		if got.Email != "base@x" || got.RepoRead {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A folder with no .git that a VM made look like a bare repo, which git
// in the folder would take for one and wait on, is no repo to devvm.
func TestIdentityBareLookAlike(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	u.write(t, map[string]string{"": idBase + "[includeIf \"gitdir:" + w + "/\"]\n\tpath = inc/a\n", "inc/a": "[user]\n\tname = a\n"})
	bare := filepath.Join(w, "bare")
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(bare, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	idFIFO(t, filepath.Join(bare, "HEAD"))
	idFIFO(t, filepath.Join(bare, "config"))
	if got, _ := tracedIdentity(t, bare); got.Name != "base" || got.Email != "base@x" {
		t.Errorf("a bare look-alike: devvm gives %q <%s>", got.Name, got.Email)
	}
}

// The repo's own user.name and user.email come first, from its config and,
// with extensions.worktreeConfig, its worktree's config.worktree over it,
// never a file either includes; in a worktree or submodule whose git dir
// is outside the project folder, and below a repo whose .git is a link out
// of it, devvm reads neither, as it doesn't follow the .git out, and
// gitdir: matches only the .git's own path, which it names as undecided
// when no known path matches.
func TestIdentityOwnAndOutside(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	u.write(t, map[string]string{
		"":      "[user]\n\tname = me\n\temail = me@x\n[includeIf \"gitdir:**/modules/**\"]\n\tpath = inc/m\n[includeIf \"gitdir:" + w + "/wt/\"]\n\tpath = inc/wt\n",
		"inc/m": "[user]\n\temail = module@x\n", "inc/wt": "[user]\n\temail = wt@x\n",
	})
	main := filepath.Join(w, "main")
	gitIn(t, w, "init", "-q", "-b", "main", main)
	gitIn(t, main, "commit", "-q", "--allow-empty", "-m", "one")
	gitIn(t, main, "config", "user.email", "main@x")
	gitIn(t, main, "config", "include.path", filepath.Join(u.home, "inc", "m"))
	gitIn(t, main, "config", "extensions.worktreeConfig", "true")
	gitIn(t, main, "config", "--worktree", "user.name", "main-wt")
	gitIn(t, main, "worktree", "add", "-q", "-b", "other", filepath.Join(w, "wt"))
	super := filepath.Join(w, "super")
	gitIn(t, w, "init", "-q", "-b", "main", super)
	gitIn(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", main, "sub")
	gitIn(t, filepath.Join(super, "sub"), "config", "user.email", "sub@x")
	// A project folder below a repo whose .git is a link to a git dir
	// beside it, outside the project folder.
	lnk := filepath.Join(w, "lnk")
	if err := os.MkdirAll(filepath.Join(lnk, "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, w, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(lnk, "store", "g.git"), lnk)
	gitIn(t, lnk, "config", "user.email", "lnk@x")
	idLink(t, filepath.Join("store", "g.git"), filepath.Join(lnk, ".git"))
	if err := os.MkdirAll(filepath.Join(lnk, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, dir, user, email string
		undecided              []string
	}{
		{"the main worktree", main, "main-wt", "main@x", nil},
		{"a linked worktree", filepath.Join(w, "wt"), "me", "wt@x", nil},
		{"a submodule", filepath.Join(super, "sub"), "me", "me@x", []string{"gitdir:**/modules/**", "gitdir:" + w + "/wt/"}},
		{"below a .git link out of the folder", filepath.Join(lnk, "src"), "me", "me@x", []string{"gitdir:**/modules/**", "gitdir:" + w + "/wt/"}},
	} {
		got, traced := tracedIdentity(t, c.dir)
		if got.Name != c.user || got.Email != c.email || !slices.Equal(got.Undecided, c.undecided) {
			t.Errorf("%s: devvm gives %q <%s>, undecided %q", c.name, got.Name, got.Email, got.Undecided)
		}
		if c.dir != main {
			noLookIn(t, c.name, traced, filepath.Join(main, ".git"), filepath.Join(super, ".git"), filepath.Join(lnk, "store"))
		}
	}
	// The warning's advice for a repo whose config devvm can't read, an
	// include under gitdir: of the repo's folder, gives the value, with
	// the project folder that repo's folder or one below it.
	// A folder whose name holds a glob's characters gets them escaped.
	glob := filepath.Join(w, `[wip] a*b?\c`)
	gitIn(t, main, "worktree", "add", "-q", "-b", "glob", glob)
	for _, dir := range []string{filepath.Join(w, "wt"), filepath.Join(super, "sub"), filepath.Join(lnk, "src"), glob} {
		u.write(t, map[string]string{"": "[user]\n\tname = me\n\temail = me@x\n[includeIf \"onbranch:corp/\"]\n\tpath = inc/m\n"})
		got := gitIdentity(t.Context(), dir)
		if got.RepoRead || got.Undecided == nil || got.RepoDir == "" || !strings.HasPrefix(dir, got.RepoDir) {
			t.Fatalf("%s: %+v", dir, got)
		}
		u.write(t, map[string]string{"": "[user]\n\tname = me\n\temail = me@x\n[includeIf \"onbranch:corp/\"]\n\tpath = inc/m\n" +
			"[includeIf \"gitdir:" + hostgit.GitdirQuoted(got.RepoDir) + "/\"]\n\tpath = inc/wt\n"})
		if got := gitIdentity(t.Context(), dir); got.Email != "wt@x" || got.Undecided != nil {
			t.Errorf("%s, as the warning says: %+v", dir, got)
		}
	}
}

// Glob patterns of each kind, in a gitdir: of yours, on repos at paths of
// each shape: devvm decides each as this machine's git does, escapes,
// brackets, classes, ranges, stars and ** included.
func TestIdentityGlobsLikeGit(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	patterns := []string{
		"main", "ma*", "m?in", "*", "**", "*/x", "**/x", "feat/**", "feat/", "f*/x", "f**/x", "**x", "*x",
		"[a-m]ain", "[!a-m]ain", "[^m]ain", "[[:lower:]]ain", "[[:upper:]]ain", "[[:alpha:]]*", "[[:digit:]]*",
		"[]]x", "[x-]", `\\main`, `\\*`, "[[:nosuch:]]ain", "[main", "a/**/b", "a/**/**/b", "**/b", "a/b/**",
		"x.y", "x?y", "v[0-9].[0-9]", "v1.*", "*.*", "[[:punct:]]*", "fe[a-z]t/*", "**/**", "a/*/c",
	}
	paths := []string{"main", "feat/x", "a/b", "a/x/y/b", "c/b/d", "x.y", "v1.2", "x-", "]x", "a-b/c"}
	n := 0
	for _, p := range paths {
		dir := filepath.Join(w, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
		for _, pat := range patterns {
			n++
			u.write(t, map[string]string{"": idBase + "[includeIf \"gitdir:" + w + "/" + pat + "/.git\"]\n\tpath = inc/a\n", "inc/a": "[user]\n\temail = a@x\n"})
			want := u.realGit(t, dir, "user.email")
			if got := gitIdentity(t.Context(), dir); got.Email != want {
				t.Errorf("gitdir:%s at %s: devvm gives <%s>, git <%s>", pat, p, got.Email, want)
			}
		}
	}
	t.Logf("%d patterns and paths", n)
}

// Your files as git finds them for each way your environment can pick
// them, GIT_CONFIG_GLOBAL unset, set or set to nothing, XDG_CONFIG_HOME
// set or not, GIT_CONFIG_SYSTEM and GIT_CONFIG_NOSYSTEM: devvm reads the
// values this machine's git does, each file's over the one git reads
// before it.
func TestIdentityFilesLikeGit(t *testing.T) {
	u := newIDUser(t)
	dir := filepath.Join(u.home, "w", "p")
	gitIn(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
	xdg := filepath.Join(u.home, "xdg")
	u.write(t, map[string]string{
		"":                   "[user]\n\tname = dot\n",
		".config/git/config": "[user]\n\tname = default-xdg\n\temail = default-xdg@x\n",
		"xdg/git/config":     "[user]\n\tname = xdg\n\temail = xdg@x\n",
		"mine":               "[user]\n\temail = mine@x\n",
		"sys":                "[user]\n\tname = sys\n\temail = sys@x\n",
	})
	mine, sys := filepath.Join(u.home, "mine"), filepath.Join(u.home, "sys")
	for _, env := range [][]string{
		{"GIT_CONFIG_GLOBAL", "XDG_CONFIG_HOME", "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM"},
		{"GIT_CONFIG_GLOBAL", "XDG_CONFIG_HOME=" + xdg, "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM"},
		{"GIT_CONFIG_GLOBAL", "XDG_CONFIG_HOME=", "GIT_CONFIG_NOSYSTEM=1"},
		{"GIT_CONFIG_GLOBAL=" + mine, "XDG_CONFIG_HOME=" + xdg, "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM"},
		{"GIT_CONFIG_GLOBAL=", "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM"},
		{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM=0"},
		{"GIT_CONFIG_GLOBAL=" + mine, "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM=true"},
		{"GIT_CONFIG_GLOBAL=" + mine, "GIT_CONFIG_SYSTEM=", "GIT_CONFIG_NOSYSTEM"},
		{"GIT_CONFIG_GLOBAL=" + filepath.Join(u.home, "gone"), "GIT_CONFIG_SYSTEM=" + sys, "GIT_CONFIG_NOSYSTEM"},
	} {
		for _, kv := range env {
			if k, v, set := strings.Cut(kv, "="); set {
				t.Setenv(k, v)
			} else {
				t.Setenv(k, "")
				if err := os.Unsetenv(k); err != nil {
					t.Fatal(err)
				}
			}
		}
		full := append([]string{"HOME=" + u.home}, env...)
		wantName, wantEmail := realGitWith(t, dir, "user.name", full...), realGitWith(t, dir, "user.email", full...)
		got := gitIdentity(t.Context(), dir)
		if got.Name != wantName || got.Email != wantEmail {
			t.Errorf("%q: devvm gives %q <%s>, git %q <%s>", env, got.Name, got.Email, wantName, wantEmail)
		}
	}
}

// An include of a folder makes git stop with an error, at any depth, and
// devvm gives none of your settings.
func TestIdentityIncludeFolderLikeGit(t *testing.T) {
	u := newIDUser(t)
	w := filepath.Join(u.home, "w")
	dir := filepath.Join(w, "p")
	gitIn(t, w, "init", "-q", "-b", "main", dir)
	if err := os.MkdirAll(filepath.Join(u.home, "inc", "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []string{
		idBase + "[include]\n\tpath = inc/dir\n",
		idBase + "[include]\n\tpath = ~\n",
		idBase + "[includeIf \"gitdir:" + w + "/\"]\n\tpath = inc/dir\n",
	} {
		u.write(t, map[string]string{"": cfg})
		want := u.want(t, dir, "user.name")
		var got GitUser
		if err := within(t, func() error { got = gitIdentity(t.Context(), dir); return nil }); err != nil {
			t.Fatal(err)
		}
		if got.Name != want || want != "" {
			t.Errorf("%q: devvm gives %q, git %q", cfg, got.Name, want)
		}
	}
}

// Eleven includes deep, git stops with an error at whatever is there, a
// FIFO or a folder too, as it looks before it opens one, and devvm gives
// none of your settings, without waiting.
func TestIdentityDeepLikeGit(t *testing.T) {
	u := newIDUser(t)
	dir := filepath.Join(u.home, "w", "none")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"": idBase + "[include]\n\tpath = inc/d1\n"}
	for i := 1; i <= 10; i++ {
		files["inc/d"+itoa(i)] = "[include]\n\tpath = d" + itoa(i+1) + "\n"
	}
	u.write(t, files)
	for name, put := range map[string]func(p string){
		"a FIFO":   func(p string) { idFIFO(t, p) },
		"a folder": func(p string) { _ = os.RemoveAll(p); _ = os.Mkdir(p, 0o700) },
	} {
		put(filepath.Join(u.home, "inc", "d11"))
		want := u.want(t, dir, "user.name")
		var got GitUser
		if err := within(t, func() error { got = gitIdentity(t.Context(), dir); return nil }); err != nil {
			t.Fatal(err)
		}
		if got.Name != want || want != "" {
			t.Errorf("%s eleven deep: devvm gives %q, git %q", name, got.Name, want)
		}
	}
}

// An include's relative path that goes up through a link is where the
// system takes it, as git opens it, not where its text would clean to.
func TestIdentityIncludeThroughLink(t *testing.T) {
	u := newIDUser(t)
	dir := filepath.Join(u.home, "w", "none")
	if err := os.MkdirAll(filepath.Join(u.home, "q", "r"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(u.home, "inc", "l"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(u.home, "q", "r"), filepath.Join(u.home, "inc", "l", "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	u.write(t, map[string]string{
		"":        idBase + "[include]\n\tpath = inc/l/sub/c1\n",
		"q/r/c1":  "[include]\n\tpath = ../y\n",
		"q/y":     "[user]\n\temail = physical@x\n",
		"inc/l/y": "[user]\n\temail = lexical@x\n",
	})
	want := u.realGit(t, dir, "user.email")
	if got := gitIdentity(t.Context(), dir); got.Email != want || want != "physical@x" {
		t.Errorf("devvm gives <%s>, git <%s>", got.Email, want)
	}
}

// A launch's setup warns once when an include devvm didn't follow would
// have set the VM's name or email, naming the conditions, the keys and
// the values the VM got instead, and sends those values; with none, it
// doesn't warn.
func TestSyncGitIdentityUndecided(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	vm := st.Name().String()
	for _, c := range []struct {
		user GitUser
		want []string
	}{
		{GitUser{Name: "me", Email: "me@x", RepoRead: true}, nil},
		{
			GitUser{Name: "me", Email: "me@x", Undecided: []string{"onbranch:corp/"}, Keys: []string{"user.email"}, RepoRead: true},
			[]string{`git_identity_undecided conditions="onbranch:corp/" count=1 keys=user.email values=user.email="me@x" vm=` + vm},
		},
		{
			GitUser{Name: "me", Email: "", Undecided: []string{"gitdir:~/w/", "hasconfig:remote.*.url:https://e.example/**"}, Keys: []string{"user.name", "user.email"}, RepoRead: true},
			[]string{`git_identity_undecided conditions="gitdir:~/w/" "hasconfig:remote.*.url:https://e.example/**" count=2 keys=user.name user.email values=user.name="me" user.email="" vm=` + vm},
		},
		// A repo whose own config devvm can't read: the value goes in an
		// include of yours for the repo's folder instead.
		{
			GitUser{Name: "me", Email: "me@x", Undecided: []string{"gitdir:~/w/"}, Keys: []string{"user.email"}, RepoDir: "/w/repo", RepoGitdir: "/w/repo"},
			[]string{`git_identity_undecided_unread conditions="gitdir:~/w/" count=1 dir=/w/repo keys=user.email values=user.email="me@x" vm=` + vm},
		},
		// Past the conditions it names, how many more; and the files of
		// yours devvm didn't read, as they lead into the folder, first.
		{
			GitUser{Name: "me", Email: "me@x", Undecided: []string{"onbranch:a"}, More: 7, Keys: []string{"user.email"}, Unread: []string{"/p/.gitconfig", "/p/inc"}, RepoRead: true},
			[]string{
				`git_config_in_folder count=2 files="/p/.gitconfig" "/p/inc" vm=` + vm,
				`git_identity_undecided conditions="onbranch:a" count=1 keys=user.email values=user.email="me@x" vm=` + vm,
				`git_identity_undecided_more count=7 keys=user.email`,
			},
		},
	} {
		e.GitIdentity = func(context.Context, string) GitUser { return c.user }
		said := printed(t, e, false)
		if _, err := e.syncer.sync(t.Context(), f, st, "web", nil, backend.Confinement{}); err != nil {
			t.Fatal(err)
		}
		got := slices.DeleteFunc(slices.Clone(*said), func(n string) bool {
			return !strings.HasPrefix(n, "git_identity_undecided") && !strings.HasPrefix(n, "git_config_in_folder")
		})
		if !slices.Equal(got, c.want) {
			t.Errorf("%+v: warned %q, want %q", c.user, got, c.want)
		}
	}
}
