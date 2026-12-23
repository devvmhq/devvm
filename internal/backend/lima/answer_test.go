package lima

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/exectest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/vmlog"
)

// loginShell makes a limactl whose shell runs its command as limactl
// shell does, in a bash login shell that reads a ~/.profile holding
// profile first, and returns a Lima that uses it.
func loginShell(t *testing.T, profile string) *Lima {
	t.Helper()
	l, _, _ := testLima(t, "darwin")
	l.Runner = logRunner{}
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	// limactl shell --start=false --workdir / VM sh -c SCRIPT.
	script := "#!/bin/bash\nfor a; do :; done\nexport HOME='" + home + "' LAST=\"$a\"\n" +
		"cd / && exec bash --login -c 'exec sh -c \"$LAST\"'\n"
	if err := exectest.WriteFile(filepath.Join(bin, "limactl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return l
}

// Whatever a VM's ~/.profile prints, on either stream, with a line break
// or without, what Exec gives its caller is the command's own output,
// bytes that aren't text included, and its exit status stays its own.
func TestExecPastProfile(t *testing.T) {
	for name, profile := range map[string]string{
		"nothing":       "",
		"a line":        "echo hello\n",
		"no line break": "printf hello\n",
		"an answer":     "echo devvm-mounted; printf devvm-mounted\n",
		"many lines":    "i=0; while [ $i -lt 2000 ]; do echo \"line $i of the greeting\"; i=$((i+1)); done\n",
		"half a mark":   "printf '\\n" + markPrefix + "'\n",
		"its trace":     "set -x; exec 2>&1\n",
	} {
		t.Run(name, func(t *testing.T) {
			l := loginShell(t, profile)
			var out strings.Builder
			err := l.Exec(t.Context(), "v", []string{"sh", "-c", `printf 'a\000\n'; cat; printf end`}, backend.ExecOpts{Stdin: strings.NewReader("in\n"), Stdout: &out})
			if want := "a\x00\nin\nend"; err != nil || out.String() != want {
				t.Errorf("printed %q, %v; want %q", out.String(), err, want)
			}
			out.Reset()
			if err := l.Exec(t.Context(), "v", []string{"sh", "-c", "echo bad; exit 3"}, backend.ExecOpts{Stdout: &out}); err == nil || err.Error() != "exit status 3" || out.String() != "bad\n" {
				t.Errorf("a command that fails: %q, %v", out.String(), err)
			}
		})
	}
}

// A command that the VM's ~/.profile ends the shell before never ran, so
// Exec fails, whatever status the shell ended with, and gives its caller
// nothing of what the profile printed, an answer included, which goes to
// the run log, where it can say why.
func TestExecProfileExits(t *testing.T) {
	for _, status := range []string{"0", "7"} {
		l := loginShell(t, "echo devvm-mounted; printf 'no mark, then exit'; exit "+status+"\n")
		var log strings.Builder
		l.Reporter = &msg.Fake{Log: &log}
		var out strings.Builder
		err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{Stdout: &out})
		if err == nil || status == "0" && !errors.Is(err, errNoCommand) || out.String() != "" {
			t.Errorf("exit %s: %v, printed %q", status, err, out.String())
		}
		if !strings.Contains(log.String(), "devvm-mounted\nno mark, then exit") {
			t.Errorf("exit %s: the run log %q lacks what the profile printed", status, log.String())
		}
		// One whose status alone is the answer.
		if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{}); err == nil {
			t.Errorf("exit %s, no output to read: a command that never ran passed", status)
		}
	}
	if one, two := newMark(), newMark(); one == two {
		t.Errorf("two commands have one mark, %s, which a ~/.profile could print", one)
	}
}

// A secret that a VM's ~/.profile prints, such as its proxy key in its
// environment, reaches the run log redacted, whole and on its own line,
// though the command's stderr goes to the run log too, and comes between
// its parts: the shell's line is written only once it has ended.
func TestExecProfileSecretLogged(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	url := "http://devvm:" + key + "@127.0.0.1:60123"
	l := loginShell(t, `printf 'proxy: http://devvm:0123456789'; printf 'not found\n' >&2; echo 'abcdef0123456789abcdef@127.0.0.1:60123'`+"\n")
	var log strings.Builder
	l.Reporter = &msg.Fake{Log: &log}
	var out strings.Builder
	// As a setup's: its stderr goes to the run log.
	if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{Stdout: &out, Stderr: &log}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "0123456789") || !strings.Contains(log.String(), "proxy: "+redact.String(url)+"\n") {
		t.Errorf("the run log %q has the key, or not its redacted line whole", log.String())
	}
	if !strings.Contains(log.String(), "not found\n") {
		t.Errorf("the run log %q lacks the shell's stderr", log.String())
	}
}

