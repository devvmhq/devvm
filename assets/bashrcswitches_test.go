package assets

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The lines devvm and Lima put around a home's own settings: the first,
// which each launch's setup adds, devvm 0.2.1's loader of ~/.bashrc.d
// after them, and Lima's last.
const (
	rcFirst  = ". /etc/profile.d/devvm-tools.sh\n"
	rcLoader = "for f in ~/.bashrc.d/*.sh; do [ -r \"$f\" ] && . \"$f\"; done\n"
	rcLima   = "# Lima BEGIN\n# Make sure iptables and mount.fuse3 are available\nPATH=\"$PATH:/usr/sbin:/sbin\"\nexport PATH\n# Lima END\n"
)

// rcEmpty is what the setup adds after its first line to a ~/.bashrc that
// was empty, the user's own.
const rcEmpty = "# devvm: this file was empty.\n"

// ombSum and ubuntuSum are the SHA-256s of ~/.bashrc.omb, as omb.sh makes
// it at the commit that 0.1.0's, 0.2.1's and today's omb.sh give the same
// file for, and of Ubuntu 26.04's /etc/skel/.bashrc, each taken of the
// file itself.
const (
	ombSum    = "c8c64ea04a26a88e9a64ed517c2cb2865c5f6309637c3caab152d727ca696cc1"
	ubuntuSum = "342099da4dd28c394d3f8782d90d7465cb2eaa611193f8f378d6918261cb9bb8"
)

// v021Bashrc is ~/.bashrc as read in a VM that the released devvm 0.2.1
// made with those features chosen (testdata/bashrc/v0.2.1), and the
// settings in it, devvm's and Lima's lines taken off.
func v021Bashrc(t *testing.T, features string) (whole, settings string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "bashrc", "v0.2.1", features)) //nolint:gosec // a file of testdata's
	if err != nil {
		t.Fatal(err)
	}
	s, ok := strings.CutPrefix(string(b), rcFirst)
	s, lima := strings.CutSuffix(s, rcLima)
	s, loader := strings.CutSuffix(s, rcLoader)
	if !ok || !lima || !loader {
		t.Fatalf("%s: not a 0.2.1 VM's ~/.bashrc", features)
	}
	return string(b), s
}

// mainBashrc is base's ~/.bashrc, from base.sh, after the setup's first
// line.
func mainBashrc(t *testing.T) string {
	t.Helper()
	return rcFirst + heredoc(t, "  cat > ~/.bashrc <<'RC'", "RC") + "\n"
}

// switchesRun runs bashrc.sh's bashrc_switches for home, with skel as the
// image's /etc/skel, after script, and returns what it printed and its
// error.
func switchesRun(t *testing.T, home, skel, script string) (string, error) {
	t.Helper()
	run := "set -euo pipefail\n. guest/bashrc.sh\n" + script + "\n" +
		`out=$(bashrc_switches "$1" "$2") || { echo "$out"; exit 1; }; echo "$out"`
	cmd := exec.CommandContext(t.Context(), "bash", "-c", run, "bash", filepath.Join(t.TempDir(), "work"), skel) //nolint:gosec // bashrc.sh itself, on the test's files
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	var errs strings.Builder
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if errs.Len() > 0 && err == nil {
		t.Errorf("stderr %q", errs.String())
	}
	return strings.TrimSpace(string(out)), err
}

// placing is a script that runs do in place of mv and of link, the two
// commands that give a new file its name, with $how the one it stands for
// and its arguments.
func placing(do string) string {
	return "placed() {\n  local how=$1; shift\n" + do + "\n}\nmv() { placed mv \"$@\"; }\nlink() { placed link \"$@\"; }\n"
}

// folder makes a folder of files, by their names.
func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	return dir
}

// contents are dir's files, by their names, a link as its target.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	out := map[string]string{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case e.Type().IsRegular():
			b, err := os.ReadFile(path) //nolint:gosec // the test's own files
			must(t, err)
			out[e.Name()] = string(b)
		case e.Type() == fs.ModeSymlink:
			to, err := os.Readlink(path)
			must(t, err)
			out[e.Name()] = "-> " + to
		default:
			out[e.Name()] = e.Type().String()
		}
	}
	return out
}

func wantContents(t *testing.T, what, dir string, want map[string]string) {
	t.Helper()
	got := contents(t, dir)
	if names, wanted := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !slices.Equal(names, wanted) {
		t.Errorf("%s: has %q, want %q", what, names, wanted)
	}
	for name, body := range want {
		if got[name] != body {
			t.Errorf("%s: %s is %q, want %q", what, name, got[name], body)
		}
	}
}

func sumOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// homeOmb is omb, oh-my-bash's settings from a slim base, as its
// installer writes them in home, a user's own home folder.
func homeOmb(omb, home string) string {
	return strings.Replace(omb, "export OSH='/etc/skel/.oh-my-bash'\n", "export OSH='"+home+"/.oh-my-bash'\n", 1)
}

// bashrc.sh holds two files of others: base's ~/.bashrc, which is
// base.sh's byte for byte, so a converted home has what a new one has, and
// Ubuntu's own, which is the one in a home that 0.2.1 made without
// oh-my-bash.
func TestBashrcCopies(t *testing.T) {
	_, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, system := v021Bashrc(t, "none")
	if sumOf(omb) != ombSum || sumOf(system) != ubuntuSum {
		t.Errorf("the 0.2.1 VMs' settings are %s and %s", sumOf(omb), sumOf(system))
	}
	for fn, want := range map[string]string{
		"bashrc_main": strings.TrimPrefix(mainBashrc(t), rcFirst), "bashrc_ubuntu": system, "bashrc_lima": rcLima,
	} {
		out, err := exec.CommandContext(t.Context(), "bash", "-c", ". guest/bashrc.sh; "+fn).Output() //nolint:gosec // bashrc.sh itself
		if err != nil || string(out) != want {
			t.Errorf("%s: %v, %q, want %q", fn, err, out, want)
		}
	}
}

