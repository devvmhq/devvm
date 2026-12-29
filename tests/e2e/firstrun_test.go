//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// firstRunSection is a new user's first install: the README's command,
// curl piped into bash, in an empty home folder, from a release that
// release.sh builds from this checkout. That release's install.sh is the
// one that ships but for the release keys it trusts, which are the run's
// own, and it reaches the release over HTTPS, through the redirects GitHub
// makes, from a stand-in whose certificate the run's CA signed. Then the
// devvm it installed runs, on macOS to its first VM, and each release that
// install.sh must refuse is offered to it: one signed with too few keys,
// with another key, for another version or not at all, one changed after it
// was signed, and one reached without TLS that checks out. No real key is
// read.
func firstRunSection(s *S) {
	dir := filepath.Join(s.sb.work, "first-run")
	madeFile(s.sb, dir)
	f := &firstRun{frHub: &frHub{frRelease: &frRelease{s: s, dir: dir, system: filepath.Join(dir, "system")}}}
	s.Check("first-run's release is the checkout's tracked files, committed in a clone of its own", f.source)
	s.Check("release.sh builds and signs a release whose install.sh trusts the run's keys", f.build, Builds(), Tail(20))
	s.Check("the release's install.sh is the checkout's but for release.sh's stamps and the release keys", f.stamped)
	s.Check("devvm's own checker vouches for every signature the run made", f.vouched)
	s.Check("curl refuses the run's server without its CA", f.untrusted)
	s.Check("the README's install command installs this release in a new home, over GitHub's redirects", f.first, Tail(20))
	s.Check("devvm doctor, as installed, finds nothing missing on this machine", f.doctor, Tail(20))
	s.Check("install.sh reads each problem that the installed devvm's doctor --json reports", f.doctorFixes)
	if runtime.GOOS == "darwin" {
		// Before upgrade's check, which gives this home settings.
		s.Check("the installed devvm opens a new Mac user's first VM, from an empty Lima home", f.vm, Builds(), Tail(20))
	}
	s.Check("the installed devvm knows install.sh installed it, and finds the newest release", f.upgrade)
	f.accepted()
	f.refusals()
	f.oldKey()
	f.withoutMinisign()
	s.Check("first-run leaves no process and no temporary file", f.left)
}

// firstRun is the section's state: the release, where it's served, and
// the home folder of the first install, once it's there.
type firstRun struct {
	*frHub
	home string
}

func (f *firstRun) cases() string { return filepath.Join(f.dir, "cases") }

// clean is a command run with this environment alone: a case's home and
// temporary folder, made when they aren't there, path and env, and
// nothing of the harness's or the user's.
func (f *firstRun) clean(home, path string, env []string, args ...string) (Cmd, error) {
	tmp := home + ".tmp"
	if err := errors.Join(os.MkdirAll(home, 0o700), os.MkdirAll(tmp, 0o700)); err != nil {
		return Cmd{}, err
	}
	all := append([]string{"/usr/bin/env", "-i", "HOME=" + home, "TMPDIR=" + tmp, "PATH=" + path, "LANG=C.UTF-8"}, env...)
	return Cmd{Args: append(all, args...), Dir: f.dir}, nil
}

// An frInstall is one run of the install command.
type frInstall struct {
	release    string   // the case's repository
	home       string   // its home's name below cases, the release's when empty
	noMinisign bool     // minisign isn't on its PATH
	bin        bool     // ~/.local/bin is
	args       []string // the script's, after --no-deps --yes
}

// homeOf is the home folder of an install.
func (f *firstRun) homeOf(i frInstall) string {
	if i.home == "" {
		return filepath.Join(f.cases(), i.release)
	}
	return filepath.Join(f.cases(), i.home)
}

