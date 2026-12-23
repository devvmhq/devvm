package backend

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/msg"
)

// Share is a folder of the host's that a build VM mounts read-only, which
// the host enforces: the VM's root can't write to it.
type Share struct {
	Dir string // on the host
	At  string // in the VM
}

// validate returns an error unless s's folders are absolute and clean, and
// its place in the VM below /mnt, where nothing of an image is.
func (s Share) validate() error {
	for _, p := range []string{s.Dir, s.At} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("a build VM's share must be of an absolute folder, at one: %q at %q", s.Dir, s.At)
		}
	}
	if filepath.Dir(s.At) != "/mnt" {
		return fmt.Errorf("a build VM's share is in /mnt, not at %q", s.At)
	}
	return nil
}

// The folders of a build VM that devvm-fetch (assets/layers) uses for the
// downloads its script pins. DownloadsAt is where the cached ones are, a
// Share of the build's own; DownloadsDir is where a build leaves what it
// gives back: out/, each file that the network gave it, and used, the names
// of all it took.
const (
	DownloadsAt  = "/mnt/devvm-downloads"
	DownloadsDir = "/var/cache/devvm/downloads"
)

// Downloads is how a build gets the downloads its recipe pins, and gives
// back those that it fetched (internal/pinned's). They change neither the
// image's key nor its bytes, as the build checks each file against its pin
// wherever it came from. A file it can't get here, it downloads, and one
// that can't be kept is left out. What does fail a build is a VM that
// can't make DownloadsDir, or be cleaned of it and the share, as no image
// may keep a trace of them.
type Downloads struct {
	// Dir is the host's folder of cached files that the build VM mounts at
	// DownloadsAt; "" when none that the recipe pins is cached.
	Dir string
	// Take reads a tar stream of DownloadsDir's used and out, made as root
	// in the build VM, which can have written anything there. It's called
	// once for each VM that the build runs in.
	Take func(r io.Reader) error
}

// shares are the shares a build VM mounts for d; none for nil.
func (d *Downloads) shares() []Share {
	if d == nil || d.Dir == "" {
		return nil
	}
	return []Share{{Dir: d.Dir, At: DownloadsAt}}
}

// shares are the shares a build VM mounts for p; none for nil.
func (p *Packages) shares() []Share {
	if p == nil || p.Dir == "" {
		return nil
	}
	return []Share{{Dir: p.Dir, At: PackagesAt}}
}

// Shares are the folders of the host's that s's build VM mounts read-only.
func (s ImageSpec) Shares() []Share { return append(s.Packages.shares(), s.Downloads.shares()...) }

// Shares are the folders of the host's that s's build VM mounts read-only,
// besides Out.
func (s ToolsSpec) Shares() []Share { return s.Downloads.shares() }

// validateShares returns an error unless each of ss is well formed.
func validateShares(ss []Share) error {
	for _, s := range ss {
		if err := s.validate(); err != nil {
			return err
		}
	}
	return nil
}

// mountsAll returns an error naming the first of ss when r's builder can
// mount none, so a build that was given one never runs without it.
func mountsAll(r Steps, ss []Share) error {
	if len(ss) > 0 && !r.MountsShares() {
		return fmt.Errorf("%s can't mount the build's share %s at %s", r.VM(), ss[0].Dir, ss[0].At)
	}
	return nil
}

// downloadsScript is the name the scripts below have in messages.
const downloadsScript = "devvm-downloads"

// openDownloads readies DownloadsDir. Its out/ has no sticky bit: a
// script's steps run as root and as the VM's user, and in a sticky folder
// Linux refuses either's writes to the other's files.
const openDownloads = `set -eu
umask 022
d=` + DownloadsDir + `
rm -rf "$d"
mkdir -p "$d/out"
: > "$d/used"
chmod 666 "$d/used"
chmod 777 "$d/out"
`

