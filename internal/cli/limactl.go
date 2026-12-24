package cli

import (
	"github.com/spf13/cobra"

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
			"On Linux a VM started this way runs unconfined, whatever its tier, so start VMs with devvm. " +
			"On macOS it refuses start and any command with --start, stop, restart, factory-reset, delete --force " +
			"and the commands devvm hasn't checked, plugins included, " +
			"which could signal what a VM's own files name: " +
			"use devvm stop, devvm restart and devvm rm.",
		Example: examples(
			"devvm limactl list", "list the lima backend's VMs and images",
			"devvm limactl shell devvm-website-71a99b1076d92c", "open a shell in a running VM through Lima",
		),
		DisableFlagParsing:    true,
		DisableFlagsInUseLine: true,
		RunE: func(_ *cobra.Command, args []string) error {
			d, err := a.dirs()
			if err == nil {
				err = lima.Limactl(d, args)
			}
			return failed(err, msg.LimactlFailed)
		},
	}
	// --help is limactl's: hidden from devvm's help for this command.
	c.Flags().BoolP("help", "h", false, "")
	_ = c.Flags().MarkHidden("help")
	return c
}
