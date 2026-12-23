package vm

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// guestLine is the report of a VM on systemd whose clock is ahead of this
// machine's.
func guestLine(agent string, ahead time.Duration) string {
	return fmt.Sprintf("agent=%s init=systemd time=%d\n", agent, time.Now().Add(ahead).Unix())
}

// A VM's report is guestagent.sh's whole line, the last one, after
// whatever else the output holds: any other last line, or more than
// devvm reads, says nothing. The clock is off past 30 seconds, ahead or
// behind, however far the VM says it is.
func TestParseGuestReport(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	known := func(up, off bool) guestReport { return guestReport{known: true, up: up, off: off} }
	for out, want := range map[string]guestReport{
		"agent=up init=systemd time=1800000000\n":    known(true, false),
		"agent=down init=systemd time=1800000000\n":  known(false, false),
		"agent=up init=systemd time=1799999970\n":    known(true, false),
		"agent=up init=systemd time=1800000030\n":    known(true, false),
		"agent=up init=systemd time=1799999969\n":    known(true, true),
		"agent=up init=systemd time=1800000031\n":    known(true, true),
		"agent=down init=systemd time=1799996400\n":  known(false, true),
		"agent=up init=systemd time=0\n":             known(true, true),
		"agent=up init=systemd time=999999999999\n":  known(true, true),
		"agent=up init=systemd time=9999999999999\n": {},
		"":                                                                                {},
		"agent=up init=systemd time=\n":                                                   {},
		"agent=up init=systemd time=-1\n":                                                 {},
		"agent=up init=systemd time=0x10\n":                                               {},
		"agent=up init=systemd time=1800000000":                                           {},
		"agent=up init=systemd time=1800000000\r\n":                                       {},
		"agent=up init=systemd time=1800000000\n\n":                                       {},
		"\nagent=up init=systemd time=1800000000\n":                                       known(true, false),
		"hello\nagent=up init=systemd time=1800000000\n":                                  known(true, false),
		"agent=up init=systemd time=1800000000\nhello\n":                                  {},
		"agent=maybe init=systemd time=1800000000\n":                                      {},
		"agent=up init=openrc time=1800000000\n":                                          {known: true, up: true, openrc: true},
		"agent=up init=openrc time=1\n":                                                   {known: true, up: true, openrc: true, off: true},
		"agent=up init=runit time=1800000000\n":                                           {},
		"agent=up init= time=1800000000\n":                                                {},
		"agent=up time=1800000000\n":                                                      {},
		"x agent=up init=systemd time=1800000000\n":                                       {},
		"agent=up init=systemd time=1800000000\nagent=down init=systemd time=1\n":         known(false, true),
		"agent=down\x1b[2J time=1800000000\n":                                             {},
		strings.Repeat("x", guestReportMax):                                               {},
		strings.Repeat("x", guestReportMax) + "agent=up\n":                                {},
		"agent=up init=systemd time=" + strings.Repeat("1", 4<<10) + "\n":                 {},
		strings.Repeat("x\n", guestReportMax) + "agent=up init=systemd time=1800000000\n": {},
	} {
		b := &bounded{max: guestReportMax}
		_, _ = io.WriteString(b, out)
		if got := parseGuestReport(b, now); got != want {
			t.Errorf("%.40q: %+v, want %+v", out, got, want)
		}
	}
	// A whole line that more followed, past what devvm reads.
	b := &bounded{max: len("agent=up init=systemd time=1800000000\n")}
	_, _ = io.WriteString(b, "agent=up init=systemd time=1800000000\nmore")
	if got := parseGuestReport(b, now); got != (guestReport{}) {
		t.Errorf("a line that more followed: %+v", got)
	}
}

