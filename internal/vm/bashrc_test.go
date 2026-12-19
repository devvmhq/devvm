package vm

import (
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A VM's word on its ~/.bashrc counts only as a whole line, wherever the
// user's login files print around it, and only in output that devvm reads
// to its end.
func TestSaidBashrcOwn(t *testing.T) {
	for out, want := range map[string]bool{
		"bashrc=own\n":                   true,
		"hello\nbashrc=own\nagent=up\n":  true,
		"":                               false,
		"bashrc=devvm\n":                 false,
		"bashrc=own":                     false,
		"bashrc=own\r\n":                 false,
		"x bashrc=own\n":                 false,
		"bashrc=own x\n":                 false,
		"bashrc=own\x1b[2J\n":            false,
		strings.Repeat("bashrc=own ", 9): false,
	} {
		b := &bounded{max: 64}
		_, _ = io.WriteString(b, out)
		if got := saidBashrcOwn(b); got != want {
			t.Errorf("%q: %v, want %v", out, got, want)
		}
	}
	b := &bounded{max: 64}
	_, _ = io.WriteString(b, "bashrc=own\n"+strings.Repeat("x", 64))
	if saidBashrcOwn(b) {
		t.Error("output past what devvm reads counted")
	}
}

// A launch says once for each VM that its ~/.bashrc is the user's own, as
// its setup reported, and again only while its state can't record that it
// did. A VM whose ~/.bashrc is devvm's says nothing. bashrc.sh, which
// sync.sh reads, goes with the setup.
func TestLaunchSaysBashrcOwnOnce(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	said, report := 0, "bashrc=devvm\n"
	fake(e).OnInfo = func(m msg.M) {
		if m.ID() == "bashrc_own" {
			said++
		}
	}
	f.ExecFunc = func(_ vmname.VM, argv []string, o backend.ExecOpts) error {
		if argv[len(argv)-1] != syncCmd {
			return nil
		}
		_, _ = io.WriteString(o.Stderr, "bashrc=own\n")
		_, err := io.WriteString(o.Stdout, report+guestLine("up", 0))
		return err
	}
	existingVM(t, e, Options{Network: "open"})
	if said != 0 {
		t.Errorf("devvm's own ~/.bashrc: said %d times", said)
	}
	want, err := fs.ReadFile(assets.FS, "guest/bashrc.sh")
	if got := staged(t, f)["bashrc.sh"]; err != nil || got != string(want) {
		t.Errorf("sent bashrc.sh %q, %v", got, err)
	}
	report = "bashrc=own\n"
	for range 3 {
		if err := (Launch{e}).Up(t.Context(), Options{}); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
	}
	if said != 1 {
		t.Errorf("the user's own ~/.bashrc, three launches: said %d times, want once", said)
	}
	st, err := state.ReadVM(e.Dirs, vmName(t, e))
	if err != nil || !sectionOf[bashrcInVM](st, bashrcSection).Said {
		t.Errorf("the VM's state doesn't record it: %v", err)
	}
}
