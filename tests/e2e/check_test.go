//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
)

// S is a running section: its checks (Check, SkipCheck) and what they run
// (cmd_test.go: devvm, limactl, a VM's shell; state_test.go: VMs' state,
// images' records, project folders). Paths are the sandbox's folders.
type S struct {
	r     *runner
	sb    *sandbox
	Paths Paths
	needs []backend.Feature // what every check of this S proves (Needing)
}

// Needing is s for checks that each prove fs too, as Needs says: a
// section whose every check proves a feature takes it once.
func (s *S) Needing(fs ...backend.Feature) *S {
	c := *s
	c.needs = append(slices.Clip(s.needs), fs...)
	return &c
}

// CheckOpt changes how a check runs.
type CheckOpt func(*checkOpts)

type checkOpts struct {
	flaky  string
	builds bool
	setup  bool
	tail   int
	needs  []backend.Feature
}

// Flaky marks a check known to flake, for the reason given: when it
// fails, it runs once more, and only a second failure fails it. Its
// result says so, and so do its timings and the summary. Every other
// check fails on its first failure.
func Flaky(reason string) CheckOpt { return func(c *checkOpts) { c.flaky = reason } }

// Builds marks a check whose own command can build base, a --from base or
// a kernel, as devvm update does when Ubuntu has released a newer one, so
// it gets at least an hour, however long its cached build took.
func Builds() CheckOpt { return func(c *checkOpts) { c.builds = true } }

// Setup marks a check that every later check of its section needs, such as
// the one that builds base: when it fails, the section stops there, as the
// rest would only fail again, or build it again, for the same reason.
func Setup() CheckOpt { return func(c *checkOpts) { c.setup = true } }

// sectionStopped is what Check panics with to stop its section at a failed
// Setup check, which runner.section recovers.
type sectionStopped struct{}

// Tail shows n lines of a failed check's output, not 5.
func Tail(n int) CheckOpt { return func(c *checkOpts) { c.tail = n } }

// Needs is the backend features a check proves: on a backend without one
// (devvm doctor --json says none or unreviewed), it's skipped and counted.
func Needs(fs ...backend.Feature) CheckOpt {
	return func(c *checkOpts) { c.needs = append(c.needs, fs...) }
}

// Check runs one check, title its label, fn what it checks: it passes when
// fn returns nil. Its title is its key in the timings, so a changed title
// starts its times again, and it's known without a run
// (testnames.E2ETitles): what only a run knows goes in a Note. A check
// that fails prints fn's error, then the last lines its commands printed,
// then the outage behind it, if there is one (outage).
func (s *S) Check(title string, fn func() error, opts ...CheckOpt) {
	c := checkOpts{needs: slices.Clip(s.needs)}
	for _, o := range opts {
		o(&c)
	}
	if c.tail == 0 {
		c.tail = 5
	}
	r := s.r
	if r.ctx.Err() != nil {
		return // interrupted, or past its deadline: the run ends
	}
	if why, ok := r.lacks(c.needs, func() (Res, error) { return s.Devvm("", "doctor", "--json") }); ok {
		s.SkipCheck(title, why)
		return
	}
	r.since = r.mark
	defer func() { r.logs.forget(r.mark) }()
	lim := r.limitOf(title, c.builds)
	var err error
	var log string
	again := ""
	if late, ok := timedOut(r.window()); ok {
		err = fmt.Errorf("%s", late)
	} else if log, err = r.attempt(lim, fn); err != nil && c.flaky != "" && r.ctx.Err() == nil {
		again = "retried"
		r.retried = append(r.retried, title)
		r.found(false, "retried once", title)
		r.out.line("  RETRY [%d/%s] %s: its first run failed", r.n+1, r.total, title)
		r.tail(err, log, c.tail)
		log, err = r.attempt(lim, fn)
	}
	r.open(limitBuild, "setup")
	r.result(title, err == nil, again)
	if err != nil {
		r.tail(err, log, c.tail)
		r.outage(title)
	}
	r.downloads.forget()
	if err != nil && c.setup {
		r.out.line("  STOP  the %s section stops here: its other checks need this one", r.cur)
		panic(sectionStopped{})
	}
}

// attempt runs fn in a window of lim; past it, fn fails, the reason last.
// It's fn's error and what its commands printed.
func (r *runner) attempt(lim time.Duration, fn func() error) (string, error) {
	w := r.open(lim, "check")
	err := fn()
	log, _ := os.ReadFile(r.sb.logFile())
	if why, ok := timedOut(w); ok {
		if err == nil {
			return string(log), fmt.Errorf("%s", why)
		}
		return string(log), fmt.Errorf("%w\n%s", err, why)
	}
	return string(log), err
}

// result counts a check and prints its line: [n/N], its time since the
// previous check (so the steps before it count), the run's time and the
// time left.
func (r *runner) result(title string, pass bool, again string) {
	word := "PASS"
	if pass {
		r.pass++
	} else {
		word = "FAIL"
		r.fail++
		r.failed = append(r.failed, title)
		r.found(true, "failed", title)
	}
	r.n++
	now := time.Now()
	r.mu.Lock()
	dur := now.Sub(r.mark).Round(time.Second)
	r.mark = now
	r.mu.Unlock()
	line := title + "\t" + strconv.Itoa(int(dur.Seconds()))
	if again != "" {
		line += "\t" + again
	}
	r.timings = append(r.timings, line)
	if t, err := strconv.Atoi(r.total); err == nil && r.n > t {
		r.total = "?" // more checks than last time
	}
	extra := ""
	if left, ok := r.left(title); ok {
		extra = ", about " + mins(left) + " left"
	}
	if again != "" {
		extra += "; retried once"
	}
	r.out.line("  %s  [%d/%s] %s (%s; %s in%s)", word, r.n, r.total, title, mins(dur), mins(now.Sub(r.started)), extra)
}

// nilError is what fmt.Errorf's %w prints for a nil error. Many a check
// returns one error for a command that failed and for one that succeeded
// but printed the wrong thing, which wraps no error.
const nilError = "%!w(<nil>)"

// tail prints a failed check's error, nilError in it as "no error" and
// each line led by "failed: " but the time limit's, then the last n lines
// of log, what its commands printed, indented, then the ends of the logs
// it keeps (keepLogs), those written since the previous check, as a step
// before this one may be what failed.
func (r *runner) tail(err error, log string, n int) {
	text := strings.ReplaceAll(err.Error(), nilError, "no error")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "timed out: ") && !strings.HasPrefix(l, "the heartbeat's") {
			lines[i] = "failed: " + l
		}
	}
	out := strings.Split(strings.TrimRight(log, "\n"), "\n")
	for _, l := range append(lines, out[max(0, len(out)-n):]...) {
		if l != "" {
			r.out.line("        %s", l)
		}
	}
	keepLogs(r.sb, &r.logs, r.out, filepath.Join(r.sb.keptLogs(), time.Now().Format("150405.000")), r.since)
}

// SkipCheck counts a check this run has nothing for, why saying so, so
// runs compare their counts.
func (s *S) SkipCheck(title, why string) {
	r := s.r
	if r.ctx.Err() != nil {
		return
	}
	r.n++
	r.skipped++
	r.timings = append(r.timings, title+"\t0")
	r.out.line("  SKIP  [%d/%s] %s (%s)", r.n, r.total, title, why)
}

// Note prints a line of what the run found, such as a version, which
// isn't a check.
func (s *S) Note(text string) {
	s.r.out.line("  NOTE  %s", text)
}

// Section prints a section's heading.
func (s *S) Section(name string) {
	s.r.out.line("")
	s.r.out.line("== %s", name)
}