// A launch warns when the guest agent isn't running, at once. A clock
// that's off gets 15 seconds, under a status line of its own, then one
// more look: Lima having set it by then says nothing, and one still off
// is warned of, or the guest agent, when it has stopped by then. A VM that
// doesn't say, then or at first, or never answers, is warned of nothing.
func TestWarnGuestAgent(t *testing.T) {
	vm := vmname.VM("devvm-a-0123456789abcd")
	const hour = time.Hour
	down := "vm_guest_agent_down vm=" + vm.String()
	off := "vm_clock_off command=sudo systemctl restart lima-guestagent vm=" + vm.String()
	offOpenRC := "vm_clock_off command=sudo pkill -KILL -x lima-guestagent; sudo rc-service lima-guestagent restart vm=" + vm.String()
	hangs := func(ctx context.Context, _ io.Writer) error { <-ctx.Done(); return ctx.Err() }
	says := func(agent string, ahead time.Duration) func(context.Context, io.Writer) error {
		return func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, guestLine(agent, ahead))
			return err
		}
	}
	for name, tc := range map[string]struct {
		first guestReport
		again func(context.Context, io.Writer) error // nil: not asked again
		took  time.Duration
		want  string
	}{
		"well":              {first: guestReport{known: true, up: true}},
		"didn't say":        {first: guestReport{}},
		"agent down":        {first: guestReport{known: true}, want: down},
		"down, clock off":   {first: guestReport{known: true, off: true}, want: down},
		"off once":          {guestReport{known: true, up: true, off: true}, says("up", 0), 15 * time.Second, ""},
		"off twice, behind": {guestReport{known: true, up: true, off: true}, says("up", -hour), 15 * time.Second, off},
		"off twice, ahead":  {guestReport{known: true, up: true, off: true}, says("up", hour), 15 * time.Second, off},
		"off twice, OpenRC": {guestReport{known: true, up: true, off: true, openrc: true}, func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, strings.Replace(guestLine("up", -hour), "systemd", "openrc", 1))
			return err
		}, 15 * time.Second, offOpenRC},
		"stopped since": {guestReport{known: true, up: true, off: true}, says("down", -hour), 15 * time.Second, down},
		"failed since": {guestReport{known: true, up: true, off: true}, func(_ context.Context, w io.Writer) error {
			_, _ = io.WriteString(w, guestLine("up", -hour))
			return io.ErrUnexpectedEOF
		}, 15 * time.Second, ""},
		"never answers": {guestReport{known: true, up: true, off: true}, hangs, 25 * time.Second, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var said, waits []string
				r := &msg.Fake{OnWarn: func(m msg.M) { said = append(said, m.Names()) }, OnStatus: func(m msg.M) { waits = append(waits, m.Names()) }}
				asked := 0
				b := funcExec{Fake: backendtest.New("fake", nil), fn: func(ctx context.Context, argv []string, o backend.ExecOpts) error {
					asked++
					if len(argv) != 3 || argv[0] != "sh" || argv[1] != "-c" || !strings.Contains(argv[2], "lima-guestagent") || o.Agent != "/vm/agent" {
						t.Errorf("ran %.60q with agent %q", argv, o.Agent)
					}
					return tc.again(ctx, o.Stdout)
				}}
				start := time.Now()
				syncer{&Env{Assets: assets.FS, Reporter: r}}.warnGuestAgent(t.Context(), b, vm, "/vm/agent", tc.first)
				if got := strings.Join(said, "\n"); got != tc.want {
					t.Errorf("said %q, want %q", got, tc.want)
				}
				if took := time.Since(start); took != tc.took {
					t.Errorf("took %s, want %s", took, tc.took)
				}
				var wantWaits []string
				if tc.again != nil {
					wantWaits = []string{"vm_clock_waiting vm=" + vm.String()}
				}
				if asked != len(wantWaits) || !slices.Equal(waits, wantWaits) {
					t.Errorf("asked %d times, under %q, want %q", asked, waits, wantWaits)
				}
			})
		})
	}
}

