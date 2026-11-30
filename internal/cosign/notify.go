package cosign

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// notifyTimeout bounds the notify command, and maxNotify what it's given.
const (
	notifyTimeout = time.Minute
	maxNotify     = 64 << 10
)

// notify runs command, the config's notify, to tell a maintainer that a
// run failed, or found a refusal or an alert waiting for them: what
// failed goes on its stdin, at most maxNotify bytes, and it runs with a
// fixed environment, none of the co-signer's, so it gets no credential
// and no runtime's socket, in the root folder, for a minute at most. What
// it writes goes to the log.
func notify(ctx context.Context, command []string, failures string, log io.Writer) error {
	// Its own minute, whatever ended the caller's context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // the maintainer's own command, from the co-signer's config
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "DEVVM_COSIGN_EVENT=failed"}
	cmd.Dir = "/"
	if len(failures) > maxNotify {
		failures = failures[:maxNotify]
	}
	cmd.Stdin = strings.NewReader(failures + "\n")
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", command[0], err)
	}
	return nil
}
