package lima

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"text/template"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/seatbelt"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// profile is what a VM's Seatbelt profile allows its Lima hostagent, the
// process that runs the VM and its user-mode network, and the limactl
// start that runs it. Every path is as Seatbelt sees it, its links
// resolved (newProfile).
type profile struct {
	// Internet: everything but the host's loopback (image builds).
	// Otherwise nothing but what's below.
	Internet bool
	// LimaHome is devvm's Lima home, whose listing limactl reads, and
	// whose _config holds Lima's login key.
	LimaHome string
	// LimaDir is the VM's folder in Lima's home: its disk, its logs, its
	// serial consoles and the unix sockets (ssh's control socket, VZ's
	// network socket, the hostagent's own) Lima uses.
	LimaDir string
	// Disks are the folders of the VM's own disks in Lima's _disks (a
	// slim VM's root, modules and layers), which Lima converts in place
	// at each start.
	Disks []string
	// Limactl is the limactl run, by its real path (none when it wasn't
	// found, which the start then fails on), and the real limactl beside
	// each of Lima's libexec folders, which a wrapper on PATH runs. Lima is
	// the folders of Lima's own files (limaInstall).
	Limactl []string
	Lima    []string
	// Temp is the hostagent's temp folder, its TMPDIR (limaTemp),
	// where it makes the VM's cloud-init disk.
	Temp string
	// Fixed are the files of LimaDir that a start reads as the VM's
	// config, its lima.yaml and the kernel it boots, which only devvm and
	// limactl's own commands outside the sandbox write, so a hostagent the
	// VM took over can't give the VM's next start a mount of your home
	// folder, and the folders the profile opens but the mounts (LimaDir,
	// Temp, Disks), which it can't then remove or swap for a link that
	// would lead devvm's own writes there elsewhere.
	Fixed []string
	// ReadOnly and ReadWrite are the folders the VM mounts: Apple's
	// Virtualization framework shares a folder only with a process that
	// can open it.
	ReadOnly, ReadWrite []string
	// AgentSocket is the ssh-agent Lima's ssh logs in with and forwards;
	// "" for none.
	AgentSocket string
	SSHPort     int // the VM's ssh forward on host loopback
	ProxyPort   int // devvm's proxy on host loopback, the VM's or a build's; 0 for none
}