// A test build's ClockWait stands in for the 15 seconds.
func TestClockWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := funcExec{Fake: backendtest.New("fake", nil), fn: func(_ context.Context, _ []string, o backend.ExecOpts) error {
			_, err := io.WriteString(o.Stdout, guestLine("up", 0))
			return err
		}}
		start := time.Now()
		r := syncer{&Env{Assets: assets.FS, Reporter: &msg.Fake{}, ClockWait: 2 * time.Second}}.clockAgain(t.Context(), b, "devvm-a-0123456789abcd", "")
		if took := time.Since(start); took != 2*time.Second || r != (guestReport{known: true, up: true}) {
			t.Errorf("%+v after %s", r, took)
		}
	})
}

// A setup's stdout goes into the run log after its stderr, whether it
// worked or failed: its report and what sync.sh has for devvm can say
// why. What the VM's login files print first is the backend's to log
// (lima's TestExecProfileLogged).
func TestSyncLogsStdout(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	for _, fails := range []error{nil, io.ErrUnexpectedEOF} {
		var log strings.Builder
		fake(e).Log = &log
		f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
			if argv[len(argv)-1] != syncCmd {
				return nil
			}
			_, _ = io.WriteString(o.Stdout, "from the setup's stdout\n")
			_, _ = io.WriteString(o.Stderr, "from the setup\n")
			return fails
		}
		_, err := e.syncer.sync(t.Context(), f, st, "web", nil, backend.Confinement{})
		if (err != nil) != (fails != nil) || log.String() != "from the setup\nfrom the setup's stdout\n" {
			t.Errorf("failing with %v: %v, logged %q", fails, err, log.String())
		}
	}
}

// A setup's stdout past the log's cap is cut in the log, which says so,
// and then holds no report.
func TestSyncStdoutCut(t *testing.T) {
	t.Parallel()
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	var log strings.Builder
	fake(e).Log = &log
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if argv[len(argv)-1] == syncCmd {
			_, _ = io.WriteString(o.Stdout, strings.Repeat("x\n", vmLogMax/2)+guestLine("down", 0))
		}
		return nil
	}
	r, err := e.syncer.sync(t.Context(), f, st, "web", nil, backend.Confinement{})
	if err != nil || r != (guestReport{}) || log.Len() != vmLogMax+len(vmLogCut) || !strings.HasSuffix(log.String(), vmLogCut) {
		t.Errorf("%+v, %v, logged %d bytes", r, err, log.Len())
	}
}

// The VM's clock is compared with this machine's as the setup ends,
// however long it took.
func TestSyncClockAfterSetup(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	synctest.Test(t, func(t *testing.T) {
		b := funcExec{Fake: f, fn: func(_ context.Context, _ []string, o backend.ExecOpts) error {
			time.Sleep(10 * time.Minute)
			_, err := io.WriteString(o.Stdout, guestLine("up", 0))
			return err
		}}
		r, err := e.syncer.sync(t.Context(), b, st, "web", nil, backend.Confinement{})
		if err != nil || r != (guestReport{known: true, up: true}) {
			t.Errorf("after a long setup: %+v, %v", r, err)
		}
	})
}

// A launch's second look at the clock goes over the connection its setup
// went over, with the VM's own SSH agent.
func TestLaunchClockAgainAgent(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	e.ClockWait = time.Millisecond
	var setup, again []string
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		switch last := argv[len(argv)-1]; {
		case last == syncCmd:
			setup = append(setup, o.Agent)
		case strings.Contains(last, "lima-guestagent"):
			again = append(again, o.Agent)
		default:
			return nil
		}
		_, err := io.WriteString(o.Stdout, guestLine("up", -time.Hour))
		return err
	}
	existingVM(t, e, Options{Network: "open", SSHAgent: true})
	if len(setup) != 1 || setup[0] == "" || !slices.Equal(again, setup) {
		t.Errorf("the setup's agent %q, the second look's %q", setup, again)
	}
}

