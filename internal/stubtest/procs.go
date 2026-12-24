package stubtest

import (
	"errors"
	"slices"
	"sync"
)

// Procs is a test's stand-in for platform.ProcessArgs over the processes
// it starts in place of devvm's background ones, such as a sleep for a
// proxy: each reads as having the arguments the test gave it until it has
// ended and been reaped, and from then on its pid is another program's
// (OtherProgram). A pid given out again is the machine's, and devvm
// signals only a process whose arguments say it's devvm's own, so a pid
// that still read as one of devvm's after its sleep ended would have
// devvm signal whatever has it now, outside the test: a Mac gives out all
// of its pids again within a few minutes, and under the gate within two.
// The zero value is ready, and its methods may be called at once.
type Procs struct {
	mu   sync.Mutex
	args map[int][]string
	done map[int]<-chan struct{}
}

// errNotOurs is Procs.Args' error for a pid that none of the test's
// processes had.
var errNotOurs = errors.New("not one of the test's processes")

// OtherProgram is the one argument Procs.Args gives a pid whose process
// ended: another program's, which nothing of devvm's takes for its own.
const OtherProgram = "/usr/bin/other"

// Add records the test's process pid, which runs with args until done is
// closed, once it has ended and been reaped. A nil done is one that
// never ends before the test, such as the test's own process.
func (p *Procs) Add(pid int, args []string, done <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.args == nil {
		p.args, p.done = map[int][]string{}, map[int]<-chan struct{}{}
	}
	p.args[pid], p.done[pid] = slices.Clone(args), done
}

// Set gives the test's process pid other arguments, as one that execs
// another program does, keeping when it ends; a pid Add hasn't recorded
// is one that never ends before the test.
func (p *Procs) Set(pid int, args []string) {
	p.mu.Lock()
	done := p.done[pid]
	p.mu.Unlock()
	p.Add(pid, args, done)
}

// Forget takes pid out, as a process none of the test's had.
func (p *Procs) Forget(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.args, pid)
	delete(p.done, pid)
}

// Of is the arguments the test gave pid, whether or not it still runs,
// for a test that checks what devvm started it with.
func (p *Procs) Of(pid int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.args[pid])
}

// Args is pid's arguments, as platform.ProcessArgs reads them: the ones
// the test gave it while it runs, OtherProgram once it has ended, and an
// error for a pid that none of the test's processes had.
func (p *Procs) Args(pid int) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.args[pid]
	if !ok {
		return nil, errNotOurs
	}
	if done := p.done[pid]; done != nil {
		select {
		case <-done:
			return []string{OtherProgram}, nil
		default:
		}
	}
	return slices.Clone(a), nil
}
