package assets

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The harness's paths of what a pinned build reads and writes in its build
// VM, under the folder that stands for it (DEVVM_SLIM_TEST's vm/).
const (
	vmPkgs   = "vm/var/cache/devvm/packages"
	vmSrcs   = "vm/etc/apt/sources.list.d"
	keptSnap = "http://127.0.0.1:9/ubuntu/20261116T000000Z"
)

// pinSource puts the pin's source in the harness's build VM, as build.sh
// sources writes it, its list in the harness's own packages folder.
func pinSource(t *testing.T, h *slimHarness) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(h.dir, vmSrcs), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, vmSrcs, "devvm-pin.sources"),
		[]byte("Types: deb\nURIs: mirror+file:"+filepath.Join(h.dir, vmPkgs, "pin.mirrors")+"\nSuites: resolute\n"), 0o600))
}

// pinFound puts what build.sh sources found of the pin in the harness: the
// snapshot service's address, the places the list left out, a line each,
// and the list.
func pinFound(t *testing.T, h *slimHarness, snapshot string, left []string, list string) {
	t.Helper()
	dir := filepath.Join(h.dir, vmPkgs)
	must(t, os.MkdirAll(filepath.Join(dir, "pin"), 0o750))
	must(t, os.WriteFile(filepath.Join(dir, "pin/snapshot"), []byte(snapshot+"\n"), 0o600))
	lines := strings.Join(left, "\n")
	if lines != "" {
		lines += "\n"
	}
	must(t, os.WriteFile(filepath.Join(dir, "pin/left-out"), []byte(lines), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "pin.mirrors"), []byte(list), 0o600))
}

// curlFake answers devvm-fetch's question of each place in a mirror list,
// by the start of the address it's asked for, as the file $T/answers says,
// a line each: an address's start, then the status it answers with, or
// "refused", for a connection that fails, as curl's exit 7 with 000; any
// other address fails as one that can't be resolved. Each address asked
// goes in $T/asked.
const curlFake = `url=
while [ $# -gt 0 ]; do [ "$1" = --url ] && url=$2; shift; done
printf '%s\n' "$url" >> "$T/asked"
while read -r at code; do
  case $url in "$at"*)
    [ "$code" = refused ] && { printf 000; exit 7; }
    printf %s "$code"; exit 0 ;;
  esac
done < "$T/answers"
printf 000; exit 6`

// fetchHarness is a harness whose curl is curlFake, with answers, and
// whose devvm-fetch runs with sh's and the tools it needs.
func fetchHarness(t *testing.T, answers string) *slimHarness {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "sh", "tr", "sed", "cat", "mkdir", "awk", "rm", "tee")
	h.fake(t, "curl", curlFake)
	must(t, os.WriteFile(filepath.Join(h.dir, "answers"), []byte(answers), 0o600))
	return h
}