// install runs the README's command for a case's release, with --no-deps,
// so it offers no host software, and --yes. A curl that fails fails it.
func (f *firstRun) install(i frInstall) (Res, error) {
	if f.hub == nil {
		return Res{}, errNo
	}
	path := f.system
	if !i.noMinisign {
		path = f.signer() + ":" + path
	}
	home := f.homeOf(i)
	if i.bin {
		path = filepath.Join(home, ".local", "bin") + ":" + path
	}
	const command = `set -o pipefail; u=$1; shift; curl -fsSL "$u" | bash -s -- --no-deps --yes "$@"`
	args := append([]string{"bash", "-c", command, "_", f.url(i.release, "install.sh")}, i.args...)
	c, err := f.clean(home, path, []string{"DEVVM_REPO_URL=" + f.hub.URL + frRepo(i.release), "CURL_CA_BUNDLE=" + f.ca.PEM}, args...)
	if err != nil {
		return Res{}, err
	}
	return f.s.Run(c)
}

// stderrOf is what a command said on stderr, a line each: its output's
// lines that its stdout doesn't have.
func stderrOf(r Res) []string {
	out := strings.Split(r.Stdout, "\n")
	return slices.DeleteFunc(strings.Split(r.Out, "\n"), func(l string) bool { return slices.Contains(out, l) })
}

// emptyTmp fails unless a home's temporary folder is empty.
func emptyTmp(home string) error {
	left, err := os.ReadDir(home + ".tmp")
	if err == nil && len(left) != 0 {
		err = fmt.Errorf("%s is left in its temporary folder", left[0].Name())
	}
	return err
}

// installs installs a case's release and checks that it's there whole: as
// version, in a folder that has the archive's files and is the only one,
// which ~/.local/bin/devvm links to, and that it said each of lines.
func (f *firstRun) installs(i frInstall, version string, lines ...string) (Res, error) {
	res, err := f.install(i)
	if err != nil {
		return res, fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
	}
	home := f.homeOf(i)
	bin, lib := filepath.Join(home, ".local", "bin", "devvm"), filepath.Join(home, ".local", "lib", "devvm")
	for _, l := range append(lines, "==> installed devvm "+version+": "+bin) {
		if !HasLine(res.Stdout, l) {
			return res, fmt.Errorf("it didn't say %q:\n%s", l, res.Out)
		}
	}
	if to, err := os.Readlink(bin); err != nil || to != filepath.Join(lib, version, "devvm") {
		return res, fmt.Errorf("%s links to %q: %w", bin, to, err)
	}
	want, err := unpacked(f.dist[f.archive()], upgrade.Archive(f.version))
	if err != nil {
		return res, err
	}
	got := map[string][]byte{}
	err = fs.WalkDir(os.DirFS(lib), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		got[p], err = fs.ReadFile(os.DirFS(lib), p)
		return err
	})
	if err != nil {
		return res, err
	}
	for _, name := range []string{"devvm", "README.md", "CHANGELOG.md", "LICENSE"} {
		if _, ok := want[name]; !ok {
			return res, fmt.Errorf("the archive has no %s", name)
		}
	}
	for name, b := range want {
		if string(got[version+"/"+name]) != string(b) {
			return res, fmt.Errorf("%s isn't the archive's", name)
		}
	}
	if folders, err := os.ReadDir(lib); err != nil || len(folders) != 1 || len(got) != len(want) {
		return res, fmt.Errorf("%s has %q, not the archive's files in %s alone: %w", lib, slices.Sorted(maps.Keys(got)), version, err)
	}
	// Every archive holds the checkout's devvm, the older release's too.
	c, err := f.clean(home, f.system, nil, bin, "--version")
	if err != nil {
		return res, err
	}
	if r, err := f.s.Run(c); err != nil || r.Out != f.version+"\n" {
		return res, fmt.Errorf("its --version says %q: %w", r.Out, err)
	}
	return res, emptyTmp(home)
}

// refused fails unless install.sh ended with status 1, saying line on
// stderr, and left nothing: no ~/.local, no temporary file.
func (f *firstRun) refused(home string, res Res, err error, line string) error {
	if errors.Is(err, errNo) {
		return err
	}
	var exit *exec.ExitError
	switch {
	case !errors.As(err, &exit) || exit.ExitCode() != 1:
		return fmt.Errorf("it wasn't refused with status 1: %w\n%s", err, lastLines(res.Out, 10))
	case !slices.Contains(stderrOf(res), line):
		return fmt.Errorf("it didn't say %q:\n%s", line, res.Out)
	case Exists(filepath.Join(home, ".local")):
		return errors.New("it left " + filepath.Join(home, ".local"))
	}
	return emptyTmp(home)
}

