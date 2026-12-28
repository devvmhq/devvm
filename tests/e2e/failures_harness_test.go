//go:build e2e

package e2e

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// fixtureRun runs secs, on ctx, as a run that chose them all does, with
// deadline and its report to GitHub, and is its runner, what it printed, its
// job's summary and whether it passed. Its timings are in tdir.
func fixtureRun(ctx context.Context, t *testing.T, tdir string, deadline time.Duration, secs ...section) (*runner, string, string, bool) {
	t.Helper()
	sb := &sandbox{work: t.TempDir(), env: os.Environ(), tdir: tdir}
	var b strings.Builder
	o := options{deadline: deadline, github: filepath.Join(sb.work, "github")}
	for _, sec := range secs {
		o.sel = append(o.sel, sec.name)
	}
	if deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, deadline, errDeadline)
		defer cancel()
	}
	r := &runner{ctx: ctx, out: newOutput(&b), sb: sb, o: o, started: time.Now(), mark: time.Now(), total: "?", sum: "go x"}
	r.open(limitBuild, "setup") //nolint:contextcheck // open's window derives from r.ctx, which is ctx
	r.run(secs)                 //nolint:contextcheck // as open's
	ok := r.finish(time.Now())
	r.window().cancel()
	r.out.mu.Lock()
	defer r.out.mu.Unlock()
	return r, b.String(), readText(o.github), ok
}

// has fails the test for each of wants that out hasn't exactly once.
func has(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q is there %d times, want once, in:\n%s", want, n, out)
		}
	}
}

func pass() error { return nil }

func fails() error { return errors.New("broken") }

// A check that fails fails the run at its first failure: it runs once, and
// the run says so to GitHub, in an annotation and the job's summary. The
// section's other checks still run.
func TestHarnessFirstFailure(t *testing.T) {
	ran, later := 0, 0
	_, out, summary, ok := fixtureRun(t.Context(), t, t.TempDir(), 0, section{name: "a", run: func(s *S) {
		s.Check("100% of\nit works", func() error { ran++; return fails() })
		s.Check("the rest works", func() error { later++; return nil })
	}})
	if ok || ran != 1 || later != 1 || strings.Contains(out, "RETRY") {
		t.Errorf("passed %v, the failing check ran %d times and the next %d", ok, ran, later)
	}
	has(t, out, "  FAIL  [1/?] 100% of", "::error title=e2e failed::a: 100%25 of%0Ait works\n", "e2e: 1 passed, 1 failed in 0m00s")
	if want := "## e2e: 1 passed, 1 failed in 0m00s\n\n- **failed** a: 100% of it works\n"; summary != want {
		t.Errorf("the job's summary is %q, want %q", summary, want)
	}
}

// A flaky check's retry is a warning on GitHub, and doesn't fail the run.
func TestHarnessRetryShows(t *testing.T) {
	ran := 0
	_, out, _, ok := fixtureRun(t.Context(), t, t.TempDir(), 0, section{name: "a", run: func(s *S) {
		s.Check("it flakes", func() error {
			if ran++; ran == 1 {
				return fails()
			}
			return nil
		}, Flaky("timing"))
	}})
	if !ok || ran != 2 {
		t.Errorf("passed %v after %d runs of the check", ok, ran)
	}
	has(t, out, "::warning title=e2e retried once::a: it flakes\n")
}