// devvm-fetch --mirror-list writes the pin's list: the pin's own files
// first, for every list, then each place packages come from, in order:
// ubuntu-mirror, your [mirrors] for Ubuntu's archive hosts, Ubuntu's
// archive pool for the build's architecture, the snapshot service's
// [mirrors] entry, then the snapshot service; each asked once, and left out
// when it doesn't answer, naming it. A place that answers with an error
// stays, as apt then says why it won't give a file. With
// DEVVM_UBUNTU_HOSTS=no, it neither lists nor asks any of Ubuntu's hosts;
// without the variable, or with another value, it fails rather than guess.
func TestDevvmFetchMirrorList(t *testing.T) {
	const snap = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	answers := "http://ubuntu-mirror.example/ 200\nhttps://archive-mirror.example/ 404\nhttp://archive.ubuntu.com/ 200\n" +
		"http://security.ubuntu.com/ refused\nhttps://snapshot-mirror.example/ 503\nhttps://snapshot.ubuntu.com/ 200\nhttp://ports.ubuntu.com/ 200\n"
	mirrors := "DEVVM_MIRRORS=archive.ubuntu.com=https://archive-mirror.example/a\nsnapshot.ubuntu.com=https://snapshot-mirror.example/s/"
	for name, c := range map[string]struct {
		env        []string
		arch, snap string
		list       []string // each place of type:deb, in order
		left       []string
		fails      string
	}{
		"every place": {
			env: []string{"DEVVM_UBUNTU_HOSTS=yes", "DEVVM_UBUNTU_MIRROR=http://ubuntu-mirror.example/ubuntu", mirrors}, arch: "amd64", snap: snap,
			list: []string{
				"http://ubuntu-mirror.example/ubuntu/", "https://archive-mirror.example/a/ubuntu/", "http://archive.ubuntu.com/ubuntu/",
				"https://snapshot-mirror.example/s/ubuntu/20261128T000000Z/", snap + "/",
			},
			left: []string{"http://security.ubuntu.com/ubuntu/"},
		},
		"no mirror": {env: []string{"DEVVM_UBUNTU_HOSTS=yes"}, arch: "arm64", snap: snap, list: []string{"http://ports.ubuntu.com/ubuntu-ports/", snap + "/"}},
		"a pin of ubuntu-mirror's lists": {
			env: []string{"DEVVM_UBUNTU_HOSTS=yes", "DEVVM_UBUNTU_MIRROR=http://ubuntu-mirror.example/ubuntu"}, arch: "arm64",
			list: []string{"http://ubuntu-mirror.example/ubuntu/", "http://ports.ubuntu.com/ubuntu-ports/"},
		},
		"none of Ubuntu's hosts": {
			env: []string{"DEVVM_UBUNTU_HOSTS=no", "DEVVM_UBUNTU_MIRROR=http://ubuntu-mirror.example/ubuntu", mirrors}, arch: "amd64", snap: snap,
			list: []string{"http://ubuntu-mirror.example/ubuntu/", "https://archive-mirror.example/a/ubuntu/", "https://snapshot-mirror.example/s/ubuntu/20261128T000000Z/"},
		},
		"none of Ubuntu's hosts and no mirror": {env: []string{"DEVVM_UBUNTU_HOSTS=no"}, arch: "amd64", snap: snap},
		"no word on Ubuntu's hosts":            {arch: "amd64", snap: snap, fails: "DEVVM_UBUNTU_HOSTS is neither yes nor no"},
		"another word on Ubuntu's hosts":       {env: []string{"DEVVM_UBUNTU_HOSTS=maybe"}, arch: "amd64", snap: snap, fails: "DEVVM_UBUNTU_HOSTS is neither yes nor no"},
		"an architecture without a pool":       {env: []string{"DEVVM_UBUNTU_HOSTS=yes"}, arch: "riscv64", snap: snap, fails: "no pool devvm knows for riscv64"},
	} {
		t.Run(name, func(t *testing.T) {
			h := fetchHarness(t, answers)
			h.env = c.env
			list, left := filepath.Join(h.dir, "list"), filepath.Join(h.dir, "left")
			args := []string{"-c", fetchText(t), "devvm-fetch", "--mirror-list", list, left, c.arch, "/x/snapshot/"}
			if c.snap != "" {
				args = append(args, c.snap)
			}
			out, code := h.runCmd(t, "sh", args...)
			if c.fails != "" {
				if code == 0 || !strings.Contains(out, c.fails) {
					t.Errorf("exit %d: %s", code, out)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			want := "file:/x/snapshot/\tpriority:1\ttype:index\n"
			for i, e := range c.list {
				want += e + "\tpriority:" + string(rune('2'+i)) + "\ttype:deb\n"
			}
			if got := readFile(t, list); got != want {
				t.Errorf("the list:\n%s\nwant:\n%s", got, want)
			}
			if got := strings.Fields(readFile(t, left)); !slices.Equal(got, c.left) && len(got)+len(c.left) > 0 {
				t.Errorf("left out %q, want %q", got, c.left)
			}
			for _, l := range c.left {
				if !strings.Contains(out, "left out of the build's package sources, as it didn't answer: "+l) {
					t.Errorf("%s isn't named: %s", l, out)
				}
			}
			asked := readFile(t, filepath.Join(h.dir, "asked"))
			for _, line := range strings.Fields(asked) {
				if !strings.HasSuffix(line, "/dists/resolute/InRelease") {
					t.Errorf("asked for %s", line)
				}
				if slices.Contains(c.env, "DEVVM_UBUNTU_HOSTS=no") && strings.Contains(line, "ubuntu.com") {
					t.Errorf("asked one of Ubuntu's hosts: %s", line)
				}
			}
			if n := len(strings.Fields(asked)); n != len(c.list)+len(c.left) {
				t.Errorf("asked %d times, for %d places:\n%s", n, len(c.list)+len(c.left), asked)
			}
		})
	}
}

// runCmd runs name, from the harness's PATH, with args and the harness's
// environment, and returns its combined output and exit code.
func (h *slimHarness) runCmd(t *testing.T, name string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(h.bin, name), args...) //nolint:gosec // G204: a command the harness lent, with the test's arguments
	cmd.Env = append([]string{"PATH=" + h.bin, "HOME=" + h.dir}, h.env...)
	out, err := cmd.CombinedOutput()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(out), e.ExitCode()
	}
	must(t, err)
	return string(out), 0
}

