//go:build e2e

package e2e

import (
	"errors"
	"os"
	"strings"
)

// finding is one thing a run reports to GitHub: what it is (failed), the
// section it's in and what it says, a check's title. An error is why the run
// fails, and anything else a warning.
type finding struct {
	err                 bool
	kind, section, text string
}

// found adds a finding of the running section's.
func (r *runner) found(isErr bool, kind, text string) {
	r.findings = append(r.findings, finding{isErr, kind, r.cur, text})
}

// report shows the run on GitHub (--github): total, its counts and time, and
// every finding in the job's summary, and each finding as an annotation too,
// of which GitHub shows the first ten of a step.
func (r *runner) report(total string) error {
	var b strings.Builder
	b.WriteString("## e2e: " + total + "\n\n")
	for _, f := range r.findings {
		level := "warning"
		if f.err {
			level = "error"
		}
		r.out.line("::%s title=e2e %s::%s", level, f.kind, escaped(f.section+": "+f.text))
		b.WriteString("- **" + f.kind + "** " + f.section + ": " + strings.Join(strings.Fields(f.text), " ") + "\n")
	}
	fh, err := os.OpenFile(r.o.github, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, err = fh.WriteString(b.String())
	return errors.Join(err, fh.Close())
}

// escaped is a workflow command's message as GitHub reads one, on a line.
func escaped(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}
