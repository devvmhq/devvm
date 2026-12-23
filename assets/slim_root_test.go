package assets

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// files.sh, fed to bash on its standard input as a build feeds it, with
// a base64 tar stream after it, unpacks that stream and nothing more: bash
// reads a script from a pipe a byte at a time, so base64 gets the rest.
func TestSlimFilesUnpacks(t *testing.T) {
	script, err := FS.ReadFile("slim/files.sh")
	must(t, err)
	var stream bytes.Buffer
	tw := tar.NewWriter(&stream)
	for name, data := range map[string]string{"build.sh": "#!/bin/bash\necho build\n", "packages.txt": "apt\n"} {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(data))
		must(t, err)
	}
	must(t, tw.Close())
	encoded := base64.StdEncoding.EncodeToString(stream.Bytes())
	var lines strings.Builder
	for len(encoded) > 76 {
		lines.WriteString(encoded[:76] + "\n")
		encoded = encoded[76:]
	}
	lines.WriteString(encoded + "\n")
	for _, bash := range bashes(t) {
		dir := t.TempDir()
		cmd := exec.CommandContext(t.Context(), bash, "-s") //nolint:gosec // G204: a bash of this machine's
		cmd.Env = []string{"DEVVM_SLIM_TEST=" + dir, "PATH=/usr/bin:/bin"}
		// A pipe, as limactl shell's input is, not a file bash could seek.
		cmd.Stdin = strings.NewReader(string(script) + lines.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", bash, err, out)
		}
		for name, want := range map[string]string{"build.sh": "#!/bin/bash\necho build\n", "packages.txt": "apt\n"} {
			got, err := os.ReadFile(filepath.Join(dir, "files", name)) //nolint:gosec // G304: the test's own folder
			if err != nil || string(got) != want {
				t.Errorf("%s: %s: %q, %v", bash, name, got, err)
			}
			if fi, err := os.Stat(filepath.Join(dir, "files", name)); err != nil || fi.Mode().Perm() != 0o644 {
				t.Errorf("%s: %s's mode: %v", bash, name, fi.Mode())
			}
		}
	}
}

// fetchFailed is apt's summary of a fetch that failed as a whole, as
// apt-get prints it, and mmdebstrap passes it on.
const fetchFailed = "E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/pool/main/l/linux/x.deb  Not Found\nE: Unable to fetch some archives, maybe run apt-get update or try with --fix-missing?"

