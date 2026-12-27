//go:build e2e

package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/image"
)

// upgradeFromSlim: an upgrade from slim release r, whose version is from.
// Its own devvm, downloaded and checked against its pinned SHA-256,
// downloads devvm's published base, as a user's does, and makes three slim
// VMs in r's own folders. app has Claude Code, the allowlist tier, a port,
// and files in its home folder and Claude Code's; web is a --clone VM with
// work in its clone; scratch is on a layer of the user's own.
//
// Today's devvm then goes into app as r's devvm left it running, which
// keeps reading Claude Code's folders where r kept them, and starts each
// VM, app with one Lima edit, to its agent's one mount, with the same ssh
// host keys, and the others with none. It gives app and web base's
// ~/.bashrc, whose oh-my-bash follows the choice of features, and leaves
// scratch's, which its user changed (switches). It refuses app while base's
// root has other bytes than the one app's root names. devvm update leaves
// app on today's base with its home folder, its agent's files and its
// settings, refuses web, whose clone's work stays,
// and builds scratch's layer again once it changed, moving scratch to it.
// devvm gc then keeps every kernel bundle a VM boots, and each VM still
// starts.
//
// Each check holds whether today's base is r's or a newer one, so it
// says what's true of today's devvm on r's VMs, not what changed since r;
// a note says which the update met. The published base serves r's root
// only while r is among the newest two releases and the index is under
// 60 days old: past that, r's devvm builds base itself and the first
// check fails, so r's entry moves to a newer slim release or goes. Every
// VM goes at the end, with r's folders.
func upgradeFromSlim(s *S, from string, r oldRelease) {
	u, tag := newUpgrader(s, from, r)
	defer u.cleanup()
	var old string
	s.Check("devvm "+from+"'s release, checked against its pinned SHA-256", func() error {
		var err error
		old, err = u.release()
		return err
	})
	v := &slimUpgrade{u: u, tag: tag}
	s.Check("devvm "+from+" downloads the published base and makes three slim VMs: one with Claude Code, one --clone, one on a layer of the user's own", func() error {
		if old == "" {
			return errNo
		}
		return v.make(old)
	}, Builds(), Tail(20))
	s.Check("a running "+from+" VM keeps its agent's folders where "+from+" kept them, and today's devvm says it sees later changes once it restarts", func() error { return v.running(old) }, Tail(20))
	s.Check("today's devvm starts each "+from+" VM, its agent's folders one mount and nothing else of its Lima config changed, still slim, warning on Linux of web's clone left in /var/tmp", v.start, Tail(20))
	s.Check("a "+from+" VM's oh-my-bash follows the choice of features from its next launch, and one whose ~/.bashrc the user changed keeps it, said once", v.switches, Tail(20))
	s.Check("today's devvm refuses to start a "+from+" VM while base's root isn't the one the VM names, then starts it", v.rootChanged, Tail(20))
	s.Check("devvm update leaves a "+from+" VM on today's base, keeping its home folder, its agent's files and its settings", v.update, Builds(), Tail(20))
	s.Check("devvm update refuses a "+from+" --clone VM, whose clone's work stays", v.clone, Builds(), Tail(20))
	s.Check("a layer of the user's own that changed since "+from+" builds again on today's base, and devvm update moves its VM to it", v.layer, Builds(), Tail(20))
	s.Check("devvm gc keeps every kernel bundle a "+from+" VM boots, and each VM starts after it", v.gc, Tail(20))
	for _, d := range []string{v.app.dir, v.web.dir, v.scratch.dir} {
		if d != "" {
			_, _ = u.run(s.sb.devvm, d, "", "rm", "--force", "--no-export")
		}
	}
}

// slimUpgrade is the upgrade from a slim release and the VMs it made.
type slimUpgrade struct {
	u                 *upgrader
	tag               string
	app, web, scratch upVM
}

// upVM is a VM a slim release made, in its project folder dir.
type upVM struct{ dir, vm string }

