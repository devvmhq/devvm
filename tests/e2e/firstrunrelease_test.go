//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/fetch/fetchtest"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/internal/upgrade/upgradetest"
)

// frOld is the older release that --version installs, which the old
// release key alone signed, as 0.1.0 was.
const frOld = "0.1.0"

// frStampedKey is the line of install.sh that release.sh stamps with the
// old release key, there while releases bridge from it.
const frStampedKey = `minisign_key=""`

// frHub is the stand-in for GitHub, with the release signed each way a
// case needs, a repository each.
type frHub struct {
	*frRelease
	signed     []frSignature
	ca, other  *CA // the server's, and one that signed nothing of it
	hub, plain *recording
	repos      map[string]http.Handler
}

// url is where a case's file NAME is downloaded from, the newest
// release's.
func (f *frHub) url(release, name string) string {
	return f.hub.URL + frRepo(release) + "/releases/latest/download/" + name
}

// frSignature is a signature the run made: what it's called, over which
// SHA256SUMS, with whose key and as which trusted comment.
type frSignature struct {
	what      string
	key       minisigntest.Key
	sums, sig []byte
	comment   string
}

// frRelease is the release the section installs, built by release.sh from
// the checkout. Each value is there once the check that makes it has
// passed.
type frRelease struct {
	s        *S
	dir      string // the section's folder
	system   string // a PATH of the system's commands, but no minisign
	minisign string // the real minisign
	script   []byte // the checkout's install.sh
	version  string
	bridge   bool // releases bridge from the old release key

	keys          map[minisign.Role]minisigntest.Key
	old, stranger minisigntest.Key
	dist          map[string][]byte // what release.sh built, by name
}

func (f *frRelease) repo() string       { return filepath.Join(f.dir, "clone") }
func (f *frRelease) keyDir() string     { return filepath.Join(f.dir, "keys") }
func (f *frRelease) releaseTmp() string { return filepath.Join(f.dir, "release-tmp") }
func (f *frRelease) signer() string     { return filepath.Join(f.dir, "signer") } // minisign alone, for a PATH

// archive is the name of the release's archive for this machine.
func (f *frRelease) archive() string { return upgrade.Archive(f.version) + ".tar.gz" }

// source makes the clone that release.sh builds: the checkout's tracked
// files, as they are now, a commit on its HEAD. It reads the checkout's
// objects through an alternate, and its index through a copy, so it
// writes nothing to the checkout, whose git takes no lock for it.
func (f *frRelease) source() error {
	if err := f.fresh(); err != nil {
		return err
	}
	for _, c := range []string{"bash", "curl", "tar", "ps"} {
		if _, err := os.Stat(filepath.Join(f.system, c)); err != nil {
			return fmt.Errorf("install.sh needs %s, which isn't in %s", c, strings.Join(systemFolders(), ", "))
		}
	}
	if !Exists(filepath.Join(f.system, "sha256sum")) && !Exists(filepath.Join(f.system, "shasum")) {
		return errors.New("install.sh needs sha256sum or shasum, and neither is in " + strings.Join(systemFolders(), ", "))
	}
	checkout := f.s.sb.root
	if _, err := f.git(checkout, "clone", "-q", "--shared", "--no-checkout", checkout, f.repo()); err != nil {
		return err
	}
	at, err := f.git(checkout, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	index, err := os.ReadFile(at)
	if err != nil {
		return err
	}
	copied := filepath.Join(f.dir, "index")
	if err := os.WriteFile(copied, index, 0o600); err != nil {
		return err
	}
	in := func(args ...string) (string, error) {
		args = append([]string{"--git-dir", filepath.Join(f.repo(), ".git"), "--work-tree", checkout}, args...)
		return f.gitWith([]string{"GIT_INDEX_FILE=" + copied}, checkout, args...)
	}
	if _, err := in("add", "-u"); err != nil {
		return err
	}
	tree, err := in("write-tree")
	if err != nil {
		return err
	}
	commit, err := in("commit-tree", "-p", "HEAD", "-m", "test: first-run's tree", tree)
	if err != nil {
		return err
	}
	if _, err := f.git(f.repo(), "checkout", "-q", "--detach", commit); err != nil {
		return err
	}
	if f.script, err = os.ReadFile(filepath.Join(f.repo(), "install.sh")); err != nil {
		return err
	}
	f.bridge = HasLine(string(f.script), frStampedKey)
	f.version = strings.TrimSpace(readText(filepath.Join(f.repo(), "VERSION")))
	left, err := f.git(checkout, "ls-files", "--others", "--exclude-standard")
	if err == nil && left != "" {
		f.s.Note("the release leaves out the files git doesn't track: " + strings.Join(strings.Split(left, "\n"), ", "))
	}
	return err
}

// fresh empties the section's folder, which a killed run leaves, once
// nothing of that run's is still writing in it.
func (f *frRelease) fresh() error {
	if err := f.quiet(); err != nil {
		return err
	}
	if err := os.RemoveAll(f.dir); err != nil {
		return err
	}
	for _, d := range []string{f.keyDir(), f.releaseTmp(), f.system} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := linkSystem(f.system, "minisign"); err != nil {
		return err
	}
	var err error
	if f.minisign, err = realMinisign(f.s); err != nil {
		return err
	}
	if err := os.Mkdir(f.signer(), 0o700); err != nil {
		return err
	}
	return os.Symlink(f.minisign, filepath.Join(f.signer(), "minisign"))
}

// quiet fails when a process names the section's folder.
func (f *frRelease) quiet() error {
	ps, err := psAll(f.s.r.window().ctx)
	if err != nil {
		return err
	}
	for l := range strings.Lines(string(ps)) {
		if strings.Contains(l, f.dir+"/") {
			return errors.New("a process runs from first-run's folder: " + Trim(l))
		}
	}
	return nil
}

// systemFolders are the folders of the system's own commands, all that a
// new user's PATH is sure to have.
func systemFolders() []string { return []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} }