// readFile is a file's text, "" when there's none.
func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name) //nolint:gosec // G304: the test's own folder
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// sourcesHarness is a build VM ready for build.sh sources: apt.sh begin's
// work done, in/pinned naming source, the snapshot's three InRelease files
// sent but each of missing, cache when the share of devvm's cache is
// there, and a curl that answers each place of answers.
func sourcesHarness(t *testing.T, source string, cache bool, answers string, missing ...string) *slimHarness {
	t.Helper()
	h := fetchHarness(t, answers)
	h.fake(t, "dpkg", "echo arm64")
	h.fake(t, "apt-get", "")
	h.env = []string{"DEVVM_UBUNTU_HOSTS=yes"}
	must(t, os.MkdirAll(filepath.Join(h.dir, vmSrcs), 0o750))
	must(t, os.MkdirAll(filepath.Join(h.dir, vmPkgs, "in"), 0o750))
	if source != "" {
		must(t, os.WriteFile(filepath.Join(h.dir, vmPkgs, "in/pinned"), []byte(source+"\n"), 0o600))
	}
	for _, s := range []string{"resolute", "resolute-updates", "resolute-security"} {
		if slices.Contains(missing, s) {
			continue
		}
		p := filepath.Join(h.dir, vmPkgs, "snapshot/dists", s, "InRelease")
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(s+"\n"), 0o600))
	}
	if cache {
		must(t, os.WriteFile(filepath.Join(h.dir, vmSrcs, "00devvm-cache.list"), []byte("deb [trusted=yes] copy:/mnt/devvm-packages ./\n"), 0o600))
	}
	return h
}

