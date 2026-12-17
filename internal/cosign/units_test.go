package cosign

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/stubtest"
)

// The timers start a run and a releases-only run, each hourly: the
// first stays active while a base builds, so the second publishes
// releases then; install.sh installs both.
func TestTimers(t *testing.T) {
	for file, unit := range map[string]string{"devvm-cosign.timer": "devvm-cosign@run.service", "devvm-cosign-releases.timer": "devvm-cosign@releases.service"} {
		if got := unitValues(t, file, "Timer", "Unit"); !slices.Equal(got, []string{unit}) || unitValues(t, file, "Timer", "OnCalendar") == nil {
			t.Errorf("%s doesn't start %s on a calendar", file, unit)
		}
	}
	if !slices.Contains(installedUnits(t), "devvm-cosign-releases.timer") {
		t.Error("install.sh doesn't install the releases timer")
	}
}

// The podman service starts with nothing of the last run's: the user's
// podman files in /dev/shm, which no folder it empties holds and which
// outlive it, its lock's among them, go first, before podman reads them.
func TestPodmanUnitStartsClean(t *testing.T) {
	pre := unitValues(t, "devvm-cosign-podman.service", "Service", "ExecStartPre")
	want := "/usr/bin/find /dev/shm -maxdepth 1 -user devvm-cosign -name libpod* -delete"
	if len(pre) == 0 || pre[0] != want {
		t.Errorf("the podman unit's first ExecStartPre is %q, want %q", pre, want)
	}
}

// The podman service puts each container's cgroup below its own, which
// systemd delegates to the co-signer's user: crun's default, beside it in
// its slice, fails every container with release.sh's limits. Its config
// is the one install.sh installs, root's and no one else's to write,
// outside the build folder, the only one the service may write.
func TestPodmanUnitSplitsCgroups(t *testing.T) {
	const unit, conf = "devvm-cosign-podman.service", "/usr/local/share/devvm-cosign/containers.conf"
	if env := unitValues(t, unit, "Service", "Environment"); !slices.Contains(env, "CONTAINERS_CONF_OVERRIDE="+conf) {
		t.Errorf("the podman unit's Environment is %q, with no CONTAINERS_CONF_OVERRIDE=%s", env, conf)
	}
	for file, want := range map[string]string{
		"install.sh": "\ninstall -d -m 0755 -o root -g root /usr/local/share/devvm-cosign\n" +
			`install -m 0644 -o root -g root "$here/containers.conf" ` + conf + "\n",
		"containers.conf": "\n[containers]\ncgroups = \"split\"\n",
	} {
		if !strings.Contains(stubtest.RepoFile(t, "packaging/cosign/"+file), want) {
			t.Errorf("%s has no %q", file, want)
		}
	}
	if rw, want := unitValues(t, unit, "Service", "ReadWritePaths"), []string{"/var/lib/devvm-cosign-build"}; !slices.Equal(rw, want) {
		t.Errorf("the podman unit's ReadWritePaths are %q, want %q", rw, want)
	}
}

// The podman service stops when the run that needed it ends, and podman
// sometimes exits 143 on that SIGTERM rather than dying of it, so 143 is
// a clean stop: without it, such a stop would tell the maintainer the
// service failed. Only 143 is added, so a crash, a SIGKILL or any other
// status still fails the service and tells them. The other units and
// drop-ins add none: the runs and the alert are oneshots that exit, and
// the firewall has no process, so none stops by a signal on a clean run.
func TestPodmanUnitStopsClean(t *testing.T) {
	const unit = "devvm-cosign-podman.service"
	if got, want := unitValues(t, unit, "Service", "SuccessExitStatus"), []string{"143"}; !slices.Equal(got, want) {
		t.Errorf("the podman unit's SuccessExitStatus is %q, want %q", got, want)
	}
	if got, want := unitValues(t, unit, "Unit", "OnFailure"), []string{"devvm-cosign-failed.service"}; !slices.Equal(got, want) {
		t.Errorf("the podman unit's OnFailure is %q, want %q", got, want)
	}
	for _, file := range []string{"devvm-cosign@.service", "devvm-cosign-failed.service", "devvm-cosign-egress.service", "devvm-cosign-base.conf", "devvm-cosign-egress.conf"} {
		if got := unitValues(t, file, "Service", "SuccessExitStatus"); got != nil {
			t.Errorf("%s's SuccessExitStatus is %q: its failures must tell the maintainer", file, got)
		}
	}
}

