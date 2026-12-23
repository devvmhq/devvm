package lima

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/vmlog"
	"github.com/devvmhq/devvm/internal/vmname"
)

// limactl shell runs each command through the VM user's login shell
// ("$SHELL" --login -c), which reads ~/.profile first, so whatever that
// prints comes before the command's own output. inGuest has the VM print
// a mark, random for each command, right before the command, passes on
// only what follows it, and puts what came before it in the run log
// (answer).

// markPrefix starts every mark: the limactl stub knows one by it.
const markPrefix = "devvm-answer-"

// newMark is one command's mark, which no ~/.profile prints by chance.
func newMark() string { return markPrefix + rand.Text() }

// unmarkedMax is how much a login shell may print before the mark: past
// it, the command is stopped, as a caller's own limit counts only what
// follows the mark.
const unmarkedMax = 1 << 20

// errNoCommand is a command that the VM's login shell ended before, as a
// ~/.profile that exits does, with whatever status it chose.
var errNoCommand = errors.New("the VM's login shell ended before it ran the command: check its ~/.profile")

// errUnmarked is a login shell that printed more than unmarkedMax before
// the command.
var errUnmarked = errors.New("the VM's login shell printed too much before the command: check its ~/.profile")

// answer is a command's standard output: what comes before mark goes to
// pre, on its way to the run log, and the mark's line break goes nowhere.
// The rest passes on to to, one writer at a time with mu, which errors
// that go to the same place take too. Past unmarkedMax without a mark, it
// stops the command (stop).
type answer struct {
	mu     *sync.Mutex
	to     io.Writer
	pre    *loginLog
	mark   []byte // with its line break
	stop   func()
	held   []byte // the end of what came so far, which may start the mark
	n      int    // how much came before the mark
	marked bool
}

func (a *answer) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.marked {
		return a.to.Write(p)
	}
	a.held = append(a.held, p...)
	if i := bytes.Index(a.held, a.mark); i >= 0 {
		a.logged(a.held[:i])
		a.pre.end()
		rest := a.held[i+len(a.mark):]
		a.held, a.marked = nil, true
		if len(rest) > 0 {
			if _, err := a.to.Write(rest); err != nil {
				return 0, err
			}
		}
		return len(p), nil
	}
	if a.n += len(p); a.n > unmarkedMax {
		a.stop()
		return 0, errUnmarked
	}
	if over := len(a.held) - len(a.mark) + 1; over > 0 {
		a.logged(a.held[:over])
		a.held = append(a.held[:0], a.held[over:]...)
	}
	return len(p), nil
}

// logged passes p, what the VM's login shell printed before the command, on
// to the run log (loginLog); a.mu is held.
func (a *answer) logged(p []byte) {
	if len(p) > 0 {
		a.pre.add(p)
	}
}

// loginLog is what a VM's login shell prints before a command, on its way
// to the run log: a line at a time, each redacted, so that nothing else
// written to the run log meanwhile, such as the command's stderr, lands
// inside a line and splits a secret (a VM's proxy key in a printed
// environment) where redaction can't see it whole, and so that w, which
// cuts a long write, cuts only what's already redacted. A line that hasn't
// ended is held whole, never cut, as a secret still arriving has no end
// for redact.Split to keep it from: unlike the run log's own redacting,
// which cuts a long line, it can, as answer stops a shell past
// unmarkedMax. end writes what's held. An empty line, as "\r\n" makes,
// isn't written.
type loginLog struct {
	w    io.Writer
	line []byte
	seen int // how much of line was looked through for its end already
}

// add takes p, writing each line it ends. It looks only through p for an
// end, as the line held before it has none, so a long line that comes a
// byte at a time costs no more than a short one.
func (g *loginLog) add(p []byte) {
	g.line = append(g.line, p...)
	start, from := 0, g.seen
	for {
		i := bytes.IndexAny(g.line[from:], "\n\r")
		if i < 0 {
			break
		}
		g.write(g.line[start : from+i])
		start = from + i + 1
		from = start
	}
	if start > 0 {
		g.line = append(g.line[:0], g.line[start:]...)
	}
	g.seen = len(g.line)
}

// end writes the line held, once nothing more of the shell's comes before
// the command.
func (g *loginLog) end() {
	if len(g.line) > 0 {
		g.write(g.line)
		g.line, g.seen = nil, 0
	}
}

// write writes one line, redacted, ended with a line break of its own, but
// an empty one. Its own failure fails no command.
func (g *loginLog) write(line []byte) {
	if len(line) > 0 {
		_, _ = io.WriteString(g.w, redact.String(string(line))+"\n")
	}
}

