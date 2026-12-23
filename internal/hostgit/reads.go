package hostgit

import (
	"slices"
	"strings"
)

// A git command in a repo reads the repo's config, which a VM can write,
// so whatever hook, filter or diff program that config names is turned
// off for it (repoOff), at the cost of a second git that lists them,
// unless the command is one that runs none whatever the config names
// (readsOnly). Which those are is an allowlist of each subcommand's
// options, so an option it doesn't know, such as one a caller adds
// later, gets repoOff.

// globals is a git command's options before its subcommand, as git reads
// them.
type globals struct {
	// args are the options, each with its value.
	args []string
	// repo is whether they name a repo: -C or --git-dir.
	repo bool
	// known is whether each of them is one globalFlags or globalValues
	// has, so what follows is the subcommand.
	known bool
}

// globalFlags are git's options before the subcommand that take no value
// and change nothing of what the subcommand runs.
func globalFlags() []string {
	return []string{
		"--no-optional-locks", "--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs",
		"--icase-pathspecs", "--no-replace-objects", "--no-lazy-fetch", "--no-advice", "--bare",
		"--no-pager", "-P",
	}
}

// globalValues are git's options before the subcommand that take a value,
// as the next argument or, for the long ones, after "=": the repo (-C,
// --git-dir), its working tree, its namespace, and a setting (-c).
func globalValues() []string {
	return []string{"-C", "-c", "--git-dir", "--work-tree", "--namespace"}
}

// splitGlobals splits args, a git command's arguments, into its options
// before the subcommand, and the subcommand with its own arguments. At an
// option it doesn't know, it stops, and the rest is what follows.
func splitGlobals(args []string) (globals, []string) {
	g := globals{known: true}
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		name, _, hasValue := strings.Cut(a, "=")
		switch {
		case slices.Contains(globalFlags(), a):
			i++
		case slices.Contains(globalValues(), a) && i+1 < len(args):
			i += 2
		case hasValue && strings.HasPrefix(name, "--") && slices.Contains(globalValues(), name):
			i++
		default:
			g.known = false
			g.args = args[:i]
			return g, args[i:]
		}
		g.repo = g.repo || name == "-C" || name == "--git-dir"
	}
	g.args = args[:i]
	return g, args[i:]
}

// readSpec is the options and operands with which a subcommand runs no
// hook, filter or diff program whatever the repo's config names: flags it
// takes alone, and options it takes with a value, each as a prefix
// (--NAME=VALUE), "-n" for -nNUMBER and "-N" for -NUMBER; and, when
// operands isn't nil, which operands, given its flags, it may have.
type readSpec struct {
	flags    []string
	values   []string
	operands func(ops, flags []string) bool
}

