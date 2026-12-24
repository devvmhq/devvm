package cli

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/lima"
	"github.com/devvmhq/devvm/internal/msg"
)

// newLimactlCmd is devvm limactl: Lima's own command on the lima
// backend's VMs and images.
func newLimactlCmd(a *app) *cobra.Command {
	c := &cobra.Command{
		Use: "limactl [ARGS...]",
		Annotations: about{
			docs: "backends/lima#running-limactl", group: groupMachine,
			noJSON: "it runs limactl, whose output is limactl's",
		}.annotations(),
		Short: "Run Lima's limactl for debugging, on devvm's own Lima home",
		Long: "Run limactl with ARGS on devvm's own Lima home, where the lima backend's VMs and images live, " +
			"passing on every argument, --help included. " +
			"A VM started this way, with start or --start, runs unconfined, whatever its tier, so start VMs with devvm. " +
			"On macOS it refuses stop, restart, factory-reset, delete --force " +
			"and the commands devvm hasn't checked, plugins included, " +
			"which could signal what a VM's own files name: " +
			"use devvm stop, devvm restart and devvm rm.",
		Example: examples(
			"devvm limactl list", "list the lima backend's VMs and images",
			"devvm limactl shell devvm-website-71a99b1076d92c", "open a shell in a running VM through Lima",
		),
		DisableFlagParsing:    true,
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := limaOf(a)
			if err == nil {
				err = lima.Limactl(cmd.Context(), l, args)
			}
			if e, ok := errors.AsType[*lima.ExitedError](err); ok {
				return exitCode(e.Code)
			}
			return failed(err, msg.LimactlFailed)
		},
	}
	// --help is limactl's: hidden from devvm's help for this command.
	c.Flags().BoolP("help", "h", false, "")
	_ = c.Flags().MarkHidden("help")
	return c
}

// limaOf is the run's lima backend, from its registry.
func limaOf(a *app) (*lima.Lima, error) {
	reg, err := a.registry()
	if err != nil {
		return nil, err
	}
	if b, ok := reg.Lookup(lima.Name); ok {
		if l, ok := backend.As[*lima.Lima](b); ok {
			return l, nil
		}
	}
	return nil, errors.New("devvm has no lima backend")
}
