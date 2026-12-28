package vm

import (
	"archive/tar"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/tools"
)

// homeOut is what reads a VM's home folder: everything on the home
// folder's own filesystem (no mount below it), what the user can't read
// skipped, as a gzipped tar stream. GNU tar's 1 is a file that changed
// while it was read, which the VM's processes do. It holds each entry's
// extended attributes and ACLs (copyHome keeps the user's), an ACL's
// users and groups by number: tar drops a whole ACL that names one the
// new VM lacks, such as a package's, which gives the file's own group
// what the ACL only allowed others. In the C locale, a name is its bytes.
// It leaves ~/.cache out itself, though copyHome would too (homeSkips): a
// file outside it with a hard link in it, as uv and pnpm make, would
// otherwise come as a link to what copyHome drops, and be lost.
const homeOut = "cd ~ && LC_ALL=C tar -czf - --one-file-system --ignore-failed-read --xattrs --acls --numeric-owner --anchored --exclude=./.cache . ; s=$?; [ \"$s\" -le 1 ]"

// homeIn is what puts a saved home folder into a new VM's: only what the
// new home lacks, so a file or folder the image put there, its metadata
// included, stays the image's (GNU tar takes no --no-overwrite-dir with
// it: it's implied), with each entry's mode whatever the umask (-p). It's
// all on the new disk (sync) before devvm deletes the old one.
const homeIn = "cd ~ && LC_ALL=C tar -xzf - --skip-old-files -p --xattrs --acls --warning=no-timestamp && sync"

// homeSkips are the paths in a VM's home, relative to it, that its
// remake doesn't keep, because the new VM's setup writes them itself:
// devvm's own files (its environment, with the tokens' placeholders),
// the ssh key its backend logs in with, the
// agents' links to their mounts (agentLink) and the files copied from
// devvm's store, every agent's logins, whichever agents the VM has
// (agents.LoginFiles, and the logins in their history,
// agents.HistoryLogins), and caches, which are made again. The VM's own
// folders of the agents' seeds, such as Claude Code's plugins, stay, and
// so does what is the VM's own as a machine (HistoryOwn), such as
// opencode's home key, which the machines it paired trust.
func homeSkips(d paths.Dirs, toolNames []string) []string {
	skips := []string{".config/devvm", ".ssh/authorized_keys", ".cache"}
	skips = append(skips, agents.HistoryLogins()...)
	skips = append(skips, agents.LoginFiles()...)
	for _, a := range image.AgentsOf(toolNames) {
		store := agentStore(d, a)
		for _, rel := range agentDirs(agentShare(d, a), a) {
			skips = append(skips, agentLink(rel))
		}
		skips = append(skips, agentFiles(store, a)...)
	}
	return skips
}