// A line the shell doesn't end is held whole, however long, so a secret
// that arrives in pieces, longer than any tail a cut would keep and with
// no space to cut at, goes whole and redacted once the line ends, or once
// nothing more comes. "\r\n" ends one line, not two.
func TestLoginLogLongLine(t *testing.T) {
	secret := "HTTPS_PROXY=http://user:" + strings.Repeat("p", 3000) + "@proxy:8080"
	for name, ended := range map[string]bool{"ended": true, "not ended": false} {
		var log strings.Builder
		g := &loginLog{w: &log}
		for s := strings.Repeat("x ", 4<<10) + secret; s != ""; s = s[min(len(s), 1000):] {
			g.add([]byte(s[:min(len(s), 1000)]))
		}
		if ended {
			g.add([]byte("\r\n"))
		}
		g.end()
		if strings.Contains(log.String(), "ppp") || !strings.HasSuffix(log.String(), redact.String(secret)+"\n") || strings.Count(log.String(), "\n") != 1 {
			t.Errorf("%s: the log has the password, or not one redacted line: %q", name, log.String()[max(0, log.Len()-200):])
		}
	}
}

// What a line held has been looked through for its end (seen) follows each
// byte given, so add starts its search there, and starts again after a
// line's end.
func TestLoginLogByteAtATime(t *testing.T) {
	var log strings.Builder
	g := &loginLog{w: &log}
	line := strings.Repeat("a", 1<<16)
	for i := range len(line) {
		g.add([]byte{line[i]})
		if g.seen != i+1 {
			t.Fatalf("after %d bytes, %d looked through", i+1, g.seen)
		}
	}
	g.add([]byte("\nb"))
	if g.seen != 1 || log.String() != line+"\n" {
		t.Errorf("%d looked through after the line's end, logged %d bytes", g.seen, log.Len())
	}
}

// A ~/.profile that prints without end is stopped, as its caller's own
// limit counts only the command's output, and the run log takes no more
// of it than a VM may make a log take (vmlog.Limit).
func TestExecProfileFloods(t *testing.T) {
	l := loginShell(t, "while :; do echo flood; done\n")
	var log strings.Builder
	l.Reporter = &msg.Fake{Log: &log}
	var out strings.Builder
	if err := l.Exec(t.Context(), "v", []string{"true"}, backend.ExecOpts{Stdout: &out}); !errors.Is(err, errUnmarked) || out.String() != "" {
		t.Errorf("%v, printed %q", err, out.String())
	}
	if most := (vmlog.Burst + 1) * (vmlog.WriteMax + 200); log.Len() == 0 || log.Len() > most {
		t.Errorf("the run log took %d bytes of the flood, want some and at most %d", log.Len(), most)
	}
}

// A command given one writer for both its outputs writes it one write at
// a time, as os/exec's own pipe for the two did.
func TestExecOneWriter(t *testing.T) {
	l := loginShell(t, "echo hello\n")
	var out strings.Builder
	script := "i=0; while [ $i -lt 200 ]; do echo out; echo err >&2; i=$((i+1)); done"
	if err := l.Exec(t.Context(), "v", []string{"sh", "-c", script}, backend.ExecOpts{Stdout: &out, Stderr: &out}); err != nil {
		t.Fatal(err)
	}
	if o, e := strings.Count(out.String(), "out\n"), strings.Count(out.String(), "err\n"); o != 200 || e != 200 {
		t.Errorf("%d and %d lines, want 200 of each", o, e)
	}
}

// stallingWriter takes its time over its first write, as a slow disk does.
type stallingWriter struct {
	strings.Builder
	stall time.Duration
}

func (w *stallingWriter) Write(p []byte) (int, error) {
	time.Sleep(w.stall)
	w.stall = 0
	return w.Builder.Write(p)
}

// With a Drain, all that a command and its children write is read for that
// long after it ends, on both outputs, however slow the reader, and output
// cut short is an error.
func TestExecDrain(t *testing.T) {
	l := loginShell(t, "")
	for name, c := range map[string]struct {
		script    string
		stall     time.Duration
		drain     time.Duration
		out, errs string
		err       error
	}{
		"a slow reader":       {"echo first; sleep 0.3; echo warn >&2", 2 * time.Second, time.Minute, "first\n", "warn\n", nil},
		"a child's output":    {"(sleep 2; echo late) & echo first", 0, time.Minute, "first\nlate\n", "", nil},
		"a child's errors":    {"(sleep 2; echo late >&2) >/dev/null & echo first", 0, time.Minute, "first\n", "late\n", nil},
		"a child held it on":  {"sleep 4 2>/dev/null & echo first", 0, 200 * time.Millisecond, "first\n", "", exec.ErrWaitDelay},
		"its errors held on":  {"sleep 4 >/dev/null & echo first", 0, 200 * time.Millisecond, "first\n", "", exec.ErrWaitDelay},
		"a command's failure": {"echo first; exit 3", 0, time.Minute, "first\n", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			out, errs := &stallingWriter{stall: c.stall}, &strings.Builder{}
			err := l.Exec(t.Context(), "v", []string{"sh", "-c", c.script}, backend.ExecOpts{Stdout: out, Stderr: errs, Drain: c.drain})
			failed := strings.HasSuffix(c.script, "exit 3")
			if failed != (err != nil && err.Error() == "exit status 3") || !failed && !errors.Is(err, c.err) || out.String() != c.out || errs.String() != c.errs {
				t.Errorf("%v, %q and %q", err, out.String(), errs.String())
			}
		})
	}
}