// The runs, their base builds' QEMU and the podman service's containers
// share one memory limit, devvm-cosign.slice's 94% with no swap, the one
// a machine that isn't the co-signer's alone lowers (the base drop-in
// has none of its own), so past it the kernel stops one of their
// processes, not the machine's. Within it, the containers get room for a
// release's container beside a base's key container, with a GiB for
// podman, conmon and pasta: a base's run builds one container at a
// time, the key's or its tag's devvm-basebuild, whose build is limited
// to 8 GiB too but peaked at 0.8 GiB, within the key's 2. The podman
// service's processes go first: at 1000, each outscores every process
// at 0, QEMU's whatever its size, as a process's score adds its
// oom_score_adj times the limit / 1000; and one stopped leaves the
// service and its other containers running (OOMPolicy=continue).
func TestUnitsShareOneMemoryLimit(t *testing.T) {
	for _, s := range []struct{ file, section, key, want string }{
		{"devvm-cosign.slice", "Slice", "MemoryMax", "94%"},
		{"devvm-cosign.slice", "Slice", "MemorySwapMax", "0"},
		{"devvm-cosign@.service", "Service", "Slice", "devvm-cosign.slice"},
		{"devvm-cosign-podman.service", "Service", "Slice", "devvm-cosign.slice"},
		{"devvm-cosign-podman.service", "Service", "MemorySwapMax", "0"},
		{"devvm-cosign-podman.service", "Service", "OOMScoreAdjust", "1000"},
		{"devvm-cosign-podman.service", "Service", "OOMPolicy", "continue"},
	} {
		if got := unitValues(t, s.file, s.section, s.key); !slices.Equal(got, []string{s.want}) {
			t.Errorf("%s's [%s] %s is %q, want %q", s.file, s.section, s.key, got, s.want)
		}
	}
	if got := unitValues(t, "devvm-cosign-base.conf", "Service", "MemoryMax"); got != nil {
		t.Errorf("the base drop-in's MemoryMax is %q: the slice's is the one limit", got)
	}
	if !slices.Contains(installedUnits(t), "devvm-cosign.slice") {
		t.Error("install.sh doesn't install devvm-cosign.slice")
	}
	release := gib(t, "release.sh's container", regexp.MustCompile(`--memory (\d+)g\b`), stubtest.RepoFile(t, "scripts/release.sh"))
	key := gib(t, "the key container", regexp.MustCompile(`"--memory", "(\d+)g"`), stubtest.RepoFile(t, "internal/cosign/vm.go"))
	want := strconv.Itoa(release+key+1) + "G"
	if got := unitValues(t, "devvm-cosign-podman.service", "Service", "MemoryMax"); !slices.Equal(got, []string{want}) {
		t.Errorf("the podman unit's MemoryMax is %q, want %s: release.sh's %d GiB container beside the key's %d GiB, and a GiB for podman", got, want, release, key)
	}
}

