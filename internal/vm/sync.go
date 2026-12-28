package vm

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/gitrepo"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/netpolicy"
	"github.com/devvmhq/devvm/internal/proxy"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/secrets"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/tools"
	"github.com/devvmhq/devvm/internal/trust"
	"github.com/devvmhq/devvm/internal/vmname"
)

// syncCmd unpacks what the host sends into a folder of its own in the VM,
// runs its sync.sh, then its guestagent.sh (guestAgentScript), and removes
// it. What sync.sh prints goes to stderr, so stdout ends with what it has
// for devvm, its file said (bashrcOwn), and guestagent.sh's report. That
// gets 10 seconds, the most that a service manager that doesn't answer
// holds a launch, and neither decides whether the setup worked.
const syncCmd = `d=$(mktemp -d); tar -xf - -C "$d" --warning=no-unknown-keyword --warning=no-timestamp && bash "$d/sync.sh" >&2; rc=$?; [ "$rc" != 0 ] || { echo; cat "$d/said"; timeout 10 sh "$d/guestagent.sh"; }; rm -rf "$d"; exit $rc`

// syncer sends a running VM its setup.
type syncer struct{ *Env }

// sync sets up a running VM on every launch: devvm's guest/sync.sh runs in it,
// with what it needs sent over as a tar stream, staged in memory (it holds
// credentials): the host's settings, the agents' config, its shared tools,
// the user's CAs (trust.Read: a folder of them that holds anything else
// fails it), and its links' addresses and names (Env.Links, checkLinks).
// On every tier its proxy's address, devvm's CA, the tokens' and logins'
// placeholders, and the agents' settings files with their keys taken out:
// no VM holds a real secret. It returns what the VM then reports: of Lima's
// guest agent and its clock, which a launch warns by (warnGuestAgent), and
// of its ~/.bashrc (sayBashrcOwn).
func (e syncer) sync(ctx context.Context, b backend.Backend, st *state.VM, slug string, files []string, conf backend.Confinement) (guestReport, error) {
	vm := st.Name()
	links, err := e.links(st)
	if err != nil {
		return guestReport{}, err
	}
	moved := sectionOf[movedInVM](st, movedSection)
	tp, err := netpolicy.TransparentOf(e.Dirs, st)
	if err != nil {
		return guestReport{}, err
	}
	in := setupInputs{
		slug: slug, files: files, proxyURL: b.ProxyURL(conf), links: links, moved: moved.From,
		transparent: netpolicy.TransparentAddr(conf, tp), resolver: conf.Resolver(),
	}
	s, err := e.stage(ctx, st, in)
	if err != nil {
		return guestReport{}, err
	}
	data, err := s.tar()
	if err != nil {
		return guestReport{}, err
	}
	// One byte past what the log takes, so the log marks what's cut.
	out, log := &bounded{max: vmLogMax + 1}, e.vmLog()
	err = b.Exec(ctx, vm, []string{"bash", "-c", syncCmd}, backend.ExecOpts{Stdin: bytes.NewReader(data), Stdout: out, Stderr: log, Agent: conf.AgentSocket})
	r := parseGuestReport(out, time.Now())
	r.bashrcOwn = saidBashrcOwn(out)
	// The log gets stdout too, once both streams have ended: the report and
	// what sync.sh has for devvm. What the VM's login files print before the
	// setup, which can say why it failed, the backend puts in the run log
	// itself (Lima's inGuest), so it never passes for the report.
	_, _ = log.Write(out.Bytes()) // the run log's own failure fails no setup
	if err != nil {
		if ctx.Err() != nil {
			return guestReport{}, ctx.Err()
		}
		if bad := e.unmounted(ctx, b, vm, files, conf.AgentSocket); len(bad) > 0 {
			return guestReport{}, backend.Logged(msg.ToolsUnmounted(tools.Label(bad), vm))
		}
		return guestReport{}, diskFull(ctx, b, vm, conf.AgentSocket, backend.Logged(msg.SyncFailed(vm)))
	}
	return r, followed(ctx, st, moved)
}