// The profile keeps a hostagent the VM took over from acting as you
// through another program: it opens nothing through LaunchServices (an app
// it wrote would run outside the sandbox), sends no Apple Event, writes no
// app's preferences, reads no clipboard and signals no process but itself
// and its children.
//
// It denies every network bind but the ssh forward's TCP port and unix
// sockets in LimaDir, so the hostagent forwards no guest port whatever its
// rules say (devvm's forwarder does). Seatbelt matches a bind by its port
// alone, on any address (localhost included), resolves a unix socket's
// path, and can't allow an ephemeral port (0): Lima's host resolver, which
// binds those, is off for every start the profile confines (startSets).
// No DNS from the host's resolver but for a build with the internet, whose
// guest asks Lima's network's own DNS, which asks macOS's resolver
// (mDNSResponder's socket): a confined VM's names resolve in the proxy. A
// build with the internet connects to no other unix socket of the host's,
// such as Docker's or an SSH agent's.
//
// It denies every file's contents but the system's (not /usr/local, which
// holds Homebrew's data on an Intel Mac), Lima's own and the VM's
// (LimaDir, Disks, Temp, the folders it mounts), so it reads none of your
// other files, devvm's folders (the VM's run folder with its proxy's
// password, other VMs' disks) included, and writes nowhere else. It never
// writes the VM's config in LimaDir, nor removes or replaces the folders
// it opens but the mounts (Fixed), nor makes a file in LimaDir whose name
// ends in .drv.pid, in any case, which Lima's forced stop, delete and edit
// SIGKILL the pid of (driverPIDFiles), nor changes a file's flags, ACL or
// set-id bits, which keeps .git protection's locks (chflags uchg) on the
// project's files, in rules last, so no folder it mounts opens them again.
// The look of any path (its metadata) stays, as a lookup through the
// system's links reads it, but for a qemu-img outside the folders it
// mounts: Lima runs one it finds on PATH, which can't read its own
// libraries here, and does the work itself when it finds none. A folder of
// that name stays, as a project can be below it, but a link of that name
// doesn't. /etc/resolv.conf is Lima's network's for the queries its DNS
// forwards. Of /dev, only the devices every program reads, its own terminal
// (/dev/tty) and /dev/fd, a process's own descriptors, which a program Lima
// runs opens: your terminals' ptys, which you can read, would give it what
// you type in them. Connecting to a unix socket needs no file rule, only its
// network one.
var profileTmpl = template.Must(template.New("sb").Funcs(template.FuncMap{"sb": seatbelt.String, "path": seatbelt.Path}).Parse(`(version 1)
(allow default)
(deny lsopen)
(deny appleevent-send)
(deny user-preference-write)
(deny mach-lookup (global-name "com.apple.pasteboard.1"))
(deny signal)
(allow signal (target self))
(allow signal (target children))
{{- if .Internet}}
(deny network-outbound (remote ip "localhost:*"))
(deny network-outbound (remote unix-socket))
(allow network-outbound (remote unix-socket (subpath {{sb .LimaDir}})))
(allow network-outbound (remote unix-socket (path-literal "/private/var/run/mDNSResponder")))
{{- else}}
(deny network-outbound)
(allow network-outbound (remote unix-socket (subpath {{sb .LimaDir}})))
{{- with .AgentSocket}}
(allow network-outbound (remote unix-socket (path-literal {{path .}})))
{{- end}}
(deny mach-lookup (global-name "com.apple.dnssd.service"))
{{- end}}
(allow network-outbound (remote ip "localhost:{{.SSHPort}}"))
{{- with .ProxyPort}}
(allow network-outbound (remote ip "localhost:{{.}}"))
{{- end}}
(deny network-bind)
(allow network-bind (local tcp "localhost:{{.SSHPort}}"))
(allow network-bind (local unix-socket (subpath {{sb .LimaDir}})))
(deny file-read* file-write*)
(allow file-read-metadata)
(deny file-read-metadata (require-all (regex #"/qemu-img$") (require-not (vnode-type DIRECTORY))))
(import "dyld-support.sb")
(allow file-read* file-map-executable (subpath "/System") (subpath "/usr") (subpath "/bin") (subpath "/sbin"))
(deny file-read* file-map-executable (subpath "/usr/local"))
(allow file-read* (subpath "/private/etc") (literal "/private/var/run/resolv.conf") (subpath "/private/var/db/timezone"))
(allow file-read* (literal "/dev") (literal "/dev/null") (literal "/dev/zero") (literal "/dev/random") (literal "/dev/urandom") (literal "/dev/tty") (literal "/dev/dtracehelper") (subpath "/dev/fd"))
(allow file-write* (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper") (subpath "/dev/fd"))
{{- range .Limactl}}
(allow file-read* file-map-executable (literal {{sb .}}))
{{- end}}
{{- range .Lima}}
(allow file-read* file-map-executable (subpath {{sb .}}))
{{- end}}
(allow file-read* (literal {{sb .LimaHome}}) (subpath {{sb (print .LimaHome "/_config")}}))
(allow file-read* file-write* (subpath {{sb .LimaDir}}) (subpath {{sb .Temp}}))
{{- range .Disks}}
(allow file-read* file-write* (subpath {{sb .}}))
{{- end}}
{{- range .ReadOnly}}
(allow file-read* file-read-metadata (subpath {{sb .}}))
{{- end}}
{{- range .ReadWrite}}
(allow file-read* file-read-metadata file-write* (subpath {{sb .}}))
{{- end}}
(deny file-write*{{range .Fixed}} (literal {{sb .}}){{end}})
(deny file-write* (require-all (subpath {{sb .LimaDir}}) (regex #"\.[dD][rR][vV]\.[pP][iI][dD]$")))
(deny file-write-flags file-write-acl file-write-setugid)
`))

func (p profile) render() string {
	var b bytes.Buffer
	if err := profileTmpl.Execute(&b, p); err != nil {
		panic(err) // the template and its data are devvm's own
	}
	return b.String()
}

// sandboxFiles is what a start's profile opens to its hostagent beyond
// its network: Lima's home and the VM's folder in it, the VM's own disks'
// names, the limactl it runs (by its path; a name alone when it wasn't
// found), its temp folder and its mounts. The start gives Disks, Limactl
// and Mounts (filesOf); confine the folders.
type sandboxFiles struct {
	VM                      vmname.VM
	LimaHome, LimaDir, Temp string
	Disks                   []string
	Limactl                 string
	Install                 limaInstall
	Mounts                  []mount
	Open                    []string // Lima.SandboxOpen
}

// limaInstall is where Lima's own files are, as limactl info has them:
// the folders of its guest agents and templates (sharePaths), and of its
// plugins and drivers (libexecPaths), each libexec/lima beside the bin
// folder of the limactl that runs. limactl info finds them from the real
// limactl, so they hold even when the limactl on PATH is a wrapper.
type limaInstall struct {
	Share   []string `json:"sharePaths"`
	Libexec []string `json:"libexecPaths"`
}