// linkSystem fills dir with a link to each of the system folders'
// commands but without, the first folder's of a name in several, so a
// PATH of dir has them all but that one, whatever this machine has.
func linkSystem(dir, without string) error {
	for _, d := range systemFolders() {
		entries, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		for _, e := range entries {
			to := filepath.Join(dir, e.Name())
			if e.Name() == without || Exists(to) {
				continue
			}
			if err := os.Symlink(filepath.Join(d, e.Name()), to); err != nil {
				return err
			}
		}
	}
	return nil
}

// realMinisign is the minisign on this run's PATH, its links followed,
// which must run with nothing else of that PATH: mise's shim doesn't.
func realMinisign(s *S) (string, error) {
	at, err := exec.LookPath("minisign")
	if err != nil {
		return "", err
	}
	if at, err = filepath.EvalSymlinks(at); err != nil {
		return "", err
	}
	res, err := s.Run(Cmd{Args: []string{"/usr/bin/env", "-i", "PATH=/usr/bin:/bin", at, "-v"}})
	if err != nil || !strings.HasPrefix(res.Stdout, "minisign 0.") {
		return "", fmt.Errorf("%s isn't minisign itself (a shim, say): %q: %w", at, res.Out, err)
	}
	return at, nil
}

// git runs git in dir with no settings of this machine's or the user's,
// and no lock on a repository it only reads, and is what it printed.
func (f *frRelease) git(dir string, args ...string) (string, error) {
	return f.gitWith(nil, dir, args...)
}

func (f *frRelease) gitWith(env []string, dir string, args ...string) (string, error) {
	res, err := f.s.Run(Cmd{Args: append([]string{"git", "--no-optional-locks"}, args...), Dir: dir, Env: append(frGitEnv(), env...)})
	return Trim(res.Stdout), err
}