// followed clears st's moved section once its setup moved what it
// recorded (moved), unless another move recorded more meanwhile.
func followed(ctx context.Context, st *state.VM, moved movedInVM) error {
	if moved.From == "" {
		return nil
	}
	return update(ctx, st, movedSection, func(m *movedInVM) error {
		if *m == moved {
			*m = movedInVM{}
		}
		return nil
	})
}

// unmountedFile is where devvm-tools (guest/tools.sh) lists the tool
// images it couldn't mount or link on its last run, a line each.
const unmountedFile = "/run/devvm/tools-unmounted"

// unmountedMax caps how much of unmountedFile devvm reads.
const unmountedMax = 16 << 10

// unmountedWait bounds reading unmountedFile: root in the VM can make the
// read hang, and a failed setup's error shouldn't wait on it.
const unmountedWait = 10 * time.Second

// unmounted returns the VM's tool files (files, from its state) that its
// devvm-tools last said it couldn't mount, read after a failed setup, its
// connection carrying agent, the VM's.
func (e syncer) unmounted(ctx context.Context, b backend.Backend, vm vmname.VM, files []string, agent string) []string {
	return readUnmounted(ctx, b, vm, files, agent, unmountedWait)
}

// readUnmounted is unmounted, giving up after wait: then no tool counts.
func readUnmounted(ctx context.Context, b backend.Backend, vm vmname.VM, files []string, agent string, wait time.Duration) []string {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	out := &bounded{max: unmountedMax}
	if err := b.Exec(ctx, vm, []string{"cat", unmountedFile}, backend.ExecOpts{Stdout: out, Stderr: io.Discard, Agent: agent}); err != nil || ctx.Err() != nil {
		return nil
	}
	return reported(files, out.Bytes())
}

// reported returns the files that a report from the VM lists, in its
// order, each once. The VM writes the report, so only a whole line that
// is one of files counts: what's returned is always devvm's own value,
// never the VM's text.
func reported(files []string, report []byte) []string {
	var bad []string
	for line := range bytes.Lines(report) {
		f, ok := bytes.CutSuffix(line, []byte("\n"))
		if !ok {
			continue // cut short
		}
		i := slices.Index(files, string(f))
		if i >= 0 && !slices.Contains(bad, files[i]) {
			bad = append(bad, files[i])
		}
	}
	return bad
}

// setupInputs is what devvm gives a VM's setup besides its state: its
// hostname (the folder's slug), its tool files, its proxy's address (empty
// when the backend gives the guest none), its links, the path its folder moved
// from, "" when it didn't (its moved section), and the stand-in address its
// names lead to its proxy by, "" when its transparent mode is off
// (netpolicy.TransparentAddr), and the one name server its programs ask
// directly, "" for its system's own (backend.Confinement.Resolver).
type setupInputs struct {
	slug, proxyURL, moved, transparent, resolver string
	files                                        []string
	links                                        []GuestLink
}

// GuestLink is one target a client VM reaches through its links: the
// address devvm chose for that target in the client, in 127.77.0.0/16
// (proxy.IsLinkAddr), and the names the client reaches it by, each one DNS
// label. The setup adds NAME.devvm.internal for each name itself.
type GuestLink struct {
	Addr  netip.Addr
	Names []string
}

// checkLinks refuses links that aren't as devvm makes them, before any of
// them reaches the VM (vm, its hostname host): an address outside
// 127.77.0.0/16 (proxy.IsLinkAddr) or given twice, or a name that isn't one lowercase DNS label, is
// localhost or the VM's hostname, or is given twice. The setup writes
// them into /etc/hosts and NO_PROXY as they are.
func checkLinks(vm vmname.VM, host string, links []GuestLink) error {
	var addrs []netip.Addr
	var names []string
	for _, l := range links {
		bad := func(name string) error { return msg.LinkSetupInvalid(l.Addr.String(), name, vm) }
		if !l.Addr.Is4() || !proxy.IsLinkAddr(l.Addr) || slices.Contains(addrs, l.Addr) {
			return bad(strings.Join(l.Names, " "))
		}
		addrs = append(addrs, l.Addr)
		if len(l.Names) == 0 {
			return bad("")
		}
		for _, n := range l.Names {
			if !dnsLabel(n) || n == "localhost" || n == host || slices.Contains(names, n) {
				return bad(n)
			}
			names = append(names, n)
		}
	}
	return nil
}

