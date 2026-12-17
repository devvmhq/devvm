package cli

import (
	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vm"
)

// newStopCmd is devvm stop [VM...] [--all].
func newStopCmd(a *app) *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use: "stop [VM...]",
		Annotations: about{
			docs: "using/vms#restarting-and-stopping", group: groupVM,
			noJSON: "it stops the VM",
		}.annotations(),
		Short: "Stop this folder's VM, or the VMs you name",
		Long: "Stop this folder's VM and its proxy, or each VM you name from any folder, by its name or ssh alias, its folder's path or its folder's name, as devvm ls lists them. " +
			"--all stops every VM that runs. " +
			"devvm, devvm restart or a command that needs the VM running starts it again.",
		Example: examples(
			"devvm stop", "stop this folder's VM",
			"devvm stop devvm-web", "stop a VM from any folder, by its ssh alias",
			"devvm stop ~/code/web api", "stop two VMs, by a folder's path and a folder's name",
			"devvm stop --all", "stop every VM that runs",
		),
		Args: vmArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case all:
				return a.env(func(env *vm.Env) error { return vm.Stops{Env: env}.StopAll(cmd.Context()) }, msg.StopVMsFailed)
			case len(args) > 0:
				return a.env(func(env *vm.Env) error { return vm.Stops{Env: env}.StopVMs(cmd.Context(), args) }, msg.StopVMsFailed)
			}
			return a.env(func(env *vm.Env) error { return vm.Stops{Env: env}.Stop(cmd.Context()) }, msg.StopVMFailed)
		},
		ValidArgsFunction: completeVMs(a, true),
	}
	cmd.Flags().BoolVar(&all, "all", false, "stop every VM that runs")
	addFolderFlags(cmd, a)
	exclusive(cmd, "all", "here", "parent")
	return cmd
}
