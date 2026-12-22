//go:build e2e

package e2e

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/redact"
)

// logWatch knows where the run's commands write logs, for a failed check
// to keep (keepLogs), and holds open the ones Lima keeps in each VM's
// folder, its hostagent's (which get QEMU's errors on Linux) and the VM's
// serial consoles'. A VM that doesn't start takes its logs with it when
// it's deleted, which devvm does itself for the shared tools' build VMs,
// before the check that ran it has failed: a file held open can still be
// read then (keep).
type logWatch struct {
	mu    sync.Mutex
	from  time.Time // the last check's end, the run's start at first: no failure keeps an older log
	homes []string  // the Lima homes
	data  []string  // devvm's data folders
	held  []limaLog
	lost  map[string]error // why a log, or a folder's, couldn't be held, by its path
}

// limaLog is one of a logWatch's: its path, and the file that was there.
type limaLog struct {
	path string
	f    *os.File
	fi   os.FileInfo
}

// logWatchPoll is how often follow looks for new logs: a start writes its
// logs well before it has failed and its VM is deleted.
const logWatchPoll = 200 * time.Millisecond

// limaLogMax is the most of a log's end that's kept.
const limaLogMax = 1 << 20

// use adds the Lima home and devvm's data folder that env, a command's
// environment, names: a section can have its own.
func (l *logWatch) use(env []string) {
	var home, data string
	for _, kv := range env { // the last one counts, as in the command
		switch k, v, _ := strings.Cut(kv, "="); k {
		case "LIMA_HOME":
			home = v
		case "XDG_DATA_HOME":
			data = v
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if home != "" && !slices.Contains(l.homes, home) {
		l.homes = append(l.homes, home)
	}
	if data != "" && !slices.Contains(l.data, filepath.Join(data, "devvm")) {
		l.data = append(l.data, filepath.Join(data, "devvm"))
	}
}

// follow looks for new logs until done, then lets every log go.
func (l *logWatch) follow(done <-chan struct{}) {
	t := time.NewTicker(logWatchPoll)
	defer t.Stop()
	for {
		select {
		case <-done:
			l.drop(func(limaLog) bool { return true })
			return
		case <-t.C:
			l.look()
		}
	}
}

// look holds each log written since from that it doesn't hold yet.
func (l *logWatch) look() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, home := range l.homes {
		for _, vm := range l.list(home) {
			if !vm.IsDir() {
				continue
			}
			dir := filepath.Join(home, vm.Name())
			for _, e := range l.list(dir) {
				serial, _ := filepath.Match("serial*.log", e.Name())
				if serial || e.Name() == "ha.stderr.log" || e.Name() == "ha.stdout.log" {
					p := filepath.Join(dir, e.Name())
					l.note(p, l.hold(p))
				}
			}
		}
	}
}

// list is what's in dir: none when it can't be read, which it notes.
func (l *logWatch) list(dir string) []fs.DirEntry {
	es, err := os.ReadDir(dir)
	l.note(dir, err)
	return es
}

// note records that path couldn't be held or read, or that it now was. One
// deleted meanwhile isn't lost.
func (l *logWatch) note(path string, err error) {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		delete(l.lost, path)
		return
	}
	if l.lost == nil {
		l.lost = map[string]error{}
	}
	l.lost[path] = err
}

// hold opens the log p, unless it's empty, older than from or held.
func (l *logWatch) hold(p string) error {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 || fi.ModTime().Before(l.from) ||
		slices.ContainsFunc(l.held, func(h limaLog) bool { return os.SameFile(h.fi, fi) }) {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	if fi, err = f.Stat(); err != nil {
		return errors.Join(err, f.Close())
	}
	l.held = append(l.held, limaLog{p, f, fi})
	return nil
}

// forget lets go of the logs last written before end, the end of a check:
// no later failure keeps them, and the runner, which the link section
// gives a low limit of open files, holds only the logs written since. So
// what a VM writes in its last moment before it's deleted, sooner than
// look sees it, isn't kept when it wrote nothing else since end.
func (l *logWatch) forget(end time.Time) {
	l.mu.Lock()
	l.from, l.lost = end, nil
	l.mu.Unlock()
	l.drop(func(h limaLog) bool {
		fi, err := h.f.Stat()
		return err != nil || fi.ModTime().Before(end)
	})
}

// drop closes the held logs that gone says to let go.
func (l *logWatch) drop(gone func(limaLog) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = slices.DeleteFunc(l.held, func(h limaLog) bool {
		if !gone(h) {
			return false
		}
		_ = h.f.Close()
		return true
	})
}

// keep keeps the end of each held log that k wants, named by its VM and
// its name, and shows the end of each hostagent's error log, which says
// why a VM didn't start.
func (l *logWatch) keep(k *keeper) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, path := range slices.Sorted(maps.Keys(l.lost)) {
		k.lost(path, l.lost[path])
	}
	for _, h := range l.held {
		text, fresh, err := h.end(k.since)
		vm, name := filepath.Base(filepath.Dir(h.path)), filepath.Base(h.path)
		if err != nil {
			k.lost(h.path, err)
		} else if fresh && k.keep(vm+"_"+name, text) && name == "ha.stderr.log" {
			// The hostagent logs six lines of its own shutdown after QEMU's error.
			k.ends(vm+"/"+name, text, 10)
		}
	}
}