// readSpecs are the subcommands readsOnly knows, each with what keeps it
// a read: none writes a ref, so no reference-transaction hook fires; none
// writes the index, so no post-index-change hook does; none writes a
// pack into the repo (pack-objects writes its own to its standard
// output); none runs git in
// another repo; and none reads a file's content through a filter, a
// textconv or a diff program. So ls-files has no -m, which compares the
// working tree's files with the index and may run a filter, no -f, which
// asks the fsmonitor, and no --recurse-submodules, which runs git in each
// submodule; and log, reflog and diff-tree have no option that makes a
// patch, a stat or a pickaxe search, which run a textconv or an external
// diff.
func readSpecs() map[string]readSpec {
	count := []string{"-n", "-N", "--max-count="}
	return map[string]readSpec{
		"config": {
			flags: []string{
				"--local", "--worktree", "--includes", "--no-includes", "--null", "-z", "--name-only",
				"--show-scope", "--show-origin", "--bool", "--int", "--path", "--get", "--get-all",
				"--get-regexp", "--list", "-l",
			},
			values: []string{"--type=", "--default="},
			// It reads: a value is asked for, or the list.
			operands: func(_, flags []string) bool {
				return slices.ContainsFunc(flags, func(f string) bool {
					return slices.Contains([]string{"--get", "--get-all", "--get-regexp", "--list", "-l"}, f)
				})
			},
		},
		"rev-parse": {
			flags: []string{
				"-q", "--quiet", "--verify", "--end-of-options", "--show-toplevel", "--absolute-git-dir",
				"--git-dir", "--git-common-dir", "--show-object-format", "--is-inside-work-tree",
				"--is-bare-repository", "--abbrev-ref", "--symbolic-full-name", "--show-prefix", "--show-cdup",
			},
			values: []string{"--path-format=", "--show-object-format="},
		},
		"for-each-ref": {values: []string{"--format=", "--count=", "--sort="}},
		"show-ref":     {flags: []string{"-s", "--hash", "--verify", "--heads", "--tags", "-q", "--quiet", "--exists"}},
		"ls-tree": {
			flags:  []string{"-r", "-z", "-l", "--long", "-d", "-t", "--name-only", "--name-status", "--object-only", "--full-name", "--full-tree"},
			values: []string{"--format=", "--abbrev="},
		},
		"rev-list": {
			flags: []string{
				"--not", "--all", "--stdin", "--objects", "--no-object-names", "--branches", "--tags",
				"--remotes", "--count", "--reverse", "--first-parent", "--quiet",
			},
			values: append([]string{"--missing=", "--progress=", "--exclude="}, count...),
		},
		"cat-file": {
			flags: []string{
				"-e", "-t", "-s", "-p", "--batch", "--batch-check", "--batch-all-objects", "--buffer",
				"--unordered", "-z", "-Z", "--allow-unknown-type",
			},
			values: []string{"--batch=", "--batch-check="},
		},
		"symbolic-ref": {
			flags: []string{"-q", "--quiet", "--short", "--no-recurse"},
			// A second operand sets the ref.
			operands: func(ops, _ []string) bool { return len(ops) <= 1 },
		},
		"reflog": {
			flags:  []string{"-z"},
			values: append([]string{"--format=", "--pretty=", "--date="}, count...),
			// show, exists or list: expire, delete and drop write it, and
			// a ref alone, which is show, can't be told from a
			// subcommand git adds later.
			operands: func(ops, _ []string) bool {
				return len(ops) == 0 || slices.Contains([]string{"show", "exists", "list"}, ops[0])
			},
		},
		"log": {
			flags:  []string{"--no-walk", "--first-parent", "-z"},
			values: append([]string{"--format=", "--pretty=", "--date="}, count...),
		},
		"diff-tree": {flags: []string{"-r", "-t", "-z", "--root", "--no-commit-id", "--name-only", "--name-status", "--no-renames"}},
		"remote": {
			flags:    []string{"--push", "--all"},
			operands: func(ops, _ []string) bool { return len(ops) > 0 && ops[0] == "get-url" },
		},
		"ls-remote": {
			flags: []string{"--get-url"},
			// Without --get-url it reaches the remote.
			operands: func(_, flags []string) bool { return slices.Contains(flags, "--get-url") },
		},
		"ls-files": {
			flags: []string{
				"-s", "--stage", "-z", "-v", "-t", "-c", "--cached", "-d", "--deleted", "-o", "--others",
				"-i", "--ignored", "--directory", "--no-empty-directory", "--exclude-standard", "-u",
				"--unmerged", "-k", "--killed", "--eol", "--full-name", "--error-unmatch", "--sparse",
				"--deduplicate",
			},
			values: []string{"--format=", "--abbrev="},
		},
		"pack-objects": {
			flags: []string{"--revs", "--stdout", "--progress", "-q", "--quiet"},
			// A pack it writes on its standard output, none in the repo.
			operands: func(_, flags []string) bool { return slices.Contains(flags, "--stdout") },
		},
		"check-ignore": {flags: []string{"--no-index", "--stdin", "-z", "-v", "--verbose", "-n", "--non-matching", "-q", "--quiet"}},
		"merge-base":   {flags: []string{"--is-ancestor", "--fork-point", "--all", "--octopus", "--independent"}},
		"var":          {flags: []string{"-l"}},
	}
}

// readsOnly reports whether args, a git command's arguments, run no hook,
// filter or diff program whatever the repo's config names: each option
// before the subcommand is one splitGlobals knows, and the subcommand's
// options and operands are those readSpecs has for it. Anything else, an
// option or a subcommand it doesn't know included, is false.
func readsOnly(args []string) bool {
	g, rest := splitGlobals(args)
	if !g.known || len(rest) == 0 {
		return false
	}
	spec, ok := readSpecs()[rest[0]]
	if !ok {
		return false
	}
	var flags, ops []string
	for i, a := range rest[1:] {
		if a == "--" {
			ops = append(ops, rest[i+2:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			ops = append(ops, a)
			continue
		}
		if !spec.takes(a) {
			return false
		}
		flags = append(flags, a)
	}
	return spec.operands == nil || spec.operands(ops, flags)
}

// takes reports whether a, an option, is one of s's.
func (s readSpec) takes(a string) bool {
	if slices.Contains(s.flags, a) {
		return true
	}
	return slices.ContainsFunc(s.values, func(v string) bool {
		switch v {
		case "-n":
			n, ok := strings.CutPrefix(a, "-n")
			return ok && digits(n)
		case "-N":
			return digits(a[1:])
		}
		return strings.HasPrefix(a, v)
	})
}

// digits reports whether s is a whole number, written in digits alone.
func digits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