// dnsLabel reports whether s is one lowercase DNS label: letters, digits
// and dashes, at most 63, with a letter or digit at each end.
func dnsLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// linkHosts is the setup's hosts file: a line per target, its address and
// then each of its names and NAME.devvm.internal, which guest/sync.sh
// puts between its markers in /etc/hosts.
func linkHosts(links []GuestLink) []byte {
	var b bytes.Buffer
	for _, l := range links {
		b.WriteString(l.Addr.String())
		for _, n := range l.Names {
			b.WriteString(" " + n + " " + n + "." + proxy.LinkDomain)
		}
		b.WriteString("\n")
	}
	return b.Bytes()
}

// links returns st's links (Env.Links): none without it.
func (e syncer) links(st *state.VM) ([]GuestLink, error) {
	if e.Links == nil {
		return nil, nil
	}
	return e.Links(st)
}

// checkStartLinks checks st's links before a start, as its setup checks
// them again against the VM's hostname. They change nothing of the
// start: its HTTP clients reach them through its proxy.
func (e syncer) checkStartLinks(st *state.VM) error {
	links, err := e.links(st)
	if err != nil {
		return err
	}
	return checkLinks(st.Name(), "", links)
}

// localProxy is where the VM's local proxy listens in the VM, ADDRESS:PORT, which sync.sh's
// devvm-local-proxy takes, or "" when the VM has no proxy (proxyURL "").
func localProxy(proxyURL string) string {
	if proxyURL == "" {
		return ""
	}
	return net.JoinHostPort(proxy.LocalProxyAddr, strconv.Itoa(proxy.LocalProxyPort))
}