// end is the end of the log, at most limaLogMax, passwords replaced as in
// devvm's run log: devvm takes the proxy's out of Lima's logs only once
// the start has ended. fresh is whether it was written since since.
func (h limaLog) end(since time.Time) (text string, fresh bool, err error) {
	fi, err := h.f.Stat()
	if err != nil || fi.ModTime().Before(since) {
		return "", false, err
	}
	at := max(0, fi.Size()-limaLogMax)
	b, err := io.ReadAll(io.NewSectionReader(h.f, at, limaLogMax))
	if err != nil {
		return "", false, err
	}
	if at > 0 {
		// From its first whole line, as a password cut in two isn't known
		// for one.
		if _, b, _ = bytes.Cut(b, []byte("\n")); len(b) == 0 {
			return "", false, errors.New("its last line is too long")
		}
	}
	_ = redact.Unended(b) // a start stopped part way may leave a line cut
	return redact.String(string(b)), true, nil
}

// keeper keeps a failed check's logs in dir, those written since since,
// and prints what it shows of them and the ones it couldn't keep.
type keeper struct {
	dir   string
	since time.Time
	out   *output
	kept  bool // whether it kept any
}

// keep writes a log's text into dir, which it makes, as name, or as name
// with a number when dir has one, as a VM made again under its name has
// logs of its own. An empty log isn't kept.
func (k *keeper) keep(name, text string) bool {
	if text == "" {
		return false
	}
	to := filepath.Join(k.dir, name)
	for n := 2; Exists(to); n++ {
		to = filepath.Join(k.dir, name+"."+strconv.Itoa(n))
	}
	err := os.MkdirAll(k.dir, 0o700)
	if err == nil {
		err = os.WriteFile(to, []byte(text), 0o600)
	}
	if err != nil {
		k.lost(name, err)
		return false
	}
	k.kept = true
	return true
}

// lost says that a log, or a folder's logs, couldn't be kept, and why. One
// that isn't there, as a VM or a build deletes its own, isn't lost.
func (k *keeper) lost(name string, err error) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		k.out.line("        %s isn't kept: %v", name, err)
	}
}

// ends prints the last n lines of a log.
func (k *keeper) ends(name, text string, n int) {
	k.out.line("        %s ends:", name)
	for l := range strings.Lines(tailLines(text, n)) {
		k.out.line("          %s", strings.TrimRight(l, "\n"))
	}
}

// keepLogs keeps in dir what a failed check's logs say, as the run
// deletes the VMs and builds that wrote them, and prints where, with the
// last lines of each proxy log and each hostagent's error log written
// since since. It keeps Lima's logs of the VMs that ran or failed to
// start since (logWatch.keep), and the logs in devvm's data folders, the
// sandbox's and those of sections with their own (logWatch.data).
func keepLogs(sb *sandbox, logs *logWatch, out *output, dir string, since time.Time) {
	k := &keeper{dir: dir, since: since, out: out}
	logs.look() // what was written since follow's last
	logs.keep(k)
	logs.mu.Lock()
	data := slices.Clone(logs.data)
	logs.mu.Unlock()
	k.data(sb.devvmDir(), "")
	for _, d := range data {
		if d != sb.devvmDir() {
			// upgrade-010/, download-first/
			k.data(d, filepath.Base(strings.TrimSuffix(d, "/data/devvm"))+"/")
		}
	}
	if k.kept {
		out.line("        the proxies', devvm's and the VMs' logs are kept in %s", dir)
	}
}

// data keeps the logs in dir, one of devvm's data folders, each named with
// prefix before its place there: every proxy log that has lines, its VMs'
// and its builds', showing the end of one written since, and the run logs
// devvm wrote since, which hold what git and ssh said. The images' and the
// shared tools' folders aren't searched.
func (k *keeper) data(dir, prefix string) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		k.lost(dir, err)
		return
	}
	defer func() { _ = root.Close() }()
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			k.lost(prefix+p, err)
			return fs.SkipDir
		case d.IsDir() && (p == "images" || p == "tools"):
			return fs.SkipDir
		case !d.Type().IsRegular() || d.Name() != "proxy.log" && !strings.HasPrefix(p, "logs/runs/"):
			return nil
		}
		b, err := root.ReadFile(p)
		info, err2 := root.Stat(p)
		if err = errors.Join(err, err2); err != nil {
			k.lost(prefix+p, err)
			return nil
		}
		fresh, proxy := !info.ModTime().Before(k.since), d.Name() == "proxy.log"
		if (fresh || proxy) && k.keep(strings.ReplaceAll(prefix+p, "/", "_"), string(b)) && fresh && proxy {
			k.ends(prefix+p, string(b), 5)
		}
		return nil
	})
}