// waitShare waits for the share at $at: Lima mounts it at boot, and one
// that failed or came late is mounted again from fstab. One that never
// comes is said in the run log, and the build fetches what it holds.
const waitShare = `i=0 err=
until mountpoint -q "$at"; do
  if [ "$i" -ge 30 ]; then
    echo "devvm: the build's share of devvm's cache didn't mount at $at, so the build fetches what it holds${err:+: $err}" >&2
    break
  fi
  i=$((i + 1))
  err=$(mount "$at" 2>&1) || sleep 1
done
`

// waitDownloads and waitPackages wait for the share of each cache.
const (
	waitDownloads = "at=" + DownloadsAt + "\n" + waitShare
	waitPackages  = "at=" + PackagesAt + "\n" + waitShare
)

// closeDownloads takes out of a build VM whatever openDownloads and the
// share left there, as an image may be made of its disk: DownloadsDir and
// the folder above it once it's empty, the mount, its folder and its line
// in fstab. A process that a layer's script left in the share doesn't keep
// it mounted.
const closeDownloads = `set -eu
d=` + DownloadsDir + ` at=` + DownloadsAt + `
rm -rf "$d"
rmdir "${d%/*}" 2>/dev/null || :
if mountpoint -q "$at"; then umount "$at" 2>/dev/null || umount -l "$at"; fi
[ ! -d "$at" ] || rmdir "$at"
if grep -qs "[[:space:]]${at}[[:space:]]" /etc/fstab; then
  f=$(mktemp)
  awk -v at="$at" '$2 != at' /etc/fstab > "$f"
  cat "$f" > /etc/fstab
  rm -f "$f"
fi
`

// OpenDownloads readies the build's VM for d, before its first script: it
// makes DownloadsDir and waits for d's share. Nothing for nil.
func OpenDownloads(ctx context.Context, r Steps, d *Downloads) error {
	if d == nil {
		return nil
	}
	if len(d.shares()) > 0 {
		return downloadsExec(ctx, r, "sudo", "sh", "-c", openDownloads+waitDownloads)
	}
	return downloadsExec(ctx, r, "sudo", "sh", "-c", openDownloads)
}

// TakeDownloads hands d.Take a tar stream of what the build gives back,
// made as root, after its last script. What fails here is in the run log
// and doesn't fail the build, which has all it needs, unless ctx ended.
// Nothing for nil.
func TakeDownloads(ctx context.Context, r Steps, d *Downloads) error {
	if d == nil || d.Take == nil {
		return nil
	}
	argv := []string{"sudo", "tar", "-c", "-C", DownloadsDir, "used", "out"}
	// With an input, though an empty one, as a layer's script or a --from
	// image can have changed what the login shell prints (takeOut).
	if err := takeOut(ctx, r, argv, strings.NewReader(""), d.Take, msg.ScriptFailed(downloadsScript, r.VM()), takeDrain); err != nil {
		if ctx.Err() != nil {
			return err
		}
		_, _ = fmt.Fprintf(r.Log(), "devvm: not every download that %s made is kept for later builds: %v\n", r.VM(), err)
	}
	return nil
}

// finishDownloads takes what the build gives back (TakeDownloads), then
// takes every trace of d out of its VM.
func finishDownloads(ctx context.Context, r Steps, d *Downloads) error {
	if d == nil {
		return nil
	}
	if err := TakeDownloads(ctx, r, d); err != nil {
		return err
	}
	return downloadsExec(ctx, r, "sudo", "sh", "-c", closeDownloads)
}

// downloadsExec runs argv, one of the scripts above as root, its output to
// the run log. The shell's words are at each call, where the structure test
// finds the script and shellcheck reads it.
func downloadsExec(ctx context.Context, r Steps, argv ...string) error {
	if err := r.Exec(ctx, argv, ExecOpts{Stderr: r.Log()}); err != nil {
		return Logged(msg.ScriptFailed(downloadsScript, r.VM()).Because(err))
	}
	return nil
}
