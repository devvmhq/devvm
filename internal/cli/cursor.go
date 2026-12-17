package cli

import (
	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vm"
)

// newCursorCmd is devvm cursor, devvm code's twin for the Cursor editor,
// named after its command (vm.CursorCommand), not Cursor's CLI agent.
func newCursorCmd(a *app) *cobra.Command {
	var include bool
	cmd := &cobra.Command{
		Use: vm.CursorCommand + " [VM]",
		Annotations: about{
			docs: "using/ssh#vs-code-and-cursor", group: groupVM,
			noJSON: "it opens Cursor",
		}.annotations(),
		Short: "Open this folder's VM, or the VM you name, in Cursor over Remote-SSH",
		Long: "Get this folder's VM, or the VM you name from any folder, ready as devvm host does, then open its folder in the Cursor editor over Remote-SSH, " +
			"with Cursor's cursor command.",
		Example: examples(
			"devvm cursor", "open this folder's VM in Cursor",
			"devvm cursor devvm-web", "open a VM from any folder, by its ssh alias",
			"devvm cursor --ssh-config", "the same, adding devvm's Include line to ~/.ssh/config without asking",
		),
		Args:              cobra.MatchAll(maxArgs(1), vmArgs),
		ValidArgsFunction: completeVMs(a, false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.envOn(cmd, args, func(env *vm.Env) error {
				env.AddInclude = include
				return vm.Launch{Env: env}.Cursor(cmd.Context())
			}, msg.CursorFailed)
		},
	}
	addSSHConfigFlag(cmd.Flags(), &include)
	addFolderFlags(cmd, a)
	return cmd
}