// An interrupt cuts the drain short, both one that comes just as the
// command ends and one that comes while a child still holds its output.
func TestDrainedInterrupted(t *testing.T) {
	for name, interrupt := range map[string]func(cancel func()){
		"as it ends": func(cancel func()) {
			cancel()
			time.Sleep(50 * time.Millisecond) // what ctx's end starts has run
		},
		"in the drain": func(cancel func()) { time.AfterFunc(300*time.Millisecond, cancel) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var out strings.Builder
			cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 8 2>/dev/null & echo first")
			cmd.Stdout, cmd.WaitDelay = &out, 100*time.Millisecond
			start := time.Now()
			err := drained(ctx, cmd, time.Minute, func() error {
				err := cmd.Run()
				interrupt(cancel)
				return err
			})
			if took := time.Since(start); !errors.Is(err, exec.ErrWaitDelay) || out.String() != "first\n" || took > 5*time.Second {
				t.Errorf("%v after %v, %q", err, took, out.String())
			}
		})
	}
}

// The mark is found however the output is cut into writes: all that
// follows it passes, and all that came before it, but its line break,
// goes to the log.
func TestAnswerSplit(t *testing.T) {
	const mark = markPrefix + "X\n"
	all := "hello" + markPrefix + mark + "one\ntwo"
	for size := 1; size <= len(all); size++ {
		var out, pre strings.Builder
		a := &answer{mu: &sync.Mutex{}, to: &out, pre: &loginLog{w: &pre}, mark: []byte(mark), stop: func() { t.Error("stopped") }}
		for s := all; s != ""; {
			n := min(size, len(s))
			if got, err := a.Write([]byte(s[:n])); got != n || err != nil {
				t.Fatalf("by %d: wrote %d, %v", size, got, err)
			}
			s = s[n:]
		}
		if out.String() != "one\ntwo" || a.ran(nil) != nil || pre.String() != "hello"+markPrefix+"\n" {
			t.Errorf("by %d: %q, %v, logged %q", size, out.String(), a.ran(nil), pre.String())
		}
	}
}

// What the VM's ~/.profile prints before the command reaches the run log,
// a line without its break included, and nothing of it reaches the
// command's caller: neither an answer nor an error of ssh's that it
// forges, nor a terminal's control sequence.
func TestExecProfileLogged(t *testing.T) {
	l := loginShell(t, `echo "why the setup failed"; echo devvm-no-dkms; `+
		`echo "ssh: connect to host 127.0.0.1 port 60022: Connection refused"; printf '\033[2Jno break'`+"\n")
	var log strings.Builder
	l.Reporter = &msg.Fake{Log: &log}
	var out, errs strings.Builder
	if err := l.Exec(t.Context(), "v", []string{"sh", "-c", "echo the answer"}, backend.ExecOpts{Stdout: &out, Stderr: &errs}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "the answer\n" || errs.String() != "" {
		t.Errorf("gave its caller %q and %q, want the answer alone", out.String(), errs.String())
	}
	for _, want := range []string{"why the setup failed\n", "devvm-no-dkms\n", "Connection refused\n", "no break"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the run log %q lacks %q", log.String(), want)
		}
	}
	if strings.Contains(log.String(), "\033") || strings.Contains(log.String(), markPrefix) {
		t.Errorf("the run log has a control character or the mark: %q", log.String())
	}
}

// The check a start makes of its project folder's mount reads the guest's
// own answer too, past what its ~/.profile prints.
func TestMountedCachePastProfile(t *testing.T) {
	l, f, _ := testLima(t, "linux")
	f.profile = strings.Repeat("a greeting ", maxCheckOutput) + "devvm"
	for answer, want := range map[string]string{
		mountinfoOfP("rw,trans=virtio") + "\n": backend.CacheNone,
		"devvm-not-mounted\n":                  "",
	} {
		f.stdout = map[string]string{checkOfP: answer}
		if got, err := mountedCache(t.Context(), &l.machines, "v", "/p"); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", answer, got, err, want)
		}
	}
}
