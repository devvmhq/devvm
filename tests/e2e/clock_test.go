//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// clockVM is a running VM whose clock and guest agent a section checks:
// sh runs a script in it, and devvm runs devvm in its folder, its messages
// by name and its shell ending at once. openrc says OpenRC runs its
// services, not systemd.
type clockVM struct {
	s      *S
	vm     string
	openrc bool
	sh     func(script string) (Res, error)
	devvm  func(args ...string) (Res, error)
}

// stop is the command that stops the VM's guest agent, and restart the one
// vm_clock_off names, which restarts it.
func (c clockVM) stop() string {
	if c.openrc {
		return "sudo rc-service lima-guestagent stop"
	}
	return "sudo systemctl stop lima-guestagent"
}

func (c clockVM) restart() string {
	if c.openrc {
		return "sudo pkill -KILL -x lima-guestagent; sudo rc-service lima-guestagent restart"
	}
	return "sudo systemctl restart lima-guestagent"
}

// setBack sets the VM's clock back an hour, and fails unless the VM then
// says it is.
func (c clockVM) setBack() error {
	r, err := c.sh(`sudo date -s "@$(($(date +%s) - 3600))" >/dev/null && date +%s`)
	if err != nil {
		return fmt.Errorf("setting its clock back: %w: %s", err, r.Out)
	}
	off, err := behind(r)
	if err == nil && off < 3500*time.Second {
		err = fmt.Errorf("its clock didn't go back an hour: it's %s behind", off)
	}
	return err
}

// behind is how far r's date +%s is behind this machine's clock.
func behind(r Res) (time.Duration, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(r.Stdout), 10, 64)
	if err != nil {
		return 0, err
	}
	return time.Since(time.Unix(n, 0)), nil
}

// right waits for the VM's clock to be within 2 seconds of this machine's,
// for at most 15 seconds.
func (c clockVM) right() error { return c.rightWithin(15 * time.Second) }

// rightWithin is right for at most d, as Lima's hostagent takes a moment to
// find a guest agent that restarted.
func (c clockVM) rightWithin(d time.Duration) error {
	return c.s.Until(d, func() error {
		r, err := c.sh("date +%s")
		if err != nil {
			return err
		}
		off, err := behind(r)
		if err == nil && off.Abs() > 2*time.Second {
			err = fmt.Errorf("its clock is %s behind", off)
		}
		return err
	})
}

// says launches the VM with args, and fails unless the launch warns of
// its guest agent or its clock with the message want alone, "" for
// neither. vm_clock_off names the VM's own command (restart).
func (c clockVM) says(want string, args ...string) error {
	r, err := c.devvm(args...)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	for id, line := range map[string]string{
		"vm_guest_agent_down": "devvm: vm_guest_agent_down vm=" + c.vm,
		"vm_clock_off":        "devvm: vm_clock_off command=" + c.restart() + " vm=" + c.vm,
	} {
		if id == want && !HasLine(r.Out, line) || id != want && strings.Contains(r.Out, id) {
			return fmt.Errorf("the launch said %s wrongly, want %q alone:\n%s", id, want, lastLines(r.Out, 20))
		}
	}
	return nil
}

// clockBack checks that Lima sets a VM's clock that went back an hour
// within 15 seconds, and that a launch meanwhile says nothing of it: the
// first launch after this machine wakes. Nor does the launch that boots
// the VM, whose guest agent has only just started. Lima may set the clock
// before that launch looks at it, so the 15-second wait is proven by
// TestWarnGuestAgent and sync.txtar, not here.
func (c clockVM) clockBack(what string) {
	c.s.Check(what+" restarts with its clock right, its launch warning of neither its clock nor its guest agent", func() error {
		if c.vm == "" {
			return errNo
		}
		if err := c.says("", "restart"); err != nil {
			return err
		}
		return c.right()
	})
	c.s.Check(what+"'s clock, set back an hour, is right again within 15 seconds", func() error {
		if c.vm == "" {
			return errNo
		}
		if err := c.setBack(); err != nil {
			return err
		}
		return c.right()
	})
	c.s.Check("and a launch right after "+what+"'s clock went back doesn't warn of it", func() error {
		if c.vm == "" {
			return errNo
		}
		if err := c.setBack(); err != nil {
			return err
		}
		return errors.Join(c.says(""), c.right())
	})
}

// agentStopped checks that a launch warns while the VM's guest agent is
// stopped, and that devvm restart, which the warning names, starts it and
// sets the clock, here an hour behind.
func (c clockVM) agentStopped(what string) {
	c.s.Check("a launch warns that "+what+"'s guest agent is stopped, and devvm restart starts it and sets the clock", func() error {
		if c.vm == "" {
			return errNo
		}
		if r, err := c.sh(c.stop()); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		warned := c.setBack()
		if warned == nil {
			warned = c.says("vm_guest_agent_down")
		}
		return errors.Join(warned, c.says("", "restart"), c.right())
	})
}

// agentFrozen checks a guest agent that runs and sets no clock, held with
// SIGSTOP: a launch warns that the clock stays off, and the command the
// warning names, run in the VM, has Lima set it again. Not devvm restart,
// as Lima's stop can wait on a guest agent that doesn't answer until it
// fails, and the hostagent it leaves holds up every later stop of the VM.
// So the VM itself lets the guest agent go after 3 minutes, past the check's
// usual end, in case the check runs out of time. The command must leave no
// frozen guest agent: one beside the new one can keep the clock off, as
// rc-service restart alone does on Alpine in some tries and not in others.
func (c clockVM) agentFrozen(what string) {
	c.s.Check("a launch warns that "+what+"'s clock stays off while its guest agent is frozen, and the command it names sets it", func() error {
		if c.vm == "" {
			return errNo
		}
		if r, err := c.sh(`nohup sh -c 'sleep 180; sudo pkill -CONT -x lima-guestagent' </dev/null >/dev/null 2>&1 &
sudo pkill -STOP -x lima-guestagent`); err != nil {
			return fmt.Errorf("%w: %s", err, r.Out)
		}
		warned := c.setBack()
		if warned == nil {
			warned = c.says("vm_clock_off")
		}
		if r, err := c.sh(c.restart()); err != nil {
			return errors.Join(warned, fmt.Errorf("%w: %s", err, r.Out))
		}
		r, left := c.sh(`for p in $(pgrep -x lima-guestagent); do grep '^State:.*T' /proc/$p/status; done; true`)
		if left == nil && r.Stdout != "" {
			left = errors.New("a frozen guest agent is left: " + r.Stdout)
		}
		return errors.Join(warned, left, c.rightWithin(time.Minute), c.says(""))
	})
}