// The egress firewall, egress.nft, holds the co-signer's user's traffic
// alone: its base chain accepts by policy and only jumps to the rules
// for that user's packets, so a packet with no user's socket, the
// kernel's ICMP replies, resets and neighbour discovery, never reaches
// a drop. The rules let out DNS to the resolvers only, no IPv6, nothing
// to the host, the ranges that aren't the internet or the network's
// public address (hairpin NAT), then TCP to 80 and 443. The machine's
// addresses come as defines from a file of its own, which install.sh
// never writes, included first, so the table's delete undoes anything
// else that file does to the table.
func TestEgressRules(t *testing.T) {
	nft := stubtest.RepoFile(t, "packaging/cosign/egress.nft")
	user := regexp.MustCompile(`(?m)^user=(\S+) `).FindStringSubmatch(stubtest.RepoFile(t, "packaging/cosign/install.sh"))
	if user == nil {
		t.Fatal("install.sh names no user")
	}
	lines := nftLines(nft)
	for i, want := range []string{
		`include "` + egressAddresses + `"`,
		"table inet " + egressTable, "delete table inet " + egressTable, "table inet " + egressTable + " {",
	} {
		if i >= len(lines) || lines[i] != want {
			t.Fatalf("egress.nft doesn't start with %q: the machine's addresses first, then the table replaced whole", want)
		}
	}
	for _, c := range []struct {
		name string
		want []string
	}{
		{"set resolvers", []string{"type ipv4_addr", "elements = { 127.0.0.53, 127.0.0.54, $resolvers }"}},
		{"set wan", []string{"type ipv4_addr", "flags interval", "elements = $wan"}},
		{"set local4", []string{
			"type ipv4_addr", "flags interval",
			"elements = { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16,",
			"172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15,",
			"224.0.0.0/4, 240.0.0.0/4 }",
		}},
		{"chain output", []string{
			"type filter hook output priority filter; policy accept;",
			`meta skuid "` + user[1] + `" jump cosign`,
		}},
		{"chain cosign", []string{
			"ip daddr @resolvers meta l4proto { udp, tcp } th dport 53 accept",
			"meta nfproto ipv6 counter reject",
			"fib daddr type local counter drop",
			"ip daddr @local4 counter drop",
			"ip daddr @wan counter drop",
			"meta l4proto tcp tcp dport { 80, 443 } accept",
			"counter drop",
		}},
	} {
		if got := nftBlock(lines, c.name); !slices.Equal(got, c.want) {
			t.Errorf("egress.nft's %s is\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
	if strings.Contains(stubtest.RepoFile(t, "docs/content/docs/contributing/cosigner.md"), "chain cosign {") {
		t.Error("the co-signer's page carries a copy of egress.nft's rules: link to the file instead")
	}
}

// The firewall's unit loads the ruleset install.sh installs, at boot and
// on reload, and has no ExecStop, so neither a stop nor a restart opens
// it under a running build. The runs and the podman service want it, not
// require it, so restarting it restarts no run, and check its table as
// root before each start, so a firewall that isn't loaded fails the run,
// which tells the maintainer through OnFailure=.
func TestEgressUnits(t *testing.T) {
	const unit, dropIn = "devvm-cosign-egress.service", "devvm-cosign-egress.conf"
	load := "/usr/sbin/nft -f " + egressRuleset
	for _, s := range []struct{ file, section, key, want string }{
		{unit, "Service", "ExecStart", load},
		{unit, "Service", "ExecReload", load},
		{unit, "Service", "RemainAfterExit", "yes"},
		{unit, "Unit", "Before", "network-pre.target"},
		{unit, "Install", "WantedBy", "multi-user.target"},
		{dropIn, "Unit", "Wants", unit},
		{dropIn, "Unit", "After", unit},
		{dropIn, "Service", "ExecStartPre", "+/usr/sbin/nft list chain inet " + egressTable + " output"},
	} {
		if got := unitValues(t, s.file, s.section, s.key); !slices.Equal(got, []string{s.want}) {
			t.Errorf("%s's [%s] %s is %q, want %q", s.file, s.section, s.key, got, s.want)
		}
	}
	if got := unitValues(t, unit, "Service", "ExecStop"); got != nil {
		t.Errorf("%s stops with %q: a stop or restart would open the firewall", unit, got)
	}
	if got := unitValues(t, dropIn, "Unit", "Requires"); got != nil {
		t.Errorf("%s requires %q: restarting the firewall would restart a run", dropIn, got)
	}
	install := stubtest.RepoFile(t, "packaging/cosign/install.sh")
	for _, want := range []string{
		`install -m 0644 -o root -g root "$here/egress.nft" ` + egressRuleset + "\n",
		"for u in devvm-cosign@.service devvm-cosign-podman.service; do\n" +
			`  install -d -m 0755 -o root -g root "/etc/systemd/system/$u.d"` + "\n" +
			`  install -m 0644 -o root -g root "$here/` + dropIn + `" "/etc/systemd/system/$u.d/egress.conf"` + "\n",
		// A firewall that's running gets the new rules, as a fresh setup's does.
		"\nif systemctl -q is-active " + unit + "; then\n  systemctl reload " + unit + " ||\n",
	} {
		if !strings.Contains(install, want) {
			t.Errorf("install.sh has no %q", want)
		}
	}
	if !slices.Contains(installedUnits(t), unit) {
		t.Errorf("install.sh doesn't install %s", unit)
	}
	if strings.Contains(install, egressAddresses) {
		t.Errorf("install.sh writes %s, the machine's own addresses, which it must keep", egressAddresses)
	}
}

// The egress firewall's table, the ruleset's installed path and the
// machine's addresses' file, where install.sh writes nothing.
const (
	egressTable     = "devvm_cosign_egress"
	egressRuleset   = "/usr/local/share/devvm-cosign/egress.nft"
	egressAddresses = "/etc/devvm-cosign/egress-addresses.nft"
)

// nftLines is an nft file's lines, trimmed, without comments or blank
// lines.
func nftLines(file string) []string {
	var lines []string
	for line := range strings.SplitSeq(file, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}

// nftBlock is the lines of the block that opens with "head {", up to
// its closing brace, or nil without one.
func nftBlock(lines []string, head string) []string {
	start := slices.Index(lines, head+" {")
	if start < 0 {
		return nil
	}
	block := []string{}
	for _, line := range lines[start+1:] {
		if line == "}" {
			return block
		}
		block = append(block, line)
	}
	return nil
}

// unitValues reads packaging/cosign's unit file and returns each value
// of key in [section], in order.
func unitValues(t *testing.T, file, section, key string) []string {
	t.Helper()
	var values []string
	in := ""
	for line := range strings.SplitSeq(stubtest.RepoFile(t, "packaging/cosign/"+file), "\n") {
		if name, ok := strings.CutPrefix(line, "["); ok {
			in = strings.TrimSuffix(name, "]")
		} else if k, v, ok := strings.Cut(line, "="); ok && in == section && k == key {
			values = append(values, v)
		}
	}
	return values
}

// installedUnits is the list of units install.sh's loop installs.
func installedUnits(t *testing.T) []string {
	t.Helper()
	for line := range strings.SplitSeq(stubtest.RepoFile(t, "packaging/cosign/install.sh"), "\n") {
		if units, ok := strings.CutPrefix(line, "for u in "); ok {
			units, _, _ = strings.Cut(units, ";")
			return strings.Fields(units)
		}
	}
	t.Fatal("install.sh has no loop over its units")
	return nil
}

// gib finds the one memory limit re matches in text, in GiB.
func gib(t *testing.T, what string, re *regexp.Regexp, text string) int {
	t.Helper()
	m := re.FindAllStringSubmatch(text, -1)
	if len(m) != 1 {
		t.Fatalf("%s's memory limit: %d matches of %s, want 1", what, len(m), re)
	}
	n, err := strconv.Atoi(m[0][1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}
