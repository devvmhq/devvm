package vm

import (
	"context"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"time"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vmname"
)

// guestAgentScript reports, in a VM, on Lima's guest agent and the VM's
// clock (assets/guest/guestagent.sh): each setup ends with it (syncCmd),
// and devvm runs it again when the clock was off.
const guestAgentScript = "guestagent.sh"

// guestReportMax caps how much devvm reads when it runs guestAgentScript
// again: its line, after whatever else a backend passes on. A setup's
// report ends its stdout, which the run log gets too, and has the log's
// cap (vmLogMax).
const guestReportMax = 16 << 10

// guestReportWait bounds running guestAgentScript again, over the VM's
// ssh: root in the VM can make it hang.
const guestReportWait = 10 * time.Second

// clockOff is how far a VM's clock may be from this machine's: past it,
// it's off.
const clockOff = 30 * time.Second

// clockWait is how long devvm gives Lima to set a clock that's off before
// it looks again. Lima has its guest agent set the clock every 10
// seconds, so the first launch after this machine wakes doesn't warn.
const clockWait = 15 * time.Second

// guestReport is what a VM said of Lima's guest agent and its own clock,
// and after a setup of its ~/.bashrc. The VM writes it, so devvm only
// decides what to say by it.
type guestReport struct {
	known  bool // the VM said, in a line devvm reads
	up     bool // the guest agent runs
	off    bool // the VM's clock is more than clockOff from this machine's
	openrc bool // OpenRC runs the VM's services (Alpine), not systemd
	// bashrcOwn: the user's own ~/.bashrc, which devvm left (saidBashrcOwn).
	bashrcOwn bool
}

// restartCommand is the command, run in the VM, that restarts its guest
// agent, one that doesn't answer too, as vm_clock_off names it: one of
// devvm's own two, whatever the VM said. rc-service restart only asks a
// guest agent to end, and leaves one that doesn't answer running beside the
// new one, so under OpenRC it's killed first. Its supervisor alone didn't
// always start another, so the service restarts too.
func (r guestReport) restartCommand() string {
	if r.openrc {
		return "sudo pkill -KILL -x lima-guestagent; sudo rc-service lima-guestagent restart"
	}
	return "sudo systemctl restart lima-guestagent"
}

// guestReportLine is guestAgentScript's line, the last of the output and
// a whole line, as a backend that doesn't keep a login shell's output
// apart from the command's may pass it on first. Lima's keeps it apart
// (inGuest).
var guestReportLine = regexp.MustCompile(`(?:\A|\n)agent=(up|down) init=(systemd|openrc) time=([0-9]{1,12})\n\z`)

// parseGuestReport reads guestAgentScript's line at the end of out, the
// VM's clock against now, this machine's as the report ended. Any other
// last line, or more than devvm reads, leaves it unknown.
func parseGuestReport(out *bounded, now time.Time) guestReport {
	m := guestReportLine.FindSubmatch(out.Bytes())
	if m == nil || out.over {
		return guestReport{}
	}
	secs, err := strconv.ParseInt(string(m[3]), 10, 64)
	if err != nil {
		return guestReport{}
	}
	return guestReport{
		known: true, up: string(m[1]) == "up", openrc: string(m[2]) == "openrc",
		off: now.Sub(time.Unix(secs, 0)).Abs() > clockOff,
	}
}

// readGuestReport runs guestAgentScript in vm, its connection carrying
// agent: unknown when it fails or doesn't end within guestReportWait.
func (e syncer) readGuestReport(ctx context.Context, b backend.Backend, vm vmname.VM, agent string) guestReport {
	script, err := fs.ReadFile(e.Assets, "guest/"+guestAgentScript)
	if err != nil {
		return guestReport{}
	}
	ctx, cancel := context.WithTimeout(ctx, guestReportWait)
	defer cancel()
	out := &bounded{max: guestReportMax}
	err = b.Exec(ctx, vm, []string{"sh", "-c", string(script)}, backend.ExecOpts{Stdout: out, Stderr: io.Discard, Agent: agent})
	if err != nil || ctx.Err() != nil {
		return guestReport{}
	}
	return parseGuestReport(out, time.Now())
}

// warnGuestAgent warns when vm's setup reported (r) that Lima's guest
// agent isn't running (vm_guest_agent_down). When it runs but the VM's
// clock is off, devvm asks the VM again once Lima has had time to set it
// (clockAgain), its connection carrying agent, and warns only if the
// clock is still off (vm_clock_off) or the guest agent has stopped. It
// says nothing when the VM didn't say. vm_clock_off names the command that
// restarts the guest agent, not devvm restart: Lima's stop can wait on a
// guest agent that runs but doesn't answer until it fails.
func (e syncer) warnGuestAgent(ctx context.Context, b backend.Backend, vm vmname.VM, agent string, r guestReport) {
	if r.up && r.off {
		r = e.clockAgain(ctx, b, vm, agent)
	}
	switch {
	case !r.known:
	case !r.up:
		e.Warn(msg.VMGuestAgentDown(vm))
	case r.off:
		e.Warn(msg.VMClockOff(r.restartCommand(), vm))
	}
}

// clockAgain waits clockWait, or Env.ClockWait in a test build, under a
// status line of its own, and returns what vm then reports: unknown when
// the launch is interrupted meanwhile.
func (e syncer) clockAgain(ctx context.Context, b backend.Backend, vm vmname.VM, agent string) guestReport {
	defer e.Status(msg.VMClockWaiting(vm))()
	wait := clockWait
	if e.ClockWait > 0 {
		wait = e.ClockWait
	}
	select {
	case <-ctx.Done():
		return guestReport{}
	case <-time.After(wait):
	}
	return e.readGuestReport(ctx, b, vm, agent)
}