// build.sh bundle downloads the kernel's packages with apt through the
// pin's list, from the first place that has each, and names each that
// didn't come from devvm's cache. When apt gets one from no place, and its
// summary says a fetch failed, the place it ended at, and why each place
// failed, say which exit (TestSlimUnfetchedRules has every rule).
func TestSlimBundleDownloads(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	const ports = "http://ports.ubuntu.com/ubuntu-ports"
	const pkg = " resolute-updates/main arm64 linux-image-generic arm64 7.0.0-44.44"
	const list = "mirror+file:/var/cache/devvm/packages/pin.mirrors"
	places := "file:/x/\tpriority:1\ttype:index\n" + ports + "/\tpriority:2\ttype:deb\n" + url + "/\tpriority:3\ttype:deb\n"
	for name, c := range map[string]struct {
		apt   string // what the fake apt-get prints
		exit  string // and its exit code
		code  int    // build.sh's, 0 for any but 75, 76 and 80 (dpkg-deb fails after a download)
		says  string
		never string
	}{
		"from devvm's cache": {"Get:1 copy:/mnt/devvm-packages ./ linux-image-generic 7.0.0-44.44 [2482 B]", "0", 0, "", "came from"},
		"from the archive":   {"Get:1 " + ports + pkg + " [2482 B]", "0", 0, "devvm: linux-image-generic 7.0.0-44.44 came from " + ports + "\n", ""},
		"the snapshot's, as the archive hasn't it": {
			"Ign:1 " + ports + pkg + "\nGet:1 " + url + pkg + " [2482 B]", "0", 0, "devvm: linux-image-generic 7.0.0-44.44 came from " + url + "\n", "",
		},
		"neither, the snapshot last": {
			"Ign:1 " + ports + pkg + "\nIgn:1 " + url + pkg + "\nErr:1 " + list + pkg + "\n  404  Not Found [IP: 1.2.3.4 80]\n  503  Service Unavailable [IP: 5.6.7.8 443]\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "",
		},
		// The snapshot service is the last place of a snapshot's pin, so
		// offline, it's what didn't give the file.
		"offline": {
			"Ign:1 " + ports + pkg + "\nIgn:1 " + url + pkg + "\nErr:1 " + list + pkg + "\n  Temporary failure resolving 'ports.ubuntu.com'\n  Temporary failure resolving 'snapshot.ubuntu.com'\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "",
		},
		// The mirror method itself failed, on this machine: no place was tried.
		"the pin's list failed": {"Err:1 " + list + pkg + "\n  Failed to read mirrorlist\n" + fetchFailed, "100", 1, "apt didn't download the kernel's packages", "didn't give"},
		// An Err: line without apt's summary isn't a fetch that failed.
		"no summary": {
			"Ign:1 " + ports + pkg + "\nErr:1 " + list + pkg + "\n  Could not connect to ports.ubuntu.com:80 (1.2.3.4), connection timed out", "100", 1,
			"apt didn't download the kernel's packages", "didn't give",
		},
		// The snapshot by another scheme, as a redirect gives it, is still the snapshot.
		"neither, the snapshot last by another scheme": {
			"Ign:1 " + ports + pkg + "\nIgn:1 http" + strings.TrimPrefix(url, "https") + pkg + "\nErr:1 " + list + pkg + "\n  503  Service Unavailable [IP: 5.6.7.8 80]\n" + fetchFailed,
			"100", 76, "Ubuntu's snapshot service didn't give the kernel's packages", "",
		},
		"no source tried": {"E: Unable to locate package linux-image-generic", "100", 1, "apt didn't download the kernel's packages", "didn't give"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			h.lend(t, "rm", "mkdir", "chmod", "sed", "tee", "awk", "cat", "tr")
			h.fake(t, "id", "exit 1")
			h.fake(t, "apt-get", "cat <<'EOF'\n"+c.apt+"\nEOF\nexit "+c.exit)
			h.fake(t, "dpkg-deb", "exit 1")
			pinSource(t, h)
			pinFound(t, h, url, nil, places)
			out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z")
			switch {
			case c.code != 0 && code != c.code, c.code == 0 && (code == 75 || code == 76 || code == 80):
				t.Errorf("exit %d, want %d: %s", code, c.code, out)
			case !strings.Contains(out, c.says):
				t.Errorf("doesn't say %q: %s", c.says, out)
			case c.never != "" && strings.Contains(out, c.never):
				t.Errorf("says %q: %s", c.never, out)
			case !hasCall(h.calls(t), "apt-get download linux-image-generic"):
				t.Errorf("no download: %q", h.calls(t))
			}
		})
	}
}

// build.sh bundle has bundle.sh unpack the kernel's packages in the
// build's own folder, on the build VM's disk, whose /tmp is in memory, and
// leaves nothing of it.
func TestSlimBundleTemp(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "bash", "rm", "mkdir", "chmod", "sed", "tee", "awk", "cat", "tr", "head", "touch")
	h.fake(t, "cp", "") // to apt's own cache, which apt.sh end records
	h.fake(t, "id", "exit 1")
	h.fake(t, "apt-get", `shift; for p; do touch "${p}_1_arm64.deb"; done`)
	h.fake(t, "dpkg-deb", "echo 'linux-image-7.0.0-44-generic (= 7.0.0-44.44)'")
	files := filepath.Join(h.dir, "files")
	must(t, os.MkdirAll(files, 0o750))
	must(t, os.WriteFile(filepath.Join(files, "bundle.sh"), []byte(`echo "TMPDIR=${TMPDIR:-} there=$([[ -d ${TMPDIR:-} ]] && echo yes)"`+"\n"), 0o600))
	out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z")
	if want := "TMPDIR=" + h.dir + "/bundle there=yes\n"; code != 0 || !strings.Contains(out, want) {
		t.Errorf("exit %d, want bundle.sh run with %q:\n%s", code, want, out)
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "bundle")); !os.IsNotExist(err) {
		t.Errorf("its folder stayed: %v", err)
	}
}

