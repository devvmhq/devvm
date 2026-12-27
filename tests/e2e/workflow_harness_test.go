//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/exectest"
)

// What CI's workflows must say for its end-to-end job, which no gate can run:
// read as text, as devvm has no YAML library, so each check fails when it
// can't find its part.
const (
	// The run, one attempt, which fails the job.
	ciRunArgs = "run e2e -- --only project --deadline 80m --github"
	// The job in ci.yml. Its if keeps a fork's pull request out.
	ciJob = `  e2e:
    needs: changes
    if: needs.changes.outputs.e2e == 'true' && (github.event_name == 'push' || github.event.pull_request.head.repo.full_name == github.repository)
    uses: ./.github/workflows/e2e.yml
`
	ciOutput = "      e2e: ${{ steps.jobs.outputs.e2e }}\n"
	// The changes job's script that sets it, which fails when changed.sh does.
	ciChanged = `        run: |
          set -euo pipefail
          base=$(scripts/base.sh)
          scripts/changed.sh "$base" | tee "$RUNNER_TEMP/jobs"
          if grep -qx carry "$RUNNER_TEMP/jobs"; then echo carry=true; else echo carry=false; fi >> "$GITHUB_OUTPUT"
          if grep -qx e2e:project "$RUNNER_TEMP/jobs"; then echo e2e=true; else echo e2e=false; fi >> "$GITHUB_OUTPUT"
`
	// e2e.yml's checkout, of the commit the run is for.
	e2eCheckout = "        with:\n          persist-credentials: false\n      - name: Install QEMU"
)