// all are the VMs, in the order they were made.
func (v *slimUpgrade) all() []upVM { return []upVM{v.app, v.web, v.scratch} }

// slimLayer is the user's own layer that scratch is on.
const slimLayer = "e2efoo"

// slimHome writes the home folder a slim release's devvm runs in: Claude
// Code's settings and a skill, which devvm agent import copies into the
// agent store, and a git identity.
func (u *upgrader) slimHome() error {
	h := u.home()
	if err := os.MkdirAll(filepath.Join(h, ".claude", "skills", "e2e"), 0o700); err != nil {
		return err
	}
	for f, body := range map[string]string{
		".claude/settings.json":       `{"theme":"e2e-slim-settings"}` + "\n",
		".claude/skills/e2e/SKILL.md": "e2e-slim-skill\n",
		".gitconfig":                  "[user]\n\tname = E2E User\n\temail = e2e@example.com\n",
	} {
		if err := os.WriteFile(filepath.Join(h, f), []byte(body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writeLayer writes the layer slimLayer, which puts each of marks in
// /opt.
func (u *upgrader) writeLayer(marks ...string) error {
	script := "#!/bin/bash\nset -e\n"
	for _, m := range marks {
		script += "sudo touch /opt/" + m + "\n"
	}
	return os.WriteFile(filepath.Join(u.paths().Layers, slimLayer+".sh"), []byte(script), 0o600)
}

// make has the release's devvm at old make the VMs, after importing Claude
// Code's settings from its home folder, then stop them: app's first
// launch downloads the published base, and no build VM makes it.
func (v *slimUpgrade) make(old string) error {
	u := v.u
	if err := u.fresh(); err != nil {
		return err
	}
	if err := u.writeLayer("e2e-layer-1"); err != nil {
		return err
	}
	if r, err := u.run(old, u.home(), "", "agent", "import", "--force", "claude"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
	}
	made := []struct {
		vm    *upVM
		name  string
		repo  bool
		input string
		args  []string
	}{
		{
			&v.app, "app", false, "touch ~/e2e-kept && mkdir -p ~/.claude/projects/e2e && echo e2e-history > ~/.claude/projects/e2e/h.jsonl\nexit\n",
			[]string{"--network", "allowlist", "--ports", "3000", "--agents", "claude", "--no-git-protect"},
		},
		{&v.web, "web", true, "echo e2e-work > e2e-work\nexit\n", []string{"--clone", "--network", "open", "--agents", "none"}},
		{&v.scratch, "scr", false, "echo 'alias e2emine=true' >> ~/.bashrc && cp ~/.bashrc ~/e2e-bashrc\nexit\n", []string{"--layers", slimLayer, "--network", "open", "--agents", "none", "--no-git-protect"}},
	}
	var first string
	for _, m := range made {
		name := "up" + v.tag + "-" + m.name
		newProject := u.s.NewProject
		if m.repo {
			newProject = u.repo
		}
		dir, err := newProject(name)
		if err != nil {
			return err
		}
		r, err := u.run(old, dir, m.input, m.args...)
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
		}
		if first == "" {
			first = r.Out
		}
		if r, err := u.run(old, dir, "", "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
		}
		if *m.vm = (upVM{dir: dir, vm: u.vmOf(name)}); m.vm.vm == "" {
			return fmt.Errorf("no VM for %s", name)
		}
		if l := u.paths().State(m.vm.vm)["layout"]; l != "slim" {
			return fmt.Errorf("%s isn't slim: %q", m.vm.vm, l)
		}
	}
	rec := u.recordPath(u.base(v.app.vm))
	switch {
	case !Matches(first, `^==> base_downloaded tag=base-\d{14}$`) || strings.Contains(first, "building_image image=base"):
		return fmt.Errorf("base wasn't downloaded:\n%s", lastLines(first, 20))
	case !strings.Contains(readText(rec), `"download": {`):
		return errors.New("base's record isn't a download's")
	}
	return nil
}

// repo makes the project folder name in the section's folder outside
// /tmp (outside), a git repo with one commit, with git's settings from
// the section's home folder alone, and is its physical path. r's --clone
// VM keeps its clone at the folder's path itself, and Ubuntu empties /tmp
// at each boot, so a folder in a Linux host's /tmp loses r's clone at the
// VM's next start, which today's devvm can't bring back; in /var/tmp it
// lasts until it goes unused for 30 days, and today's devvm warns that it
// can be lost (clone_in_emptied).
func (u *upgrader) repo(name string) (string, error) {
	dir := filepath.Join(u.outside(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // a project folder, as a user's mkdir makes it
		return "", err
	}
	env := []string{"GIT_CONFIG_GLOBAL=" + filepath.Join(u.home(), ".gitconfig"), "GIT_CONFIG_NOSYSTEM=1"}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", "one"}} {
		if _, err := u.s.Run(Cmd{Args: append([]string{"git", "-C", dir}, args...), Env: env}); err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(dir)
}

// switches checks each VM's oh-my-bash, which the release turned on in all
// three, with every feature on, then with omb off, then on again, whose
// launches build nothing. app's and web's ~/.bashrc, as the release wrote
// it, is base's after start's launch, so an interactive shell has
// oh-my-bash only while omb is on, and Ubuntu's aliases while it isn't.
// scratch's, which its user changed, is as it was byte for byte, and
// start's launch said so, so no launch here does. Each VM is stopped at
// the end, after a failure too, as the checks after it expect.
func (v *slimUpgrade) switches() (err error) {
	u := v.u
	if v.scratch.vm == "" {
		return errNo
	}
	config := filepath.Join(u.root, "config", "devvm", "config.toml")
	defer func() {
		errs := []error{err, os.WriteFile(config, []byte(everyFeature), 0o600)}
		for _, m := range v.all() {
			if r, serr := u.run(u.s.sb.devvm, m.dir, "", "stop"); serr != nil {
				errs = append(errs, fmt.Errorf("%w\n%s", serr, lastLines(r.Out, 10)))
			}
		}
		err = errors.Join(errs...)
	}()
	script := `bash -ic 'echo "omb=${OSH:+on}"; echo "ll=$(alias ll 2>/dev/null)"' 2>/dev/null; ` +
		`echo "devvm=$(grep -c '^# devvm: settings' ~/.bashrc)"; ` +
		"cmp ~/.bashrc ~/e2e-bashrc 2>/dev/null && echo kept\nexit 0\n"
	for _, c := range []struct{ features, omb string }{
		{everyFeature, "omb=on"}, {`features = ["cli-tools", "fzf"]` + "\n", "omb="}, {everyFeature, "omb=on"},
	} {
		if err := os.WriteFile(config, []byte(c.features), 0o600); err != nil {
			return err
		}
		for _, m := range v.all() {
			r, err := u.run(u.s.sb.devvm, m.dir, script)
			if err != nil {
				return fmt.Errorf("%s: %w\n%s", m.vm, err, lastLines(r.Out, 20))
			}
			out := strings.ReplaceAll(r.Out, "\r", "")
			own := m.vm == v.scratch.vm
			want := []string{c.omb, "devvm=1"}
			if own {
				want = []string{"omb=on", "devvm=0", "kept"}
			} else if c.omb == "omb=" {
				want = append(want, "ll=alias ll='ls -alF'")
			}
			for _, line := range want {
				if !HasLine(out, line) {
					return fmt.Errorf("%s with %s: no %q:\n%s", m.vm, strings.TrimSpace(c.features), line, lastLines(out, 20))
				}
			}
			if strings.Contains(out, "bashrc_own") || strings.Contains(out, "building_image") {
				return fmt.Errorf("%s said or built something:\n%s", m.vm, lastLines(out, 20))
			}
		}
	}
	return nil
}

// agentStore is Claude Code's folder in the section's agent store, where
// the release kept its settings folders and files alike.
func (u *upgrader) agentStore() string {
	return filepath.Join(u.root, "config", "devvm", "agents", "claude")
}

// skillInVM reads the agent's skill through the VM's own link, and where
// the link leads.
const skillInVM = `echo "skill=$(cat ~/.claude/skills/e2e/SKILL.md) at=$(readlink ~/.claude/skills)"` + "\nexit\n"

// running has the release's devvm at old start app, then goes into it with
// today's: app keeps running on the mounts it has, so its skill is still
// where the release kept it, which stays there beside the copy VMs mount
// from now on, and the launch says that app sees later changes once it
// restarts. Today's devvm then stops it.
func (v *slimUpgrade) running(old string) error {
	u := v.u
	if v.app.vm == "" || old == "" {
		return errNo
	}
	if r, err := u.run(old, v.app.dir, "exit\n"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	config := filepath.Join(u.lima, v.app.vm, "lima.yaml")
	before := readText(config)
	r, err := u.run(u.s.sb.devvm, v.app.dir, skillInVM)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	kept := filepath.Join(u.agentStore(), ".claude", "skills")
	switch {
	case !strings.Contains(r.Out, "agent_dirs_one_mount_later vm="+v.app.vm):
		return fmt.Errorf("the launch didn't say it:\n%s", lastLines(r.Out, 20))
	case !strings.Contains(strings.ReplaceAll(r.Out, "\r", ""), "skill=e2e-slim-skill at="+kept):
		return fmt.Errorf("its skill isn't where it mounts it:\n%s", lastLines(r.Out, 20))
	case before == "" || readText(config) != before:
		return errors.New("its Lima config changed while it ran")
	case !Exists(filepath.Join(kept, "e2e", "SKILL.md")) || !Exists(filepath.Join(u.agentStore(), "dirs", ".claude", "skills", "e2e", "SKILL.md")):
		return errors.New("the store lacks the folder it mounts, or the copy of it")
	}
	if r, err := u.run(u.s.sb.devvm, v.app.dir, "", "stop"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
	}
	return nil
}

// oneMount checks app's start by today's devvm, whose output is out: its
// Lima config, before the start, differs only in the agent's mount, its
// skill is read through it, the folder the release kept is gone, no
// settings file is in what it mounts, and its ssh host keys are those it
// had (keys).
func (v *slimUpgrade) oneMount(out, before, keys string) error {
	u := v.u
	share := filepath.Join(u.agentStore(), "dirs")
	kept := filepath.Join(u.agentStore(), ".claude", "skills")
	after := readText(filepath.Join(u.lima, v.app.vm, "lima.yaml"))
	switch {
	case !strings.Contains(out, "agent_dirs_one_mount vm="+v.app.vm):
		return fmt.Errorf("the launch didn't say it:\n%s", lastLines(out, 20))
	case !strings.Contains(strings.ReplaceAll(out, "\r", ""), "skill=e2e-slim-skill at="+filepath.Join(share, ".claude", "skills")):
		return fmt.Errorf("its skill isn't in the one mount:\n%s", lastLines(out, 20))
	case !strings.Contains(before, kept) || strings.Contains(after, kept) || strings.Count(after, u.agentStore()) != strings.Count(before, u.agentStore()):
		return fmt.Errorf("its mounts aren't one for its agent:\n%s", after)
	case Exists(kept) || !Exists(filepath.Join(u.agentStore(), ".claude", "settings.json")) || Exists(filepath.Join(share, ".claude", "settings.json")):
		return errors.New("the folder the release kept stays, or the settings file isn't beside what VMs mount")
	case keys == "" || v.hostKeys() != keys:
		return errors.New("its ssh host keys changed")
	}
	return nil
}

// hostKeys are app's pinned ssh host keys, without the line that names its
// start.
func (v *slimUpgrade) hostKeys() string {
	var keys []string
	for l := range strings.Lines(readText(filepath.Join(v.u.paths().VMDir(v.app.vm), "run", "known_hosts"))) {
		if strings.HasPrefix(l, v.app.vm+" ") {
			keys = append(keys, l)
		}
	}
	slices.Sort(keys)
	return strings.Join(keys, "")
}

// start starts each VM with today's devvm and stops it: app's agent's
// folders are one mount from now on (oneMount), the others' Lima configs
// stay as the release left them, nothing says new VMs get the slim layout,
// each state stays slim, and only scratch's ~/.bashrc is said to be the
// user's own (bashrc_own). On Linux, web's clone, which r made at its
// folder's path in /var/tmp, is left there with a warning
// (clone_in_emptied).
func (v *slimUpgrade) start() error {
	u := v.u
	if v.scratch.vm == "" {
		return errNo
	}
	for _, m := range v.all() {
		config := filepath.Join(u.lima, m.vm, "lima.yaml")
		before, keys, input := readText(config), v.hostKeys(), "exit\n"
		if m.vm == v.app.vm {
			input = skillInVM
		}
		r, err := u.run(u.s.sb.devvm, m.dir, input)
		switch {
		case err != nil:
			return fmt.Errorf("%s: %w\n%s", m.vm, err, lastLines(r.Out, 20))
		case strings.Contains(r.Out, "slim_base_new"):
			return fmt.Errorf("%s: slim_base_new said:\n%s", m.vm, lastLines(r.Out, 20))
		case Matches(r.Out, `^==> bashrc_own vm=`+m.vm+`$`) != (m.vm == v.scratch.vm):
			return fmt.Errorf("%s: bashrc_own said of a ~/.bashrc as %s wrote it, or not of one its user changed:\n%s", m.vm, u.from, lastLines(r.Out, 20))
		case runtime.GOOS == "linux" && m.vm == v.web.vm && !strings.Contains(r.Out, "clone_in_emptied "):
			return fmt.Errorf("%s: its clone in /var/tmp wasn't warned of:\n%s", m.vm, lastLines(r.Out, 20))
		case before == "" || m.vm != v.app.vm && readText(config) != before:
			return fmt.Errorf("%s's Lima config changed", m.vm)
		case u.paths().State(m.vm)["layout"] != "slim":
			return fmt.Errorf("%s isn't slim any more", m.vm)
		}
		if m.vm == v.app.vm {
			if err := v.oneMount(r.Out, before, keys); err != nil {
				return fmt.Errorf("%s: %w", m.vm, err)
			}
		}
		if r, err := u.run(u.s.sb.devvm, m.dir, "", "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
		}
	}
	return nil
}

// rootChanged gives base's record another root's SHA-256: today's devvm
// refuses to start app, naming it, and starts nothing; with the record put
// back, it starts app, then stops it.
func (v *slimUpgrade) rootChanged() error {
	u := v.u
	if v.app.vm == "" {
		return errNo
	}
	rec := u.recordPath(u.base(v.app.vm))
	saved, err := os.ReadFile(rec)
	if err != nil {
		return err
	}
	other := regexp.MustCompile(`"root_sha256": "[0-9a-f]{64}"`).ReplaceAll(saved, []byte(`"root_sha256": "`+strings.Repeat("0", 64)+`"`))
	if bytes.Equal(other, saved) {
		return errors.New("base's record names no root's SHA-256")
	}
	fi, err := os.Stat(rec)
	if err != nil {
		return err
	}
	if err := os.Chmod(rec, 0o600); err != nil {
		return err
	}
	putBack := func() error {
		if err := os.WriteFile(rec, saved, 0o600); err != nil {
			return err
		}
		return os.Chmod(rec, fi.Mode().Perm())
	}
	if err := os.WriteFile(rec, other, 0o600); err != nil {
		_ = putBack()
		return err
	}
	r, err := u.run(u.s.sb.devvm, v.app.dir, "exit\n")
	if perr := putBack(); perr != nil {
		return perr
	}
	switch {
	case err == nil:
		return errors.New("it started")
	case !Matches(r.Out, `^devvm: slim_vm_root_changed vm=`+v.app.vm+`$`):
		return fmt.Errorf("it wasn't refused for its root:\n%s", lastLines(r.Out, 10))
	case u.status(v.app.vm) == "Running":
		return errors.New("it's running")
	}
	if r, err = u.run(u.s.sb.devvm, v.app.dir, "exit\n"); err != nil {
		return fmt.Errorf("with the record put back: %w\n%s", err, lastLines(r.Out, 20))
	}
	if r, err := u.run(u.s.sb.devvm, v.app.dir, "", "stop"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
	}
	return nil
}

// update runs devvm update --force on app, which, when today's base isn't
// the release's, makes app again on it, building base here when the
// published base has no root for today's recipe; a note says which it
// did. A second devvm update then finds app current, and app keeps its
// ID, layout, tier, ports and agents, runs today's base's root, by its key
// and SHA-256, and still has the files in its home folder, Claude Code's
// history and the settings the agent store gave it.
func (v *slimUpgrade) update() error {
	u := v.u
	if v.app.vm == "" {
		return errNo
	}
	// The sandbox's cloud image and pin, so a build here needn't download
	// them; without them, as on a host with none yet, the build does.
	_ = linkCloudImage(u.s.Paths.Images, u.paths().Images)
	id := u.paths().State(v.app.vm)["id"]
	r, err := u.run(u.s.sb.devvm, v.app.dir, "exit\n", "update", "--force")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	if Matches(r.Out, `^==> remade .*vm=`+v.app.vm+`$`) {
		u.s.Note("devvm update made " + v.app.vm + " again on today's base")
	} else {
		u.s.Note("devvm update found " + v.app.vm + " on today's base already")
	}
	if r, err = u.run(u.s.sb.devvm, v.app.dir, "exit\n", "update", "--force"); err != nil {
		return fmt.Errorf("again: %w\n%s", err, lastLines(r.Out, 20))
	}
	if !Matches(r.Out, `^==> vm_current .*vm=`+v.app.vm+`$`) {
		return fmt.Errorf("it isn't current after devvm update:\n%s", lastLines(r.Out, 20))
	}
	script := "test -e ~/e2e-kept && echo home-kept; grep -qx e2e-history ~/.claude/projects/e2e/h.jsonl && echo history-kept; " +
		"grep -q e2e-slim-settings ~/.claude/settings.json && echo settings-kept; command -v claude >/dev/null && echo has-claude; " +
		`echo "root-key=$(cat /devvm/base-key)"` + "\nexit\n"
	if r, err = u.run(u.s.sb.devvm, v.app.dir, script); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	out := strings.ReplaceAll(r.Out, "\r", "")
	for _, line := range []string{"home-kept", "history-kept", "settings-kept", "has-claude"} {
		if !HasLine(out, line) {
			return fmt.Errorf("no %s:\n%s", line, lastLines(out, 20))
		}
	}
	return v.updated(id, out)
}

// updated checks app's state after devvm update, its ID still id, and
// that out, what its shell said, names base's root key.
func (v *slimUpgrade) updated(id, out string) error {
	p := v.u.paths()
	st := p.State(v.app.vm)
	base := v.u.base(v.app.vm)
	switch {
	case id == "" || st["id"] != id || st["layout"] != "slim":
		return fmt.Errorf("its ID is %q, its layout %q", st["id"], st["layout"])
	case st["net.tier"] != "allowlist" || st["ports.forward"] != "3000" || st["tools.names"] != "claude":
		return fmt.Errorf("its settings changed: tier %q, ports %q, tools %q", st["net.tier"], st["ports.forward"], st["tools.names"])
	case p.Record(base, "root") == "" || !HasLine(out, "root-key="+p.Record(base, "root")):
		return fmt.Errorf("it doesn't run base's root %q:\n%s", p.Record(base, "root"), lastLines(out, 10))
	case st["root.sha256"] == "" || st["root.sha256"] != p.Record(base, "root_sha256"):
		return fmt.Errorf("its root's SHA-256 is %q, base's %q", st["root.sha256"], p.Record(base, "root_sha256"))
	}
	return nil
}

// clone runs devvm update --force on web, which refuses it as every
// remake refuses a --clone VM, and web still opens on its clone's work.
func (v *slimUpgrade) clone() error {
	u := v.u
	if v.web.vm == "" {
		return errNo
	}
	r, err := u.run(u.s.sb.devvm, v.web.dir, "", "update", "--force")
	switch {
	case err == nil:
		return errors.New("it wasn't refused")
	case !Matches(r.Out, `^devvm: remake_clone vm=`+v.web.vm+`$`):
		return fmt.Errorf("it wasn't refused as a --clone VM:\n%s", lastLines(r.Out, 10))
	case u.paths().State(v.web.vm)["clone.on"] != "true":
		return errors.New("it isn't a --clone VM any more")
	}
	if r, err = u.run(u.s.sb.devvm, v.web.dir, "cat e2e-work\nexit\n"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	if !HasLine(strings.ReplaceAll(r.Out, "\r", ""), "e2e-work") {
		return fmt.Errorf("its clone's work is gone:\n%s", lastLines(r.Out, 20))
	}
	if r, err := u.run(u.s.sb.devvm, v.web.dir, "", "stop"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
	}
	return nil
}

// layer changes slimLayer, so devvm update builds it again on today's base
// and makes scratch again on it, which has what both of its versions put
// in /opt.
func (v *slimUpgrade) layer() error {
	u := v.u
	if v.scratch.vm == "" {
		return errNo
	}
	if err := u.writeLayer("e2e-layer-1", "e2e-layer-2"); err != nil {
		return err
	}
	was := u.paths().State(v.scratch.vm)["chain"]
	r, err := u.run(u.s.sb.devvm, v.scratch.dir, "test -e /opt/e2e-layer-1 && test -e /opt/e2e-layer-2 && echo layer-built\nexit\n", "update", "--force", "--no-export")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	st := u.paths().State(v.scratch.vm)
	switch {
	case !HasLine(strings.ReplaceAll(r.Out, "\r", ""), "layer-built"):
		return fmt.Errorf("it isn't on the layer's new build:\n%s", lastLines(r.Out, 20))
	case st["image"] != slimLayer || st["layout"] != "slim":
		return fmt.Errorf("its image is %q, its layout %q", st["image"], st["layout"])
	case st["chain"] == was:
		return errors.New("its image's chain didn't change")
	}
	if r, err := u.run(u.s.sb.devvm, v.scratch.dir, "", "stop"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
	}
	return nil
}

// gc runs devvm gc --force with every VM stopped: the kernel bundle each
// boots stays, and each starts again, then stops.
func (v *slimUpgrade) gc() error {
	u := v.u
	if v.scratch.vm == "" {
		return errNo
	}
	for _, m := range v.all() {
		if r, err := u.run(u.s.sb.devvm, m.dir, "", "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
		}
	}
	if r, err := u.run(u.s.sb.devvm, u.root, "", "gc", "--force"); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
	}
	for _, m := range v.all() {
		b := u.paths().State(m.vm)["kernel.boot.bundle"]
		if b == "" || !Exists(filepath.Join(u.paths().Images, "kernels", b)) {
			return fmt.Errorf("%s's kernel bundle %q is gone", m.vm, b)
		}
		if r, err := u.run(u.s.sb.devvm, m.dir, "exit\n"); err != nil {
			return fmt.Errorf("%s: %w\n%s", m.vm, err, lastLines(r.Out, 20))
		}
		if r, err := u.run(u.s.sb.devvm, m.dir, "", "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
		}
	}
	return nil
}

// base is the key of the base vm's image is built on, from its chain.
func (u *upgrader) base(vm string) string {
	c := image.ParseChain(u.paths().State(vm)["chain"])
	if len(c) == 0 {
		return ""
	}
	return c[0].Key
}

// recordPath is the record of the image whose key is key, in the
// section's data folder.
func (u *upgrader) recordPath(key string) string {
	return filepath.Join(u.paths().Images, key, "record.json")
}