// ran is the command's error, given limactl shell's: a success without
// the mark is none of the command's, which never ran. What it held of a
// shell that never printed the mark goes to the run log too.
func (a *answer) ran(err error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.marked {
		a.logged(a.held)
		a.pre.end()
		a.held = nil
	}
	switch {
	case a.marked:
		return err
	case a.n > unmarkedMax:
		return errUnmarked
	case err == nil:
		return errNoCommand
	}
	return err
}

// sharing is w, written with mu held.
type sharing struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s sharing) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// drained runs cmd with run, copying its output and its error output to
// cmd.Stdout and cmd.Stderr through pipes of its own, which it still reads
// for drain once cmd has ended, and for cmd.WaitDelay once ctx has: os/exec
// has one delay for both, and a child of cmd's that's silent and holds a
// pipe would keep an interrupted caller for all of drain. Output cut short
// is an error (exec.ErrWaitDelay).
func drained(ctx context.Context, cmd *exec.Cmd, drain time.Duration, run func() error) error {
	var prs, pws []*os.File
	defer func() {
		for _, f := range slices.Concat(prs, pws) {
			_ = f.Close()
		}
	}()
	copied := make(chan error, 2)
	for _, out := range []*io.Writer{&cmd.Stdout, &cmd.Stderr} {
		to := *out
		if _, file := to.(*os.File); to == nil || file {
			continue
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			return err
		}
		prs, pws, *out = append(prs, pr), append(pws, pw), pw
		go func() {
			_, err := io.Copy(to, pr)
			// A writer that refuses ends the command, by a broken pipe.
			_ = pr.Close()
			copied <- err
		}()
	}
	readFor := func(d time.Duration) {
		at := time.Now().Add(d)
		for _, pr := range prs {
			_ = pr.SetReadDeadline(at)
		}
	}
	soon := func() { readFor(cmd.WaitDelay) }
	defer context.AfterFunc(ctx, soon)()
	err := run()
	for _, pw := range pws {
		_ = pw.Close()
	}
	readFor(drain)
	if ctx.Err() != nil {
		soon() // it may have come before the line above
	}
	var cut error
	for range prs {
		cut = cmp.Or(cut, <-copied)
	}
	switch {
	case err != nil:
		return err
	case errors.Is(cut, os.ErrDeadlineExceeded):
		return exec.ErrWaitDelay
	}
	return cut
}

// inGuest runs script with sh in the running VM, from /, with o's streams
// and agent: how every command devvm asks the VM something with runs. Its
// output is the script's alone, never what the VM's ~/.profile prints,
// which goes only to the run log, and
// a success means the script ran (answer.ran), for one with no output to
// read too. One with a file for its output, such as a terminal's, runs
// without a mark, as limactl shell must get a terminal's file as it is.
// Its output's pipes close a second after it ends or ctx does (bounded),
// but with o.Drain, what it wrote is read for that long after it ends
// (drained).
func inGuest(ctx context.Context, l *machines, vm vmname.VM, script string, o backend.ExecOpts) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout, stderr := o.Stdout, o.Stderr
	if stdout == nil {
		stdout = io.Discard
	}
	var a *answer
	if _, file := stdout.(*os.File); !file {
		mark := newMark()
		// What the login shell prints first can say why a command failed. A VM
		// writes it, so it goes only to the run log, a redacted line at a time,
		// at the rate and length a VM may drive a log (vmlog.Limit), and never
		// to the command's answer or a message.
		pre := &loginLog{w: vmlog.NewLimit(l.LogWriter(), "the VM's login shell", time.Now)}
		a = &answer{mu: new(sync.Mutex), to: stdout, pre: pre, mark: []byte(mark + "\n"), stop: cancel}
		stdout, script = a, "echo "+mark+" && "+script
		// It may be the same writer as stdout, which two pipes then write.
		if _, file := stderr.(*os.File); stderr != nil && !file {
			stderr = sharing{mu: a.mu, w: stderr}
		}
	}
	cmd := bounded(l.limactl(ctx, "shell", "--workdir", "/", vm.String(), "sh", "-c", script))
	withAgent(cmd, o.Agent)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = o.Stdin, stdout, stderr
	run := func() error { return l.Runner.Attach(cmd) }
	var err error
	if a != nil && o.Drain > 0 {
		err = drained(ctx, cmd, o.Drain, run)
	} else {
		err = run()
	}
	if a != nil {
		return a.ran(err)
	}
	return err
}