func frGitEnv() []string { return []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"} }

// trusting is install.sh with the run's release keys in place of
// devvm's, each on its one line.
func (f *frRelease) trusting(script []byte) ([]byte, error) {
	for _, r := range minisign.Roles() {
		line := regexp.MustCompile(`(?m)^release_` + string(r) + `_key=.*$`)
		if n := len(line.FindAll(script, -1)); n != 1 {
			return nil, fmt.Errorf("install.sh has %d release_%s_key lines, not one", n, r)
		}
		script = line.ReplaceAllLiteral(script, []byte("release_"+string(r)+"_key="+f.keys[r].Public()))
	}
	return script, nil
}

// build makes the run's keys, commits install.sh trusting its release
// keys, and has the clone's own release.sh build that commit, signed with
// the run's old release key, as it builds and signs a release.
func (f *frRelease) build() error {
	if f.version == "" {
		return errNo
	}
	f.keys = map[minisign.Role]minisigntest.Key{}
	for _, r := range minisign.Roles() {
		f.keys[r] = minisigntest.NewKey()
	}
	f.old, f.stranger = minisigntest.NewKey(), minisigntest.NewKey()
	secret, public := filepath.Join(f.keyDir(), "old.key"), filepath.Join(f.keyDir(), "old.pub")
	if err := os.WriteFile(secret, f.old.SecretFile(), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(public, []byte("untrusted comment: first-run's old release key\n"+f.old.Public()+"\n"), 0o600); err != nil {
		return err
	}
	script, err := f.trusting(f.script)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(f.repo(), "install.sh"), script, 0o600); err != nil {
		return err
	}
	if _, err := f.git(f.repo(), "commit", "-q", "-a", "-m", "test: first-run's release keys"); err != nil {
		return err
	}
	dist := filepath.Join(f.dir, "dist")
	res, err := f.s.Run(Cmd{
		Args: []string{"bash", filepath.Join(f.repo(), "scripts", "release.sh"), "--head"}, Dir: f.repo(),
		Env: append(
			frGitEnv(), "DEVVM_MINISIGN_KEY="+secret, "DEVVM_MINISIGN_PUB="+public, "DEVVM_RELEASE_DIST="+dist,
			"DEVVM_RELEASE_RUNTIME="+downloadTools()[0].cmd, "TMPDIR="+f.releaseTmp(),
			// Go's and GoReleaser's downloads, each checked against
			// mise.lock before each build, stay for the next run.
			"XDG_CACHE_HOME="+filepath.Join(f.s.sb.work, "first-run-cache"),
			// None of the caller's own settings of release.sh.
			"DEVVM_RELEASE_URL=", "DEVVM_RELEASE_SRC=", "DEVVM_RELEASE_TEST_FILE_URLS=", "DEVVM_RELEASE_TIMEOUT=",
		),
	})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	return f.readDist(dist)
}

// readDist reads the release's files, which must be the ones a release
// has.
func (f *frRelease) readDist(dist string) error {
	files := map[string][]byte{}
	names := []string{"install.sh", upgradetest.Sums, "devvm-" + f.version + ".tar.gz"}
	for _, goos := range []string{"darwin", "linux"} {
		for _, arch := range []string{"arm64", "amd64"} {
			names = append(names, "devvm-"+f.version+"-"+goos+"-"+arch+".tar.gz")
		}
	}
	if f.bridge {
		names = append(names, upgradetest.LegacySig)
	}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dist, name))
		if err != nil {
			return err
		}
		files[name] = b
	}
	f.dist = files
	return nil
}

// stamped checks that the release's install.sh is the checkout's, byte
// for byte, but for the lines release.sh stamps and the run's release
// keys, and that SHA256SUMS lists it.
func (f *frRelease) stamped() error {
	if f.dist == nil {
		return errNo
	}
	want, err := f.trusting(f.script)
	if err != nil {
		return err
	}
	stamps := map[string]string{`release_version=""`: `release_version="` + f.version + `"`}
	if f.bridge {
		stamps[frStampedKey] = `minisign_key="` + f.old.Public() + `"`
	}
	lines := strings.Split(string(want), "\n")
	for i, l := range lines {
		if to, ok := stamps[l]; ok {
			lines[i] = to
			delete(stamps, l)
		}
	}
	if len(stamps) != 0 {
		return fmt.Errorf("install.sh has no line %q", slices.Sorted(maps.Keys(stamps)))
	}
	got := strings.Split(string(f.dist["install.sh"]), "\n")
	for i := range max(len(lines), len(got)) {
		if i >= len(lines) || i >= len(got) || lines[i] != got[i] {
			return fmt.Errorf("the release's install.sh differs from the checkout's at line %d: %q, want %q", i+1, at(got, i), at(lines, i))
		}
	}
	if line := sumLine("install.sh", f.dist["install.sh"]); !HasLine(string(f.dist[upgradetest.Sums]), line) {
		return errors.New("SHA256SUMS has no line " + line)
	}
	return nil
}