// copyHome copies a home folder's tar stream, gzipped, from r to w,
// gzipped again, keeping only what's safe to put into a new VM's home:
// regular files, folders and symlinks, and hard links to a file it kept,
// each with a relative path inside the home folder that doesn't pass
// through a symlink it kept, no setuid, setgid or sticky bit, and no
// owner. A file or folder keeps the attributes its user can set
// (attributes). Paths under skips (homeSkips) are left out, and so is the
// home folder's own entry. The stream is the VM's, so nothing in it is
// trusted: it's never unpacked on the host, and what devvm remembers of
// it is at most names bytes (homeNamesMax), and what follows its end at
// most homeTailMax. Each header is at most the few MiB archive/tar reads.
func copyHome(r io.Reader, w io.Writer, skips []string, names int) error {
	br := bufio.NewReader(r)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return err
	}
	zr.Multistream(false)
	zw := gzip.NewWriter(w)
	tr, tw := tar.NewReader(zr), tar.NewWriter(zw)
	kept := map[string]byte{} // by path: its type
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		name, ok := homePath(h.Name)
		if !ok || skipped(name, skips) || throughLink(name, kept) || !keepType(h, kept) {
			continue
		}
		out := &tar.Header{
			Typeflag: h.Typeflag, Name: name, Mode: h.Mode & 0o777, ModTime: h.ModTime, Format: tar.FormatPAX,
			PAXRecords: attributes(h),
		}
		switch h.Typeflag {
		case tar.TypeDir:
			out.Name += "/"
		case tar.TypeReg:
			out.Size = h.Size
		case tar.TypeSymlink:
			out.Linkname = h.Linkname
		case tar.TypeLink:
			out.Linkname, _ = homePath(h.Linkname)
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		// Its size as its header has it, which the tar writer holds it to:
		// the home folder's size is the VM's (design.md).
		if h.Typeflag == tar.TypeReg {
			if _, err := io.CopyN(tw, tr, h.Size); err != nil {
				return err
			}
		}
		if names -= len(name) + homeNameCost; names < 0 {
			return errHomeNames
		}
		// A copy: name is part of its entry's records, up to 1 MiB of them.
		kept[strings.Clone(name)] = h.Typeflag
	}
	// tar's padding after its end, which gzip's check of the whole stream
	// comes after, then what a tar pads its gzipped stream with.
	for _, rest := range []io.Reader{zr, br} {
		if n, err := io.CopyN(io.Discard, rest, homeTailMax+1); err == nil {
			return fmt.Errorf("the home folder's stream goes on %d bytes past its end", n)
		} else if !errors.Is(err, io.EOF) {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

// homeNamesMax is the most memory copyHome uses for the entries it kept:
// each one's name and homeNameCost more, which is room for some seven
// million files. homeTailMax is the most that may follow the stream's end.
const (
	homeNamesMax = 1 << 30
	homeNameCost = 64
	homeTailMax  = 1 << 20
)

// errHomeNames is copyHome's error for a home folder with more files than
// devvm remembers.
var errHomeNames = errors.New("the home folder has more files than devvm copies")

// The records GNU tar keeps a file's extended attributes and its ACLs in.
const (
	userAttribute = "SCHILY.xattr.user."
	accessACL     = "SCHILY.acl.access"
	defaultACL    = "SCHILY.acl.default"
)

// attributes is what a file or folder's copy keeps of h's records: its
// user.* extended attributes and its ACLs, all that its user can set. The
// rest goes: the namespaces only root sets, file capabilities among them
// (security.capability), an ACL's second copy as an attribute, and what
// copyHome writes itself. A link has none.
func attributes(h *tar.Header) map[string]string {
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
		return nil
	}
	var kept map[string]string
	for k, v := range h.PAXRecords {
		if strings.HasPrefix(k, userAttribute) || k == accessACL || k == defaultACL {
			if kept == nil {
				kept = map[string]string{}
			}
			kept[k] = v
		}
	}
	return kept
}

// homePathMax is the longest path a home folder's copy keeps, Linux's
// PATH_MAX: the new VM's tar couldn't make a longer one.
const homePathMax = 4095

// homePath is a tar entry's path relative to the home folder, cleaned,
// and whether it's one inside it: not the folder itself, not absolute, no
// .., no control characters and no longer than homePathMax.
func homePath(name string) (string, bool) {
	if len(name) > homePathMax {
		return "", false
	}
	p := path.Clean(strings.TrimPrefix(name, "./"))
	switch {
	case p == "." || p == "" || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../"):
		return "", false
	case strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "", false
	}
	return p, true
}

// skipped reports whether p is one of skips or inside one.
func skipped(p string, skips []string) bool {
	return slices.ContainsFunc(skips, func(s string) bool { return paths.Within(p, s) })
}

// throughLink reports whether p is inside a symlink kept before it,
// which tar would follow out of the home folder.
func throughLink(p string, kept map[string]byte) bool {
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if kept[d] == tar.TypeSymlink {
			return true
		}
	}
	return false
}

