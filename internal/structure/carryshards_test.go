package structure

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/skiptest"
)

// TestCarryShardsCheck runs scripts/carry-shards.sh check over two shards'
// files and the file of a run with none of the units: it passes when each
// unit ran in one shard and the last run skipped the units' tests, and fails
// when any of the files is missing or lacks a line.
func TestCarryShardsCheck(t *testing.T) {
	skiptest.NeedTool(t, "bash")
	const units = "# the units\nshards 2\nTestA/part1 stop 1\nTestA/part2 stop 1\nTestB case 1\n"
	whole := map[string]string{
		"shard-1.txt": "shard 1/2\nplanned 30\nran TestA/part1\nskip TestA/part2\nskip TestB\n",
		"shard-2.txt": "shard 2/2\nplanned 39\nskip TestA/part1\nran TestA/part2\nran TestB\n",
		"check.txt":   "skip TestA/part1\nskip TestA/part2\nskip TestB\n",
	}
	for name, tc := range map[string]struct {
		file, body string // the file that's another, or gone when it's ""
		says       string // what a failure says, or "" when it passes
	}{
		"whole":                          {},
		"no file of the run with none":   {"check.txt", "", "no check.txt"},
		"the run with none misses a one": {"check.txt", "skip TestA\n", "skipped the units of other tests"},
		"no file of a shard":             {"shard-2.txt", "", "1 shards' files, not 2"},
		"a unit that ran in no shard":    {"shard-2.txt", "shard 2/2\nskip TestA/part1\nran TestA/part2\nskip TestB\n", "ran in no shard"},
		"a unit with no line":            {"shard-2.txt", "shard 2/2\nskip TestA/part1\nran TestA/part2\n", "has no line for these units"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			files := maps.Clone(whole)
			files[tc.file] = tc.body
			for f, body := range files {
				if body == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			unitsFile := filepath.Join(t.TempDir(), "units.txt")
			if err := os.WriteFile(unitsFile, []byte(units), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "bash", filepath.Join(root, "scripts", "carry-shards.sh"), "check", dir, unitsFile).CombinedOutput() //nolint:gosec // the repo's own script
			if (err == nil) != (tc.says == "") || !strings.Contains(string(out), tc.says) {
				t.Errorf("%v, want a failure that says %q:\n%s", err, tc.says, out)
			}
		})
	}
}

// TestCarryShardsJobNeeds checks that CI's carry-shards job waits only for
// the jobs whose files it reads and the one that says whether it's due, none
// of them on macOS, so a run whose macOS runner never comes still checks that
// every unit ran, and that it runs after one of them failed, so that a file
// that's missing fails it.
func TestCarryShardsJobNeeds(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string]string{}
	heads := regexp.MustCompile(`(?m)^  ([a-z-]+):\n`).FindAllStringSubmatchIndex(string(b), -1)
	for i, h := range heads {
		end := len(b)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		jobs[string(b[h[2]:h[3]])] = string(b[h[1]:end])
	}
	job := jobs["carry-shards"]
	needs := regexp.MustCompile(`(?m)^    needs: \[(.*)\]$`).FindStringSubmatch(job)
	if needs == nil {
		t.Fatalf("carry-shards has no list of needs:\n%s", job)
	}
	got := strings.Split(needs[1], ", ")
	if want := []string{"changes", "check", "carry"}; !slices.Equal(got, want) {
		t.Errorf("carry-shards needs %v, want %v", got, want)
	}
	for _, n := range got {
		if jobs[n] == "" || regexp.MustCompile(`(?m)^[^#\n]*macos`).MatchString(jobs[n]) {
			t.Errorf("carry-shards needs %s, which isn't a job of ci.yml or can run on macOS:\n%s", n, jobs[n])
		}
	}
	if want := "\n    if: ${{ !cancelled() && needs.changes.outputs.carry == 'true' }}\n"; !strings.Contains("\n"+job, want) {
		t.Errorf("carry-shards hasn't %q:\n%s", want, job)
	}
}