// uncommented is a workflow's text without its comments and blank lines.
func uncommented(text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		line = strings.TrimRight(regexp.MustCompile(`(^|\s)#.*`).ReplaceAllString(line, ""), " \n")
		if line != "" {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// ranOnce checks that e2e.yml, its text, has one job, whose steps use no
// action but GitHub's and mise's own, as a retry's would be, and that no step
// passes over a failure or is left out, but the logs' upload. It's the script
// of the one step that runs the end-to-end tests.
func ranOnce(text string) (string, error) {
	text = uncommented(text)
	all := func(re string) []string {
		var out []string
		for _, m := range regexp.MustCompile("(?m)"+re).FindAllStringSubmatch(text, -1) {
			out = append(out, m[1])
		}
		return out
	}
	if got, want := all(`^on:\n((?:  .*\n)+)`), []string{"  workflow_call:\n  workflow_dispatch:\n"}; !slices.Equal(got, want) {
		return "", fmt.Errorf("it runs on %q, want %q", got, want)
	}
	_, jobs, _ := strings.Cut(text, "\njobs:\n")
	if got := regexp.MustCompile(`(?m)^  \S.*`).FindAllString(jobs, -1); !slices.Equal(got, []string{"  project:"}) {
		return "", fmt.Errorf("its jobs are %q", got)
	}
	if got, want := all(`uses: ([^@\s]+)`), []string{"actions/checkout", "jdx/mise-action", "actions/upload-artifact"}; !slices.Equal(got, want) {
		return "", fmt.Errorf("it uses %q, want %q", got, want)
	}
	if !strings.Contains(text, e2eCheckout) {
		return "", errors.New("its checkout isn't of the run's own commit alone")
	}
	if got, want := all(`\bif["']?\s*: (.*)`), []string{"${{ !success() }}"}; !slices.Equal(got, want) {
		return "", fmt.Errorf("its conditions are %q, want %q", got, want)
	}
	if got := all(`(continue-on-error|strategy|shell)["']?\s*:`); len(got) > 0 {
		return "", fmt.Errorf("it has %q", got)
	}
	if strings.Count(text, "permissions") != 1 || !strings.Contains(text, "\npermissions:\n  contents: read\nenv:\n") {
		return "", errors.New("its token can do more than read the repository")
	}
	// The job's limit, then each step's, the run's last: past its deadline.
	if got, want := all(`timeout-minutes: (.*)`), []string{"120", "10", "5", "5", "90"}; !slices.Equal(got, want) {
		return "", fmt.Errorf("its limits are %q minutes, want %q", got, want)
	}
	var scripts []string
	for _, s := range all(`run: \|\n((?:          .*\n)+)`) {
		if strings.Contains(s, "mise") {
			scripts = append(scripts, strings.ReplaceAll("\n"+s, "\n          ", "\n"))
		}
	}
	if len(scripts) != 1 || len(all(`(run e2e)`)) != 1 {
		return "", fmt.Errorf("%d steps run mise, want one", len(scripts))
	}
	return scripts[0], nil
}

// runsOnce checks that script, a step's, runs mise once, with ciRunArgs, keeps
// its output, and passes and fails with it.
func runsOnce(t *testing.T, script string) error {
	t.Helper()
	for _, exit := range []int{0, 1} {
		dir := t.TempDir()
		stub := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %s/calls\necho the output\nexit %d\n", dir, exit)
		if err := exectest.WriteFile(filepath.Join(dir, "mise"), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
		// As GitHub runs a step without a shell of its own.
		cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNNER_TEMP="+dir)
		out, err := cmd.CombinedOutput()
		if (err != nil) != (exit != 0) {
			return fmt.Errorf("mise exits %d, and the step ends with %w: %s", exit, err, out)
		}
		if calls := readText(filepath.Join(dir, "calls")); calls != ciRunArgs+"\n" {
			return fmt.Errorf("mise exits %d, and it's run with %q", exit, calls)
		}
		if log := readText(filepath.Join(dir, "e2e.log")); log != "the output\n" {
			return fmt.Errorf("e2e.log has %q", log)
		}
	}
	return nil
}

// ciCalls checks that ci.yml, its text, has ciJob as the one job that runs
// e2e.yml, and the output that its condition reads.
func ciCalls(text string) error {
	text = uncommented(text)
	if n := strings.Count(text, "e2e.yml"); n != 1 {
		return fmt.Errorf("e2e.yml is named %d times, want once", n)
	}
	i := strings.Index(text, ciJob)
	if i < 0 {
		return errors.New("its e2e job isn't the one wanted")
	}
	if rest := text[i+len(ciJob):]; !regexp.MustCompile(`^  \S`).MatchString(rest) {
		return errors.New("its e2e job goes on after its uses")
	}
	if strings.Contains(text, "pull_request_target") {
		return errors.New("it runs on pull_request_target, which gives a fork's code this repository's token")
	}
	// A changes job whose failure passed would skip the e2e job in a green run.
	if m := regexp.MustCompile(`(?m)^  changes:\n((?:    .*\n)+)`).FindString(text); m == "" || regexp.MustCompile(`continue-on-error|\bif["']?\s*:`).MatchString(m) {
		return errors.New("its changes job isn't there, is left out of some runs, or its failure passes")
	}
	for _, want := range []string{ciOutput, ciChanged} {
		if strings.Count(text, want) != 1 {
			return fmt.Errorf("it hasn't %q once", want)
		}
	}
	return nil
}

// CI runs the project section once for a push or a branch of this
// repository, never for a fork, and a failure fails it. Each control is a
// change that would undo that.
func TestHarnessWorkflow(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	e2e := readText(filepath.Join(root, ".github", "workflows", "e2e.yml"))
	ci := readText(filepath.Join(root, ".github", "workflows", "ci.yml"))
	checkE2E := func(text string) error {
		script, err := ranOnce(text)
		if err != nil {
			return err
		}
		return runsOnce(t, script)
	}
	if err := checkE2E(e2e); err != nil {
		t.Errorf("e2e.yml: %v", err)
	}
	if err := ciCalls(ci); err != nil {
		t.Errorf("ci.yml: %v", err)
	}
	const run = "mise " + ciRunArgs
	for _, c := range []struct {
		name, text, old, with string
		check                 func(string) error
	}{
		{"a retry action", e2e, "      - name: Run the project section\n", "      - name: Run the project section\n        uses: nick-fields/retry@0 # v4\n", checkE2E},
		{"a loop", e2e, run, "for i in 1 2 3; do " + run + " && break; done", checkE2E},
		{"a second try", e2e, run, run + " || " + run, checkE2E},
		{"a failure passed over", e2e, `"$RUNNER_TEMP/e2e.log"`, `"$RUNNER_TEMP/e2e.log" || true`, checkE2E},
		{"no pipefail", e2e, "set -euo pipefail\n          " + run, "set -eu\n          " + run, checkE2E},
		{"continue-on-error", e2e, "        timeout-minutes: 90\n", "        timeout-minutes: 90\n        continue-on-error: true\n", checkE2E},
		{"continue-on-error, quoted", e2e, "        timeout-minutes: 90\n", "        timeout-minutes: 90\n        \"continue-on-error\" : true\n", checkE2E},
		{"a limit before the deadline", e2e, "timeout-minutes: 90", "timeout-minutes: 30", checkE2E},
		{"a token that writes", e2e, "  contents: read\n", "  contents: write\n", checkE2E},
		{"a token with more", e2e, "  contents: read\n", "  contents: read\n  id-token: write\n", checkE2E},
		{"another commit's checkout", e2e, "          persist-credentials: false\n", "          persist-credentials: false\n          ref: main\n", checkE2E},
		{"a condition, quoted", e2e, "        timeout-minutes: 90\n", "        timeout-minutes: 90\n        \"if\": false\n", checkE2E},
		{"changed.sh's failure passed over", ci, `| tee "$RUNNER_TEMP/jobs"`, `| tee "$RUNNER_TEMP/jobs" || true`, ciCalls},
		{"a changes job left out", ci, "  changes:\n", "  changes:\n    if: github.event_name == 'push'\n", ciCalls},
		{"a changes job whose failure passes", ci, "  changes:\n", "  changes:\n    continue-on-error: true\n", ciCalls},
		{"a fork's pull request with this repository's token", ci, "  pull_request:\n", "  pull_request_target:\n", ciCalls},
		{"a condition", e2e, "        timeout-minutes: 90\n", "        timeout-minutes: 90\n        if: github.actor != 'x'\n", checkE2E},
		{"no deadline", e2e, " --deadline 80m", "", checkE2E},
		{"a pull request's own trigger", e2e, "  workflow_dispatch:\n", "  workflow_dispatch:\n  pull_request:\n", checkE2E},
		{"a fork's pull request", ci, " && (github.event_name == 'push' || github.event.pull_request.head.repo.full_name == github.repository)", "", ciCalls},
		{"a failure the CI run passes over", ci, "    uses: ./.github/workflows/e2e.yml", "    continue-on-error: true\n    uses: ./.github/workflows/e2e.yml", ciCalls},
		{"a second job", ci, "  check:\n", "  again:\n    uses: ./.github/workflows/e2e.yml\n\n  check:\n", ciCalls},
		{"no output", ci, ciOutput, "", ciCalls},
	} {
		if strings.Count(c.text, c.old) != 1 {
			t.Errorf("%s: %q isn't there once to change", c.name, c.old)
			continue
		}
		if err := c.check(strings.Replace(c.text, c.old, c.with, 1)); err == nil {
			t.Errorf("%s: not refused", c.name)
		}
	}
}