// An interrupt ends the wait for the clock at once, with no warning and no
// other look.
func TestWarnGuestAgentInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &msg.Fake{OnWarn: func(m msg.M) { t.Errorf("said %s", m.Names()) }}
		b := funcExec{Fake: backendtest.New("fake", nil), fn: func(context.Context, []string, backend.ExecOpts) error {
			t.Error("asked the VM again")
			return nil
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		syncer{&Env{Assets: assets.FS, Reporter: r}}.warnGuestAgent(ctx, b, "devvm-a-0123456789abcd", "", guestReport{known: true, up: true, off: true})
		if took := time.Since(start); took != time.Second {
			t.Errorf("took %s", took)
		}
	})
}

// A launch reads the report its setup ends with, from the setup's stdout
// alone, and warns by it.
func TestLaunchWarnsGuestAgent(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	report := guestLine("down", 0)
	var said []string
	fake(e).OnWarn = func(m msg.M) { said = append(said, m.ID()) }
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if argv[len(argv)-1] != syncCmd {
			return nil
		}
		_, _ = io.WriteString(o.Stderr, "agent=up init=systemd time=1\n")
		_, err := io.WriteString(o.Stdout, report)
		return err
	}
	existingVM(t, e, Options{Network: "open"})
	if !slices.Contains(said, "vm_guest_agent_down") {
		t.Errorf("a new VM's launch said %q", said)
	}
	// The script whose report that is went with the setup.
	want, err := fs.ReadFile(assets.FS, "guest/guestagent.sh")
	if got := staged(t, f)["guestagent.sh"]; err != nil || got != string(want) {
		t.Errorf("sent guestagent.sh %q, %v", got, err)
	}
	said, report = nil, guestLine("up", 0)
	if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	if slices.Contains(said, "vm_guest_agent_down") || slices.Contains(said, "vm_clock_off") {
		t.Errorf("a well VM's launch said %q", said)
	}
}

// syncCmd sends what sync.sh prints to stderr, so stdout is the file it
// leaves for devvm, said, each line of it whole, then guestagent.sh's
// report, which gets 10 seconds. A failed setup
// reports nothing and keeps its exit code, and a report that fails or
// takes too long leaves the setup a success. The folder it unpacked is
// gone each time.
func TestSyncCmdReport(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sync, report string
		code         int
		out, errs    string
	}{
		"works":        {"echo setup; echo more >&2", "echo report", 0, "\nbashrc=own\nreport\n", "setup\nmore\n"},
		"setup fails":  {"echo setup; exit 3", "echo report", 3, "", "setup\n"},
		"report fails": {"echo setup", "exit 4", 0, "\nbashrc=own\n", "setup\n"},
		"report slow":  {"echo setup", "echo slow", 0, "\nbashrc=own\n", "setup\n"},
	} {
		s := &stage{}
		s.put("sync.sh", 0o755, []byte("echo bashrc=own > \"$(dirname \"$0\")/said\"\n"+tc.sync+"\n"))
		s.put(guestAgentScript, 0o755, []byte(tc.report+"\n"))
		data, err := s.tar()
		if err != nil {
			t.Fatal(err)
		}
		bin, tmp := t.TempDir(), t.TempDir()
		// The VM's own commands: mktemp in a folder the test looks in, a
		// timeout that notes its limit and ends a slow report as GNU's
		// does, as macOS has none, and GNU tar, whose --warning macOS's
		// tar doesn't have: -m keeps it from saying that a time Go rounded
		// up is in the future, as --warning=no-timestamp does.
		unpacked, limit := filepath.Join(tmp, "unpacked"), filepath.Join(bin, "limit")
		writeProgram(t, filepath.Join(bin, "mktemp"), `mkdir "`+unpacked+`" && echo "`+unpacked+`"`)
		writeProgram(t, filepath.Join(bin, "timeout"), `echo "$1" > "`+limit+`"; shift; ! grep -q slow "$2" || exit 124; exec "$@"`)
		tar, err := exec.LookPath("tar")
		if err != nil {
			t.Fatal(err)
		}
		writeProgram(t, filepath.Join(bin, "tar"), `exec `+tar+` -xmf - -C "$4"`)
		cmd := exec.CommandContext(t.Context(), "bash", "-c", syncCmd)
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
		var out, errs strings.Builder
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(string(data)), &out, &errs
		_ = cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != tc.code || out.String() != tc.out || errs.String() != tc.errs {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, want %d, %q, %q", name, code, out.String(), errs.String(), tc.code, tc.out, tc.errs)
		}
		if got, _ := os.ReadFile(limit); tc.code == 0 && string(got) != "10\n" { //nolint:gosec // the test's own file
			t.Errorf("%s: the report's limit %q, want 10 seconds", name, got)
		}
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Errorf("%s: left %v", name, left)
		}
	}
}