// refuses is refused for the install command.
func (f *firstRun) refuses(i frInstall, line string) error {
	res, err := f.install(i)
	return f.refused(f.homeOf(i), res, err, line)
}

// What install.sh says of a release it takes or refuses.
const (
	frTwoKeys   = "==> signatures checked: two of devvm's three release keys"
	frOldSigned = "==> signature checked: devvm's old release key"
	frNotSigned = "install: devvm's SHA256SUMS isn't signed with devvm's release keys: not installed"
)

func (f *firstRun) noSignatures() string {
	return "install: couldn't download devvm " + f.version + "'s signatures (SHA256SUMS.ci.minisig, SHA256SUMS.cosign.minisig, " +
		"SHA256SUMS.recovery.minisig or SHA256SUMS.minisig)"
}

func (f *firstRun) badChecksum() string {
	return "install: " + f.archive() + " doesn't match its checksum: not installed"
}

func (f *firstRun) noDownload() string { return "install: couldn't download " + f.archive() }

// untrusted is the control for every download after it: the server's
// certificate is refused by a curl that isn't given the run's CA.
func (f *firstRun) untrusted() error {
	if f.hub == nil {
		return errNo
	}
	c, err := f.clean(filepath.Join(f.cases(), "untrusted"), f.system, nil, "curl", "-q", "-fsSL", f.url(frBridge, "install.sh"))
	if err != nil {
		return err
	}
	_, err = f.s.Run(c)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 60 {
		return fmt.Errorf("curl's status isn't 60, a certificate it can't check: %w", err)
	}
	return nil
}