// at is lines' line i, "" past its end.
func at(lines []string, i int) string {
	if i >= len(lines) {
		return ""
	}
	return lines[i]
}

// sumLine is name's line of a SHA256SUMS, for a file of these bytes.
func sumLine(name string, b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]) + "  " + name
}

// sign has the minisign command sign sums with key, as release.sh and a
// maintainer do.
func (f *frHub) sign(what string, key minisigntest.Key, sums []byte, comment string) ([]byte, error) {
	secret, file := filepath.Join(f.keyDir(), "signer.key"), filepath.Join(f.keyDir(), upgradetest.Sums)
	if err := errors.Join(os.WriteFile(secret, key.SecretFile(), 0o600), os.WriteFile(file, sums, 0o600)); err != nil {
		return nil, err
	}
	if _, err := f.s.Run(Cmd{Args: []string{f.minisign, "-S", "-s", secret, "-m", file, "-x", file + ".minisig", "-t", comment}}); err != nil {
		return nil, err
	}
	sig, err := os.ReadFile(file + ".minisig")
	f.signed = append(f.signed, frSignature{what: what, key: key, sums: sums, sig: sig, comment: comment})
	return sig, err
}

// cosign signs sums as the co-signer does, with internal/minisign.
func (f *frHub) cosign(sums []byte, comment string) ([]byte, error) {
	key, err := minisign.ParseSecretKey(f.keys[minisign.Cosign].SecretFile())
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(sums, comment)
	f.signed = append(f.signed, frSignature{what: "the co-signer's, " + comment, key: f.keys[minisign.Cosign], sums: sums, sig: sig, comment: comment})
	return sig, err
}

// The releases that the stand-in for GitHub has, each a repository of its
// own there, by what's particular to it.
const (
	frBridge         = "bridge"          // as a release ships while releases bridge from the old key
	frKeys           = "keys"            // no signature of the old key's
	frRecoveryCI     = "recovery-ci"     // CI's and the recovery key's
	frRecoveryCosign = "recovery-cosign" // the co-signer's and the recovery key's
	frOne            = "one"             // CI's alone
	frStranger       = "stranger"        // CI's, and as the co-signer's, one that another key made
	frOtherVersion   = "other-version"   // the right keys', made for another version
	frUnsigned       = "unsigned"        // none
	frStrangerOld    = "stranger-old"    // as the old key's alone, one that another key made
	frOldAlone       = "old-alone"       // the old key's alone
	frOneOld         = "one-old"         // CI's and the old key's
	frChangedArchive = "changed-archive" // this machine's archive swapped after it was signed
	frChangedSums    = "changed-sums"    // and SHA256SUMS changed to match it
	frPlain          = "plain"           // this machine's archive redirected to plain HTTP
	frOlder          = "older"           // an older release beside it, frOld
)