// Each form of ~/.bashrc that devvm 0.2.1 wrote becomes base's three
// files: with oh-my-bash and without it, in a slim base's home and in a
// --from one's, whose oh-my-bash is in the user's own folder and whose
// system settings are its own distribution's, or none, and whose image
// Lima booted before base's lines went in. What Lima added at the end
// stays there, and the next run changes nothing.
func TestBashrcSwitchesForms(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	plainRC, ubuntu := v021Bashrc(t, "none")
	const debian = "# Debian's own\ncase $- in *i*) ;; *) return;; esac\n"
	main := mainBashrc(t)
	slimOmb, slimPlain := map[string]string{".bashrc": omb + rcLoader}, map[string]string{".bashrc": ubuntu + rcLoader}
	for name, c := range map[string]struct {
		rc     string // with HOME for the home folder
		skel   map[string]string
		main   string
		system string
		omb    string // "" for none
	}{
		"slim, omb":                             {ombRC, slimOmb, main + rcLima, ubuntu, omb},
		"slim, no omb":                          {plainRC, slimPlain, main + rcLima, ubuntu, ""},
		"slim, omb, before Lima's lines":        {rcFirst + omb + rcLoader, slimOmb, main, ubuntu, omb},
		"slim, omb, before the setup's line":    {omb + rcLoader + rcLima, slimOmb, main + rcLima, ubuntu, omb},
		"slim, omb, on a newer base":            {ombRC, map[string]string{".bashrc": main, ".bashrc.system": ubuntu, ".bashrc.omb": "newer"}, main + rcLima, ubuntu, omb},
		"slim, no omb, on a newer base":         {plainRC, map[string]string{".bashrc": main, ".bashrc.system": "newer"}, main + rcLima, ubuntu, ""},
		"--from debian, omb":                    {rcFirst + homeOmb(omb, "HOME") + rcLoader + rcLima, map[string]string{".bashrc": debian}, main + rcLima, debian, homeOmb(omb, "HOME")},
		"--from debian, no omb":                 {rcFirst + debian + rcLima + rcLoader, map[string]string{".bashrc": debian}, main, debian + rcLima, ""},
		"--from alpine, omb":                    {rcFirst + homeOmb(omb, "HOME") + rcLoader + rcLima, nil, main + rcLima, "", homeOmb(omb, "HOME")},
		"--from alpine, no omb":                 {rcFirst + rcLima + rcLoader, nil, main, rcLima, ""},
		"--from alpine, no omb, no Lima's":      {rcFirst + rcLoader, nil, main, "", ""},
		"a legacy Ubuntu home, no omb":          {rcFirst + ubuntu + rcLima + rcLoader, map[string]string{".bashrc": ubuntu}, main, ubuntu + rcLima, ""},
		"a legacy Ubuntu home, omb":             {rcFirst + homeOmb(omb, "HOME") + rcLoader + rcLima, map[string]string{".bashrc": ubuntu}, main + rcLima, ubuntu, homeOmb(omb, "HOME")},
		"cut short: both others in place":       {ombRC, slimOmb, main + rcLima, ubuntu, omb},
		"cut short: one other, and a temp file": {ombRC, slimOmb, main + rcLima, ubuntu, omb},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, skel := t.TempDir(), folder(t, c.skel)
			inHome := func(s string) string { return strings.ReplaceAll(s, "'HOME/", "'"+home+"/") }
			must(t, os.WriteFile(filepath.Join(home, ".bashrc"), []byte(inHome(c.rc)), 0o600))
			want := map[string]string{".bashrc": c.main, ".bashrc.system": c.system}
			if c.omb != "" {
				want[".bashrc.omb"] = inHome(c.omb)
			}
			if strings.HasPrefix(name, "cut short") {
				must(t, os.WriteFile(filepath.Join(home, ".bashrc.omb"), []byte(omb), 0o600))
			}
			switch name {
			case "cut short: both others in place":
				must(t, os.WriteFile(filepath.Join(home, ".bashrc.system"), []byte(ubuntu), 0o600))
			case "cut short: one other, and a temp file":
				must(t, os.WriteFile(filepath.Join(home, ".bashrc.system.devvm-tmp.a1B2c3"), []byte("half"), 0o600))
			}
			for _, run := range []string{"first", "again"} {
				if out, err := switchesRun(t, home, skel, ""); err != nil || out != "" {
					t.Errorf("%s: %v, %q", run, err, out)
				}
				wantContents(t, run, home, want)
			}
			for f := range want {
				fi, err := os.Stat(filepath.Join(home, f))
				must(t, err)
				if fi.Mode().Perm() != 0o600 {
					t.Errorf("%s: %v, want ~/.bashrc's mode", f, fi.Mode())
				}
			}
		})
	}
}

// A ~/.bashrc that isn't one of those forms byte for byte stays as it is,
// with the home's every other file, and so does one of them beside a file
// of the user's own where one of base's would go: the run says own. A
// home that base's three files came with, whose user put their own
// ~/.bashrc there, says nothing.
func TestBashrcSwitchesOwn(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	plainRC, ubuntu := v021Bashrc(t, "none")
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	for name, files := range map[string]map[string]string{
		"the theme":                    {".bashrc": strings.Replace(ombRC, `OSH_THEME="font"`, `OSH_THEME="agnoster"`, 1)},
		"a line added":                 {".bashrc": ombRC + "alias x=y\n"},
		"a line added to the system's": {".bashrc": plainRC + "alias x=y\n"},
		"a line before Lima's":         {".bashrc": strings.Replace(plainRC, "# Lima BEGIN", "alias x=y\n# Lima BEGIN", 1)},
		"a newline added":              {".bashrc": ombRC + "\n"},
		"a newline added inside":       {".bashrc": strings.Replace(ombRC, rcLoader, "\n"+rcLoader, 1)},
		"the last newline gone":        {".bashrc": strings.TrimSuffix(ombRC, "\n")},
		"a newline gone before ours":   {".bashrc": strings.Replace(ombRC, "\n"+rcLoader, rcLoader, 1)},
		"a NUL":                        {".bashrc": strings.Replace(ombRC, "font", "fo\x00nt", 1)},
		"a NUL in the folder's line":   {".bashrc": strings.Replace(ombRC, "/etc/skel/", "/etc/sk\x00el/", 1)},
		"CRLF":                         {".bashrc": strings.ReplaceAll(plainRC, "\n", "\r\n")},
		"another oh-my-bash folder":    {".bashrc": strings.Replace(ombRC, "/etc/skel/.oh-my-bash", "/opt/omb", 1)},
		"Lima's lines changed":         {".bashrc": strings.Replace(ombRC, ":/sbin", ":/sbin:/opt", 1)},
		"Lima's lines twice":           {".bashrc": ombRC + rcLima},
		"the loader gone":              {".bashrc": strings.Replace(ombRC, rcLoader, "", 1)},
		"empty":                        {".bashrc": ""},
		"an empty one's, launched":     {".bashrc": rcFirst + rcEmpty},
		"past what's read":             {".bashrc": ombRC + strings.Repeat("#\n", 64<<10)},
		"a .bashrc.omb of the user's":  {".bashrc": ombRC, ".bashrc.omb": "mine\n"},
		"a .bashrc.system of theirs":   {".bashrc": ombRC, ".bashrc.system": "mine\n"},
		"the same, without omb":        {".bashrc": plainRC, ".bashrc.system": "mine\n"},
	} {
		home := folder(t, files)
		if out, err := switchesRun(t, home, skel, ""); err != nil || out != "own" {
			t.Errorf("%s: %v, %q, want own", name, err, out)
		}
		wantContents(t, name, home, files)
	}
	// On a system with no ~/.bashrc of its own, as Alpine has none, any
	// line but devvm's and Lima's is the user's.
	alpine := map[string]string{".bashrc": rcFirst + "alias x=y\n" + rcLoader}
	edited := folder(t, alpine)
	if out, err := switchesRun(t, edited, folder(t, nil), ""); err != nil || out != "own" {
		t.Errorf("an edited Alpine one: %v, %q, want own", err, out)
	}
	wantContents(t, "an edited Alpine one", edited, alpine)
	files := map[string]string{".bashrc": "mine\n", ".bashrc.system": ubuntu, ".bashrc.omb": omb}
	home := folder(t, files)
	newer := folder(t, map[string]string{".bashrc": mainBashrc(t), ".bashrc.system": ubuntu, ".bashrc.omb": omb})
	if out, err := switchesRun(t, home, newer, ""); err != nil || out != "" {
		t.Errorf("the user's own in a new home: %v, %q", err, out)
	}
	// On 0.2.1's image, the other two are from a run cut short.
	if out, err := switchesRun(t, home, skel, ""); err != nil || out != "own" {
		t.Errorf("one changed after a run cut short: %v, %q, want own", err, out)
	}
	wantContents(t, "the user's own in a new home", home, files)
}

