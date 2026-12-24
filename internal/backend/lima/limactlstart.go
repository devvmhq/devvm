package lima

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// ExitedError is devvm limactl's limactl, which devvm ran as its own
// child, exiting with Code once it had said why itself: devvm limactl
// exits with it, saying nothing more.
type ExitedError struct{ Code int }

func (e *ExitedError) Error() string { return "limactl exited with " + strconv.Itoa(e.Code) }

// exited is err, a limactl's that devvm limactl ran as its own child, as
// devvm limactl's: an ExitedError once limactl exited with a code, and
// program_missing when there's no limactl to run.
func exited(err error) error {
	if e, ok := errors.AsType[*exec.ExitError](err); ok && e.ExitCode() > 0 {
		return &ExitedError{Code: e.ExitCode()}
	}
	if errors.Is(err, exec.ErrNotFound) {
		return limaMissing()
	}
	return err
}

// startsAt reports whether the limactl command cmd starts a VM as devvm
// limactl runs it on macOS (runOwnStart): start, and shell, edit, clone and
// rename with --start. at is where the VM it starts is among the words
// that aren't options: the first, or for clone and rename, which start
// the VM they make, the second.
func startsAt(cmd string) (at int, ok bool) {
	switch cmd {
	case "start", "shell", "edit":
		return 0, true
	case "clone", "rename":
		return 1, true
	}
	return 0, false
}

// limactlOption reports whether name, an option's long name, is one
// Lima 2.3's limactl cmd has, a command startsAt has (limactl cmd --help),
// or a global option every command has, and whether it takes a value
// rather than a true or false of its own. limactl start's own are only
// those that leave the VM as it is: --timeout and --progress.
func limactlOption(cmd, name string) (value, ok bool) {
	switch name {
	case "log-level", "log-format":
		return true, true
	case "debug", "tty", "yes", "help":
		return false, true
	}
	switch cmd {
	case "start":
		switch name {
		case "timeout":
			return true, true
		case "progress":
			return false, true
		}
	case "shell":
		switch name {
		case "shell", "sync", "sync-exclude", "workdir":
			return true, true
		case "preserve-env", "reconnect", "start":
			return false, true
		}
	case "edit", "clone", "rename":
		switch name {
		case "block-device", "cpus", "disk", "dns", "memory", "mount", "mount-only", "mount-type", "network",
			"param", "set", "shell", "ssh-port", "vm-type":
			return true, true
		case "mount-inotify", "mount-none", "mount-writable", "nested-virt", "rosetta", "start", "video":
			return false, true
		}
	}
	return false, false
}

// startArgs is devvm limactl's arguments to a command startsAt has, as
// limactl reads them (readStart).
type startArgs struct {
	cmd string
	// kept is the arguments but each --start, and words is the index in
	// kept of each word that isn't an option, the command's own name left
	// out: for a shell, the VM's alone, as what follows it is the command
	// the shell runs.
	kept  []string
	words []int
	// globals is the global options and their values but --tty and --yes,
	// which a start that devvm limactl makes of another command's --start
	// gets too.
	globals []string
	// starts is the last --start's value, help whether it asks for help,
	// and unknown the first option devvm doesn't know, whose value, if any,
	// it can't tell from a word ("" for none), or a --start whose value
	// isn't true or false.
	starts, help bool
	unknown      string
}

// readStart reads args, those of a command startsAt has, cmd, as limactl
// does: options anywhere, before the command's name too, until "--", but
// a shell's only until its VM, as its own command follows.
func readStart(cmd string, args []string) startArgs {
	s := startArgs{cmd: cmd}
	named := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--" || cmd == "shell" && len(s.words) > 0:
			for _, w := range args[i:] {
				if w != "--" && (cmd != "shell" || len(s.words) == 0) {
					s.words = append(s.words, len(s.kept))
				}
				s.kept = append(s.kept, w)
			}
			return s
		case !strings.HasPrefix(a, "-") || a == "-":
			if a == cmd && !named {
				named = true
			} else {
				s.words = append(s.words, len(s.kept))
			}
			s.kept = append(s.kept, a)
		default:
			i = s.option(args, i)
		}
	}
	return s
}

// option reads the option args[i] (readStart), and returns the index of
// its last word: its value's, when it takes one that follows it.
func (s *startArgs) option(args []string, i int) int {
	a := args[i]
	name, value, eq := strings.Cut(strings.TrimPrefix(a, "--"), "=")
	if !strings.HasPrefix(a, "--") {
		switch a {
		case "-h":
			name = "help"
		case "-y":
			name = "yes"
		default:
			name = ""
		}
	}
	takes, ok := limactlOption(s.cmd, name)
	if !ok {
		if s.unknown == "" {
			s.unknown = a
		}
		s.kept = append(s.kept, a)
		return i
	}
	words := []string{a}
	if takes && !eq && i+1 < len(args) {
		i++
		words = append(words, args[i])
	}
	switch name {
	case "start":
		b, err := strconv.ParseBool(value)
		if !eq {
			b, err = true, nil
		}
		if err == nil {
			s.starts = b
			return i
		}
		if s.unknown == "" {
			s.unknown = a
		}
	case "help":
		// The last --help counts, as for any option pflag reads, and
		// --help=false asks for none, so the command runs.
		b, err := strconv.ParseBool(value)
		if !eq {
			b, err = true, nil
		}
		if err == nil {
			s.help = b
		} else if s.unknown == "" {
			s.unknown = a
		}
	case "log-level", "log-format", "debug":
		s.globals = append(s.globals, words...)
	}
	s.kept = append(s.kept, words...)
	return i
}