// build.sh sources writes the pin's one source, its list from
// devvm-fetch, what it found of the pin for unfetched, and reads the pin's
// lists with one update, from devvm's files alone. What apt would read
// besides the pin's and the share of devvm's cache fails it before the
// update, as does a pin devvm didn't give, an InRelease it didn't send, or
// no snapshot's address for a snapshot's pin. A replay writes nothing.
func TestSlimSourcesPinned(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	answers := "http://ports.ubuntu.com/ 200\nhttps://snapshot.ubuntu.com/ refused\n"
	for name, c := range map[string]struct {
		source string
		cache  bool
		other  string // another source apt would read
		url    string
		miss   []string
		replay bool
		says   string // "" for none, and a pass
		list   []string
		left   []string
	}{
		"a snapshot's pin":          {source: "snapshot", url: url, list: []string{"http://ports.ubuntu.com/ubuntu-ports/"}, left: []string{url + "/"}},
		"with devvm's cache":        {source: "snapshot", cache: true, url: url, list: []string{"http://ports.ubuntu.com/ubuntu-ports/"}, left: []string{url + "/"}},
		"a pin of the mirror's":     {source: "mirror", list: []string{"http://ports.ubuntu.com/ubuntu-ports/"}},
		"another source":            {source: "snapshot", url: url, other: "ubuntu.sources", says: "apt reads more sources than the pin's and devvm's cache, or in another order: devvm-pin.sources ubuntu.sources"},
		"one before the cache's":    {source: "snapshot", cache: true, url: url, other: "000.list", says: "or in another order: 000.list 00devvm-cache.list devvm-pin.sources"},
		"a backup apt doesn't read": {source: "snapshot", url: url, other: "ubuntu.sources.save", list: []string{"http://ports.ubuntu.com/ubuntu-ports/"}, left: []string{url + "/"}},
		"no pin":                    {url: url, says: "no pin it knows: none"},
		"no address":                {source: "snapshot", says: "not a snapshot's address"},
		"-security missing":         {source: "snapshot", url: url, miss: []string{"resolute-security"}, says: "no InRelease of the pin's resolute-security"},
		"a replay":                  {source: "snapshot", url: url, replay: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := sourcesHarness(t, c.source, c.cache, answers, c.miss...)
			if c.other != "" {
				must(t, os.WriteFile(filepath.Join(h.dir, vmSrcs, c.other), nil, 0o600))
			}
			if c.replay {
				must(t, os.WriteFile(filepath.Join(h.dir, vmPkgs, "in/Packages"), nil, 0o600))
			}
			args := []string{"sources"}
			if c.url != "" {
				args = append(args, c.url)
			}
			out, code := h.exit(t, slimBash(t), "build.sh", args...)
			updated := hasCall(h.calls(t), "apt-get update --error-on=any")
			if c.says != "" {
				if code == 0 || !strings.Contains(out, c.says) || updated {
					t.Errorf("exit %d, updated %v: %s", code, updated, out)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			src := readFile(t, filepath.Join(h.dir, vmSrcs, "devvm-pin.sources"))
			if c.replay {
				if src != "" || updated {
					t.Errorf("a replay wrote %q, updated %v", src, updated)
				}
				return
			}
			list := filepath.Join(h.dir, vmPkgs, "pin.mirrors")
			for _, want := range []string{
				"URIs: mirror+file:" + list + "\n", "Suites: resolute resolute-updates resolute-security\n",
				"Components: main restricted universe multiverse\n", "Signed-By: " + filepath.Join(h.dir, "files/ubuntu-archive.gpg") + "\n",
			} {
				if !strings.Contains(src, want) {
					t.Errorf("the pin's source has no %q:\n%s", want, src)
				}
			}
			want := "file:" + filepath.Join(h.dir, vmPkgs, "snapshot") + "/\tpriority:1\ttype:index\n"
			for i, e := range c.list {
				want += e + "\tpriority:" + string(rune('2'+i)) + "\ttype:deb\n"
			}
			if got := readFile(t, list); got != want {
				t.Errorf("the list:\n%s\nwant:\n%s", got, want)
			}
			if got := readFile(t, filepath.Join(h.dir, vmPkgs, "pin/snapshot")); got != c.url+"\n" {
				t.Errorf("the snapshot's address: %q", got)
			}
			if got := strings.Fields(readFile(t, filepath.Join(h.dir, vmPkgs, "pin/left-out"))); !slices.Equal(got, c.left) && len(got)+len(c.left) > 0 {
				t.Errorf("left out %q, want %q", got, c.left)
			}
			if !updated {
				t.Errorf("no update: %q", h.calls(t))
			}
			if c.source == "mirror" && strings.Contains(readFile(t, filepath.Join(h.dir, "asked")), "snapshot") {
				t.Error("a pin of the mirror's asked the snapshot service")
			}
		})
	}
}

// fetchLog runs build.sh bundle with apt-get printing log and exiting with
// exit, as apt-get download does, through the pin's list, list, that left
// out left, the snapshot service at snap: the exit and what it printed.
func fetchLog(t *testing.T, log, exit, snap, list string, left ...string) (string, int) {
	t.Helper()
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "chmod", "sed", "tee", "awk", "cat", "tr", "head")
	h.fake(t, "id", "exit 1")
	must(t, os.WriteFile(filepath.Join(h.dir, "log"), []byte(log), 0o600))
	h.fake(t, "apt-get", `cat "$T/log"; exit `+exit)
	h.fake(t, "dpkg-deb", "exit 1")
	pinSource(t, h)
	pinFound(t, h, snap, left, list)
	return h.exit(t, slimBash(t), "build.sh", "bundle", "20261116T000000Z")
}