// stage returns what sync sends; see devvm's guest/sync.sh for each file.
func (e syncer) stage(ctx context.Context, st *state.VM, in setupInputs) (*stage, error) {
	vm, names := st.Name(), tools.Names(st)
	slug, files, proxyURL := in.slug, in.files, in.proxyURL
	if err := checkLinks(vm, slug, in.links); err != nil {
		return nil, err
	}
	store := e.Proxy.Secrets
	s := &stage{}
	s.put("hosts", 0o644, linkHosts(in.links))
	if m := claudeMoved(in.moved, st.Dir); m != nil {
		s.put("moved", 0o644, m)
	}
	for _, name := range []string{"sync.sh", "tools.sh", "ca.sh", "claude.sh", "bashrc.sh", "guide.md", opencodeScript, "transparent.sh", guestAgentScript} {
		data, err := fs.ReadFile(e.Assets, "guest/"+name)
		if err != nil {
			return nil, err
		}
		s.put(name, 0o755, data)
	}
	// The user's CAs, every VM's: only the certificates parsed out of
	// their files.
	cas, err := trust.Read(e.Dirs.TrustedCAs())
	if err != nil {
		return nil, err
	}
	for i, c := range cas {
		s.put("ca/"+trust.Name(i), 0o644, c)
	}
	s.put("tools", 0o644, tools.Mounts(files))
	aliases, err := tools.Aliases(e.Assets)
	if err != nil {
		return nil, err
	}
	s.put("tool-alias.toml", 0o644, aliases)
	s.put("agent-env", 0o644, agentEnv())
	s.put("forces", 0o644, agentForces(names))
	s.put("toolchain-env", 0o644, toolchainEnv())
	s.put("version-files.toml", 0o644, versionFiles())
	// The features on in VMs, a line of their names, which guest/sync.sh
	// installs as /etc/devvm/features for base's ~/.bashrc and follows
	// with each feature's drop-in. Reading them builds nothing.
	on, err := e.Builder(nil, "").ChosenFeatures()
	if err != nil {
		return nil, err
	}
	s.put("features", 0o644, []byte(strings.Join(on, " ")+"\n"))

	// The host's settings, for every VM.
	lang := e.Getenv("LC_ALL")
	if lang == "" {
		lang = e.Getenv("LANG")
	}
	if !strings.HasSuffix(lang, ".UTF-8") {
		lang = ""
	}
	tz := e.Getenv("TZ")
	if tz == "" {
		tz = e.HostTZ()
	}
	pasteDir, err := settings.PasteDir(e.Dirs)
	if err != nil {
		return nil, err
	}
	gitName, gitEmail := e.gitUser(ctx, st)
	vars := [][2]string{
		{"DEVVM_HOSTNAME", slug},
		{"DEVVM_TZ", tz},
		{"DEVVM_LANG", lang},
		{"DEVVM_GIT_NAME", gitName},
		{"DEVVM_GIT_EMAIL", gitEmail},
		{"DEVVM_PROXY", proxyURL},
		{"DEVVM_NO_PROXY", netpolicy.NoProxy},
		{"DEVVM_LOCAL_PROXY", localProxy(proxyURL)},
		// Transparent mode (guest/transparent.sh): the stand-in address, or
		// none for off, and the proxy's reserved target.
		{"DEVVM_TRANSPARENT_ADDR", in.transparent},
		{"DEVVM_TRANSPARENT_HOST", proxy.TransparentHost},
		// The one name server the guest's programs ask, past
		// systemd-resolved, on a confined VM; none for the system's own.
		{"DEVVM_RESOLVER", in.resolver},
		{"DEVVM_PASTE_DIR", pasteDir},
		// What the VM's copies of the agents' settings hold in place of a
		// secret, which marks a copy that devvm made (clean_machine_own).
		{"DEVVM_REDACTED", agentlogin.RedactMark},
	}
	// The devcontainer.json's variables first: devvm's own win.
	dcEnv, err := devcontainerEnv(st)
	if err != nil {
		return nil, err
	}
	var env bytes.Buffer
	env.WriteString(dcEnv)
	if lang != "" {
		env.WriteString("export LANG=" + shell.Quote(lang) + "\n")
	}

	// The agents' settings from devvm's store: folders to link to their
	// mounts, each its path in the home folder and its mount's, files
	// copied (the logins' copies are stageSecrets'). Never their history.
	links, err := e.stageAgents(s, names)
	if err != nil {
		return nil, err
	}

	// Tokens: always a placeholder, which the proxy puts the value in for.
	salt, err := netpolicy.Salt(ctx, st)
	if err != nil {
		return nil, err
	}
	all, err := secrets.YoursOf(store).Using(secrets.Names(st))
	if err != nil {
		return nil, err
	}
	for _, name := range secrets.Names(st) {
		sec, ok := secrets.Find(all, name)
		if !ok {
			continue
		}
		// A secret of yours the VM was bound to before it was saved again
		// (its definition's ID another) gives it nothing, nor one none of
		// whose hosts it was bound to are left.
		if _, used := secrets.UsedAs(st, sec); sec.Custom && !used {
			if secrets.Stale(st, sec) {
				e.Warn(msg.SecretStale(name, vm))
			}
			continue
		}
		v, err := store.Value(ctx, name)
		if errors.Is(err, secrets.ErrNone) {
			switch {
			case claudeTokenUnsaved(store, name, vm, e.Warn):
			case name == "github":
				e.Warn(msg.NoGithubToken(vm))
			default:
				e.Warn(msg.SecretNotSaved(name, vm))
			}
			continue
		} else if err != nil {
			return nil, err
		}
		if claudeTokenInvalid(name, v) {
			e.Warn(msg.ClaudeTokenInvalid())
			continue
		}
		env.WriteString("export " + sec.Env + "=" + shell.Quote(sec.Placeholder(salt)) + "\n")
		if name == "github" {
			vars = append(vars, [2]string{"DEVVM_GITHUB", "1"})
		}
	}

	if err := e.stageSecrets(ctx, s, store, vm, names, salt); err != nil {
		return nil, err
	}
	var vmFile bytes.Buffer
	for _, kv := range vars {
		vmFile.WriteString(kv[0] + "=" + shell.Quote(kv[1]) + "\n")
	}
	s.put("vm", 0o644, vmFile.Bytes())
	s.put("env", 0o600, env.Bytes())
	s.put("links", 0o644, links)
	return s, nil
}