// startPlan is how devvm limactl runs a command that starts a VM on
// macOS (runOwnStart): first the command itself without its start, its
// before (edit, clone, rename; nil for none), then the VM's start, as
// limactl start's arguments with the VM last, then the command that runs
// once the VM runs, its after (a shell; nil for none), in devvm's place.
type startPlan struct {
	vm            vmname.VM
	before, after []string
	start         []string
	// input is whether the start reads devvm's input: limactl start's own
	// does.
	input bool
}

// planStart reports whether args, devvm limactl's on macOS, start a VM,
// and plans it: a start of a VM in d's Lima home, with none of limactl
// start's options that change it (limactlOption), or a shell's, an
// edit's, a clone's or a rename's --start, the shell's and the edit's of
// a VM in it too. Any other is refused, naming the option devvm doesn't
// take (limactl_start_option_refused) or saying it starts only a VM
// there (limactl_start_no_vm). One asking for help starts nothing.
func planStart(d paths.Dirs, args []string) (startPlan, bool, error) {
	cmd, _ := signalsPIDs(args)
	at, ok := startsAt(cmd)
	if !ok {
		return startPlan{}, false, nil
	}
	s := readStart(cmd, args)
	if cmd != "start" && !s.starts {
		return startPlan{}, false, nil
	}
	// An option devvm doesn't know comes first, as a -h after it may be
	// its value.
	if s.unknown != "" {
		return startPlan{}, false, msg.LimactlStartOptionRefused(s.unknown)
	}
	if s.help {
		return startPlan{}, false, nil
	}
	if len(s.words) <= at {
		return startPlan{}, false, msg.LimactlStartNoVM()
	}
	vm, err := vmname.ParseListed(s.kept[s.words[at]])
	if err != nil {
		return startPlan{}, false, msg.LimactlStartNoVM().Because(err)
	}
	if at == 0 {
		if _, err := os.Lstat(filepath.Join(d.LimaVM(vm), "lima.yaml")); err != nil {
			return startPlan{}, false, msg.LimactlStartNoVM().Because(err)
		}
	}
	p := startPlan{vm: vm, start: slices.Concat(s.globals, []string{"start", "--tty=false", vm.String()})}
	switch cmd {
	case "start":
		// The VM last, as devvm's watch for its hostagent knows limactl
		// start by it (vmPIDs.spawned).
		p.start = append(slices.Delete(slices.Clone(s.kept), s.words[at], s.words[at]+1), vm.String())
		p.input = true
	case "shell":
		p.after = noStart(s.kept)
	default:
		p.before = noStart(s.kept)
	}
	return p, true, nil
}

// runOwnStart runs p, a start devvm limactl planned (planStart), on macOS:
// the command it runs first, then the VM's start, then, in devvm's place,
// the command that runs once the VM runs. The start is devvm's own start
// of an open VM, but for the VM's config and disks, which it leaves as
// they are: devvm limactl leaves the VM unconfined, whatever its tier. It
// readies the VM as devvm's start does (ready), checks a slim VM's disks
// (slimDisks.asIs), and runs limactl start, in devvm's terminal, under
// the profile that keeps it from signalling any process but its own and
// its children (signalsOnly), with the VM's pid lock held, its pid files
// taken off first, and its hostagent recorded, so devvm's stop pins it
// (startPinned). A VM that runs isn't started.
func runOwnStart(ctx context.Context, l *Lima, p startPlan) error {
	if p.before != nil {
		cmd := limactlChild(ctx, l.Dirs, p.before)
		cmd.Stdin = os.Stdin
		if err := l.Runner.Attach(cmd); err != nil {
			return exited(err)
		}
	}
	if err := startAsIs(ctx, &l.machines, p); err != nil {
		return err
	}
	if p.after != nil {
		return execLimactl(l.Dirs, p.after, true)
	}
	return nil
}

// startAsIs is runOwnStart's start of p's VM.
func startAsIs(ctx context.Context, l *machines, p startPlan) error {
	stop := l.Status(msg.Starting(p.vm.String()))
	in, stopped, running, err := ready(ctx, l, p.vm, nil)
	if err == nil && !running {
		err = slimDisks{l.Lima}.asIs(in, stopped)
	}
	stop()
	if err != nil || running {
		return err
	}
	// Its records: the user's alone.
	for _, dir := range []string{l.Dirs.Run(), l.Dirs.VM(p.vm).Run()} {
		if err := state.PrivateDir(dir); err != nil {
			return err
		}
	}
	cmd := limactlChild(ctx, l.Dirs, p.start)
	if p.input {
		cmd.Stdin = os.Stdin
	}
	defer l.redactLog(p.vm)
	ran, err := l.startPinned(ctx, p.vm, func() error { return l.Runner.Attach(cmd) }, backend.NetDirect, time.Now())
	if err != nil {
		return err
	}
	return exited(ran)
}
