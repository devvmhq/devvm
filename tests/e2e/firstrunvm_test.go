//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/exectest"
)

// vm has the installed devvm open its first VM, on macOS, as a new user's
// does: a release build with nothing in its data folder, no settings of
// its own and a Lima home that no VM has started in, on the default
// network tier, with an agent, so a shared tool is built in a VM first. It
// has programs as Homebrew's QEMU and OpenSSH install them first on PATH
// (homebrews). The start may warn of nothing, as Lima's own checks of the
// VM fail there on what devvm's sandbox keeps from it. Then the VM goes.
func (f *firstRun) vm() error {
	if f.home == "" {
		return errNo
	}
	me, err := user.Current()
	if err != nil {
		return err
	}
	// Short, as Lima's sockets need.
	lima := fmt.Sprintf("/tmp/devvm-e2e-fr%d", f.s.sb.o.slot)
	deleteLimaHome(f.s.r.window().ctx, lima)
	if err := os.Mkdir(lima, 0o700); err != nil {
		// In /tmp, which any user can write: a folder another made first
		// would hold the VMs this run starts.
		return fmt.Errorf("making %s, which must be this run's own: %w", lima, err)
	}
	f.s.Defer(func(ctx context.Context) {
		deleteLimaHome(ctx, lima)
		makeWritable(filepath.Join(f.home, ".local", "share"))
	})
	project := filepath.Join(f.home, "proj")
	if err := os.Mkdir(project, 0o750); err != nil {
		return err
	}
	f.s.sb.projects = append(f.s.sb.projects, project)
	mine := filepath.Join(f.dir, "mine")
	if err := homebrews(mine); err != nil {
		return err
	}
	devvm := func(input string, args ...string) (Res, error) {
		bin := filepath.Join(f.home, ".local", "bin")
		c, err := f.clean(f.home, mine+":"+bin+":"+os.Getenv("PATH"), []string{
			"USER=" + me.Username, "LOGNAME=" + me.Username, "SHELL=/bin/zsh", "TERM=dumb", "DEVVM_MESSAGES=names",
			"DEVVM_LIMA_HOME=" + lima, "DEVVM_SECRET_SERVICE=" + f.s.sb.service + "-fr",
		}, append([]string{filepath.Join(bin, "devvm")}, args...)...)
		if err != nil {
			return Res{}, err
		}
		// The Lima home whose logs a failed check keeps.
		c.Dir, c.Stdin, c.Env = project, input, []string{"LIMA_HOME=" + lima}
		return f.s.Run(c)
	}
	res, err := devvm("echo from-the-vm > made\nexit\n", "--agents", "claude")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	made, err := os.ReadFile(filepath.Join(project, "made"))
	switch {
	case err != nil || string(made) != "from-the-vm\n":
		return fmt.Errorf("the VM wrote %q in the project folder: %w", made, err)
	case !strings.Contains(res.Out, "building_tools"):
		return errors.New("it built no shared tool")
	case strings.Contains(res.Out, "started_with_warnings"):
		return fmt.Errorf("a VM started with warnings:\n%s", lastLines(res.Out, 20))
	}
	_, err = devvm("", "rm", "--force", "--no-export")
	return err
}

// homebrews writes stand-ins for the qemu-img and the ssh that Homebrew's
// packages put on PATH, in dir. They work, but not in devvm's sandbox,
// which closes the files they need: Homebrew's their libraries, these the
// scripts themselves.
func homebrews(dir string) error {
	const qemuImg = `#!/bin/sh
[ "$1" = info ] || { echo "the stand-in qemu-img only does info: $*" >&2; exit 1; }
for f; do :; done
printf '{"virtual-size":%s,"filename":"%s","format":"raw","dirty-flag":false}\n' "$(/usr/bin/stat -f %z "$f")" "$f"
`
	return errors.Join(
		os.MkdirAll(dir, 0o700),
		exectest.WriteFile(filepath.Join(dir, "qemu-img"), []byte(qemuImg), 0o700),
		exectest.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexec /usr/bin/ssh \"$@\"\n"), 0o700),
	)
}