// keptLog is one of the logs that proto-pin-source kept of apt and
// mmdebstrap failing through the pin's list, its snapshot service refused.
func keptLog(t *testing.T, name string) string {
	t.Helper()
	return readFile(t, filepath.Join("testdata/pinsource", name))
}

// unfetched reads the kept logs of apt's downloads and mmdebstrap's,
// through the pin's list with the snapshot service a closed port, on each
// host: every item ends at the refused snapshot service, so each is 76.
func TestSlimUnfetchedKept(t *testing.T) {
	for _, host := range []string{"mini", "fedora", "ubuntu"} {
		list := keptLog(t, host+"-pin.mirrors")
		for _, f := range []string{"dl-perl-base.log", "dl-tar.log", "dl-rust-coreutils.log", "mm-1.log"} {
			out, code := fetchLog(t, keptLog(t, host+"-"+f), "100", keptSnap, list)
			if code != 76 || !strings.Contains(out, "Ubuntu's snapshot service didn't give the kernel's packages") {
				t.Errorf("%s %s: exit %d: %s", host, f, code, lastOf(out))
			}
		}
	}
}

// lastOf is the last few lines of out.
func lastOf(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.Join(lines[max(0, len(lines)-6):], "\n")
}

// unfetched's rules, each read over an item's lines: which place it ended
// at, by its last Ign:<n> line or its Err:<n> line's, and each reason after
// it.
func TestSlimUnfetchedRules(t *testing.T) {
	const pkg = " resolute-updates/main amd64 perl-base amd64 5.40.1-7ubuntu0.4\n"
	const pool, pool2 = "http://archive.ubuntu.com/ubuntu", "http://security.ubuntu.com/ubuntu"
	const mirror, snap = "https://mirror.example/ubuntu", "https://snapshot.ubuntu.com/ubuntu/20261116T000000Z"
	const list = "mirror+file:/var/cache/devvm/packages/pin.mirrors"
	const end = "E: Failed to fetch " + list + "/pool/main/p/perl/perl-base_5.40.1-7ubuntu0.4_amd64.deb  x\n"
	entries := func(places ...string) string {
		out := "file:/x/\tpriority:1\ttype:index\n"
		for i, p := range places {
			out += p + "/\tpriority:" + string(rune('2'+i)) + "\ttype:deb\n"
		}
		return out
	}
	ign := func(places ...string) string {
		out := ""
		for _, p := range places {
			out += "Ign:2 " + p + pkg
		}
		return out
	}
	notFound := "  404  Not Found [IP: 1.2.3.4 80]\n"
	refused := "  Could not connect to 127.0.0.1:9 (127.0.0.1). - connect (111: Connection refused)\n"
	for name, c := range map[string]struct {
		log, snap, list string
		left            []string
		code            int
	}{
		"the snapshot tried last and refused": {
			log: ign(pool, pool2, snap) + "Err:2 " + list + pkg + notFound + notFound + refused + end, snap: snap, list: entries(pool, pool2, snap), code: 76,
		},
		// The second run's other form: the Err:<n> line names a place, the
		// first, though the snapshot service was tried after it.
		"an Err line naming a place, after the snapshot": {
			log:  ign("http://ports.ubuntu.com/ubuntu-ports", snap) + "Err:2 http://ports.ubuntu.com/ubuntu-ports" + pkg + notFound + "  Unable to connect to 127.0.0.1:9:\n" + end,
			snap: snap, list: entries("http://ports.ubuntu.com/ubuntu-ports", snap), code: 76,
		},
		"the snapshot left out, the pool's 404": {
			log: ign(pool, pool2) + "Err:2 " + list + pkg + notFound + notFound + end, snap: snap, list: entries(pool, pool2), left: []string{snap + "/"}, code: 76,
		},
		"every place left out": {log: "Err:2 " + list + pkg + "  No mirror\n" + end, snap: snap, list: entries(), left: []string{pool + "/", pool2 + "/", snap + "/"}, code: 75},
		"a mirror's 404 under a pin of the mirror's": {
			log: ign(mirror) + "Err:2 " + list + pkg + notFound + end, list: entries(mirror), code: 80,
		},
		"a mirror's 410":    {log: ign(mirror) + "Err:2 " + list + pkg + "  410  Gone [IP: 1.2.3.4 443]\n" + end, list: entries(mirror), code: 80},
		"a mirror's 503":    {log: ign(mirror) + "Err:2 " + list + pkg + "  503  Service Unavailable [IP: 1.2.3.4 443]\n" + end, list: entries(mirror), code: 75},
		"a mirror refusing": {log: ign(mirror) + "Err:2 " + list + pkg + refused + end, list: entries(mirror), code: 75},
		"an earlier mirror's 404, the last refused": {
			log: ign(mirror, "https://mirror2.example/ubuntu") + "Err:2 " + list + pkg + notFound + refused + end, list: entries(mirror, "https://mirror2.example/ubuntu"), code: 80,
		},
		// apt names a place by the server it reached, after a redirect: it's
		// any other place, and its 404 is read as the place's.
		"a 404 after a redirect": {
			log: "Ign:2 https://archive.ubuntu.com/ubuntu" + pkg + "Err:2 " + list + pkg + "  404  Not Found [IP: 1.2.3.4 443]\n" + end, list: entries("http://ports.ubuntu.com/ubuntu-ports"), code: 80,
		},
		"the snapshot's mirror tried last and refused": {
			log: ign(mirror, "https://snapmirror.example/s") + "Err:2 " + list + pkg + refused + refused + end, snap: "https://snapmirror.example/s", list: entries(mirror, "https://snapmirror.example/s"), code: 76,
		},
		"the mirror method's own failure": {log: "Err:2 " + list + pkg + "  Failed to read mirrorlist\n" + end, snap: snap, list: entries(pool, snap), code: 1},
		"no summary":                      {log: ign(pool) + "Err:2 " + list + pkg + notFound, snap: snap, list: entries(pool, snap), code: 1},
	} {
		t.Run(name, func(t *testing.T) {
			if _, code := fetchLog(t, c.log, "100", c.snap, c.list, c.left...); code != c.code {
				out, _ := fetchLog(t, c.log, "100", c.snap, c.list, c.left...)
				t.Errorf("exit %d, want %d: %s", code, c.code, lastOf(out))
			}
		})
	}
}