// writeProgram writes a program of one shell script to path.
func writeProgram(t *testing.T, path, script string) {
	t.Helper()
	if err := exectest.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// guestagent.sh asks systemd where it runs, and OpenRC, through sudo,
// elsewhere, whether lima-guestagent runs, and prints that, which of them
// it asked and the VM's time on one line, with nothing of theirs: devvm
// reads what it prints.
func TestGuestAgentScript(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(assets.FS, "guest/"+guestAgentScript)
	if err != nil {
		t.Fatal(err)
	}
	const booted = "/run/systemd/system"
	if strings.Count(string(src), booted) != 1 {
		t.Fatalf("guestagent.sh doesn't look for %s once", booted)
	}
	for _, tc := range []struct {
		name    string
		systemd bool
		code    string // the exit code of the service manager's answer; "" for no service manager
		process bool   // the guest agent's process is there
		up      bool
		asked   string
	}{
		{"systemd, running", true, "0", true, true, "systemctl is-active lima-guestagent\n"},
		{"systemd, stopped", true, "3", true, false, "systemctl is-active lima-guestagent\n"},
		{"OpenRC, running", false, "0", true, true, "sudo -n rc-service lima-guestagent status\n"},
		{"OpenRC, its supervisor alone", false, "0", false, false, "sudo -n rc-service lima-guestagent status\n"},
		{"OpenRC, stopped", false, "3", true, false, "sudo -n rc-service lima-guestagent status\n"},
		{"OpenRC, crashed", false, "32", true, false, "sudo -n rc-service lima-guestagent status\n"},
		{"neither", false, "", true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			if tc.code != "" {
				for _, p := range []string{"systemctl", "sudo"} {
					writeProgram(t, filepath.Join(dir, p), `read -r in; echo "`+p+` $*$in" >> "`+calls+`"; echo active; echo noise >&2; exit `+tc.code)
				}
			}
			if tc.process {
				writeProgram(t, filepath.Join(dir, "pgrep"), `[ "$*" = "-x lima-guestagent" ] && echo 42`)
			} else {
				writeProgram(t, filepath.Join(dir, "pgrep"), `exit 1`)
			}
			run := filepath.Join(dir, "run")
			if tc.systemd {
				run = dir
			}
			writeProgram(t, filepath.Join(dir, "date"), `[ "$*" = +%s ] && echo 1800000000`)
			// Something printed first, without ending its line.
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "printf hello\n"+strings.Replace(string(src), booted, run, 1)) //nolint:gosec // devvm's own script, on the test's files
			cmd.Env = []string{"PATH=" + dir}
			cmd.Stdin = strings.NewReader(" input\n") // which the service manager doesn't get
			var errs strings.Builder
			cmd.Stderr = &errs
			out, err := cmd.Output()
			if err != nil || errs.Len() > 0 {
				t.Errorf("failed: %v, stderr %q", err, errs.String())
			}
			b := &bounded{max: guestReportMax}
			_, _ = b.Write(out)
			want := guestReport{known: true, up: tc.up, openrc: !tc.systemd}
			if got := parseGuestReport(b, time.Unix(1_800_000_000, 0)); got != want {
				t.Errorf("printed %q: %+v, want %+v", out, got, want)
			}
			if asked, _ := os.ReadFile(calls); string(asked) != tc.asked { //nolint:gosec // the test's own file
				t.Errorf("asked %q, want %q", asked, tc.asked)
			}
		})
	}
}