// What isn't a plain file that the user can write is the user's, even
// when it reads as one of devvm's forms: a link, to a file in the home
// or to nothing, a folder, a FIFO, which nothing opens, and a read-only
// file. So is a link, a folder or a FIFO where one of base's other files
// would go. Nothing is written through a link.
func TestBashrcSwitchesOddFiles(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	// A link's target holds what the file itself would.
	same := map[string]string{".bashrc": ombRC, ".bashrc.omb": omb, ".bashrc.system": ubuntu}
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	link := func(to string) func(string) error { return func(path string) error { return os.Symlink(to, path) } }
	kinds := map[string]func(path string) error{
		"a link to a file":  link("real"),
		"a link to nothing": link("gone"),
		"a folder":          func(path string) error { return os.Mkdir(path, 0o700) },
		"a FIFO":            func(path string) error { return syscall.Mkfifo(path, 0o600) },
	}
	for _, at := range []string{".bashrc", ".bashrc.omb", ".bashrc.system"} {
		for kind, odd := range kinds {
			what := at + " is " + kind
			files := map[string]string{"real": same[at]}
			if at != ".bashrc" {
				files[".bashrc"] = ombRC
			}
			home := folder(t, files)
			must(t, odd(filepath.Join(home, at)))
			before := contents(t, home)
			if out, err := switchesRun(t, home, skel, ""); err != nil || out != "own" {
				t.Errorf("%s: %v, %q, want own", what, err, out)
			}
			wantContents(t, what, home, before)
		}
	}
	if os.Geteuid() == 0 {
		return // root writes a read-only file
	}
	home := folder(t, map[string]string{".bashrc": ombRC})
	must(t, os.Chmod(filepath.Join(home, ".bashrc"), 0o400))
	if out, err := switchesRun(t, home, skel, ""); err != nil || out != "own" {
		t.Errorf("read-only: %v, %q, want own", err, out)
	}
	wantContents(t, "read-only", home, map[string]string{".bashrc": ombRC})
}

// A run killed at any rename, or one that can't write, leaves a whole
// ~/.bashrc, the old one until the new one replaces it, and the next run
// finishes. A link planted under a temp file's name is replaced, not
// written through, and a ~/.bashrc that changes while the run reads it
// stays as it was changed.
func TestBashrcSwitchesCutShort(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	done := map[string]string{".bashrc": mainBashrc(t) + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu}
	// The run is killed as it gives the nth file its name in the home,
	// before it or right after.
	for _, n := range []string{"1", "2", "3"} {
		for _, when := range []string{"before", "after"} {
			what := "killed " + when + " rename " + n
			home := folder(t, map[string]string{".bashrc": ombRC})
			count := filepath.Join(t.TempDir(), "n")
			_, err := switchesRun(t, home, skel, placing(`  case ${*: -1} in "$HOME"/*) echo x >> `+count+` ;; *) command "$how" "$@"; return ;; esac
  if [[ $(grep -c x `+count+`) == `+n+` ]]; then [[ `+when+` == before ]] || command "$how" "$@"; kill -9 $$ $BASHPID; fi
  command "$how" "$@"`))
			if err == nil {
				t.Fatalf("%s: it wasn't killed", what)
			}
			want := ombRC
			if n == "3" && when == "after" {
				want = done[".bashrc"]
			}
			if got := contents(t, home)[".bashrc"]; got != want {
				t.Errorf("%s: ~/.bashrc is %q", what, got)
			}
			if out, err := switchesRun(t, home, skel, ""); err != nil || out != "" {
				t.Errorf("%s, then again: %v, %q", what, err, out)
			}
			wantContents(t, what+", then again", home, done)
		}
	}
	for what, script := range map[string]string{
		"the disk full": `cat() { case ${1:-} in */omb | */system | */new) command head -c 100 "$1"; return 1 ;; esac; command cat "$@"; }`,
		"no sync":       `sync() { return 1; }`,
		// Not own: the work folder's disk is full, as the file is read.
		"Lima's lines not cut off":   `mv() { case $2 in */settings.cut) return 1 ;; esac; command mv "$@"; }`,
		"its last line not cut off":  `mv() { case $2 in */settings.cut) [[ ! -s $(dirname "$2")/tail ]] || return 1 ;; esac; command mv "$@"; }`,
		"the image's file not split": `bashrc_split() { [[ $2 == */skel ]] && return 1; cp "$1" "$2/settings"; echo omb; }`,
		"changed":                    `bashrc_fill() { echo "alias x=y" >> ~/.bashrc; }`,
	} {
		home := folder(t, map[string]string{".bashrc": ombRC})
		if _, err := switchesRun(t, home, skel, script); err == nil {
			t.Errorf("%s: it said it worked", what)
		}
		want := ombRC
		if what == "changed" {
			want += "alias x=y\nalias x=y\n"
		}
		wantContents(t, what, home, map[string]string{".bashrc": want})
	}
	home := folder(t, map[string]string{".bashrc": ombRC, "mine": "mine\n", ".bashrc.devvm.backup": "mine\n"})
	for _, f := range []string{".bashrc", ".bashrc.omb", ".bashrc.system"} {
		must(t, os.Symlink("mine", filepath.Join(home, f+".devvm-tmp.a1B2c3")))
	}
	if out, err := switchesRun(t, home, skel, ""); err != nil || out != "" {
		t.Errorf("links under the temp files' names: %v, %q", err, out)
	}
	withMine := maps.Clone(done)
	withMine["mine"], withMine[".bashrc.devvm.backup"] = "mine\n", "mine\n"
	wantContents(t, "links under the temp files' names", home, withMine)
}