// A replay's failed fetch, from its folder of recorded packages, is the
// script's failure, as no server failed it.
func TestSlimUnfetchedReplay(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "chmod", "sed", "tee", "awk", "cat", "tr", "head")
	h.fake(t, "id", "exit 1")
	h.fake(t, "apt-get", `printf 'Err:1 file:/var/cache/devvm/packages/in ./ linux-image-generic 1\n  File not found\nE: Failed to fetch file:/var/cache/devvm/packages/in/x.deb  File not found\n'; exit 100`)
	must(t, os.MkdirAll(filepath.Join(h.dir, vmPkgs, "in"), 0o750))
	must(t, os.WriteFile(filepath.Join(h.dir, vmPkgs, "in/Packages"), nil, 0o600))
	if out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261116T000000Z"); code != 1 || !strings.Contains(out, "apt didn't download the kernel's packages") {
		t.Errorf("exit %d: %s", code, lastOf(out))
	}
}

// Each package a download took from anywhere but devvm's cache is named
// with the place it came from, without a login; one from the cache isn't.
func TestSlimCameFrom(t *testing.T) {
	log := "Get:1 file:/var/cache/devvm/packages/pin.mirrors Mirrorlist [236 B]\n" +
		"Get:2 copy:/mnt/devvm-packages ./ perl-base 5.40.1-7ubuntu0.4 [1851 kB]\n" +
		"Get:3 http://archive.ubuntu.com/ubuntu resolute-updates/main amd64 perl amd64 5.40.1-7ubuntu0.4 [263 kB]\n" +
		"Get:4 https://me:secret@mirror.example/ubuntu resolute/main amd64 tar amd64 1.35 [100 kB]\n"
	out, code := fetchLog(t, log, "0", keptSnap, "")
	if code == 75 || code == 76 || code == 80 {
		t.Fatalf("exit %d: %s", code, out)
	}
	// What build.sh says, apart from apt's own lines, which tee passes on.
	var said []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "devvm: ") && strings.Contains(line, " came from ") {
			said = append(said, strings.TrimSuffix(line, "\n"))
		}
	}
	if want := []string{"devvm: perl 5.40.1-7ubuntu0.4 came from http://archive.ubuntu.com/ubuntu", "devvm: tar 1.35 came from https://mirror.example/ubuntu"}; !slices.Equal(said, want) {
		t.Errorf("said %q, want %q", said, want)
	}
}