// agentEnv is the setup's agent-env file: an export line for each of the
// agents' guest environment (agents.GuestEnv), every agent's whichever
// the VM has, a value in the VM's home folder below $HOME, which
// guest/sync.sh installs as /etc/devvm/agents.sh, for base's
// devvm-tools.sh to read in every shell.
func agentEnv() []byte {
	var b bytes.Buffer
	for _, v := range agents.GuestEnv() {
		b.WriteString("export " + v.Name + "=" + homeValue(v.Value, v.Home) + "\n")
	}
	return b.Bytes()
}

// agentForces is the setup's forces file: a line for each of the forced
// settings (agents.Def's Forces) of the agents among the VM's shared
// tools, names, in their order, which guest/sync.sh's force_settings
// writes into the VM's own copies of their settings files. Its fields are
// tab-separated: the file, its format, the key's table (- for none), the
// key, its value, when it's written, and what goes on in the VM when it
// can't be (its Why), last, as it has spaces.
func agentForces(names []string) []byte {
	var b bytes.Buffer
	for _, a := range image.AgentsOf(names) {
		for _, f := range agents.Of(a).Forces {
			// Always one of the agent's JSON or TOML Files: TestForces.
			format, _ := agents.SettingsFormat(f.File)
			table := cmp.Or(f.Table, "-")
			b.WriteString(strings.Join([]string{f.File, string(format), table, f.Key, f.Value, string(f.When), f.Why}, "\t") + "\n")
		}
	}
	return b.Bytes()
}

// homeValue is an environment variable's value, quoted for a shell: below
// "$HOME" when it's a path in the VM's home folder (home).
func homeValue(v string, home bool) string {
	if home {
		return `"$HOME"/` + shell.Quote(v)
	}
	return shell.Quote(v)
}

// toolchainEnv is the setup's toolchain-env file: an export line for each
// of the toolchains' guest environment (image.GuestEnv), then devvm_path,
// their folders of the VM's home for the PATH (image.GuestPath), each
// followed by a colon, which guest/sync.sh installs as
// /etc/devvm/toolchains.sh, for base's devvm-tools.sh to read in every
// shell and put ahead of mise's shims.
func toolchainEnv() []byte {
	var b bytes.Buffer
	for _, v := range image.GuestEnv() {
		b.WriteString("export " + v.Name + "=" + homeValue(v.Value, v.Home) + "\n")
	}
	b.WriteString("devvm_path=")
	for _, dir := range image.GuestPath() {
		b.WriteString(`"$HOME"/` + shell.Quote(dir) + ":")
	}
	b.WriteString("\n")
	return b.Bytes()
}

// versionFiles is the setup's version-files.toml: the VM's mise's
// idiomatic_version_file_enable_tools setting, the toolchains' tools whose
// version files a project's folder chooses versions with
// (image.VersionFileTools), which guest/sync.sh adds to the VM's mise
// settings.
func versionFiles() []byte {
	var names []string
	for _, n := range image.VersionFileTools() {
		names = append(names, strconv.Quote(n))
	}
	return []byte("idiomatic_version_file_enable_tools = [" + strings.Join(names, ", ") + "]\n")
}