// keepType reports whether h is of a type a home folder keeps: a file, a
// folder or a symlink, or a hard link to a file kept before it.
func keepType(h *tar.Header, kept map[string]byte) bool {
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		return true
	case tar.TypeLink:
		target, ok := homePath(h.Linkname)
		return ok && kept[target] == tar.TypeReg
	}
	return false
}

// saveHome saves the running VM's home folder (homeOut) to its folder
// (paths.Saved.Home), through copyHome, with what its remake doesn't keep
// left out. It takes at most the room this machine's disk can spare
// (backend.Space's Spare), so a VM that sends without end can't fill it.
// command is the remake's, as typed.
func (e remaking) saveHome(ctx context.Context, t *target, command string) error {
	vm := t.f.Name
	file := e.Dirs.VM(vm)
	room, err := (backend.Space{Free: e.FreeSpace}).Spare(t.b, file.Dir)
	if err != nil {
		return err
	}
	e.Info(msg.SavingHome(vm))
	defer e.Status(msg.SavingHome(vm))()
	return saves(e).write(file.Saved().Home(), func(w io.Writer) error {
		run, cancel := context.WithCancel(ctx)
		defer cancel()
		out := &bounded{to: w, max: int(min(room, math.MaxInt)), cancel: cancel}
		pr, pw := io.Pipe()
		copied := make(chan error, 1)
		go func() {
			err := copyHome(pr, out, homeSkips(e.Dirs, tools.Names(t.st)), homeNamesMax)
			_ = pr.CloseWithError(err)
			if err != nil {
				cancel() // a VM that goes on regardless isn't waited for
			}
			copied <- err
		}()
		err := t.exec(run, []string{"bash", "-c", homeOut}, backend.ExecOpts{Stdout: pw, Stderr: e.vmLog()})
		_ = pw.CloseWithError(err)
		cerr := <-copied
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case out.over:
			return msg.RemakeHomeRoom(command, backend.GiB(room), vm)
		case cmp.Or(cerr, err) != nil:
			_, _ = fmt.Fprintf(e.LogWriter(), "devvm: saving the home folder: %v\n", cmp.Or(cerr, err))
			return msg.RemakeHomeFailed(command, vm)
		}
		return nil
	})
}

// restoreHome puts the VM's saved home folder into its new disk's
// (homeIn), once it runs. One that's gone fails, so the old machine is
// never deleted for a new one without it. tar goes on past an attribute it
// can't set, such as one of a folder its user can't write, so devvm warns.
func (e remaking) restoreHome(ctx context.Context, t *target) error {
	vm := t.f.Name
	f, err := os.Open(e.Dirs.VM(vm).Saved().Home()) //nolint:forbidigo // a file devvm wrote itself from the VM's stream, in its data folder
	if err != nil {
		_, _ = fmt.Fprintf(e.LogWriter(), "devvm: the saved home folder: %v\n", err)
		return msg.RemakeRestoreFailed(vm)
	}
	defer func() { _ = f.Close() }()
	e.Info(msg.RestoringHome(vm))
	defer e.Status(msg.RestoringHome(vm))()
	log := &tarLines{to: e.vmLog()}
	err = t.exec(ctx, []string{"bash", "-c", homeIn}, backend.ExecOpts{Stdin: f, Stderr: log})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return msg.RemakeRestoreFailed(vm)
	}
	if log.any {
		e.Warn(msg.RemakeHomePartial(vm))
	}
	return nil
}

// tarLines passes what's written through it on to to, and notes whether
// any line of it is one of tar's own, which start with tarLine.
type tarLines struct {
	to   io.Writer
	line []byte // how the current line starts, up to tarLine's length
	any  bool
}

// tarLine is how each line of GNU tar's on stderr starts.
const tarLine = "tar: "

func (l *tarLines) Write(p []byte) (int, error) {
	for _, b := range p {
		switch {
		case b == '\n':
			l.line = l.line[:0]
		case len(l.line) < len(tarLine):
			l.line = append(l.line, b)
			l.any = l.any || string(l.line) == tarLine
		}
	}
	return l.to.Write(p)
}