// build.sh root's mmdebstrap fetches the root's packages with apt, as
// bundle's download does, with --verbose, as only then does it print
// apt's lines, and exits 25 on any failure (Perl's die, with ENOTTY left in
// errno): apt's lines it passes on say which place failed, as for a
// download, so a build is tried again as for any other fetch; a failure
// that reached no place, or one with no summary of apt's that a fetch
// failed, fails as the script. Each package from anywhere but devvm's
// cache is named.
func TestSlimRootDownloads(t *testing.T) {
	const url = "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"
	const ports = "http://ports.ubuntu.com/ubuntu-ports"
	const pkg = " resolute-updates/main arm64 libc6 arm64 2.42-2ubuntu3"
	const list = "mirror+file:/var/cache/devvm/packages/pin.mirrors"
	places := "file:/x/\tpriority:1\ttype:index\n" + ports + "/\tpriority:2\ttype:deb\n" + url + "/\tpriority:3\ttype:deb\n"
	for name, c := range map[string]struct {
		mm   string // what the fake mmdebstrap prints
		exit string // and its exit code
		code int
		says string
	}{
		"made": {
			"Get:1 copy:/mnt/devvm-packages ./ perl-base 5.40.1-7ubuntu0.4 [1851 kB]\nGet:2 " + ports + pkg + " [3 MB]\nI: success in 77.0 seconds", "0", 0,
			"devvm: libc6 2.42-2ubuntu3 came from " + ports + "\n",
		},
		"a package the snapshot service didn't give": {
			"Ign:5 " + ports + pkg + "\nIgn:5 " + url + pkg + "\nErr:5 " + list + pkg + "\n  404  Not Found [IP: 1.2.3.4 80]\n  503  Service Unavailable\n" + fetchFailed + "\nE: mmdebstrap failed to run",
			"25", 76, "Ubuntu's snapshot service didn't give the root's packages",
		},
		// A package fetched from the snapshot after the archive failed, then
		// a failure of dpkg's: no summary of apt's, so not a fetch.
		"a fetch apt recovered from, then dpkg": {
			"Ign:5 " + ports + pkg + "\nGet:5 " + url + pkg + " [3 MB]\ndpkg: error processing package libc6 (--configure)\nE: mmdebstrap failed to run",
			"25", 1, "mmdebstrap didn't make the root",
		},
		"no source": {"E: setup hook failed\nE: mmdebstrap failed to run", "25", 1, "mmdebstrap didn't make the root"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSlimHarness(t)
			// GNU xargs runs echo from the PATH; BSD's has its own.
			h.lend(t, "rm", "mkdir", "sed", "xargs", "echo", "tr", "tee", "awk", "cat")
			h.fake(t, "date", "echo 1764288000")
			h.fake(t, "dpkg", "echo arm64")
			h.fake(t, "mmdebstrap", "cat <<'EOF' >&2\n"+c.mm+"\nEOF\nexit "+c.exit)
			pinSource(t, h)
			pinFound(t, h, url, nil, places)
			must(t, os.MkdirAll(filepath.Join(h.dir, "files"), 0o750))
			must(t, os.WriteFile(filepath.Join(h.dir, "files/packages.txt"), []byte("apt\n"), 0o600))
			out, code := h.exit(t, slimBash(t), "build.sh", "root", "20261128T000000Z")
			if code != c.code || !strings.Contains(out, c.says) {
				t.Errorf("exit %d, want %d: %s", code, c.code, out)
			}
			if !hasCall(h.calls(t), "mmdebstrap --mode=root --variant=minbase --verbose ") {
				t.Errorf("no mmdebstrap --verbose: %q", h.calls(t))
			}
			if strings.Contains(out, "perl-base 5.40.1-7ubuntu0.4 came from") {
				t.Errorf("a package from devvm's cache named: %s", out)
			}
		})
	}
}