// stageAgents adds the agents' settings from devvm's store (agentStore)
// to s, with the setup's own-dirs file, a line for each of their folders
// that the VM keeps of its own (agents.Seed), which guest/sync.sh makes a
// folder where a link was, and its machine-own file, a line for each
// pattern of what's each machine's own in the agents' folders
// (agents.MachineOwnFiles), which guest/sync.sh takes out of the VM when
// it's a copy an earlier devvm gave it. A settings file that's a link, or
// below one, as only a hand-made store has, could lead to any file of this
// machine's, so the VM doesn't get it, with a warning
// (agent_store_file_link). It returns the setup's links file: two lines
// for each folder, its path in the VM's home (agentLink) and its path in
// the agent's one mount (agentShare), which a VM that still runs with an
// older devvm's mounts hasn't, so guest/sync.sh leaves its link as it is.
func (e syncer) stageAgents(s *stage, names []string) ([]byte, error) {
	var links, own bytes.Buffer
	for _, a := range image.AgentsOf(names) {
		store, share := agentStore(e.Dirs, a), agentShare(e.Dirs, a)
		for _, rel := range agentDirs(share, a) {
			links.WriteString(agentLink(rel) + "\n" + filepath.Join(share, rel) + "\n")
		}
		for _, sd := range agents.Of(a).Seeds {
			own.WriteString(sd.Rel + "\n")
		}
		for _, rel := range agentFiles(store, a) {
			if !inStore(e.Dirs.Config, store, rel) {
				if p := filepath.Join(store, filepath.FromSlash(rel)); isThere(p) {
					e.Warn(msg.AgentStoreFileLink(p))
				}
				continue
			}
			if err := s.copy("home/"+rel, filepath.Join(store, rel)); err != nil {
				return nil, err
			}
		}
	}
	s.put("own-dirs", 0o644, own.Bytes())
	s.put("machine-own", 0o644, []byte(strings.Join(agents.MachineOwnFiles(), "\n")+"\n"))
	return links.Bytes(), nil
}

// claudeMoved is the setup's moved file for a project folder that moved
// from from to dir, its paths and their Claude Code slugs (claudeSlug),
// for guest/claude.sh's claude_project_moved; nil when it didn't move.
func claudeMoved(from, dir string) []byte {
	if from == "" || from == dir {
		return nil
	}
	var b bytes.Buffer
	for _, kv := range [][2]string{
		{"moved_from", from},
		{"moved_to", dir},
		{"claude_from", claudeSlug(from)},
		{"claude_to", claudeSlug(dir)},
	} {
		b.WriteString(kv[0] + "=" + shell.Quote(kv[1]) + "\n")
	}
	return b.Bytes()
}

// stageSecrets adds what every VM gets so that it holds no real secret:
// devvm's CA, which its proxy signs the hosts it puts secrets in for
// with, its logins' copies with placeholders ending in its salt, and its
// agents' settings files with the values under secret-looking keys taken
// out (one that can't be read that way isn't sent, nor are opencode's
// files that aren't settings or Markdown: withheld).
func (e syncer) stageSecrets(ctx context.Context, s *stage, store *secrets.Store, vm vmname.VM, tools []string, salt string) error {
	ca := e.Dirs.VM(vm).CA()
	for _, f := range [][2]string{{"ca/devvm-proxy.crt", ca.Cert()}, {"ca/devvm-proxy-next.crt", ca.NextCert()}} {
		cert, err := os.ReadFile(f[1]) //nolint:forbidigo // the VM's CA certificates, in its run folder
		if err != nil {
			return err
		}
		s.put(f[0], 0o644, cert)
	}
	for _, kind := range store.Logins(ctx, tools) {
		data, err := store.VMLogin(kind, salt)
		if err != nil {
			return msg.LoginCopyFailed(kind, err.Error(), vm).Because(err)
		}
		name, merged := claudeSyncName(kind)
		if !merged {
			name = "home/" + secrets.LoginRel(kind)
		}
		s.put(name, 0o600, data)
		if err := opencodeSyncImport(s, kind, data); err != nil {
			return msg.LoginCopyFailed(kind, err.Error(), vm).Because(err)
		}
	}
	for _, f := range slices.Clone(s.files) {
		rel, ok := strings.CutPrefix(f.name, "home/")
		if !ok || f.from == "" {
			continue
		}
		shown := f.from
		format, ok := settingsFormat(rel)
		if !ok {
			if withheld(rel) {
				s.drop(f.name)
				e.Warn(msg.ConfigNotCopied(shown, vm))
			}
			continue
		}
		data, err := e.piSettings(rel, f.data, vm)
		if err != nil {
			s.drop(f.name)
			e.Warn(msg.ConfigNotCopied(shown, vm))
			continue
		}
		out, keys, err := agentlogin.Redact(format, data)
		if err != nil {
			s.drop(f.name)
			e.Warn(msg.ConfigNotCopied(shown, vm))
			continue
		}
		f.data = out
		s.add(f)
		if len(keys) > 0 {
			e.Note(msg.ConfigRedacted(shown, strings.Join(keys, " "), vm))
		}
	}
	return nil
}