// build.sh lists leaves apt only the pin's lists, by the names apt gives
// its mirror+file: source, and its lock and partial folder, which apt.sh
// end then gives back: not the share's list, which no InRelease signs. A
// replay's lists are left as they are.
func TestSlimListsPinned(t *testing.T) {
	for _, replay := range []bool{false, true} {
		h := newSlimHarness(t)
		h.lend(t, "rm", "sed")
		pinSource(t, h)
		prefix := strings.ReplaceAll(strings.TrimPrefix(filepath.Join(h.dir, vmPkgs, "pin.mirrors"), "/"), "/", "_")
		keep := []string{"_" + prefix + "_dists_resolute_InRelease", "_" + prefix + "_dists_resolute-updates_main_binary-arm64_Packages", "lock", "partial"}
		gone := []string{"_mnt_devvm-packages_._Packages", "ports.ubuntu.com_ubuntu-ports_dists_resolute_InRelease"}
		lists := filepath.Join(h.dir, "vm/var/lib/apt/lists")
		must(t, os.MkdirAll(lists, 0o750))
		for _, n := range slices.Concat(keep, gone) {
			must(t, os.WriteFile(filepath.Join(lists, n), nil, 0o600))
		}
		if replay {
			must(t, os.MkdirAll(filepath.Join(h.dir, vmPkgs, "in"), 0o750))
			must(t, os.WriteFile(filepath.Join(h.dir, vmPkgs, "in/Packages"), nil, 0o600))
		}
		if out, code := h.exit(t, slimBash(t), "build.sh", "lists"); code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		for _, n := range keep {
			if !fileExists(filepath.Join(lists, n)) {
				t.Errorf("replay %v: %s gone", replay, n)
			}
		}
		for _, n := range gone {
			if fileExists(filepath.Join(lists, n)) != replay {
				t.Errorf("replay %v: %s", replay, n)
			}
		}
	}
	// Without the pin's source, there's nothing to keep, and it fails
	// rather than delete every list.
	h := newSlimHarness(t)
	h.lend(t, "rm", "sed")
	lists := filepath.Join(h.dir, "vm/var/lib/apt/lists")
	must(t, os.MkdirAll(lists, 0o750))
	must(t, os.WriteFile(filepath.Join(lists, "x_InRelease"), nil, 0o600))
	if out, code := h.exit(t, slimBash(t), "build.sh", "lists"); code == 0 || !fileExists(filepath.Join(lists, "x_InRelease")) {
		t.Errorf("no pin's source: exit %d: %s", code, out)
	}
}

