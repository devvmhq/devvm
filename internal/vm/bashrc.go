package vm

import (
	"bytes"
	"context"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// bashrcInVM is a VM's bashrc section: whether a launch said that the
// VM's ~/.bashrc is the user's own (bashrc_own), which it says once.
type bashrcInVM struct {
	Said bool `json:"said,omitempty"`
}

// bashrcOwn is the line a setup's output has when ~/.bashrc in the VM is
// the user's own, so devvm left it as it is and oh-my-bash there doesn't
// follow the choice of features (assets/guest/bashrc.sh, through syncCmd).
const bashrcOwn = "bashrc=own"

// saidBashrcOwn reports whether out, a setup's output, has bashrcOwn as a
// whole line. The VM writes it, so it only decides whether devvm says
// bashrc_own, and output past what devvm reads says nothing.
func saidBashrcOwn(out *bounded) bool {
	return !out.over && bytes.Contains(append([]byte("\n"), out.Bytes()...), []byte("\n"+bashrcOwn+"\n"))
}

// sayBashrcOwn says once for each VM that its ~/.bashrc is the user's own
// (bashrc_own), when its setup reported so (r). A record that can't be
// written leaves it to say at the next launch.
func sayBashrcOwn(ctx context.Context, rep msg.Reporter, st *state.VM, r guestReport) {
	if !r.bashrcOwn || sectionOf[bashrcInVM](st, bashrcSection).Said {
		return
	}
	rep.Info(msg.BashrcOwn(st.Name()))
	_ = update(ctx, st, bashrcSection, func(b *bashrcInVM) error { b.Said = true; return nil }) // unwritten, it's said again
}