// build.sh root's mmdebstrap runs no apt-get update of its own, which
// would read the snapshot's lists from the snapshot service: its setup
// hook gives its apt the build VM's lists, the archive's and the
// snapshot's that sources gave apt, but apt's lock.
func TestSlimRootLists(t *testing.T) {
	h := newSlimHarness(t)
	h.lend(t, "rm", "mkdir", "sed", "xargs", "echo", "tr", "tee", "awk", "cat", "cp", "sh")
	h.fake(t, "date", "echo 1764288000")
	h.fake(t, "dpkg", "echo arm64")
	// mmdebstrap's setup hooks, each run with the root it makes, as mmdebstrap runs them.
	h.fake(t, "mmdebstrap", `mkdir -p "$T/mm-root/var/lib/apt/lists"
for a in "$@"; do case $a in --setup-hook=*) sh -c "${a#--setup-hook=}" sh "$T/mm-root" || exit 1 ;; esac; done`)
	lists := []string{
		"ports.ubuntu.com_ubuntu-ports_dists_resolute_InRelease",
		"snapshot.ubuntu.com_ubuntu_20261128T000000Z_dists_resolute-updates_main_binary-arm64_Packages",
	}
	for p, body := range map[string]string{
		"files/packages.txt":                       "apt\n",
		"vm/etc/apt/sources.list.d/ubuntu.sources": "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\nSigned-By: /x\n",
		"vm/var/lib/apt/lists/lock":                "",
		"vm/var/lib/apt/lists/" + lists[0]:         lists[0],
		"vm/var/lib/apt/lists/" + lists[1]:         lists[1],
	} {
		must(t, os.MkdirAll(filepath.Join(h.dir, filepath.Dir(p)), 0o750))
		must(t, os.WriteFile(filepath.Join(h.dir, p), []byte(body), 0o600))
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "root", "20261128T000000Z"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if !hasCall(h.calls(t), "mmdebstrap --mode=root") || !strings.Contains(strings.Join(h.calls(t), "\n"), " --skip=update ") {
		t.Errorf("mmdebstrap updates its lists: %q", h.calls(t))
	}
	for _, n := range lists {
		if b, err := os.ReadFile(filepath.Join(h.dir, "mm-root/var/lib/apt/lists", n)); err != nil || string(b) != n { //nolint:gosec // the harness's own
			t.Errorf("%s in mmdebstrap's lists: %q, %v", n, b, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "mm-root/var/lib/apt/lists/lock")); err == nil {
		t.Error("apt's lock copied")
	}
}

// build.sh bundle takes the full set alone after its time, and lists no
// argument.
func TestSlimBundleArgs(t *testing.T) {
	h := newSlimHarness(t)
	if out, code := h.exit(t, slimBash(t), "build.sh", "lists", "https://snapshot.ubuntu.com/ubuntu/20261128T000000Z"); code == 0 || !strings.Contains(out, "usage") {
		t.Errorf("lists with an argument: exit %d: %s", code, out)
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z", "subset"); code == 0 || !strings.Contains(out, "not a set of modules") {
		t.Errorf("another set: exit %d: %s", code, out)
	}
	if out, code := h.exit(t, slimBash(t), "build.sh", "bundle", "20261128T000000Z", "full", "x"); code == 0 || !strings.Contains(out, "usage") {
		t.Errorf("one argument more: exit %d: %s", code, out)
	}
}

// sealRoot is a root that passes the seal: system users only, every
// folder the seal looks in empty, an empty machine ID, Ubuntu's archive in
// its apt sources.
func sealRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	r := filepath.Join(dir, "root")
	for _, d := range []string{
		"home", "root/.ssh", "etc/ssh/devvm", "var/log/journal", "etc/apt/apt.conf.d", "etc/apt/sources.list.d",
		"usr/local/share/ca-certificates", "var/lib/dbus",
	} {
		must(t, os.MkdirAll(filepath.Join(r, d), 0o750))
	}
	for name, data := range map[string]string{ //nolint:gosec // G101: /etc/passwd's lines, which hold no password
		"etc/passwd":                            "root:x:0:0:root:/root:/bin/bash\nmessagebus:x:100:102::/nonexistent:/usr/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n",
		"etc/machine-id":                        "",
		"etc/environment":                       "PATH=\"/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin\"\nBASH_ENV=/etc/profile.d/devvm-tools.sh\n",
		"etc/apt/sources.list.d/ubuntu.sources": "Types: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\n",
		"etc/apt/apt.conf.d/70debconf":          "DPkg::Pre-Install-Pkgs {\"/usr/sbin/dpkg-preconfigure --apt || true\";};\n",
	} {
		must(t, os.WriteFile(filepath.Join(r, name), []byte(data), 0o600))
	}
	return dir
}

// runSeal runs build.sh seal on the root in dir, and returns its output
// and whether it passed.
func runSeal(t *testing.T, dir string) (string, bool) {
	t.Helper()
	script, err := FS.ReadFile("slim/build.sh")
	must(t, err)
	p := filepath.Join(dir, "build.sh")
	must(t, os.WriteFile(p, script, 0o600))
	cmd := exec.CommandContext(t.Context(), slimBash(t), p, "seal") //nolint:gosec // G204: devvm's own embedded script
	cmd.Env = []string{"DEVVM_SLIM_TEST=" + dir, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// The seal passes a root that holds nothing of the build's or anyone's,
// and refuses each thing that would be: a user, a home folder, root's or
// devvm's ssh keys, ssh host keys, a machine ID, a journal, a proxy in
// /etc/environment or apt's settings, mmdebstrap's or the build's apt
// settings, a CA of the build's, and the snapshot in the root's sources.
func TestSlimSeal(t *testing.T) {
	if out, ok := runSeal(t, sealRoot(t)); !ok {
		t.Fatalf("a clean root: %s", out)
	}
	for name, c := range map[string]struct{ path, data, want string }{
		"a user":           {"etc/passwd", "root:x:0:0::/root:/bin/bash\ncj:x:1000:1000::/home/cj:/bin/bash\n", "the user cj"},
		"a home":           {"home/cj/.bashrc", "", "/home"},
		"root's keys":      {"root/.ssh/authorized_keys", "ssh-ed25519 x", "/root/.ssh"},
		"devvm's keys":     {"etc/ssh/devvm/cj", "ssh-ed25519 x", "/etc/ssh/devvm"},
		"host keys":        {"etc/ssh/ssh_host_ed25519_key", "x", "host keys"},
		"a machine ID":     {"etc/machine-id", "0123456789abcdef0123456789abcdef\n", "machine ID"},
		"dbus's ID":        {"var/lib/dbus/machine-id", "0123\n", "machine ID"},
		"a journal":        {"var/log/journal/0123/system.journal", "x", "journal"},
		"a proxy":          {"etc/environment", "https_proxy=http://10.0.0.1:3128\n", "/etc/environment"},
		"an apt proxy":     {"etc/apt/apt.conf.d/90proxy", "Acquire::http::Proxy \"http://p:3128\";\n", "apt's settings"},
		"mmdebstrap's":     {"etc/apt/apt.conf.d/99mmdebstrap", "x", "99mmdebstrap"},
		"the build's apt":  {"etc/apt/apt.conf.d/50devvm-build", "x", "apt settings"},
		"the tools' pin":   {"etc/apt/preferences.d/00devvm-tools", "x", "00devvm-tools"},
		"a CA":             {"usr/local/share/ca-certificates/devvm-extra-1.crt", "x", "CA"},
		"devvm's CAs":      {"etc/ssl/devvm.pem", "x", "devvm.pem"},
		"the snapshot":     {"etc/apt/sources.list.d/snapshot.sources", "URIs: https://snapshot.ubuntu.com/ubuntu/20261128T000000Z\n", "snapshot"},
		"policy-rc.d":      {"usr/sbin/policy-rc.d", "exit 101", "policy-rc.d"},
		"sudo's proxy":     {"etc/sudoers.d/devvm-build-proxy", "Defaults env_keep", "devvm-build-proxy"},
		"skel's keys":      {"etc/skel/.ssh/authorized_keys", "ssh-ed25519 x", "/etc/skel/.ssh"},
		"a CA's link":      {"etc/ssl/certs/devvm-extra-1.pem", "x", "/etc/ssl/certs"},
		"ca.sh's copy":     {"var/lib/devvm-ca/bundle", "x", "/var/lib/devvm-ca"},
		"a random seed":    {"var/lib/systemd/random-seed", "r", "random seed"},
		"a credential key": {"var/lib/systemd/credential.secret", "k", "credentials key"},
		"a VM's ID":        {"var/lib/devvm/vm-id", "0123\n", "VM's ID"},
	} {
		dir := sealRoot(t)
		p := filepath.Join(dir, "root", c.path)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(c.data), 0o600))
		if out, ok := runSeal(t, dir); ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: passed %v: %s", name, ok, out)
		}
	}
}