// publish signs the release each way a case needs, and starts GitHub's
// stand-in with each case's.
func (f *frHub) publish() error {
	if f.dist == nil {
		return errNo
	}
	sums, v := f.dist[upgradetest.Sums], minisign.Release.Comment(f.version)
	const other = "0.0.1"
	older, err := f.older()
	if err != nil {
		return err
	}
	ciSig, cosignSig, recoverySig := minisign.SigName(upgradetest.Sums, minisign.CI), minisign.SigName(upgradetest.Sums, minisign.Cosign), minisign.SigName(upgradetest.Sums, minisign.Recovery)
	made := map[string][]byte{}
	for _, m := range []struct {
		what    string
		key     minisigntest.Key
		sums    []byte
		comment string
	}{
		{"CI's", f.keys[minisign.CI], sums, v},
		{"the recovery key's", f.keys[minisign.Recovery], sums, v},
		{"CI's for another version", f.keys[minisign.CI], sums, minisign.Release.Comment(other)},
		{"the old key's for another version", f.old, sums, minisign.LegacyComment(other)},
		{"another key's, as the co-signer's", f.stranger, sums, v},
		{"another key's, as the old key's", f.stranger, sums, minisign.LegacyComment(f.version)},
		{"the old key's for " + frOld, f.old, older[upgradetest.Sums], minisign.LegacyComment(frOld)},
	} {
		if made[m.what], err = f.sign(m.what, m.key, m.sums, m.comment); err != nil {
			return err
		}
	}
	cosigned, err := f.cosign(sums, v)
	if err != nil {
		return err
	}
	cosignedOther, err := f.cosign(sums, minisign.Release.Comment(other))
	if err != nil {
		return err
	}
	old, ok := f.dist[upgradetest.LegacySig]
	if ok { // release.sh's own
		f.signed = append(f.signed, frSignature{what: "the old key's", key: f.old, sums: sums, sig: old, comment: minisign.LegacyComment(f.version)})
	} else if old, err = f.sign("the old key's", f.old, sums, minisign.LegacyComment(f.version)); err != nil {
		return err
	}
	older[upgradetest.LegacySig] = made["the old key's for "+frOld]

	ci, recovery := made["CI's"], made["the recovery key's"]
	shipped := map[string][]byte{ciSig: ci, cosignSig: cosigned, upgradetest.LegacySig: old}
	archive := f.archive()
	// Whole, and another devvm's: unchecked, it would install.
	changed := upgradetest.Archive(upgrade.Archive(f.version), map[string]upgradetest.Entry{"devvm": {Body: upgradetest.Script(f.version)}})
	changedSums := bytes.Replace(sums, []byte(sumLine(archive, f.dist[archive])), []byte(sumLine(archive, changed)), 1)
	if bytes.Equal(changedSums, sums) {
		return errors.New("SHA256SUMS has no line of " + archive + "'s")
	}
	repos := map[string]http.Handler{}
	for name, own := range map[string]map[string][]byte{
		frBridge:         shipped,
		frPlain:          shipped,
		frOlder:          shipped,
		frKeys:           {ciSig: ci, cosignSig: cosigned},
		frRecoveryCI:     {ciSig: ci, recoverySig: recovery},
		frRecoveryCosign: {cosignSig: cosigned, recoverySig: recovery},
		frOne:            {ciSig: ci},
		frStranger:       {ciSig: ci, cosignSig: made["another key's, as the co-signer's"]},
		frOtherVersion: {
			ciSig: made["CI's for another version"], cosignSig: cosignedOther,
			upgradetest.LegacySig: made["the old key's for another version"],
		},
		frUnsigned:       {},
		frStrangerOld:    {upgradetest.LegacySig: made["another key's, as the old key's"]},
		frOldAlone:       {upgradetest.LegacySig: old},
		frOneOld:         {ciSig: ci, upgradetest.LegacySig: old},
		frChangedArchive: merged(shipped, map[string][]byte{archive: changed}),
		frChangedSums:    merged(shipped, map[string][]byte{archive: changed, upgradetest.Sums: changedSums}),
	} {
		files := maps.Clone(f.dist)
		delete(files, upgradetest.LegacySig)
		srv := upgradetest.Start()
		f.s.Defer(func(context.Context) { srv.Close() })
		srv.Add(f.version, merged(files, own), true)
		if name == frOlder {
			srv.Add(frOld, older, false)
		}
		repos[frRepo(name)] = srv.Config.Handler
	}
	return f.serve(repos)
}

// merged is a's files with b's over them.
func merged(a, b map[string][]byte) map[string][]byte {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

// older is frOld's release for this machine, but for its signature: the
// checkout's own devvm, as install.sh's part in an older release is what's
// checked.
func (f *frHub) older() (upgradetest.Release, error) {
	files, err := unpacked(f.dist[f.archive()], upgrade.Archive(f.version))
	if err != nil {
		return nil, err
	}
	entries := map[string]upgradetest.Entry{}
	for name, body := range files {
		entries[name] = upgradetest.Entry{Body: body}
	}
	top := upgrade.Archive(frOld)
	archive := upgradetest.Archive(top, entries)
	return upgradetest.Release{top + ".tar.gz": archive, upgradetest.Sums: []byte(sumLine(top+".tar.gz", archive) + "\n")}, nil
}

// unpacked is the files in a release's archive, by their names below its
// one folder, top, which must hold them all.
func unpacked(archive []byte, top string) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name, ok := strings.CutPrefix(h.Name, top+"/")
		if !ok {
			return nil, fmt.Errorf("the archive's %s isn't in its folder %s", h.Name, top)
		}
		if files[name], err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
}