// Two launches' setups at once never mix their files up: each file is
// whole, the old one or the new, however the two interleave, and the next
// launch finishes what they didn't.
func TestBashrcSwitchesTwoAtOnce(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	done := map[string]string{".bashrc": mainBashrc(t) + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu}
	// The first waits at its nth rename into the home while the second
	// runs from start to end, or until its temp file holds a copy of the
	// old ~/.bashrc, which it makes for the mode.
	for i := range 6 {
		n, second := i/2+1, []string{"", "chmod() { exit 9; }; "}[i%2]
		home := folder(t, map[string]string{".bashrc": ombRC})
		first := "count=0\n" + placing(`  case ${*: -1} in "$HOME"/*) count=$((count + 1)) ;; esac
  if [[ $count == `+strconv.Itoa(n)+` ]]; then
    count=9
    (unset -f mv link; `+second+`bashrc_switches "`+filepath.Join(t.TempDir(), "second")+`" "`+skel+`" >&2) || true
  fi
  command "$how" "$@" 2>/dev/null`)
		out, err := switchesRun(t, home, skel, first)
		if out != "" {
			t.Errorf("at rename %d: it said %q, %v", n, out, err)
		}
		for name, body := range contents(t, home) {
			if want, ok := done[name]; ok && body != want && (name != ".bashrc" || body != ombRC) {
				t.Errorf("at rename %d: %s is %q", n, name, body)
			}
		}
		if out, err := switchesRun(t, home, skel, ""); err != nil || out != "" {
			t.Errorf("at rename %d, then again: %v, %q", n, err, out)
		}
		wantContents(t, "at rename "+strconv.Itoa(n), home, done)
	}
	// The second's cleanup takes the first's temp file before it's
	// written: what's made again is no more open than ~/.bashrc, 600.
	home := folder(t, map[string]string{".bashrc": ombRC})
	if out, err := switchesRun(t, home, skel, `umask 022; chmod() { command chmod "$@" && { [[ $1 != 600 ]] || rm -f "$2"; }; }`); err != nil || out != "" {
		t.Errorf("its temp files taken: %v, %q", err, out)
	}
	wantContents(t, "its temp files taken", home, done)
	for name := range done {
		if fi, err := os.Stat(filepath.Join(home, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("its temp files taken: %s isn't 600, or %v", name, err)
		}
	}
}

// A private ~/.bashrc, 600, that's away for a moment, or that another file,
// 644, stands in for, at any of the setup's looks at it, is back before the
// last one: no file the setup writes is ever more open than it, whole or
// not, at that launch or the next, which finishes what the first one left.
// One that's away at every look until a file is written counts as none, so
// that file, devvm's or the image's own, is 644.
func TestBashrcSwitchesKeepsMode(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	const (
		mine = "alias x=y\n"
		// It goes once it has been read, and is back before its last look
		// or once the step has failed.
		away = `gone() { [[ ${*: -1} != "$HOME"/.bashrc ]] || command mv ~/.bashrc ~/away; }
back() { [[ ! -e ~/away ]] || command mv -f ~/away ~/.bashrc; }
cat() { command cat "$@" && gone "$@"; }
head() { command head "$@" && { [[ $1 != -c ]] || gone "$@"; }; }
sync() { back; whole "$1"; command sync "$@"; }
rm() { back; command rm "$@"; }`
		// Only a second look would miss it, or only the first finds another.
		second = `ls() {
  [[ $1 != -ldL ]] || { command mv ~/.bashrc ~/away; return 1; }
  command ls "$@"
}
cat() { [[ ! -L ~/away ]] || command mv -f ~/away ~/.bashrc; command cat "$@"; }
mktemp() { [[ ! -e ~/away ]] || command mv -f ~/away ~/.bashrc; command mktemp "$@"; }`
		first = `ls() {
  [[ ! -e ~/looked ]] || { command ls "$@"; return; }
  command mv ~/.bashrc ~/away && echo other > ~/.bashrc && command chmod 644 ~/.bashrc && command ls "$@"
  command mv -f ~/away ~/.bashrc && : > ~/looked && command chmod 600 ~/looked
}`
		other = `cp() {
  [[ $2 == "$HOME"/.bashrc ]] || { command cp "$@"; return; }
  command mv ~/.bashrc ~/away && echo other > ~/.bashrc && command chmod 644 ~/.bashrc && command cp "$@" && command mv -f ~/away ~/.bashrc
}`
	)
	// A second look, at what a link leads to, would find another.
	const follows = `ls() {
  [[ $1 == -ldL ]] || { command ls "$@"; return; }
  command mv ~/.bashrc ~/away && echo other > ~/.bashrc && command chmod 644 ~/.bashrc && command ls "$@"
  command mv -f ~/away ~/.bashrc
}`
	const link = "a link, away at a second look"
	// Away at every look until the setup has taken the home for one without
	// a ~/.bashrc.
	const none = `command mv ~/.bashrc ~/away
mkdir() { [[ $2 != */image ]] || command mv -f ~/away ~/.bashrc; command mkdir "$@"; }`
	// Back only for the second of the first two looks, which are bash's own
	// tests, and the read: base's own, which gets the files it lacks.
	const twice = `command mv ~/.bashrc ~/away; looks=0; set -T
trap 'if [[ $BASH_COMMAND == "[[ ! -e \$rc"* ]]; then looks=$((looks + 1)); if [[ $looks == 2 ]]; then command mv ~/away ~/.bashrc; fi; fi' DEBUG
head() { command head "$@" && { [[ $1 != -c ]] || command mv ~/.bashrc ~/away; }; }`
	main := mainBashrc(t)
	newer := folder(t, map[string]string{".bashrc": strings.TrimPrefix(main, rcFirst), ".bashrc.omb": omb, ".bashrc.system": ubuntu})
	for name, c := range map[string]struct{ home, script, want string }{
		"base's, away at two looks":             {main, twice, main},
		"devvm's, another at a second look":     {ombRC, follows, main + rcLima},
		"the user's, another at a second look":  {mine, follows, rcFirst + mine},
		"devvm's, another at the first look":    {ombRC, first, mainBashrc(t) + rcLima},
		"devvm's, away at first":                {ombRC, none, mainBashrc(t) + rcLima},
		link:                                    {mine, second, rcFirst + mine},
		"devvm's, away":                         {ombRC, away, mainBashrc(t) + rcLima},
		"devvm's, another in its place":         {ombRC, other, mainBashrc(t) + rcLima},
		"the user's, away":                      {mine, away, rcFirst + mine},
		"the user's, another in its place":      {mine, other, rcFirst + mine},
		"devvm's, away at a second look":        {ombRC, second, mainBashrc(t) + rcLima},
		"the user's, away at a second look":     {mine, second, rcFirst + mine},
		"the user's, another at the first look": {mine, "bashrc_switches() { :; }\n" + first, rcFirst + mine},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := folder(t, map[string]string{".bashrc": c.home})
			want, skel := map[string]string{".bashrc": c.want}, skel
			if c.home == main {
				skel = newer
			}
			if name == link {
				must(t, os.Rename(filepath.Join(home, ".bashrc"), filepath.Join(home, "real")))
				must(t, os.Symlink("real", filepath.Join(home, ".bashrc")))
				want["real"] = c.home
			}
			for _, script := range []string{c.script, ""} {
				run := "set -euo pipefail\numask 022\n. guest/bashrc.sh\n" +
					"whole() { [[ $(command ls -l \"$1\") == -rw-------* ]] || : > ~/open; }\nsync() { whole \"$1\"; command sync \"$@\"; }\n" + script + "\n" +
					`home() { [[ ! -e ~/away ]] || command mv -f ~/away ~/.bashrc; }; bashrc_switches "$1/a" "$2" || :; home; bashrc_first "$1/b" || :; home`
				cmd := exec.CommandContext(t.Context(), "bash", "-c", run, "bash", filepath.Join(t.TempDir(), "work"), skel) //nolint:gosec // bashrc.sh itself, on the test's files
				cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
				if out, err := cmd.Output(); err != nil {
					t.Fatalf("%v, %q", err, out)
				}
				for file := range contents(t, home) {
					if fi, err := os.Stat(filepath.Join(home, file)); err != nil || fi.Mode().Perm() != 0o600 {
						t.Errorf("with %q, %s isn't 600 but %v, %v", script, file, fi.Mode(), err)
					}
				}
			}
			if strings.Contains(c.script, "looked") {
				want["looked"] = ""
			}
			if c.home != mine {
				want[".bashrc.omb"], want[".bashrc.system"] = omb, ubuntu
			}
			wantContents(t, name, home, want)
		})
	}
}