// The seal refuses a CA of the build VM's (yours, which it trusts while
// it builds) left in the root's bundle, however its lines are wrapped,
// unless the root's own ca-certificates ships it too, and a link in
// /etc/ssl/certs that's dangling in the root or goes through one of
// devvm's CAs.
func TestSlimSealCABundle(t *testing.T) {
	const yours = "MIIBfakeCAbody0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ+/=="
	const public = "MIIBpublicCAbody9876543210zyxwvutsrqponmlkjihgfedcbaZYXWVUTSRQPONMLKJIHGFEDCBA//=="
	pem := func(body string, width int) string {
		s := "-----BEGIN CERTIFICATE-----\n"
		for len(body) > width {
			s, body = s+body[:width]+"\n", body[width:]
		}
		return s + body + "\n-----END CERTIFICATE-----\n"
	}
	link := func(t *testing.T, dir, at, to string) {
		t.Helper()
		p := filepath.Join(dir, "root", at)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.Symlink(to, p))
	}
	put := func(t *testing.T, dir, at, data string) {
		t.Helper()
		p := filepath.Join(dir, at)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(data), 0o600))
	}
	for name, c := range map[string]struct {
		set  func(t *testing.T, dir string)
		want string // "" for a root that passes
	}{
		"the root's own CAs": {func(t *testing.T, dir string) {
			put(t, dir, "root/usr/share/ca-certificates/mozilla/Public.crt", pem(public, 64))
			link(t, dir, "etc/ssl/certs/Public.pem", "/usr/share/ca-certificates/mozilla/Public.crt")
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "Public.pem")
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64))
		}, ""},
		"yours gone from it": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64))
		}, ""},
		"yours in the bundle": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(public, 64)+pem(yours, 64))
		}, "ca-certificates.crt"},
		"yours, which the root ships too": {func(t *testing.T, dir string) {
			put(t, dir, "vm/usr/local/share/ca-certificates/devvm-extra-1.crt", pem(yours, 76))
			put(t, dir, "root/usr/share/ca-certificates/mozilla/Yours.crt", pem(yours, 64))
			put(t, dir, "root/etc/ssl/certs/ca-certificates.crt", pem(yours, 64))
		}, ""},
		"a dangling hash link": {func(t *testing.T, dir string) {
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "Gone.pem")
		}, "0a1b2c3d.0"},
		"a link to a CA gone": {func(t *testing.T, dir string) {
			link(t, dir, "etc/ssl/certs/Gone.pem", "/usr/local/share/ca-certificates/Gone.crt")
		}, "Gone.pem"},
		"a link through yours": {func(t *testing.T, dir string) {
			put(t, dir, "root/usr/share/ca-certificates/x.crt", pem(public, 64))
			link(t, dir, "usr/share/ca-certificates/devvm-extra-1.crt", "x.crt")
			link(t, dir, "etc/ssl/certs/0a1b2c3d.0", "/usr/share/ca-certificates/devvm-extra-1.crt")
		}, "0a1b2c3d.0"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := sealRoot(t)
			c.set(t, dir)
			out, ok := runSeal(t, dir)
			if c.want == "" && !ok {
				t.Errorf("refused: %s", out)
			}
			if c.want != "" && (ok || !strings.Contains(out, c.want)) {
				t.Errorf("passed %v: %s", ok, out)
			}
		})
	}
}
