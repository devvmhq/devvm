package cli

import (
	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vm"
)

// newDesktopCmd is devvm desktop [VM].
func newDesktopCmd(a *app) *cobra.Command {
	var o vm.DesktopOptions
	c := &cobra.Command{
		Use: "desktop [VM]",
		Annotations: about{
			docs: "using/desktop", group: groupVM,
			noJSON: "it opens a VNC viewer, or shows the address and password to type into one",
		}.annotations(),
		Short: "Open the desktop of this folder's VM, or the VM you name, in a VNC viewer",
		Long: "Start the desktop of this folder's VM, or the VM you name from any folder, which needs the desktop layer, and serve it on " +
			"this machine's 127.0.0.1 with a password of the VM's own until you press Ctrl+C or the VM stops. " +
			"On macOS, Screen Sharing opens it and asks for the password, which devvm shows.",
		Example: examples(
			"devvm desktop", "open the VM's desktop in Screen Sharing",
			"devvm desktop --clipboard", "the same, sharing the clipboard both ways",
			"devvm desktop --no-open", "show the address and password for a VNC viewer of your own",
			"devvm desktop devvm-web", "open a VM's desktop from any folder, by its ssh alias",
		),
		Args:              cobra.MatchAll(maxArgs(1), vmArgs),
		ValidArgsFunction: completeVMs(a, false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.envOn(cmd, args, func(env *vm.Env) error { return vm.Desktop{Env: env}.Open(cmd.Context(), o) }, msg.DesktopFailed)
		},
	}
	f := c.Flags()
	f.BoolVar(&o.Clipboard, "clipboard", false, "share the clipboard between this machine and the VM, both ways")
	f.BoolVar(&o.NoOpen, "no-open", false, "show the address and password without opening Screen Sharing")
	addFolderFlags(c, a)
	return c
}