// first is a user's first install, and the requests it made: the
// script's, then each file's, each through its redirects and once, and
// nothing else.
func (f *firstRun) first() error {
	if f.hub == nil {
		return errNo
	}
	before := len(f.hub.log())
	i := frInstall{release: frBridge}
	res, err := f.installs(i, f.version, frTwoKeys)
	home := f.homeOf(i)
	if Exists(filepath.Join(home, ".local", "bin", "devvm")) {
		f.home = home
	}
	if err != nil {
		return err
	}
	if hint := home + "/.local/bin isn't on your PATH. Add it, in ~/.zshrc or ~/.bashrc:"; !HasLine(res.Stdout, hint) {
		return fmt.Errorf("it didn't say %q", hint)
	}
	repo := frRepo(frBridge)
	files := []string{"install.sh", f.archive(), upgradetest.Sums}
	for _, r := range minisign.Roles() {
		files = append(files, minisign.SigName(upgradetest.Sums, r))
	}
	if f.bridge {
		files = append(files, upgradetest.LegacySig)
	}
	want := []string{"GET " + repo + "/releases/latest/download/install.sh"}
	for _, name := range files {
		at := repo + "/releases/download/v" + f.version + "/" + name
		want = append(want, "GET "+at, "GET /assets"+at)
	}
	var got []string
	for _, l := range f.hub.log()[before:] {
		w := strings.Fields(l) // the method, the host, the path and its query
		path, _, _ := strings.Cut(w[2], "?")
		got = append(got, w[0]+" "+path)
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("it asked for\n%s\nnot\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	return nil
}

// installed is a command of the devvm that the first install left, with
// this run's own PATH after its folder, or path when it's given.
func (f *firstRun) installed(path string, env []string, args ...string) (Res, error) {
	if f.home == "" {
		return Res{}, errNo
	}
	bin := filepath.Join(f.home, ".local", "bin")
	if path == "" {
		path = bin + ":" + os.Getenv("PATH")
	}
	c, err := f.clean(f.home, path, env, append([]string{filepath.Join(bin, "devvm")}, args...)...)
	if err != nil {
		return Res{}, err
	}
	return f.s.Run(c)
}

// frProblem is a problem in devvm doctor --json.
type frProblem struct {
	Key     string  `json:"key"`
	Fix     *string `json:"fix"`
	Message string  `json:"message"`
}

// problems is the problems devvm doctor --json reports.
func problems(res Res) ([]frProblem, error) {
	var d struct {
		Problems []frProblem `json:"problems"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &d); err != nil {
		return nil, fmt.Errorf("%w: %s", err, res.Stdout)
	}
	if d.Problems == nil {
		return nil, errors.New("doctor --json has no problems list")
	}
	return d.Problems, nil
}

// doctor has the installed devvm check this machine, which has what the
// run's other sections need.
func (f *firstRun) doctor() error {
	if res, err := f.installed("", nil, "doctor"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
	}
	res, err := f.installed("", nil, "doctor", "--json")
	if err != nil {
		return err
	}
	ps, err := problems(res)
	if err == nil && len(ps) != 0 {
		err = fmt.Errorf("doctor --json reports %s: %s", ps[0].Key, ps[0].Message)
	}
	return err
}

// doctorFixes gives the release's install.sh what the installed devvm's
// doctor --json prints without Lima, and with a Homebrew that's only
// looked for, never run: install.sh, which --no-deps keeps from asking,
// must read each problem as it is.
func (f *firstRun) doctorFixes() error {
	system, brew := filepath.Join(f.dir, "no-lima"), filepath.Join(f.dir, "brew")
	if err := errors.Join(os.RemoveAll(system), os.RemoveAll(brew), os.MkdirAll(system, 0o700), os.MkdirAll(brew, 0o700)); err != nil {
		return err
	}
	if err := errors.Join(linkSystem(system, "limactl"), os.Symlink("/usr/bin/false", filepath.Join(brew, "brew"))); err != nil {
		return err
	}
	res, err := f.installed(brew+":"+system, nil, "doctor", "--json")
	if err != nil {
		return err
	}
	ps, err := problems(res)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(ps, func(p frProblem) bool { return p.Key == "lima" && p.Fix != nil && *p.Fix == "brew install lima" }) {
		return fmt.Errorf("doctor --json doesn't report Lima missing with Homebrew's fix: %s", res.Stdout)
	}
	var want strings.Builder
	for _, p := range ps {
		fix := ""
		if p.Fix != nil {
			fix = *p.Fix
		}
		want.WriteString(p.Key + "\t" + fix + "\t" + strings.NewReplacer("\t", " ", "\n", " ").Replace(p.Message) + "\n")
	}
	// The hook install.sh has for its tests: sourced, it runs nothing.
	script := `DEVVM_INSTALL_TEST=1; . "$1"; doctor_fixes`
	c, err := f.clean(f.home, f.system, nil, "bash", "-c", script, "_", filepath.Join(f.dir, "dist", "install.sh"))
	if err != nil {
		return err
	}
	c.Stdin = res.Stdout
	got, err := f.s.Run(c)
	if err == nil && got.Out != want.String() {
		err = fmt.Errorf("install.sh reads %q, not %q", got.Out, want.String())
	}
	return err
}

// upgrade has the installed devvm, a release build, which takes no test's
// server, look for a newer release through a mirror of its settings',
// with every other host refused.
func (f *firstRun) upgrade() error {
	if f.home == "" {
		return errNo
	}
	mirror, err := f.mirrored(f.home)
	if err != nil {
		return err
	}
	refuse := &recording{}
	refuse.Server = httptest.NewServer(refuse.record(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "refused", http.StatusForbidden)
	})))
	f.s.Defer(func(context.Context) { refuse.Close() })
	res, err := f.installed("", []string{"HTTPS_PROXY=" + refuse.URL, "HTTP_PROXY=" + refuse.URL}, "upgrade", "--json")
	if err != nil {
		return err
	}
	if got := refuse.log(); len(got) != 0 {
		return fmt.Errorf("it asked for hosts without a mirror: %q", got)
	}
	type answer struct {
		Current, Latest, Install, Path string
		Newer                          bool
	}
	var got answer
	if err := json.Unmarshal([]byte(res.Stdout), &got); err != nil {
		return fmt.Errorf("%w: %s", err, res.Stdout)
	}
	latest := f.version
	if upgrade.Prerelease(latest) {
		latest = frOld // install.sh's devvm follows releases alone
	}
	want := answer{
		Current: f.version, Latest: latest, Install: string(upgrade.Script),
		Path: resolved(filepath.Join(f.home, ".local", "lib", "devvm", f.version, "devvm")),
	}
	if got != want {
		return fmt.Errorf("upgrade --json says %+v, not %+v", got, want)
	}
	if len(mirror.Log()) == 0 {
		return errors.New("it asked the mirror for nothing")
	}
	return nil
}

// accepted checks that any two of the three release keys are enough.
func (f *firstRun) accepted() {
	two := func(release string) error {
		_, err := f.installs(frInstall{release: release}, f.version, frTwoKeys)
		return err
	}
	f.s.Check("a release that CI's and the co-signer's keys alone signed installs", func() error { return two(frKeys) })
	f.s.Check("a release that the recovery key and either other release key signed installs", func() error {
		return errors.Join(two(frRecoveryCI), two(frRecoveryCosign))
	})
}

// refusals offers install.sh each release that it must refuse, which
// leaves nothing in the home folder.
func (f *firstRun) refusals() {
	refuses := func(release, line string) error { return f.refuses(frInstall{release: release}, line) }
	f.s.Check("a release that one release key alone signed is refused", func() error { return refuses(frOne, frNotSigned) })
	f.s.Check("a release whose second signature is another key's is refused", func() error { return refuses(frStranger, frNotSigned) })
	f.s.Check("a release whose signatures were made for another version is refused", func() error { return refuses(frOtherVersion, frNotSigned) })
	f.s.Check("a release with no signature is refused", func() error { return refuses(frUnsigned, f.noSignatures()) })
	f.s.Check("a release whose old-key signature is another key's is refused", func() error { return refuses(frStrangerOld, frNotSigned) })
	f.s.Check("an archive changed after it was signed is refused", func() error { return refuses(frChangedArchive, f.badChecksum()) })
	f.s.Check("a changed archive whose SHA256SUMS was changed to match is refused", func() error { return refuses(frChangedSums, frNotSigned) })
	f.s.Check("an archive redirected to plain HTTP is refused, and never asked for there", func() error {
		if err := refuses(frPlain, f.noDownload()); err != nil {
			return err
		}
		if got := f.plain.log(); len(got) != 0 {
			return fmt.Errorf("the plain HTTP server was asked for %q", got)
		}
		return nil
	})
	f.s.Check("install.sh's own downloads refuse a server its CAs don't vouch for", func() error {
		if f.hub == nil {
			return errNo
		}
		home := filepath.Join(f.cases(), "other-ca")
		env := []string{"DEVVM_REPO_URL=" + f.hub.URL + frRepo(frBridge), "CURL_CA_BUNDLE=" + f.other.PEM}
		c, err := f.clean(home, f.signer()+":"+f.system, env, "bash", filepath.Join(f.dir, "dist", "install.sh"), "--no-deps", "--yes")
		if err != nil {
			return err
		}
		res, err := f.s.Run(c)
		return f.refused(home, res, err, f.noDownload())
	})
}

// bridged installs a case's release while releases bridge from the old
// release key, which signed it. Once they don't, install.sh must refuse
// it, as it would a release with no signature.
func (f *firstRun) bridged(i frInstall, version string, lines ...string) (Res, error) {
	if f.bridge || f.hub == nil {
		return f.installs(i, version, lines...)
	}
	res, err := f.install(i)
	if err == nil {
		return res, errors.New("it installed a release that only the old release key vouches for")
	}
	if Exists(filepath.Join(f.homeOf(i), ".local")) {
		return res, errors.New("it left a ~/.local")
	}
	return res, nil
}

// oldKey checks what the old release key's signature is worth while
// releases bridge from it.
func (f *firstRun) oldKey() {
	f.s.Check("while releases bridge from the old key, its signature alone installs", func() error {
		_, err := f.bridged(frInstall{release: frOldAlone}, f.version, frOldSigned)
		return err
	})
	f.s.Check("while releases bridge from the old key, it makes up for a missing release key", func() error {
		_, err := f.bridged(frInstall{release: frOneOld}, f.version, frOldSigned)
		return err
	})
	f.s.Check("--version installs an older release, and the install command then replaces it", func() error {
		if _, err := f.bridged(frInstall{release: frOlder, args: []string{"--version", frOld}}, frOld, frOldSigned); err != nil {
			return err
		}
		res, err := f.installs(frInstall{release: frOlder, bin: true}, f.version, frTwoKeys)
		if err == nil && (strings.Contains(res.Out, "isn't on your PATH") || strings.Contains(res.Out, "another devvm")) {
			err = fmt.Errorf("it warns of a PATH that's right:\n%s", res.Out)
		}
		return err
	})
}

// withoutMinisign checks a machine without minisign: the archive's
// checksum is still checked, a release with no signatures is still
// refused, and the commands the warning gives do check the signatures.
func (f *firstRun) withoutMinisign() {
	f.s.Check("without minisign, a release installs with a warning whose commands check its signatures", func() error {
		i := frInstall{release: frBridge, home: "no-minisign", noMinisign: true}
		res, err := f.installs(i, f.version)
		if err != nil {
			return err
		}
		comment := minisign.Release.Comment(f.version)
		var commands []string
		for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
			commands = append(commands, "  minisign -Vm SHA256SUMS -x "+minisign.SigName(upgradetest.Sums, r)+" -P "+f.keys[r].Public())
		}
		return f.byHand(res, frBridge, comment, `two of these must each print "Trusted comment: `+comment+`":`, commands)
	})
	f.s.Check("without minisign, a release that only the old key signed installs with its command", func() error {
		res, err := f.bridged(frInstall{release: frOldAlone, home: "no-minisign-old", noMinisign: true}, f.version)
		if err != nil || !f.bridge {
			return err
		}
		comment := minisign.LegacyComment(f.version)
		return f.byHand(res, frOldAlone, comment, `this must print "Trusted comment: `+comment+`":`,
			[]string{"  minisign -Vm SHA256SUMS -P " + f.old.Public()})
	})
	f.s.Check("without minisign, a changed archive and a release with no signature are still refused", func() error {
		return errors.Join(
			f.refuses(frInstall{release: frChangedArchive, home: "no-minisign-changed", noMinisign: true}, f.badChecksum()),
			f.refuses(frInstall{release: frUnsigned, home: "no-minisign-unsigned", noMinisign: true}, f.noSignatures()),
		)
	})
}

// byHand checks that install.sh's stderr is its warning, with what a
// user must see and commands, then downloads the release's SHA256SUMS and
// signatures and runs each command as printed: it must print comment.
func (f *firstRun) byHand(res Res, release, comment, must string, commands []string) error {
	want := append([]string{
		"install: minisign isn't installed, so only devvm's checksum is checked, which can't tell who made the release",
		"  to check it yourself, " + must,
	}, commands...)
	got := slices.DeleteFunc(stderrOf(res), func(l string) bool { return l == "" })
	if !slices.Equal(got, want) {
		return fmt.Errorf("its stderr is %q, not %q", got, want)
	}
	dir := filepath.Join(f.dir, "by-hand-"+release)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, line := range commands {
		w := strings.Fields(line)
		sig := upgradetest.LegacySig
		if i := slices.Index(w, "-x"); i >= 0 {
			sig = w[i+1]
		}
		c, err := f.clean(dir, f.signer()+":"+f.system, []string{"CURL_CA_BUNDLE=" + f.ca.PEM},
			"bash", "-ec", `curl -fsSL -O "$1/SHA256SUMS" -O "$1/$2"; `+line, "_", strings.TrimSuffix(f.url(release, "x"), "/x"), sig)
		if err != nil {
			return err
		}
		c.Dir = dir
		r, err := f.s.Run(c)
		if err != nil || !HasLine(r.Stdout, "Trusted comment: "+comment) {
			return fmt.Errorf("%s printed %q: %w", strings.TrimSpace(line), r.Out, err)
		}
	}
	return nil
}

// left checks that the section's runs have ended and emptied their
// temporary folders, release.sh's too.
func (f *firstRun) left() error {
	if f.home == "" {
		return errNo
	}
	tmps, err := filepath.Glob(filepath.Join(f.cases(), "*.tmp"))
	if err != nil || len(tmps) == 0 {
		return fmt.Errorf("no case has a temporary folder: %w", err)
	}
	for _, d := range append(tmps, f.releaseTmp()) {
		left, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		if len(left) != 0 {
			return fmt.Errorf("%s is left in %s", left[0].Name(), d)
		}
	}
	return f.quiet()
}