// apt.sh begin, for a pinned recording (in/pinned), keeps every download
// for record, puts the image's sources aside and writes no source of
// Ubuntu's, only the share of devvm's cache when it holds a Packages, and
// runs no update: slim/build.sh sources writes the pin's one source.
func TestAptBeginPinned(t *testing.T) {
	for _, cache := range []bool{false, true} {
		h := aptHarness(t, "")
		h.put(t, "etc/apt/apt.conf.d/70debconf", "")
		h.put(t, "var/cache/devvm/packages/in/pinned", "snapshot\n")
		h.put(t, "etc/apt/sources.list.d/ubuntu.sources", "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\n")
		h.put(t, "etc/apt/sources.list", "# none\n")
		if cache {
			h.put(t, "mnt/devvm-packages/Packages", "Package: perl-base\n")
		}
		if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", "begin"); code != 0 {
			t.Fatalf("cache %v: exit %d: %s", cache, code, out)
		}
		if hasCall(h.calls(t), "apt-get update") {
			t.Errorf("cache %v: an update: %q", cache, h.calls(t))
		}
		entries, err := os.ReadDir(filepath.Join(h.root, "etc/apt/sources.list.d"))
		must(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		want := []string(nil)
		if cache {
			want = []string{"00devvm-cache.list"}
		}
		if !slices.Equal(names, want) {
			t.Errorf("cache %v: the sources %q", cache, names)
		}
		if cache {
			wantFile(t, h, "etc/apt/sources.list.d/00devvm-cache.list", "deb [trusted=yes] copy:"+h.root+"/mnt/devvm-packages ./\n")
		}
		wantFile(t, h, "etc/apt/devvm-sources/sources.list.d/ubuntu.sources", "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\n")
		for _, want := range []string{`APT::Keep-Downloaded-Packages "true";`, `Always-Include-Phased-Updates "true";`} {
			if !strings.Contains(h.read(t, "etc/apt/apt.conf.d/50devvm-keep"), want) {
				t.Errorf("cache %v: no %s", cache, want)
			}
		}
		if !strings.Contains(h.read(t, "etc/apt/apt.conf.d/50devvm-build"), `Acquire::Retries "3";`) {
			t.Errorf("cache %v: the build's settings: %s", cache, h.read(t, "etc/apt/apt.conf.d/50devvm-build"))
		}
	}
}

// apt.sh end records a pinned recording's downloads with the lists apt
// used, but never the share's list of devvm's cache, which no InRelease
// signs, so the host would refuse the recording; and puts the image's
// sources back whole, the share's gone.
func TestAptRecordsPinnedWithoutTheShare(t *testing.T) {
	h := aptHarness(t, "git arm64 1 installed\n")
	h.lend(t, "cp", "cut")
	h.put(t, "var/cache/devvm/packages/in/pinned", "snapshot\n")
	h.put(t, "var/lib/apt/lists/_var_cache_devvm_packages_pin.mirrors_dists_resolute_InRelease", "in\n")
	h.put(t, "var/lib/apt/lists/_var_cache_devvm_packages_pin.mirrors_dists_resolute_main_binary-arm64_Packages", "list\n")
	h.put(t, "var/lib/apt/lists/_mnt_devvm-packages_._Packages", "share\n")
	h.put(t, "etc/apt/sources.list.d/00devvm-cache.list", "deb copy:/mnt/devvm-packages ./\n")
	h.put(t, "etc/apt/devvm-sources/sources.list.d/ubuntu.sources", "Types: deb\n")
	if out, code := h.exitOf(t, slimBash(t), "layers/apt.sh", "end"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var got []string
	entries, err := os.ReadDir(filepath.Join(h.root, "var/cache/devvm/packages/out"))
	must(t, err)
	for _, e := range entries {
		got = append(got, e.Name()+"="+h.read(t, "var/cache/devvm/packages/out/"+e.Name()))
	}
	if want := []string{"1.InRelease=in\n", "2.Packages=list\n", "Packages="}; !slices.Equal(got, want) {
		t.Errorf("given back %q, want %q", got, want)
	}
	entries, err = os.ReadDir(filepath.Join(h.root, "etc/apt/sources.list.d"))
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "ubuntu.sources" {
		t.Errorf("the sources after: %v", entries)
	}
}

// The seal refuses a root that kept any of the build's own apt sources,
// sudo's keep of its variables, or a share's folder of devvm's caches.
func TestSlimSealPinned(t *testing.T) {
	for _, f := range []string{
		"etc/sudoers.d/devvm-build-exports", "etc/apt/sources.list.d/00devvm-cache.list", "etc/apt/sources.list.d/devvm-pin.sources",
		"mnt/devvm-packages", "mnt/devvm-downloads",
	} {
		dir := sealRoot(t)
		p := filepath.Join(dir, "root", f)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, nil, 0o600))
		if out, ok := runSeal(t, dir); ok || !strings.Contains(out, "/"+f) {
			t.Errorf("%s: passed %v: %s", f, ok, out)
		}
	}
}