// piSettings is pi's settings.json, at rel below the home folder, as the
// VM's copy holds it (agentlogin.PiSettings): without the keys that undo
// what devvm sets in the VM, which it names, with a warning when it
// trusts every project folder. Any other file is data as it is.
func (e syncer) piSettings(rel string, data []byte, vm vmname.VM) ([]byte, error) {
	if rel != agents.PiSettings {
		return data, nil
	}
	out, dropped, trustsAll, err := agentlogin.PiSettings(data)
	if err != nil {
		return nil, err
	}
	if len(dropped) > 0 {
		e.Note(msg.PiSettingsDropped(strings.Join(dropped, " "), vm))
	}
	if trustsAll {
		e.Warn(msg.PiTrustsAll(vm))
	}
	return out, nil
}

// settingsFormat returns the format of an agent's settings file whose
// VM copy devvm makes from what it parsed, by its path relative to the
// home folder (agents.SettingsFormat), as agentlogin.Redact names it.
func settingsFormat(rel string) (string, bool) {
	f, ok := agents.SettingsFormat(rel)
	return string(f), ok
}

// withheld reports whether a VM doesn't get an agent's file, by its path
// relative to the home folder, because devvm can't take secrets out of it
// (agents.Withheld): a .env in opencode's config folder is one.
func withheld(rel string) bool { return agents.Withheld(rel) }

// hostTZ is the host's timezone: what /etc/localtime links to, else
// /etc/timezone.
func hostTZ() string {
	if l, err := os.Readlink("/etc/localtime"); err == nil {
		if _, tz, ok := strings.Cut(l, "zoneinfo/"); ok {
			return tz
		}
	}
	b, _ := os.ReadFile("/etc/timezone") //nolint:forbidigo // /etc/timezone, the system's
	return strings.TrimSpace(string(b))
}

// gitUser is the user.name and user.email the VM st's git gets for its
// project folder (GitIdentity), with a warning when devvm didn't read a
// config file of yours as it leads into the folder (git_config_in_folder),
// and one when an include devvm didn't follow would have set one
// (GitUser.warning), naming how many more there are past those it names
// (git_identity_undecided_more).
func (e syncer) gitUser(ctx context.Context, st *state.VM) (name, email string) {
	g := e.GitIdentity(ctx, st.Dir)
	if len(g.Unread) > 0 {
		files := make([]string, 0, len(g.Unread))
		for _, f := range g.Unread {
			files = append(files, strconv.Quote(f))
		}
		e.Warn(msg.GitConfigInFolder(len(files), strings.Join(files, " "), st.Name()))
	}
	if len(g.Undecided) > 0 {
		e.Warn(g.warning(st.Name()))
	}
	if g.More > 0 {
		e.Warn(msg.GitIdentityUndecidedMore(g.More, strings.Join(g.Keys, " ")))
	}
	return g.Name, g.Email
}

// GitUser is the user.name and user.email a VM's git gets for a project
// folder (gitIdentity), each "" when unset; the conditions of your
// includes that devvm didn't decide, and so didn't follow, whose files
// would have set Keys, which came from your other settings instead, the
// first few of them, and how many more (More); your config files that
// devvm didn't read, as they lead into the folder (Unread); whether devvm
// read the repo's own config, where a value set wins; and the repo's
// folder, the one its .git is in, the project folder or one above it, ""
// for no repo, and RepoGitdir that folder as a config file's includeIf
// "gitdir:" takes it (hostgit.GitdirQuoted).
type GitUser struct {
	Name, Email         string
	Undecided, Keys     []string
	More                int
	Unread              []string
	RepoRead            bool
	RepoDir, RepoGitdir string
}

