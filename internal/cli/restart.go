package cli

import (
	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vm"
)

// newRestartCmd is devvm restart [VM].
func newRestartCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use: "restart [VM]",
		Annotations: about{
			docs: "using/vms#restarting-and-stopping", group: groupVM,
			noJSON: "it restarts the VM",
		}.annotations(),
		Short: "Restart this folder's VM, or the VM you name, and open a shell in it",
		Long: "Stop this folder's VM, or the VM you name from any folder, then start it and open a shell in it as devvm does in its folder. " +
			"Changes that apply only when a VM starts, such as a new size or an agent's folders, apply then.",
		Example: examples(
			"devvm restart", "restart this folder's VM and open a shell in it",
			"devvm restart devvm-web", "restart a VM from any folder, by its ssh alias",
		),
		Args:              cobra.MatchAll(maxArgs(1), vmArgs),
		ValidArgsFunction: completeVMs(a, false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.envOn(cmd, args, func(env *vm.Env) error { return vm.Launch{Env: env}.Restart(cmd.Context(), vm.Options{}) }, msg.UpFailed)
		},
	}
	addFolderFlags(cmd, a)
	return cmd
}
