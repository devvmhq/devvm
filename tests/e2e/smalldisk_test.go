//go:build e2e

package e2e

import (
	"fmt"
	"strconv"
	"strings"
)

// smallDisks: a slim VM made with a 4 GiB disk, base's template's, boots
// at that size and grows with devvm size --disk at its next start; new
// VMs' default disk is 20 GiB.
func (sv *slimVMs) smallDisks() {
	s := sv.s
	dir, err := s.NewProject("slim-small")
	var vm string
	s.Check("slim: a VM made with a 4 GiB disk has it, and grows to 6 GiB at its next start", func() error {
		if err != nil {
			return err
		}
		var res Res
		if vm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open", "--agents", "none", "--disk", "4"}, Dir: dir, Stdin: "exit\n", Env: sv.env}); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if gib, err := homeGiB(s, vm); err != nil || gib < 3 || gib > 4 {
			return fmt.Errorf("/home is %d GiB, not 4: %w", gib, err)
		}
		if res, err := sv.devvm(dir, "size", "--disk", "6", "--no-input"); err != nil {
			return fmt.Errorf("%w: %s", err, res.Out)
		}
		if res, err := s.Run(Cmd{Args: []string{s.sb.devvm, "restart"}, Dir: dir, Stdin: "exit\n", Env: sv.env}); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if gib, err := homeGiB(s, vm); err != nil || gib < 5 || gib > 6 {
			return fmt.Errorf("/home is %d GiB after the grow, not 6: %w", gib, err)
		}
		return nil
	}, Builds())
	if dir != "" {
		_, _ = s.Devvm(dir, "rm", "--force", "--no-export")
	}
	s.Check("slim: new VMs' default disk is 20 GiB", func() error {
		res, err := sv.devvm("", "size", "-g")
		if err != nil || !Matches(res.Stdout, `^disk=20 # devvm: default$`) {
			return fmt.Errorf("%w: %s", err, res.Out)
		}
		return nil
	})
}

// homeGiB is the size of the file system at vm's /home, its own disk's,
// in whole GiB as df rounds it.
func homeGiB(s *S, vm string) (int, error) {
	r, err := s.InVM(vm, `df -BG --output=size /home | tail -n 1`)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", err, r.Out)
	}
	return strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(r.Stdout), "G"))
}
