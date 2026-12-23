package hostgit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

// Every host git command has a time limit, so a repo a VM can write
// can't hold devvm: a FIFO where git opens a file, a config that includes
// one, or a VM's side of a fetch that never answers. A read (Command) is
// killed once it has run for Limits.Read; a transfer (Transfer), which
// may rightly run for as long as its data takes, once it has gone
// Limits.Stall without progress: a byte through a stream its caller
// wraps (Progress), such as a fetch's --progress lines or a pack's
// bytes, so a big, honest fetch goes on.

// Limits are a host git command's time limits.
type Limits struct {
	// Read is the most a read may run, all told.
	Read time.Duration
	// Stall is the most a transfer may go without progress.
	Stall time.Duration
}

// DefaultLimits are the limits a command gets when its context carries
// none (limitsKey): a read's is far past what reading a big repo's refs,
// index or config takes, and a transfer's past the silence of git
// counting a big repo's objects before its first progress line.
func DefaultLimits() Limits { return Limits{Read: 2 * time.Minute, Stall: 2 * time.Minute} }

// waitDelay is how long a command killed at its limit, or done, may keep
// its output open through a process of its own, such as a fetch's ssh,
// before its pipes are closed.
const waitDelay = 10 * time.Second

// ErrStalled is the cause (context.Cause) of the context of a command
// killed at its limit.
var ErrStalled = errors.New("git ran past its time limit")

// limitsKey is the key of the limits a context carries, which only this
// package's tests set (withLimits), to shorter ones.
type limitsKey struct{}

// limitsOf is ctx's limits, else DefaultLimits.
func limitsOf(ctx context.Context) Limits {
	if l, ok := ctx.Value(limitsKey{}).(Limits); ok {
		return l
	}
	return DefaultLimits()
}

// readLimited is ctx ended with ErrStalled once its read limit passes,
// from now: the command is made just before it starts. Its timer is all
// it holds, and that goes once it fires, so a command that ends first
// leaves nothing waiting.
func readLimited(ctx context.Context) context.Context {
	limited, cancel := context.WithCancelCause(ctx)
	time.AfterFunc(limitsOf(ctx).Read, func() { cancel(ErrStalled) })
	return limited
}

// Progress is a transfer's progress: each read or write through a stream
// it wraps puts its stall limit off again. A transfer whose caller wraps
// none has its stall limit for its whole run.
type Progress struct {
	timer *time.Timer
	limit time.Duration
}

// touch puts the stall limit off again.
func (p *Progress) touch() { p.timer.Reset(p.limit) }

// Writer is w, each write through it progress.
func (p *Progress) Writer(w io.Writer) io.Writer { return progressWriter{w, p} }

// Reader is r, each read through it progress.
func (p *Progress) Reader(r io.Reader) io.Reader { return progressReader{r, p} }

// Quiet is w for git's standard error with --progress: each write is
// progress, and git's progress lines, each update ending in a carriage
// return and the last in ", done.", are left out of w, so it gets git's
// errors and warnings alone.
func (p *Progress) Quiet(w io.Writer) io.Writer { return &quietWriter{w: w, p: p} }

type quietWriter struct {
	w    io.Writer
	p    *Progress
	line []byte
}

func (q *quietWriter) Write(b []byte) (int, error) {
	q.p.touch()
	for _, c := range b {
		switch q.line = append(q.line, c); {
		case c == '\r':
			q.line = q.line[:0]
		case c == '\n':
			line := q.line
			q.line = q.line[:0]
			if bytes.HasSuffix(line, []byte(", done.\n")) {
				continue
			}
			if _, err := q.w.Write(line); err != nil {
				return 0, err
			}
		case len(q.line) >= 4096:
			if _, err := q.w.Write(q.line); err != nil {
				return 0, err
			}
			q.line = q.line[:0]
		}
	}
	return len(b), nil
}

type progressWriter struct {
	w io.Writer
	p *Progress
}

func (w progressWriter) Write(b []byte) (int, error) {
	w.p.touch()
	return w.w.Write(b)
}

type progressReader struct {
	r io.Reader
	p *Progress
}

func (r progressReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	if n > 0 {
		r.p.touch()
	}
	return n, err
}

// Transfer is Command for git that moves data for as long as it takes
// (a fetch, a pack, a stream of objects), killed once it goes its stall
// limit without progress through the streams its caller wraps with the
// Progress it returns.
func Transfer(ctx context.Context, args ...string) (*exec.Cmd, *Progress) {
	limited, cancel := context.WithCancelCause(ctx)
	l := limitsOf(ctx).Stall
	p := &Progress{timer: time.AfterFunc(l, func() { cancel(ErrStalled) }), limit: l}
	return command(limited, withRepoOff(readLimited(ctx), args), args), p
}
