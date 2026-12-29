package lima

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/daemon"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/seatbelt"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmlog"
	"github.com/devvmhq/devvm/internal/vmname"
)

// limaHost is the host's address on Lima's user-mode network
// (host.lima.internal), with vz and with QEMU: host loopback as a guest
// reaches it. An address, not the name, so a chroot with its own
// /etc/hosts reaches it too.
const limaHost = "192.168.5.2"

// limaHostName is limaHost's name in every Lima guest.
const limaHostName = "host.lima.internal"

// The consoles' logs a VM's kernel writes to, in its Lima folder: QEMU's
// serial port, and vz's virtio console.
const (
	serialLog  = "serial.log"
	serialvLog = "serialv.log"
)

// haPIDFile is the pid file of the VM's hostagent, in Lima's own folder
// for it.
func (l *Lima) haPIDFile(vm vmname.VM) string { return filepath.Join(l.Dirs.LimaVM(vm), "ha.pid") }

// vmLogs are the logs Lima's processes write in the VM's Lima folder as it
// runs, each started anew by its start and written at its writer's own
// offset (backend.Run.Logs): the serial consoles' (serial.log, and
// serialv.log and serialp.log, Lima's other consoles), which QEMU or
// Apple's Virtualization framework writes and the VM's root reaches
// through /dev/hvc0 and the others, and the hostagent's output, which
// carries QEMU's errors too. The hostagent's error log and the consoles'
// hold the proxy's password at its start (redactLog), and a console's
// again at each reboot inside the VM, which QEMU carries out in place
// (vz ends the VM): the keeper replaces what they gain as they grow
// (redact.In), and a rotation's copy has it replaced too.
func (l *Lima) vmLogs(vm vmname.VM) []string {
	dir := l.Dirs.LimaVM(vm)
	var out []string
	for _, name := range []string{serialLog, serialvLog, "serialp.log", "ha.stdout.log", "ha.stderr.log"} {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// Start starts a stopped VM as w wants it, confined as c asks, and
// returns once it answers over ssh. A running VM is left as it is.
//
// What differs of w and c is changed in one limactl edit, none when
// nothing does: any edit gives the VM new ssh host keys at its next boot.
// The VM's guest environment (Lima's env:, written to /etc/environment on
// every boot) is c.Env, plus, for NetProxy, the proxy's address in
// HTTP_PROXY and HTTPS_PROXY (and lowercase), its password written into
// lima.yaml by devvm, never in limactl's arguments.
func (l *machines) Start(ctx context.Context, vm vmname.VM, w backend.Want, c backend.Confinement) error {
	return boot(ctx, l, vm, &w, w.Kernel, c)
}

// start is Start, for a project VM (w set, booting its Kernel) or a
// build's VM (w nil: its config is left as it was made, but for c's), a
// slim one booting the kernel it came with.
func (l *machines) start(ctx context.Context, vm vmname.VM, w *backend.Want, c backend.Confinement) error {
	var k backend.Kernel
	if w != nil {
		k = w.Kernel
	}
	return boot(ctx, l, vm, w, k, c)
}

// boot is start, a slim VM booting the kernel k (zero for the one it
// came with): a slim build VM's, its spec's. It reads the VM's config, and
// writes files of its folder itself (remake), so a killed devvm's limactl
// edit that still writes there is waited for first.
func boot(ctx context.Context, l *machines, vm vmname.VM, w *backend.Want, k backend.Kernel, c backend.Confinement) error {
	in, stopped, running, err := ready(ctx, l, vm, w)
	if err != nil || running {
		return err
	}
	// A slim VM's root, modules and layers disks, made again from their files
	// before anything of Lima's reads them, and the kernel it boots.
	if err := (slimDisks{l.Lima}).remake(ctx, in, stopped, k); err != nil {
		return err
	}
	sshPort := c.SSHPort
	if sshPort == 0 && c.Net != backend.NetDirect {
		// A build VM's, chosen as a VM's are and held until its hostagent
		// has it, so no VM's forwarder takes it first (on macOS its
		// profile names it too). Never the port its clone kept from its
		// image, so configure always edits the new one in.
		var release func()
		if sshPort, release, err = l.Ports.Build(ctx, vm, in.Config.SSH.LocalPort); err != nil {
			return err
		}
		defer release()
	}
	// Its project folder mounted again with its new cache mode once it
	// runs, or, started again after that failed (RemountError), checked.
	remount := w != nil && cacheChanges(in, *w)
	check := remount || w != nil && w.CheckCache && w.Project != "" && w.ProjectCache != "" && in.ninep()
	if err := configure(ctx, l.Lima, in, w, c, sshPort); err != nil {
		return err
	}
	// Its profile, wrapper and records: the user's alone.
	for _, d := range []string{l.Dirs.Run(), l.Dirs.VM(vm).Run()} {
		if err := state.PrivateDir(d); err != nil {
			return err
		}
	}
	// It forwards the agent its config now says.
	forwarding := in.backend().AgentForwarding
	if w != nil {
		forwarding = w.AgentForwarding
	}
	// Pins hold only where QEMU serves the folder, from its namespace.
	if !c.Pins.Empty() && (l.pinSupport() != backend.Native || in.Config.MountType != "" && in.Config.MountType != "9p") {
		return msg.BackendLacks(Name, string(backend.FeatureReadOnlyPaths), vm.String())
	}
	cmd := l.limactl(ctx, "start", "--tty=false", vm.String())
	files := filesOf(in, w, cmd.Path)
	if l.OS == "darwin" && c.Net != backend.NetDirect {
		// The sandbox opens Lima's own files to it, and it runs in the
		// VM's Lima folder, which the sandbox opens, as devvm's data
		// folder is closed to it.
		if files.Install, err = install(ctx, l.Lima); err != nil {
			return err
		}
		if err := networksFile(ctx, l.Lima); err != nil {
			return err
		}
		cmd.Dir = l.Dirs.LimaVM(vm)
	}
	wrap, env, err := l.confine(vm, c, sshPort, forwarding, files)
	if err != nil {
		return err
	}
	if len(wrap) > 0 {
		// sandbox-exec runs limactl by its path.
		cmd.Args = append(slices.Clone(wrap), append([]string{cmd.Path}, cmd.Args[1:]...)...)
		cmd.Path = wrap[0]
	}
	cmd.Env = setEnv(cmd.Env, env...)
	defer l.redactLog(vm)
	// A VM that installs its DKMS modules again as it boots, building them
	// for a new kernel, takes minutes, and the status line says why.
	step := msg.Starting(shown(ctx, vm))
	if k.Rebuild {
		step = msg.StartingDkms(shown(ctx, vm))
	}
	started := time.Now()
	ran, err := l.startPinned(ctx, vm, func() error { return l.Runner.Run(ctx, step, cmd) }, c.Net, started)
	if err != nil {
		return err
	}
	if ran != nil {
		if err := l.degraded(ctx, in, c.AgentSocket, started); err != nil {
			return err
		}
	}
	if check {
		return remountProject(ctx, l, vm, *w, remount)
	}
	return nil
}

// networksFile has Lima make networks.yaml in its home's _config when it
// isn't there: Lima's defaults for its named networks, which a home's
// first start makes and no later one changes. A sandboxed start can't make
// it, as the sandbox lets no VM's Lima process write _config, which holds
// Lima's login key and settings that every VM's start reads. Tools' builds
// start side by side, so one makes it and the others wait until it's whole.
func networksFile(ctx context.Context, l *Lima) error {
	select {
	case l.networks <- struct{}{}:
		defer func() { <-l.networks }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if _, err := os.Lstat(filepath.Join(l.Dirs.Lima, "_config", "networks.yaml")); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := l.Runner.Output(l.limactl(ctx, "network", "list")); err != nil {
		return fmt.Errorf("limactl network list: %w", err)
	}
	return nil
}

// ready readies the VM for a start, as w wants it (nil for a build VM's,
// or devvm limactl's, which leave its config as it is), before anything of
// Lima's reads its disks, and returns it as limactl list has it, and
// whether it's stopped, or running, when there's nothing to start. It
// waits for a killed devvm's limactl edit that still writes the VM's
// folder, refuses Lima's global configs, a network of the VM's own and
// more disks and shared folders than its driver has room for, and stops a
// broken VM with --force.
func ready(ctx context.Context, l *machines, vm vmname.VM, w *backend.Want) (in instance, stopped, running bool, err error) {
	if err := l.checkGlobalConfigs(); err != nil {
		return in, false, false, err
	}
	if err := (instanceLock{l.Lima, vm}).settle(ctx); err != nil {
		return in, false, false, err
	}
	if in, err = l.inspect(ctx, vm); err != nil {
		return in, false, false, err
	}
	// devvm never gives a VM a network of its own: one would reach
	// around the proxy.
	if len(in.Config.Networks) > 0 {
		return in, false, false, msg.VMHasNetworks(filepath.Join(l.Dirs.LimaVM(vm), "lima.yaml"), vm)
	}
	if backend.Status(in.Status) == backend.StatusRunning {
		return in, false, true, nil
	}
	if err := checkDevices(l.Lima, in, w); err != nil {
		return in, false, false, err
	}
	// A driver left running without its hostagent (a start cut short
	// on a slow host) holds the VM's disk, so a new one can't start:
	// it's stopped with --force first. So is a VM on macOS whose ha.pid
	// names a process that isn't its hostagent (pidfiles.go), such as one
	// given the pid of a hostagent that ended with its files locked: Lima
	// takes it for a hostagent that doesn't answer and its start refuses
	// the VM, and the stop signals nothing then, only taking them off. So
	// is one whose recorded hostagent runs though Lima took it for stopped
	// (instance.recorded), whose stop kills that hostagent.
	stopped = backend.Status(in.Status) == backend.StatusStopped
	broken := backend.Status(in.Status) == statusBroken
	if broken && (in.recorded || in.DriverPID != 0 && in.HostAgentPID == 0 || in.HostAgentPID != 0 && (vmPIDs{l.Lima, vm}).none()) {
		if err := l.stop(ctx, vm, "--force"); err != nil {
			return in, false, false, err
		}
		stopped = true
	}
	return in, stopped, false, nil
}

// startPinned runs run, the VM's limactl start, under its pid lock
// (vmPIDs.lock), which limactl doesn't get, as its hostagent runs on:
// first its pid files are taken off (vmPIDs.clear), the hostagent that
// limactl starts is watched for as its child while it runs
// (vmPIDs.watch), and once it has ended that hostagent is recorded
// (recordStart), whether it started fully or not, as a VM that started
// degraded runs on. No other devvm's pin, stop or clear comes between.
// ran is limactl's error, and err the lock's, the clear's, or the
// record's after a start that didn't fail, as one that did is its
// caller's to explain. since is when it started.
func (l *machines) startPinned(ctx context.Context, vm vmname.VM, run func() error, n backend.Net, since time.Time) (ran, err error) {
	p := vmPIDs{l.Lima, vm}
	release, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// Another devvm's start, which held the lock first, may have started
	// it on the hostagent it recorded: its record stays, and limactl start,
	// which would start none, isn't run.
	if p.recorded() {
		return nil, nil
	}
	// The record of its last start: "<hostagent's pid> <net>".
	if err := os.Remove(l.Dirs.VM(vm).Started()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := p.clear(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	got := p.watch(since, done)
	ran = run()
	close(done)
	if err := l.recordStart(vm, n, <-got); err != nil && ran == nil {
		return nil, err
	}
	return ran, nil
}

// redactLog takes proxy passwords out of the VM's hostagent log and its
// serial consoles' logs, once limactl start has ended, started or not. The
// hostagent logs a proxy variable's value, password and all, as it reads
// it at its start (the limactl comment says when), and Lima's boot scripts
// trace the commands that write the guest's environment to its console,
// the proxy URL among them, before the start ends. Those logs are Lima's,
// outside devvm's run log. Each password becomes as many "*" in place, so
// the hostagent or QEMU, which keeps writing to the file at its own
// offset, goes on where it was.
func (l *machines) redactLog(vm vmname.VM) {
	dir := l.Dirs.LimaVM(vm)
	serial, _ := filepath.Glob(filepath.Join(dir, "serial*.log"))
	for _, path := range append([]string{filepath.Join(dir, "ha.stderr.log")}, serial...) {
		if err := vmlog.Redact(path); err != nil {
			l.Warn(msg.LimaLogUnredacted(path, err.Error()).Because(err))
		}
	}
}

// degraded decides on a start Lima reported as failed. Lima reports that
// for a VM that's running but degraded (one of its own boot scripts
// failed), which is usable: carry on with a warning. Unless it doesn't
// answer over ssh: then it never booted (QEMU can keep running a guest
// stuck in its firmware), and it's stopped. Its check carries agent, the
// start's. A slim VM (as was, its config before the start) that isn't
// running powered itself off, as its initrd and shim do on any failure,
// with why on its console, which the error names when this start, begun
// at started, wrote it: one that failed before the guest booted left the
// last boot's. A slim VM whose boot this start wrote why it stopped, or
// that didn't answer ssh and was stopped, is a backend.NoBootError, so a
// start that moved it to another kernel can fall back to the one it had;
// a start that failed before the guest booted isn't. Its DiskFull and
// FilesFull say what the console said of a full disk (consoleSaysFull).
func (l *machines) degraded(ctx context.Context, was instance, agent string, started time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	vm := was.Name
	slim := len(slimNamed(was)) > 0
	noBoot := func(m msg.M) error {
		if slim {
			return &backend.NoBootError{Err: backend.Logged(m)}
		}
		return backend.Logged(m)
	}
	in, err := l.inspect(ctx, vm)
	if err != nil || backend.Status(in.Status) != backend.StatusRunning {
		console := slimDisks{l.Lima}.console(was)
		// Only a boot that wrote why it stopped is the kernel's to blame:
		// a start that failed on this machine wasn't one, and nor is a
		// boot whose disk was full.
		if fi, err := os.Stat(console); err == nil && slim && fi.Size() > 0 && !fi.ModTime().Before(started) {
			full, files := consoleSaysFull(console)
			return &backend.NoBootError{Err: backend.Logged(msg.SlimBootFailed(console, vm)), DiskFull: full, FilesFull: files}
		}
		return backend.Logged(msg.StartFailed(vm))
	}
	sctx, cancel := context.WithTimeout(ctx, l.SSHTimeout)
	defer cancel()
	if err := l.Exec(sctx, vm, []string{"true"}, backend.ExecOpts{Agent: agent}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if l.OS == "darwin" && slim {
			err = slimDisks{l.Lima}.stopVM(ctx, was, true)
		} else {
			err = l.stop(ctx, vm, "--force")
		}
		m := msg.StartNoSSH(filepath.Join(l.Dirs.LimaVM(vm), "serial*.log"), vm)
		if err != nil {
			// Not stopped, so not one a start can boot on another kernel.
			return backend.Logged(m.Because(err))
		}
		return noBoot(m)
	}
	l.Warn(msg.StartedWithWarnings(vm))
	return nil
}

// signalsOnly is the profile an open VM's limactl start runs under on
// macOS: everything but a signal to any process but its own and its
// children, which Lima's start logs and goes on past.
const signalsOnly = "(version 1)(allow default)(deny signal)(allow signal (target self))(allow signal (target children))"

// systemFirst is path, a PATH, with macOS's own program folders first, which
// the sandbox opens. So Lima runs macOS's ssh and not one of yours, such as
// Homebrew's, whose files the sandbox closes. What macOS doesn't have is
// still found on path.
func systemFirst(path string) string {
	const system = "/usr/bin:/bin:/usr/sbin:/sbin"
	if path == "" {
		return system // no empty entry, which is the folder it runs in
	}
	return system + ":" + path
}

// confine returns how limactl start runs confined: the command it runs
// under (sandbox-exec and its profile, which opens s's to it; none), and
// the environment it adds (KEY=value, or a bare KEY to remove).
func (l *machines) confine(vm vmname.VM, c backend.Confinement, sshPort int, forwarding bool, s sandboxFiles) (wrap, env []string, err error) {
	// Lima's processes forward the agent they find at start: the VM's
	// own, or none (limactl gives it none).
	agent := c.AgentSocket
	if agent != "" {
		env = append(env, "SSH_AUTH_SOCK="+agent)
	}
	// A VM on Lima's own network without devvm's proxy gets the host's
	// proxy settings from Lima (propagateProxyEnv), which limactl
	// otherwise runs without.
	if c.Net == backend.NetDirect && !c.GuestProxy() {
		for _, k := range backend.ClientProxyVars() {
			if v := l.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	switch l.OS {
	case "darwin":
		if c.Net == backend.NetDirect {
			// Unconfined, an open VM's included: a profile that limits only
			// signals (signalsOnly), so Lima's start, which SIGKILLs what
			// vz.pid names when ha.pid's process has gone, signals nothing
			// a process an earlier confined run left in its sandbox puts
			// there (pidfiles.go). Its guest reaches devvm's proxy on host
			// loopback as Lima's network has it (proxyURL).
			return []string{seatbelt.Exec, "-p", signalsOnly}, env, nil
		}
		// Its own temp folder, emptied of an earlier start's: the
		// sandbox opens it alone of the run folder.
		s.VM, s.LimaHome, s.LimaDir, s.Temp, s.Open = vm, l.Dirs.Lima, l.Dirs.LimaVM(vm), limaTemp(l.Dirs, vm), l.SandboxOpen
		if err := os.RemoveAll(s.Temp); err != nil {
			return nil, nil, err
		}
		if err := state.PrivateDir(s.Temp); err != nil {
			return nil, nil, err
		}
		env = append(env, "TMPDIR="+s.Temp+"/", "PATH="+systemFirst(os.Getenv("PATH")), "SSH")
		p, err := newProfile(s)
		if err != nil {
			return nil, nil, err
		}
		p.SSHPort = sshPort
		switch c.Net {
		case backend.NetProxy:
			p.ProxyPort = c.ProxyPort
			if !forwarding {
				agent = ""
			}
			p.AgentSocket = agent
		case backend.NetNone:
			p.AgentSocket = agent
		case backend.NetInternet:
			// A build's own proxy, behind a company proxy (buildproxy.go).
			p.Internet, p.ProxyPort = true, c.ProxyPort
		case backend.NetDirect:
			// Unconfined: returned above.
		}
		if err := writeProfile(l.Dirs.VM(vm).Profile(), p); err != nil {
			return nil, nil, err
		}
		return []string{seatbelt.Exec, "-f", l.Dirs.VM(vm).Profile()}, env, nil
	case "linux":
		qenv, err := l.qemuEnv(vm, c)
		return nil, append(env, qenv...), err
	}
	return nil, nil, msg.LimaHostUnsupported(l.OS)
}

// qemuEnv is the environment a Linux host's start gives Lima, so its QEMU
// runs through devvm's wrapper (qemu.go): its network as c's tier says,
// and c's pins, or none. vm's connections to the proxy hold its slots
// (paths.VM.Proxy's .slots).
func (l *machines) qemuEnv(vm vmname.VM, c backend.Confinement) ([]string, error) {
	w, err := writeWrapper(l.Dirs.QEMUWrapper(), l.Self, l.Arch)
	if err != nil {
		return nil, err
	}
	env := []string{qemuEnvVar(l.Arch) + "=" + w}
	switch c.Net {
	case backend.NetDirect, backend.NetInternet:
		// QEMU can't keep the internet and drop host loopback. An open
		// VM's guest reaches devvm's proxy as host loopback (proxyURL).
		env = append(env, NetEnv+"="+netOpen, GuestFwdEnv)
	case backend.NetProxy:
		env = append(env, NetEnv, GuestFwdEnv+"="+guestFwdCmd(l.Self, "127.0.0.1:"+strconv.Itoa(c.ProxyPort), l.Dirs.VM(vm).Proxy(".slots")))
	case backend.NetNone:
		env = append(env, NetEnv, GuestFwdEnv) // nothing forwarded
	}
	if c.Pins.Empty() {
		return append(env, PinsEnv), nil
	}
	pins, err := encodePins(c.Pins)
	if err != nil {
		return nil, err
	}
	return append(env, PinsEnv+"="+pins), nil
}

// configure edits a stopped VM's config (in, as limactl list has it) to
// match what w wants of it (wantEdits; nothing for nil) and how it starts
// with c and sshPort (startSets), in one edit and only where it doesn't
// already, then fills in the proxy's password.
func configure(ctx context.Context, l *Lima, in instance, w *backend.Want, c backend.Confinement, sshPort int) error {
	var opts []string
	if w != nil {
		var err error
		if opts, err = wantEdits(in, *w); err != nil {
			return err
		}
	}
	sets, fill := l.startSets(in.Config, c, sshPort)
	opts = append(opts, sets...)
	if len(opts) == 0 {
		return nil
	}
	vm := in.Name
	if err := l.edit(ctx, vm, opts...); err != nil {
		return err
	}
	if fill {
		return l.fillPassword(vm, c)
	}
	return nil
}

// passwordStandIn stands for the proxy's password in the edit that sets
// the VM's environment: limactl's arguments are visible to other users, so
// devvm writes the password into the VM's lima.yaml itself (fillPassword).
const passwordStandIn = "devvm-proxy-password" //nolint:gosec // a stand-in, no password

// startSets returns the --set edits that make a VM's config match how it
// starts, none when it already does: an edit gives the VM new ssh host keys
// at its next boot (cloud-init sees a new instance). fill reports that the
// edits hold passwordStandIn for fillPassword to replace.
func (l *machines) startSets(cfg *config, c backend.Confinement, sshPort int) (opts []string, fill bool) {
	var sets []string
	if sshPort != 0 && cfg.SSH.LocalPort != sshPort {
		sets = append(sets, ".ssh.localPort="+strconv.Itoa(sshPort))
	}
	if env := l.guestEnv(c); !maps.Equal(env, cfg.Env) && (len(env) > 0 || len(cfg.Env) > 0) {
		if len(env) == 0 {
			sets = append(sets, "del(.env)")
		} else {
			stand := c
			stand.ProxyPassword = redact.NewSecret(passwordStandIn)
			sets = append(sets, ".env = "+yqJSON(l.guestEnv(stand)))
			fill = c.GuestProxy()
		}
	}
	// The host's own proxy settings only for a VM on Lima's own network
	// without devvm's proxy: Lima writes them into the guest's
	// /etc/environment, which a build VM's image would keep, password and
	// all (its scripts get them on their input instead: buildproxy.go),
	// and a project VM goes through devvm's proxy, which goes through the
	// company proxy itself.
	direct := c.Net == backend.NetDirect && !c.GuestProxy()
	propagates := cfg.PropagateProxyEnv == nil || *cfg.PropagateProxyEnv
	if !direct && propagates {
		sets = append(sets, ".propagateProxyEnv=false")
	} else if direct && !propagates {
		sets = append(sets, ".propagateProxyEnv=true")
	}
	// Names resolve in the proxy. On Linux restrict=on drops Lima's DNS
	// too, so lookups would time out; on macOS Lima's host resolver binds
	// loopback ports, which the sandbox denies (seatbelt.go). The guest's
	// one name server is its own loopback (Confinement.Resolver), which
	// its programs ask directly (guest/sync.sh), so with nothing listening
	// there a lookup fails at once. A build with the internet on macOS
	// runs in the sandbox too, so its resolver is off as well, and the
	// guest asks the name servers Lima's network gives it.
	dns := c.Resolver()
	noDNS := dns != ""
	off := noDNS || l.OS == "darwin" && c.Net == backend.NetInternet
	resolver := cfg.HostResolver.Enabled == nil || *cfg.HostResolver.Enabled
	switch {
	case off && resolver:
		sets = append(sets, ".hostResolver.enabled=false")
	case !off && !resolver:
		sets = append(sets, "del(.hostResolver)")
	}
	switch {
	case noDNS && !slices.Equal(cfg.DNS, []string{dns}):
		sets = append(sets, ".dns="+yqJSON([]string{dns}))
	case !noDNS && len(cfg.DNS) > 0:
		sets = append(sets, "del(.dns)")
	}
	// Lima forwards no port: devvm's forwarder does (ports.go).
	if !forwardsNone(cfg.PortForwards) {
		sets = append(sets, noForwardsSet())
	}
	for _, s := range sets {
		opts = append(opts, "--set", s)
	}
	return opts, fill
}

// guestEnv is the VM's guest environment as c has it: c.Env, and where
// the guest's proxy settings name devvm's proxy (GuestProxy), its
// address. An open VM reaches this machine as Lima's network has it
// (host.lima.internal) without the proxy, which can't resolve that name:
// its NO_PROXY names it.
func (l *machines) guestEnv(c backend.Confinement) map[string]string {
	env := maps.Clone(c.Env)
	if env == nil {
		env = map[string]string{}
	}
	if !c.GuestProxy() {
		return env
	}
	u := l.proxyURL(c)
	for _, k := range backend.GuestProxyVars() {
		env[k] = u
	}
	if c.Net == backend.NetDirect {
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			if v, ok := env[k]; ok {
				env[k] = v + "," + limaHostName + "," + limaHost
			}
		}
	}
	return env
}

// fillPassword replaces the proxy URL with passwordStandIn in the VM's
// lima.yaml, as limactl edit wrote it, with the real one: the file, unlike
// a process's arguments, is the user's alone (devvm writes it 0600).
func (l *machines) fillPassword(vm vmname.VM, c backend.Confinement) error {
	path := filepath.Join(l.Dirs.LimaVM(vm), "lima.yaml")
	// In the VM's Lima folder, which its hostagent writes: never a link or
	// a FIFO, and at most a template's size, as it's base.yaml with
	// devvm's settings.
	data, err := safefile.Read(path, templateMax, safefile.Opts{})
	if err != nil {
		return err
	}
	stand := c
	stand.ProxyPassword = redact.NewSecret(passwordStandIn)
	from, to := l.proxyURL(stand), l.proxyURL(c)
	// The URL goes into YAML as it is: only characters no YAML scalar
	// treats specially.
	if strings.Trim(to, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~%:/@") != "" {
		return fmt.Errorf("lima: %s: the proxy's URL can't go into lima.yaml", vm)
	}
	if !bytes.Contains(data, []byte(from)) {
		return fmt.Errorf("lima: %s: lima.yaml has no proxy settings to fill in", vm)
	}
	return state.WriteFile(path, bytes.ReplaceAll(data, []byte(from), []byte(to)))
}

// proxyURL is devvm's proxy as the guest reaches it, with the VM's
// password: the host's address on Lima's network and the proxy's own port
// on macOS, and for an open VM (NetDirect), whose user-mode network
// reaches host loopback there on Linux too; else on Linux QEMU's guestfwd
// address.
func (l *machines) proxyURL(c backend.Confinement) string {
	if l.OS == "darwin" || c.Net == backend.NetDirect {
		return backend.ProxyURL(limaHost, c.ProxyPort, c.ProxyPassword)
	}
	return backend.ProxyURL(guestFwdHost, guestFwdPort, c.ProxyPassword)
}

// recordStart notes the hostagent Lima started for the VM, which a
// confined start started confined (a process can't leave its sandbox).
// On macOS it's spawned, the child of devvm's own limactl start that the
// start's watch found, by its pid and start, never what ha.pid says.
// Elsewhere, and on macOS when the watch found none, it's the pid ha.pid
// names (readPIDFile), which on macOS only Running goes by (unverified).
// Its caller holds the VM's pid lock (vmPIDs.lock).
func (l *machines) recordStart(vm vmname.VM, n backend.Net, spawned [2]string) error {
	if l.OS == "darwin" && spawned[0] != "" {
		return state.WriteFile(l.Dirs.VM(vm).Started(), fmt.Appendf(nil, "%s %d %s\n", spawned[0], n, spawned[1]))
	}
	b, _, err := readPIDFile(l.haPIDFile(vm))
	if errors.Is(err, os.ErrNotExist) {
		return nil // no hostagent to record: Running says it's not confined
	} else if err != nil {
		return err
	}
	rec := fmt.Appendf(nil, "%s %d", strings.TrimSpace(string(b)), n)
	if l.OS == "darwin" {
		// The watch found no hostagent: ha.pid's pid, for Running alone,
		// " -" saying no stop goes by it (vmPIDs.find).
		rec = append(rec, " -"...)
	}
	return state.WriteFile(l.Dirs.VM(vm).Started(), append(rec, '\n'))
}

// startRecord is what the VM's last start recorded (recordStart), in its
// run folder, which no sandbox opens: "<pid> <net>", and on macOS
// " <its start>" (start), the hostagent devvm's start started, by which
// it's found (vmPIDs.find), or " -" when the start's watch found none and
// the pid is ha.pid's, which only Running goes by (unverified).
type startRecord struct {
	pid, net, start string
	unverified      bool
}

// pidOf is the pid the record names.
func (r startRecord) pidOf() (int, bool) {
	n, err := strconv.Atoi(r.pid)
	return n, err == nil && n > 0 && strconv.Itoa(n) == r.pid
}

// readStartRecord reads the start record at path, a VM's
// (paths.VM.Started); os.ErrNotExist when there's none.
func readStartRecord(path string) (startRecord, error) {
	b, err := os.ReadFile(path) //nolint:forbidigo,gosec // the start record in the VM's run folder, outside lima-tmp, the only part of it a hostagent writes
	if err != nil {
		return startRecord{}, err
	}
	f := append(strings.Fields(string(b)), "", "", "")
	if f[2] == "-" {
		return startRecord{pid: f[0], net: f[1], unverified: true}, nil
	}
	return startRecord{pid: f[0], net: f[1], start: f[2]}, nil
}

// Running reads the VM's hostagent's pid file, its lifeline: the process
// that runs the VM and its network, which Lima removes when the VM stops.
// Each start writes it anew, so the pid it holds and when it was written
// are the start's ID. The VM is confined when it runs on the hostagent
// Start started with NetProxy (recordStart): anything else (limactl
// start) is a new hostagent, unconfined.
//
// ha.pid is the sandbox's to write, so it's read never through a link,
// never waiting on a FIFO, and only when it's short (readPIDFile).
func (l *machines) Running(_ context.Context, vm vmname.VM) (backend.Run, error) {
	r := backend.Run{Lifeline: l.haPIDFile(vm), Logs: l.vmLogs(vm)}
	ha, fi, err := readPIDFile(r.Lifeline)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	} else if err != nil {
		return r, err
	}
	pid := strings.TrimSpace(string(ha))
	r.ID = pid + " " + fi.ModTime().UTC().Format(time.RFC3339Nano)
	if l.OS == "linux" {
		r.ReadOnly, r.Mounted = qemuMounts(filepath.Join(l.Dirs.LimaVM(vm), "qemu.pid"))
	}
	rec, err := readStartRecord(l.Dirs.VM(vm).Started())
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	} else if err != nil {
		return r, err
	}
	p, err := strconv.Atoi(pid)
	if err != nil || strconv.Itoa(p) != rec.pid || rec.net != strconv.Itoa(int(backend.NetProxy)) {
		return r, nil //nolint:nilerr // an unreadable pid is no hostagent of devvm's
	}
	r.Confined = daemon.Alive(p)
	return r, nil
}

// ProxyURL is devvm's proxy as a VM started with c reaches it.
func (l *machines) ProxyURL(c backend.Confinement) string {
	if !c.GuestProxy() {
		return ""
	}
	return l.proxyURL(c)
}