// warning is the warning for the VM vm that g's Keys came from your other
// settings, as devvm didn't follow the includes of Undecided: set them in
// the repo when devvm reads its config, else in an include of yours whose
// gitdir: the repo's .git matches, as devvm always knows that path.
func (g GitUser) warning(vm vmname.VM) msg.M {
	values := make([]string, 0, len(g.Keys))
	for _, k := range g.Keys {
		v := g.Name
		if k == "user.email" {
			v = g.Email
		}
		values = append(values, k+"="+strconv.Quote(v))
	}
	conds := make([]string, 0, len(g.Undecided))
	for _, c := range g.Undecided {
		conds = append(conds, strconv.Quote(c))
	}
	c, keys, v := strings.Join(conds, " "), strings.Join(g.Keys, " "), strings.Join(values, " ")
	if !g.RepoRead {
		return msg.GitIdentityUndecidedUnread(c, len(g.Keys), g.RepoGitdir, keys, v, vm)
	}
	return msg.GitIdentityUndecided(c, len(g.Keys), keys, v, vm)
}

// gitIdentity is the user.name and user.email a VM's git gets for the
// project folder dir, and git runs in no folder a VM can write for them:
// the repo's own, its config read by devvm with no link followed
// (gitrepo.Identity); else yours (hostgit.UserConfigsIn), with your
// includes followed by devvm and only the includeIf conditions it decides
// from paths it knows followed. devvm looks up no path a VM wrote that
// leads out of dir (safefile.Fenced), and names the includes it didn't
// follow whose files would have set a key (GitUser.Undecided).
func gitIdentity(ctx context.Context, dir string) GitUser {
	fence := safefile.OpenFenced(dir)
	defer func() { _ = fence.Close() }()
	return identityIn(ctx, fence, dir)
}

// identityIn is gitIdentity with fence, which fences dir.
func identityIn(ctx context.Context, fence *safefile.Fenced, dir string) GitUser {
	keys := []string{"user.name", "user.email"}
	got, read, where := gitrepo.Identity(ctx, fence, dir, keys...)
	var mine []string
	for _, k := range keys {
		if _, ok := got[k]; !ok {
			mine = append(mine, k)
		}
	}
	g := GitUser{RepoRead: read}
	if where != nil {
		g.RepoDir, g.RepoGitdir = where.Top, hostgit.GitdirQuoted(where.Top)
	}
	if len(mine) > 0 {
		l := hostgit.UserConfigsIn(ctx, fence, where, mine...)
		maps.Copy(got, l.Values)
		g.Undecided, g.Keys, g.More, g.Unread = l.Undecided, l.Keys, l.More, l.Unread
	}
	g.Name, g.Email = got["user.name"], got["user.email"]
	return g
}

// stageFile is one file sync sends; from is the host file a copy is of.
type stageFile struct {
	name  string
	mode  int64
	mtime time.Time
	data  []byte
	from  string
}

// stage is the files sync sends, in order; a name added again replaces
// its file.
type stage struct{ files []stageFile }

func (s *stage) index(name string) int {
	return slices.IndexFunc(s.files, func(f stageFile) bool { return f.name == name })
}

func (s *stage) add(f stageFile) {
	if i := s.index(f.name); i >= 0 {
		s.files[i] = f
		return
	}
	s.files = append(s.files, f)
}

func (s *stage) put(name string, mode int64, data []byte) {
	s.add(stageFile{name: name, mode: mode, mtime: time.Now(), data: data})
}

func (s *stage) drop(name string) {
	if i := s.index(name); i >= 0 {
		s.files = slices.Delete(s.files, i, i+1)
	}
}

// copy adds the host file at path, with its mode and time, if it's a
// file: never a link to one, which is an error, as it became one since its
// caller looked.
func (s *stage) copy(name, path string) error {
	if fi, err := os.Lstat(path); err != nil || fi.IsDir() {
		return nil // nothing to copy
	}
	f, err := safefile.Open(path, safefile.Opts{})
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data, err := f.ReadAll(storeFileMax)
	if err != nil {
		return err
	}
	s.add(stageFile{name: name, mode: int64(f.Info.Mode().Perm()), mtime: f.Info.ModTime(), data: data, from: path})
	return nil
}

// isThere reports whether there's a file, a folder or a link at p, one that
// leads nowhere included.
func isThere(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().Type()&^(fs.ModeSymlink|fs.ModeDir) == 0
}

// tar returns the files as a tar stream.
func (s *stage) tar() ([]byte, error) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range s.files {
		h := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: f.mtime, Typeflag: tar.TypeReg}
		if err := w.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