// frRepo is a case's repository at the stand-in for GitHub.
func frRepo(name string) string { return "/devvmhq/devvm-" + name }

// serve starts GitHub's stand-in over TLS with a certificate of the run's
// CA, and the plain HTTP server that frPlain's archive is redirected to,
// which has it, so an install.sh that followed would install it.
func (f *frHub) serve(repos map[string]http.Handler) error {
	ca, err := NewCA(f.s)
	if err != nil {
		return err
	}
	cert, key, err := ca.Sign("first-run", "127.0.0.1")
	if err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return err
	}
	if f.other, err = makeCA(filepath.Join(f.dir, "other-ca"), f.s.Paths); err != nil {
		return err
	}
	hub := gitHub(repos)
	f.plain = &recording{}
	f.plain.Server = httptest.NewServer(f.plain.record(hub))
	f.s.Defer(func(context.Context) { f.plain.Close() })
	redirected := "/assets" + frRepo(frPlain) + "/releases/download/v" + f.version + "/" + f.archive()
	f.hub = &recording{}
	f.hub.Server = httptest.NewUnstartedServer(f.hub.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == redirected {
			http.Redirect(w, r, f.plain.URL+redirected+"?sp=r&sig=signed", http.StatusFound)
			return
		}
		hub.ServeHTTP(w, r)
	})))
	f.hub.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	// Two checks' curls refuse its certificate, which it would log.
	f.hub.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.hub.StartTLS()
	f.s.Defer(func(context.Context) { f.hub.Close() })
	f.repos, f.ca = repos, ca
	return nil
}

// vouched checks every signature the run made with devvm's own checker,
// so what install.sh refuses later isn't a bad signature of the run's,
// and that CI's and the co-signer's together make a release of devvm's.
func (f *frHub) vouched() error {
	if err := f.publish(); err != nil {
		return err
	}
	pub := map[minisign.Role]string{}
	for r, k := range f.keys {
		pub[r] = k.Public()
	}
	keys, err := minisign.NewKeys(minisign.Release, pub)
	if err != nil {
		return err
	}
	var errs []error
	both := map[minisign.Role][]byte{}
	for _, sig := range f.signed {
		k, err := minisign.ParsePublicKey(sig.key.Public())
		if err == nil {
			err = k.Check(sig.sums, sig.sig, sig.comment)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sig.what, err))
		}
		for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
			if sig.key.Public() == pub[r] && sig.comment == minisign.Release.Comment(f.version) {
				both[r] = sig.sig
			}
		}
	}
	return errors.Join(append(errs, keys.Check(f.dist[upgradetest.Sums], both, f.version))...)
}

// mirrored is devvm's settings folder's files in home for a release
// build's devvm, which reaches releases at github.com alone: a mirror of
// GitHub's stand-in, where devvm's repository has the release and frOld,
// which is the newest when the release is a prerelease, and its CA.
func (f *frHub) mirrored(home string) (*fetchtest.Mirror, error) {
	hub := httptest.NewServer(gitHub(map[string]http.Handler{"/devvmhq/devvm": f.repos[frRepo(frOlder)]}))
	f.s.Defer(func(context.Context) { hub.Close() })
	m := fetchtest.NewMirror(map[string]string{"/github": hub.URL}, nil)
	f.s.Defer(func(context.Context) { m.Close() })
	config := filepath.Join(home, ".config", "devvm")
	if err := os.MkdirAll(filepath.Join(config, "ca"), 0o700); err != nil {
		return nil, err
	}
	return m, errors.Join(
		os.WriteFile(filepath.Join(config, "ca", "first-run.pem"), m.CA(), 0o600),
		os.WriteFile(filepath.Join(config, "config.toml"), []byte("[mirrors]\n\"github.com\" = \""+m.URL+"/github\"\n"), 0o600),
	)
}

// firstRunTools is what the first-run section runs on this machine beyond
// what install.sh itself needs: the container runtime release.sh builds
// in, git, and minisign, which signs the release and which install.sh
// checks it with.
func firstRunTools() []tool {
	return append(downloadTools(), gitTool(), tool{"minisign", "minisign", "minisign", "minisign"})
}