// A section stops at a Setup check that fails, with that one failure, and
// keeps the timings it had, and the next section runs. One that passes stops
// nothing.
func TestHarnessSetupStops(t *testing.T) {
	tdir := t.TempDir()
	const had = "base is built\t9\nnext\t1\n"
	if err := os.WriteFile(filepath.Join(tdir, "a"), []byte(had), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tdir, "a.sum"), []byte("go x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after := 0
	r, out, _, ok := fixtureRun(t.Context(), t, tdir, 0,
		section{name: "a", run: func(s *S) {
			s.Check("base is built", fails, Setup())
			after++
		}},
		section{name: "b", run: func(s *S) {
			s.Check("its base is built", pass, Setup())
			s.Check("it goes on", pass)
		}})
	if ok || after != 0 || r.pass != 2 || r.fail != 1 || len(r.short) != 0 {
		t.Errorf("passed %v, %d steps after the stop, %d passed, %d failed, short %v", ok, after, r.pass, r.fail, r.short)
	}
	has(t, out, "  STOP  the a section stops here")
	if got := readText(filepath.Join(tdir, "a")); got != had {
		t.Errorf("the stopped section's timings are %q", got)
	}
}

// A section that panics fails the run on a machine that never ran it, where
// no count of its checks says it ended early. The next section's steps get a
// window of their own, not what's left of the check's that panicked.
func TestHarnessPanicFails(t *testing.T) {
	tdir := t.TempDir()
	r, out, _, ok := fixtureRun(t.Context(), t, tdir, 0,
		section{name: "a", run: func(s *S) {
			s.Check("it works", func() error { panic("no\nmap") })
		}},
		section{name: "b", run: func(s *S) {
			if w := s.r.window(); w.kind != "setup" {
				t.Errorf("the next section starts in a %s window", w.kind)
			}
		}})
	if ok || r.fail != 1 || !slices.Equal(r.failed, []string{"the a section stopped: no map"}) {
		t.Errorf("passed %v with %d failures, %q", ok, r.fail, r.failed)
	}
	has(t, out, "::error title=e2e failed::a: the a section stopped: no map\n")
	if Exists(filepath.Join(tdir, "a")) {
		t.Error("it kept the section's timings")
	}
}

// The run's deadline ends it wherever it is, in a check, a flaky one that
// then isn't run again, between two or after a section's last: the run
// fails, says where it was, and runs and times nothing more. A check past
// its own limit says that instead, and the run goes on.
func TestHarnessDeadline(t *testing.T) {
	const deadline = 80 * time.Minute
	// until waits for d or the end of the window it's in, and then for the
	// line that says the window ended, which a goroutine prints.
	until := func(d time.Duration) func(s *S) {
		return func(s *S) {
			select {
			case <-s.r.window().ctx.Done():
			case <-time.After(d):
			}
			synctest.Wait()
		}
	}
	for _, tc := range []struct {
		name  string
		run   func(s *S)
		at    string // where the deadline was reached, "" when it wasn't
		fails int
		says  string
	}{
		{name: "in a check", at: "in a, whose last check to end was: slow", fails: 1, says: "failed: broken\n        timed out: the run reached its deadline of 80m00s", run: func(s *S) {
			until(50 * time.Minute)(s)
			s.Check("slow", func() error { until(time.Hour)(s); return fails() }, Builds(), Flaky("timing"))
			s.Check("later", pass)
		}},
		{name: "between two checks", at: "in a, whose last check to end was: first", says: "the run's deadline reached (80m00s): stopping what the setup started", run: func(s *S) {
			until(50 * time.Minute)(s)
			s.Check("first", pass)
			until(50 * time.Minute)(s)
			s.Check("later", pass)
			panic("what it asked for wasn't there")
		}},
		{name: "after the last check", at: "in a, whose last check to end was: first", says: "PASS  [1/?] first", run: func(s *S) {
			s.Check("first", pass)
			time.Sleep(deadline + time.Second)
		}},
		{name: "before the first", at: "in a, before its first check", says: "e2e: 0 passed, 0 failed", run: func(*S) {
			time.Sleep(deadline + time.Second)
		}},
		{name: "a check's own limit", fails: 1, says: "timed out: the check ran past its limit of 10m00s", run: func(s *S) {
			s.Check("slow", func() error { until(time.Hour)(s); return nil })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tdir, next := t.TempDir(), 0
				r, out, _, ok := fixtureRun(t.Context(), t, tdir, deadline,
					section{name: "a", run: tc.run}, section{name: "b", run: func(*S) { next++ }})
				if ok || r.fail != tc.fails || strings.Contains(out, "RETRY") || len(r.short) != 0 {
					t.Errorf("passed %v, %d failed, short %v:\n%s", ok, r.fail, r.short, out)
				}
				has(t, out, tc.says)
				if tc.at == "" {
					if next != 1 || strings.Contains(out, errDeadline.Error()) {
						t.Errorf("the next section ran %d times:\n%s", next, out)
					}
					return
				}
				has(t, out, "e2e: FAILED: the run reached its deadline of 80m00s, "+tc.at, "::error title=e2e failed::a: the run reached its deadline")
				if next != 0 || Exists(filepath.Join(tdir, "a")) {
					t.Errorf("the next section ran %d times, a's timings kept %v", next, Exists(filepath.Join(tdir, "a")))
				}
			})
		})
	}
}

// --deadline and --github are for one slot's run, and --github for a job of
// GitHub's, which names the file of its summary.
func TestHarnessGitHubOptions(t *testing.T) {
	secs := []section{{name: "project"}}
	for _, tc := range []struct {
		args    string
		summary string
		wantErr string
	}{
		{args: "--deadline 80m --github", summary: "/tmp/x"},
		{args: "--github", wantErr: "GITHUB_STEP_SUMMARY"},
		{args: "--github --slots 2", summary: "/tmp/x", wantErr: "not --slots"},
		{args: "--deadline 80m --slots 2", wantErr: "not --slots"},
		{args: "--deadline 80m --newest-base", wantErr: "not --slots or --newest-base"},
		{args: "--deadline -1m", wantErr: "--deadline takes"},
	} {
		t.Setenv("GITHUB_STEP_SUMMARY", tc.summary)
		fs := flag.NewFlagSet("e2e", flag.ContinueOnError)
		registerFlags(fs)
		if err := fs.Parse(strings.Fields(tc.args)); err != nil {
			t.Fatal(err)
		}
		o, err := readOptions(fs, secs)
		switch {
		case tc.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: %v, want an error with %q", tc.args, err, tc.wantErr)
			}
		case err != nil || o.deadline != 80*time.Minute || o.github != tc.summary:
			t.Errorf("%s: deadline %v, summary %q, %v", tc.args, o.deadline, o.github, err)
		}
	}
}