// install is l's Lima install, as limactl info reports it.
func install(ctx context.Context, l *Lima) (limaInstall, error) {
	out, err := l.Runner.Output(l.limactl(ctx, "info"))
	if err != nil {
		return limaInstall{}, fmt.Errorf("limactl info: %w", err)
	}
	var in limaInstall
	if err := json.Unmarshal(out, &in); err != nil {
		return limaInstall{}, fmt.Errorf("limactl info: %w", err)
	}
	return in, nil
}

// filesOf is what the start of in, as w wants it (nil: as it is), opens to
// its hostagent's sandbox, which runs limactl at limactl: its own disks
// and the mounts it starts with.
func filesOf(in instance, w *backend.Want, limactl string) sandboxFiles {
	s := sandboxFiles{Limactl: limactl}
	if in.Config == nil {
		return s
	}
	for _, d := range in.Config.AdditionalDisks {
		s.Disks = append(s.Disks, d.Name)
	}
	s.Mounts = in.Config.Mounts
	if w != nil {
		s.Mounts, _ = wantMounts(in, *w)
	}
	return s
}

// newProfile is the profile of a start that opens s, every path resolved
// as Seatbelt sees it. A folder that is or resolves to the root, which
// would open the whole disk, is refused, and so is a mount by its device
// and inode (/.vol, platform.VolPath) that isn't the folder at its path in
// the VM, the one path of it devvm knows: Seatbelt matches the folder by
// its path, not /.vol's.
func newProfile(s sandboxFiles) (profile, error) {
	p := profile{LimaHome: paths.Physical(s.LimaHome), LimaDir: paths.Physical(s.LimaDir), Temp: paths.Physical(s.Temp)}
	for _, f := range []string{"lima.yaml", paths.KernelImageFile, paths.KernelInitrdFile, "kernel.cmdline"} {
		p.Fixed = append(p.Fixed, filepath.Join(p.LimaDir, f))
	}
	for _, d := range s.Disks {
		if d == "" || d == "." || d == ".." || filepath.Base(d) != d {
			return profile{}, fmt.Errorf("lima: the sandbox can't open the disk %q", d)
		}
		p.Disks = append(p.Disks, paths.Physical(filepath.Join(disksDir(s.LimaHome), d)))
	}
	// The folders themselves, which a link in their place would lead
	// devvm's own writes (a disk's zeroed head) elsewhere.
	p.Fixed = slices.Concat(p.Fixed, []string{p.LimaDir, p.Temp}, p.Disks)
	if filepath.IsAbs(s.Limactl) {
		p.Limactl = append(p.Limactl, paths.Physical(s.Limactl))
	}
	for _, d := range s.Install.Libexec {
		p.Limactl = append(p.Limactl, paths.Physical(filepath.Join(d, "..", "..", "bin", "limactl")))
	}
	p.Limactl = slices.Compact(slices.Sorted(slices.Values(p.Limactl)))
	for _, d := range append(slices.Clone(s.Install.Share), s.Install.Libexec...) {
		p.Lima = append(p.Lima, paths.Physical(d))
	}
	for _, m := range s.Mounts {
		dir, err := mountFolder(s.VM, m)
		if err != nil {
			return profile{}, err
		}
		if m.writable() {
			p.ReadWrite = append(p.ReadWrite, dir)
		} else {
			p.ReadOnly = append(p.ReadOnly, dir)
		}
	}
	for _, d := range s.Open {
		p.ReadWrite = append(p.ReadWrite, paths.Physical(d))
	}
	for _, d := range slices.Concat([]string{p.LimaHome, p.LimaDir, p.Temp}, p.Disks, p.Lima, p.ReadOnly, p.ReadWrite) {
		if !filepath.IsAbs(d) || filepath.Clean(d) == "/" {
			return profile{}, fmt.Errorf("lima: the sandbox can't open the folder %q", d)
		}
	}
	return p, nil
}

// mountFolder is the folder m mounts, resolved: by its device and inode,
// the folder at its path in the VM, which is its path here
// (projectMount), when that's the same folder.
func mountFolder(vm vmname.VM, m mount) (string, error) {
	if !m.byInode() {
		return paths.Physical(m.Location), nil
	}
	dir := paths.Physical(m.at())
	if !sameFolder(m.Location, dir) {
		return "", msg.SandboxFolderMoved(m.at(), vm)
	}
	return dir, nil
}

// limaTemp is the temp folder (TMPDIR) of a VM's hostagent on macOS in
// its run folder, which d's VM folders hold: the one folder of the run
// folder its profile opens to it.
func limaTemp(d paths.Dirs, vm vmname.VM) string { return filepath.Join(d.VM(vm).Run(), "lima-tmp") }

// sameFolder reports whether a and b are the same folder.
func sameFolder(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil || !fa.IsDir() {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// writeProfile writes a VM's profile into the run folder, owner-only.
func writeProfile(path string, p profile) error {
	return state.WriteFile(path, []byte(p.render()))
}