// What the user saves while the setup writes a file, up to the moment it
// would take its place, stays as they saved it, in place or by a rename as
// vim does, and the step fails, so the next launch looks at it again. A
// file that became a link meanwhile, or got another mode, is changed too,
// though its bytes aren't. That goes for the setup's first line in a file
// of the user's own as well. A file or a folder that comes where there was
// none stays even when it comes after the last look.
func TestBashrcSwitchesEditedMeanwhile(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	const mine, edit = "alias x=y\n", "alias edited=1\n"
	// Each edits once a file's new copy is whole, as it's flushed, or, at
	// the rename, after the last look at what's there.
	flushing := func(file, do string) string {
		return `sync() { command sync "$@"; case $1 in "$HOME"/` + file + `.devvm-tmp.*) ` + do + ` ;; esac; }`
	}
	renaming := func(file, do string) string {
		return placing(`  case ${*: -1} in "$HOME"/` + file + `) ` + do + ` ;; esac; command "$how" "$@"`)
	}
	const (
		links   = `command mv ~/.bashrc ~/real && ln -s real ~/.bashrc`
		appends = `echo 'alias edited=1' >> ~/.bashrc`
		renames = `{ cat ~/.bashrc; echo 'alias edited=1'; } > ~/.swp && command mv ~/.swp ~/.bashrc`
	)
	creates := func(file string) string { return `echo 'alias edited=1' > ~/` + file }
	for name, c := range map[string]struct {
		home        map[string]string
		step        string // the step that writes, bashrc_switches or bashrc_first
		script      string
		want, again map[string]string // after it, and after the whole setup again
	}{
		"devvm's, appended to": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", flushing(".bashrc", appends),
			map[string]string{".bashrc": ombRC + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": ombRC + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"devvm's, renamed over": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", flushing(".bashrc", renames),
			map[string]string{".bashrc": ombRC + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": ombRC + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"the user's own, appended to": {
			map[string]string{".bashrc": mine},
			"bashrc_first", flushing(".bashrc", appends),
			map[string]string{".bashrc": mine + edit},
			map[string]string{".bashrc": rcFirst + mine + edit},
		},
		"the user's own, renamed over": {
			map[string]string{".bashrc": mine},
			"bashrc_first", flushing(".bashrc", renames),
			map[string]string{".bashrc": mine + edit},
			map[string]string{".bashrc": rcFirst + mine + edit},
		},
		"devvm's, made a link": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", flushing(".bashrc", links),
			map[string]string{".bashrc": "-> real", "real": ombRC, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": "-> real", "real": ombRC, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"the user's own, made a link": {
			map[string]string{".bashrc": mine},
			"bashrc_first", flushing(".bashrc", links),
			map[string]string{".bashrc": "-> real", "real": mine},
			map[string]string{".bashrc": rcFirst + mine, "real": mine},
		},
		"devvm's, given another mode": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", flushing(".bashrc", `command chmod 640 ~/.bashrc`),
			map[string]string{".bashrc": ombRC, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": mainBashrc(t) + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"the user's own, made a link once it's copied": {
			map[string]string{".bashrc": mine},
			"bashrc_first", `cat() { command cat "$@"; if [[ ${1:-} == "$HOME"/.bashrc ]]; then ` + links + `; fi; }`,
			map[string]string{".bashrc": "-> real", "real": mine},
			map[string]string{".bashrc": rcFirst + mine, "real": mine},
		},
		"the user's own, a link whose file gets another mode": {
			map[string]string{".bashrc": mine},
			"bashrc_first", links + "\n" + flushing(".bashrc", `command chmod 640 ~/.bashrc`),
			map[string]string{".bashrc": "-> real", "real": mine},
			map[string]string{".bashrc": rcFirst + mine, "real": mine},
		},
		"the user's own, given another mode as it's compared": {
			map[string]string{".bashrc": mine},
			"bashrc_first", `cmp() { local rc=0; command cmp "$@" || rc=$?; [[ ${3:-} != "$HOME"/.bashrc ]] || command chmod 640 ~/.bashrc; return "$rc"; }`,
			map[string]string{".bashrc": mine},
			map[string]string{".bashrc": rcFirst + mine},
		},
		"the user's own, made a FIFO": {
			map[string]string{".bashrc": mine},
			"bashrc_first", flushing(".bashrc", `command rm ~/.bashrc && mkfifo ~/.bashrc`),
			map[string]string{".bashrc": "p---------"},
			map[string]string{".bashrc": "p---------"},
		},
		"a folder that comes at the rename": {
			nil, "bashrc_switches", renaming(".bashrc", `mkdir ~/.bashrc; echo mine > ~/real`),
			map[string]string{".bashrc": "d---------", "real": "mine\n", ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": "d---------", "real": "mine\n", ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"a .bashrc.omb that comes": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", flushing(".bashrc.omb", creates(".bashrc.omb")),
			map[string]string{".bashrc": ombRC, ".bashrc.omb": edit},
			map[string]string{".bashrc": ombRC, ".bashrc.omb": edit},
		},
		"a .bashrc.omb that comes at the rename": {
			map[string]string{".bashrc": ombRC},
			"bashrc_switches", renaming(".bashrc.omb", creates(".bashrc.omb")),
			map[string]string{".bashrc": ombRC, ".bashrc.omb": edit},
			map[string]string{".bashrc": ombRC, ".bashrc.omb": edit},
		},
		"a ~/.bashrc that comes": {
			nil, "bashrc_switches", flushing(".bashrc", creates(".bashrc")),
			map[string]string{".bashrc": edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": rcFirst + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"a ~/.bashrc that comes at the rename": {
			nil, "bashrc_switches", renaming(".bashrc", creates(".bashrc")),
			map[string]string{".bashrc": edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
			map[string]string{".bashrc": rcFirst + edit, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := folder(t, c.home)
			run := func(script string) error {
				cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail\n. guest/bashrc.sh\n"+script, "bash", filepath.Join(t.TempDir(), "work"), skel) //nolint:gosec // bashrc.sh itself, on the test's files
				cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
				return cmd.Run()
			}
			if err := run(c.script + "\n" + c.step + ` "$1" "$2"`); err == nil {
				t.Error("it said it worked")
			}
			wantContents(t, "edited", home, c.want)
			if fi, err := os.Stat(filepath.Join(home, ".bashrc")); err == nil && fi.IsDir() {
				if in := contents(t, filepath.Join(home, ".bashrc")); len(in) != 0 {
					t.Errorf("the folder got %v", in)
				}
			}
			if err := run(`bashrc_switches "$1/a" "$2" && bashrc_first "$1/b"`); err != nil {
				t.Errorf("the setup again: %v", err)
			}
			wantContents(t, "the setup again", home, c.again)
		})
	}
}

// switchesFailing is switchesRun with the nth of the run's commands that
// write, copy or measure a file failing, none for 0, and those it ran, in
// order. The ones that only compare or read (cmp, grep, sed, sha256sum,
// tail and a head of lines) don't fail on a full disk, and don't here.
func switchesFailing(t *testing.T, home, skel string, n int) (out string, ran []string, err error) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "ran")
	// Counted with bash's own read and echo: in subshells too, and with no
	// process of its own for each command.
	out, err = switchesRun(t, home, skel, `test_log='`+log+`' test_nth=`+strconv.Itoa(n)+`
fails() {
  local test_i=0 test_line
  echo "${*//$'\n'/ }" >> "$test_log"
  while IFS= read -r test_line; do test_i=$((test_i + 1)); done < "$test_log"
  [[ $test_i != "$test_nth" ]] || return 1
  command "$@"
}
for c in cat chmod cp link ls mkdir mktemp mv rm sync wc; do eval "$c() { fails $c \"\$@\"; }"; done
head() { if [[ $1 == -c ]]; then fails head "$@"; else command head "$@"; fi; }`)
	b, rerr := os.ReadFile(log) //nolint:gosec // the test's own file
	must(t, rerr)
	return out, strings.Split(strings.TrimSpace(string(b)), "\n"), err
}

// Whichever one of those commands fails, as on a disk that fills then,
// the run either fails and leaves ~/.bashrc as it was, or whole when only
// its temp file couldn't be deleted, for the next run to finish, or it did
// all of its work: it never takes the failure for a change of the user's,
// and never writes part of a file.
func TestBashrcSwitchesAnyFailure(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	plainRC, ubuntu := v021Bashrc(t, "none")
	main := mainBashrc(t)
	slim := map[string]string{".bashrc": omb + rcLoader}
	newer := map[string]string{".bashrc": strings.TrimPrefix(main, rcFirst), ".bashrc.omb": omb, ".bashrc.system": ubuntu}
	const debian = "# Debian's own\n"
	for name, c := range map[string]struct{ skel, home, want map[string]string }{
		"omb":                  {slim, map[string]string{".bashrc": ombRC}, map[string]string{".bashrc": main + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
		"no omb":               {slim, map[string]string{".bashrc": plainRC}, map[string]string{".bashrc": main + rcLima, ".bashrc.system": ubuntu}},
		"before Lima's lines":  {slim, map[string]string{".bashrc": rcFirst + ubuntu + rcLoader}, map[string]string{".bashrc": main, ".bashrc.system": ubuntu}},
		"--from debian":        {map[string]string{".bashrc": debian}, map[string]string{".bashrc": rcFirst + debian + rcLima + rcLoader}, map[string]string{".bashrc": main, ".bashrc.system": debian + rcLima}},
		"none":                 {slim, nil, map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
		"Lima's lines alone":   {newer, map[string]string{".bashrc": rcLima}, map[string]string{".bashrc": main + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
		"base's, lacking omb":  {newer, map[string]string{".bashrc": main, ".bashrc.system": ubuntu}, map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
		"base's, lacking both": {newer, map[string]string{".bashrc": main}, map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			skel := folder(t, c.skel)
			// The commands a run that works runs, then a run for each of
			// them, which fails.
			_, ran, err := switchesFailing(t, folder(t, c.home), skel, 0)
			if err != nil || len(ran) < 5 {
				t.Fatalf("nothing failing: %v, after %q", err, ran)
			}
			for i, command := range ran {
				t.Run(strconv.Itoa(i+1), func(t *testing.T) {
					t.Parallel()
					home := folder(t, c.home)
					out, _, err := switchesFailing(t, home, skel, i+1)
					if err != nil {
						whole := strings.HasPrefix(command, "rm ") && c.home == nil
						if got := contents(t, home)[".bashrc"]; got != c.home[".bashrc"] && (!whole || got != c.want[".bashrc"]) {
							t.Errorf("%s failing: ~/.bashrc is %q", command, got)
						}
						if out, err = switchesRun(t, home, skel, ""); err != nil {
							t.Errorf("%s failing, then again: %v", command, err)
						}
					}
					if out != "" {
						t.Errorf("%s failing: it said %q", command, out)
					}
					wantContents(t, command+" failing", home, c.want)
				})
			}
		})
	}
}

// A home without a ~/.bashrc gets base's, with the user's ~/.bashrc.omb or
// ~/.bashrc.system as it is, so a user who renames their own ~/.bashrc to
// either, as the docs say, keeps it and gets the switches. What it lacks
// comes from the image. One with base's ~/.bashrc, and no oh-my-bash when
// it was made, gets oh-my-bash's settings once its base has them.
func TestBashrcSwitchesFills(t *testing.T) {
	t.Parallel()
	_, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	_, ubuntu := v021Bashrc(t, "none")
	main := mainBashrc(t)
	newer := map[string]string{".bashrc": strings.TrimPrefix(main, rcFirst), ".bashrc.omb": omb, ".bashrc.system": ubuntu}
	for name, c := range map[string]struct{ skel, home, want map[string]string }{
		"0.2.1's slim base": {
			map[string]string{".bashrc": omb + rcLoader},
			nil,
			map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"0.2.1's without omb": {
			map[string]string{".bashrc": ubuntu + rcLoader},
			nil,
			map[string]string{".bashrc": main, ".bashrc.system": ubuntu},
		},
		"today's slim base": {newer, nil, map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu}},
		"renamed to .bashrc.omb": {
			map[string]string{".bashrc": omb + rcLoader},
			map[string]string{".bashrc.omb": "mine\n"},
			map[string]string{".bashrc": main, ".bashrc.omb": "mine\n", ".bashrc.system": ubuntu},
		},
		"renamed to .bashrc.system": {
			newer,
			map[string]string{".bashrc.system": "mine\n"},
			map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": "mine\n"},
		},
		// What 0.2.1's setup and Lima's boot made of a missing one.
		"the setup's line alone": {
			map[string]string{".bashrc": omb + rcLoader},
			map[string]string{".bashrc": rcFirst},
			map[string]string{".bashrc": main, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"the setup's line and Lima's": {
			map[string]string{".bashrc": omb + rcLoader},
			map[string]string{".bashrc": rcFirst + rcLima},
			map[string]string{".bashrc": main + rcLima, ".bashrc.omb": omb, ".bashrc.system": ubuntu},
		},
		"--from debian": {map[string]string{".bashrc": "# Debian's\n"}, nil, map[string]string{".bashrc": main, ".bashrc.system": "# Debian's\n"}},
		"--from alpine": {nil, nil, map[string]string{".bashrc": main, ".bashrc.system": ""}},
		"base's, without omb, on a base with it": {
			newer,
			map[string]string{".bashrc": main + rcLima + "alias x=y\n", ".bashrc.system": "mine\n"},
			map[string]string{".bashrc": main + rcLima + "alias x=y\n", ".bashrc.omb": omb, ".bashrc.system": "mine\n"},
		},
	} {
		home := folder(t, c.home)
		if out, err := switchesRun(t, home, folder(t, c.skel), ""); err != nil || out != "" {
			t.Errorf("%s: %v, %q", name, err, out)
		}
		wantContents(t, name, home, c.want)
	}
}

// The command that the docs give a user who changed their ~/.bashrc
// (using/customizing.md), pasted whole, moves it, changes and all, to the
// file it belongs in, and the next launch gives the home the switches,
// also when the VM restarted meanwhile and Lima's boot made a ~/.bashrc of
// its own lines. With a file of that name there already, or none to move,
// as when it's pasted again, it changes nothing, and it works in a shell
// that won't overwrite files, as oh-my-bash's are. It keeps the file whole
// beside the moved one, and when it can't write, the moved one is whole.
func TestBashrcDocsCommand(t *testing.T) {
	t.Parallel()
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	plainRC, ubuntu := v021Bashrc(t, "none")
	b, err := os.ReadFile("../docs/content/docs/using/customizing.md")
	must(t, err)
	_, rest, ok := strings.Cut(string(b), "\n### A `~/.bashrc` you changed\n")
	_, rest, opened := strings.Cut(rest, "\n```sh\n")
	command, _, closed := strings.Cut(rest, "\n```\n")
	if !ok || !opened || !closed {
		t.Fatal("customizing.md has no command that moves ~/.bashrc")
	}
	skel := folder(t, map[string]string{".bashrc": omb + rcLoader})
	for to, c := range map[string]struct{ rc, settings, other, otherBody string }{
		".bashrc.omb":    {ombRC, omb, ".bashrc.system", ubuntu},
		".bashrc.system": {plainRC, ubuntu, ".bashrc.omb", omb},
	} {
		move := func(home string) {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -o noclobber\n"+command) //nolint:gosec // the docs' own command, on the test's files
			cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: %v: %s", to, err, out)
			}
		}
		for _, lima := range []string{"", rcLima} {
			// With a byte that isn't UTF-8, which a tool may take for a
			// binary file's.
			const mine = "alias x=y # caf\xe9\n"
			home := folder(t, map[string]string{".bashrc": c.rc + mine})
			move(home)
			moved := map[string]string{to: rcFirst + c.settings + rcLima + mine, to + ".bak": c.rc + mine}
			wantContents(t, to, home, moved)
			move(home)
			wantContents(t, to+", pasted again", home, moved)
			if lima != "" {
				must(t, os.WriteFile(filepath.Join(home, ".bashrc"), []byte(lima), 0o600))
			}
			if out, err := switchesRun(t, home, skel, ""); err != nil || out != "" {
				t.Errorf("%s: %v, %q", to, err, out)
			}
			moved[".bashrc"], moved[c.other] = mainBashrc(t)+lima, c.otherBody
			wantContents(t, to+", launched", home, moved)
		}
		for _, name := range []string{to, to + ".bak"} {
			taken := map[string]string{".bashrc": c.rc, name: "mine\n"}
			home := folder(t, taken)
			move(home)
			wantContents(t, name+" there already", home, taken)
		}
		home := folder(t, map[string]string{".bashrc": c.rc})
		must(t, os.Symlink("gone", filepath.Join(home, to)))
		move(home)
		wantContents(t, to+" there already, a link to nothing", home, map[string]string{".bashrc": c.rc, to: "-> gone"})
		home = folder(t, map[string]string{".bashrc": c.rc})
		cmd := exec.CommandContext(t.Context(), "bash", "-c", "sed() { return 4; }\n"+command) //nolint:gosec // the docs' own command, on the test's files
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		_ = cmd.Run()
		wantContents(t, to+", with no room to write", home, map[string]string{to: c.rc})
	}
}

// A converted home's shells follow the features on in the VM: oh-my-bash's
// settings while omb is on, and the system's own while it isn't, with the
// drop-ins of ~/.bashrc.d after either, each once.
func TestBashrcSwitchesShell(t *testing.T) {
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	home := folder(t, map[string]string{".bashrc": ombRC})
	if out, err := switchesRun(t, home, folder(t, map[string]string{".bashrc": omb + rcLoader}), ""); err != nil || out != "" {
		t.Fatal(err, out)
	}
	must(t, os.Mkdir(filepath.Join(home, ".bashrc.d"), 0o700))
	must(t, os.WriteFile(filepath.Join(home, ".bashrc.d", "a.sh"), []byte("DROP=${DROP-}x\n"), 0o600))
	features := filepath.Join(t.TempDir(), "features")
	b, err := os.ReadFile(filepath.Join(home, ".bashrc")) //nolint:gosec // the test's own file
	must(t, err)
	rc := strings.Replace(strings.ReplaceAll(string(b), "/etc/devvm/features", features), rcFirst, "", 1)
	must(t, os.WriteFile(filepath.Join(home, ".bashrc"), []byte(rc), 0o600))
	for on, want := range map[string]string{"cli-tools omb": "font  x", "cli-tools": " ls -alF x"} {
		must(t, os.WriteFile(features, []byte(on+"\n"), 0o600))
		// oh-my-bash itself isn't there, so its settings only say so.
		if got := bashrcRun(t, home, "-i", `echo "${OSH_THEME-} ${BASH_ALIASES[ll]-$(alias ll 2>/dev/null | sed "s/.*='\(.*\)'/\1/")} $DROP"`); got != strings.TrimSpace(want) {
			t.Errorf("%s on: %q, want %q", on, got, want)
		}
	}
}

// setupSteps are sync.sh's steps for ~/.bashrc.
func setupSteps(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(FS, "guest/sync.sh")
	must(t, err)
	_, rest, ok := strings.Cut(string(b), "\n. \"$s/bashrc.sh\"\n")
	block, _, closed := strings.Cut(rest, "\n# dropin_ours BASE")
	if !ok || !closed {
		t.Fatal("sync.sh doesn't source bashrc.sh")
	}
	return block
}

// The setup's steps for ~/.bashrc, together: a user's own file gets the
// setup's first line and keeps the rest and its mode, a link's place is
// taken by such a copy and its target stays, and what isn't a file stays.
// When nothing can be written, every file stays as it was, a home with no
// ~/.bashrc still has none, and the next launch does it all.
func TestBashrcSetupSteps(t *testing.T) {
	t.Parallel()
	steps := strings.Replace(setupSteps(t), `bashrc_switches "$s/bashrc"`, `bashrc_switches "$s/bashrc" "$2"`, 1)
	skel := folder(t, map[string]string{".bashrc": "# Debian's\n"})
	run := func(home, script string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail; s=$1\n. guest/bashrc.sh\n"+script+"\n"+steps+"\necho on", "bash", t.TempDir(), skel) //nolint:gosec // sync.sh's own steps, on the test's files
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		if out, err := cmd.Output(); err != nil || string(out) != "on\n" {
			t.Errorf("the steps: %v, %q", err, out)
		}
	}
	mine := strings.Repeat("alias x=y\n", 1000)
	ombRC, omb := v021Bashrc(t, "cli-tools,fzf,omb")
	for name, c := range map[string]struct{ home, want map[string]string }{
		"devvm 0.2.1's":         {map[string]string{".bashrc": ombRC}, map[string]string{".bashrc": mainBashrc(t) + rcLima, ".bashrc.omb": omb, ".bashrc.system": "# Debian's\n"}},
		"the user's own":        {map[string]string{".bashrc": mine}, map[string]string{".bashrc": rcFirst + mine}},
		"one with the line":     {map[string]string{".bashrc": rcFirst + mine}, map[string]string{".bashrc": rcFirst + mine}},
		"one without a newline": {map[string]string{".bashrc": "alias x=y"}, map[string]string{".bashrc": rcFirst + "alias x=y"}},
		"none":                  {nil, map[string]string{".bashrc": mainBashrc(t), ".bashrc.system": "# Debian's\n"}},
		"an empty one":          {map[string]string{".bashrc": ""}, map[string]string{".bashrc": rcFirst + rcEmpty}},
	} {
		home := folder(t, c.home)
		failing := []string{"sync() { return 1; }", "cat() { return 1; }", "mv() { return 1; }; link() { return 1; }"}
		if c.home != nil { // what can't be looked at isn't written over
			failing = append(failing, "ls() { return 1; }")
		}
		for _, full := range failing {
			run(home, full)
			wantContents(t, name+", with "+full, home, maps.Clone(c.home))
		}
		for range 2 {
			run(home, "")
			wantContents(t, name, home, c.want)
		}
		if fi, err := os.Stat(filepath.Join(home, ".bashrc")); err != nil || c.home != nil && fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: its mode changed, or %v", name, err)
		}
	}
	// One its owner can't write gets the line and keeps its mode.
	for _, mode := range []os.FileMode{0o444, 0o464} {
		home := folder(t, map[string]string{".bashrc": mine})
		must(t, os.Chmod(filepath.Join(home, ".bashrc"), mode))
		run(home, "")
		wantContents(t, mode.String(), home, map[string]string{".bashrc": rcFirst + mine})
		fi, err := os.Stat(filepath.Join(home, ".bashrc"))
		must(t, err)
		if os.Geteuid() != 0 && fi.Mode().Perm() != mode {
			t.Errorf("%v became %v", mode, fi.Mode())
		}
	}
	// So does another user's, such as root's /etc/hosts, which every system
	// has, though this user can't write it.
	const roots = "/etc/hosts"
	home := t.TempDir()
	must(t, os.Symlink(roots, filepath.Join(home, ".bashrc")))
	run(home, "")
	body, err := os.ReadFile(roots)
	must(t, err)
	if len(body) == 0 { // as a container's may be
		body = []byte(rcEmpty)
	}
	wantContents(t, "another user's", home, map[string]string{".bashrc": rcFirst + string(body)})
	was, err := os.Stat(roots)
	must(t, err)
	now, err := os.Stat(filepath.Join(home, ".bashrc"))
	must(t, err)
	if now.Mode() != was.Mode() {
		t.Errorf("another user's %v became %v", was.Mode(), now.Mode())
	}
	// Another launch's setup puts the line there after this one looked for
	// it: it's there once.
	home = folder(t, map[string]string{".bashrc": mine})
	run(home, `cat() {
  if [[ ${1:-} == "$HOME"/.bashrc && ! -e ~/both ]]; then : > ~/both; (unset -f cat; bashrc_first "$s/other"); fi
  command cat "$@"
}`)
	wantContents(t, "two at once", home, map[string]string{".bashrc": rcFirst + mine, "both": ""})
	// Lima's lines alone, when base's can't be written but the setup's line
	// can, which takes less room: the next launch still finishes.
	home = folder(t, map[string]string{".bashrc": rcLima})
	run(home, "bashrc_system() { return 1; }")
	run(home, "")
	wantContents(t, "Lima's lines alone, with no room once", home, map[string]string{".bashrc": mainBashrc(t) + rcLima, ".bashrc.system": "# Debian's\n"})
	for kind, odd := range map[string]func(path string) error{
		"a link":            func(path string) error { return os.Symlink("mine", path) },
		"a link to nothing": func(path string) error { return os.Symlink("gone", path) },
		"a folder":          func(path string) error { return os.Mkdir(path, 0o700) },
	} {
		home := folder(t, map[string]string{"mine": mine})
		must(t, odd(filepath.Join(home, ".bashrc")))
		want := contents(t, home)
		if kind == "a link" {
			want[".bashrc"] = rcFirst + mine
		}
		run(home, "")
		wantContents(t, kind, home, want)
	}
}

// A home's ~/.bashrc that nothing can be written beside fails the step,
// and the setup goes on: sync.sh runs it so that it can't end the launch.
func TestBashrcSwitchesNeverEndsSetup(t *testing.T) {
	block := setupSteps(t)
	for body, want := range map[string]string{"return 1": "bashrc=devvm\n", "echo own": "bashrc=own\n", ":": "bashrc=devvm\n"} {
		s := t.TempDir()
		cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail; s=$1\nbashrc_switches() { "+body+"; }\nbashrc_first() { mkdir \"$1\"; return 1; }\n"+block+"\necho on", "bash", s) //nolint:gosec // sync.sh's own step
		out, err := cmd.Output()
		if err != nil || string(out) != "on\n" {
			t.Errorf("%s: %v, %q", body, err, out)
		}
		if said, err := os.ReadFile(filepath.Join(s, "said")); err != nil && !errors.Is(err, fs.ErrNotExist) || string(said) != want { //nolint:gosec // the test's own file
			t.Errorf("%s: said %q, %v, want %q", body, said, err, want)
		}
		if _, err := os.Stat(filepath.Join(s, "bashrc")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: its work files stay: %v", body, err)
		}
	}
	// With no room for what it says to the host, as a folder there stands
	// in for, it goes on.
	s := t.TempDir()
	must(t, os.Mkdir(filepath.Join(s, "said"), 0o700))
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail; s=$1\nbashrc_switches() { mkdir \"$1\"; }\nbashrc_first() { :; }\n"+block+"\necho on", "bash", s) //nolint:gosec // sync.sh's own step
	if out, err := cmd.Output(); err != nil || string(out) != "on\n" {
		t.Errorf("no room to say it: %v, %q", err, out)
	}
}
