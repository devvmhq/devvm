package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// inputsFile is the map of inputs: which jobs a change to each path needs.
const inputsFile = "testdata/test-inputs.txt"

// The forms a map's jobs take beyond carry and e2e:SECTION.
const (
	jobCarry    = "carry"     // the carry's stop units, in their shards
	jobAll      = "all"       // every job
	jobNone     = "none"      // no job but the gate's and CI's check
	jobE2EAll   = "e2e:*"     // every end-to-end section
	jobE2EReach = "e2e-reach" // the sections whose run reaches the file (reachOf)
	e2ePrefix   = "e2e:"
	depsPrefix  = "deps:"
)

// inputLine is one line of the map: a glob or a computed input, then the
// jobs a path it matches needs.
type inputLine struct {
	n       int    // its line number
	pattern string // a glob, or deps:PKG
	jobs    []string
}

// parseInputs reads the map's text: a line each, a pattern then its jobs,
// split by spaces, with # starting a comment line.
func parseInputs(text string) ([]inputLine, error) {
	var lines []inputLine
	for i, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 0 || strings.HasPrefix(f[0], "#"):
			continue
		case len(f) == 1:
			return nil, fmt.Errorf("%s:%d: %s names no job", inputsFile, i+1, f[0])
		}
		lines = append(lines, inputLine{n: i + 1, pattern: f[0], jobs: f[1:]})
	}
	return lines, nil
}

// glob reports whether p, a path from the repository's root, matches
// pattern: path.Match's forms within a part of the path, and ** for any
// number of parts, none included.
func glob(pattern, p string) bool {
	return globParts(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

// globParts is glob, part by part.
func globParts(pat, parts []string) bool {
	if len(pat) == 0 {
		return len(parts) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(parts); i++ {
			if globParts(pat[1:], parts[i:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], parts[0])
	return err == nil && ok && globParts(pat[1:], parts[1:])
}

// inputs is the map with what its computed inputs need: the packages each
// deps: line names, every package's folder, and the end-to-end tests'
// sections and what reaches each file.
type inputs struct {
	lines []inputLine
	// deps are the folders of each deps:PKG's packages, by PKG.
	deps map[string]map[string]bool
	// packages are the folders of every package of the module.
	packages map[string]bool
	// e2e is what reaches tests/e2e's files.
	e2e reach
}

// loadInputs reads the map at e's HEAD's checkout, and works out its
// computed inputs.
func loadInputs(ctx context.Context, e env) (inputs, error) {
	text, err := os.ReadFile(filepath.Join(e.Dir, inputsFile))
	if err != nil {
		return inputs{}, err
	}
	lines, err := parseInputs(string(text))
	if err != nil {
		return inputs{}, err
	}
	in := inputs{lines: lines, deps: map[string]map[string]bool{}}
	if in.e2e, err = reachOf(e.Dir); err != nil {
		return inputs{}, err
	}
	if in.packages, err = moduleDirs(ctx, e, "-e", "-tags", "e2e", "./..."); err != nil {
		return inputs{}, err
	}
	for _, l := range lines {
		if bad := in.badJobs(l); bad != nil {
			return inputs{}, bad
		}
		pkg, ok := strings.CutPrefix(l.pattern, depsPrefix)
		if !ok || in.deps[pkg] != nil {
			continue
		}
		if in.deps[pkg], err = moduleDirs(ctx, e, "-deps", "-test", pkg); err != nil {
			return inputs{}, err
		}
	}
	return in, nil
}

// badJobs is an error naming each of l's jobs that isn't one of the known
// forms, or nil.
func (in inputs) badJobs(l inputLine) error {
	var errs []error
	for _, j := range l.jobs {
		s, e2e := strings.CutPrefix(j, e2ePrefix)
		known := j == jobCarry || j == jobAll || j == jobNone || j == jobE2EAll || j == jobE2EReach || (e2e && slices.Contains(in.e2e.sections, s))
		if !known {
			errs = append(errs, fmt.Errorf("%s:%d: %s isn't a job: carry, all, none, e2e:*, e2e-reach or e2e:SECTION, a section of tests/e2e's sections()", inputsFile, l.n, j))
		}
	}
	return errors.Join(errs...)
}

// jobsOf is the jobs a change to p needs, the union of every line it
// matches, as the map writes them, and whether any line matched.
func (in inputs) jobsOf(p string) ([]string, bool) {
	var jobs []string
	matched := false
	for _, l := range in.lines {
		if !in.matches(l.pattern, p) {
			continue
		}
		matched = true
		for _, j := range l.jobs {
			if j == jobE2EReach {
				jobs = append(jobs, in.e2e.jobsOf(p)...)
			} else {
				jobs = append(jobs, j)
			}
		}
	}
	return jobs, matched
}

// matches reports whether p matches pattern: a glob, or deps:PKG, which
// matches a path whose package, the nearest folder above it that holds
// one of the module's packages, is one of PKG's (go list -deps -test), so
// a deleted file, a file built for another OS and an embedded file all
// match, and a nested package that isn't one of them doesn't.
func (in inputs) matches(pattern, p string) bool {
	pkg, ok := strings.CutPrefix(pattern, depsPrefix)
	if !ok {
		return glob(pattern, p)
	}
	for dir := path.Dir(p); ; dir = path.Dir(dir) {
		if in.packages[dir] {
			return in.deps[pkg][dir]
		}
		if dir == "." {
			return false
		}
	}
}

// every is the jobs that jobs name, each concrete and once, in a fixed
// order: carry, then each section's end-to-end job in sections()'s order.
// all names every job and e2e:* every section; none alone, or no job at
// all, is none.
func (in inputs) every(jobs []string) []string {
	want := map[string]bool{}
	for _, j := range jobs {
		want[j] = true
	}
	var out []string
	if want[jobAll] || want[jobCarry] {
		out = append(out, jobCarry)
	}
	for _, s := range in.e2e.sections {
		if want[jobAll] || want[jobE2EAll] || want[e2ePrefix+s] {
			out = append(out, e2ePrefix+s)
		}
	}
	if len(out) == 0 {
		return []string{jobNone}
	}
	return out
}
