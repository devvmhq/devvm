package assets

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// How the checks of carry.sh read a command's options. sort, sed, tar and awk only read in some of their forms,
// so each is known by the options listed here and by its program, read as it reads them: one-letter options
// together or joined to their value, long ones with a =, options after operands and --. A form that isn't known
// is refused, never taken for one that reads.

// shOpts are the options of a command that the checks know.
type shOpts struct {
	flags, values    string   // one-letter options with no value, and with one, joined or the next word
	suffix           string   // one-letter options whose value is the rest of the word, if any
	long, longValues []string // long options, with no value or one after a =, and with one that can be the next word
}

// shOpt is an option of a command: its name without dashes, and its value.
type shOpt struct {
	name  string
	value shWord
}

// shOptsOf are the known options of the command name.
func shOptsOf(name string) shOpts {
	switch name {
	case "sort":
		return shOpts{
			flags: "bcCdfghiMmnRrsuVz", values: "kot",
			long: []string{"numeric-sort", "reverse", "stable", "unique", "zero-terminated"}, longValues: []string{"field-separator", "key", "output"},
		}
	case "sed":
		return shOpts{
			flags: "Enrsuz", values: "e", suffix: "i",
			long:       []string{"in-place", "null-data", "quiet", "regexp-extended", "separate", "silent", "unbuffered"},
			longValues: []string{"expression"},
		}
	case "tar":
		return shOpts{
			flags: "cjJptvxz", values: "CfT",
			long: []string{
				"acls", "create", "extract", "get", "list", "no-recursion", "null", "numeric-owner", "quoting-style",
				"sparse", "version", "warning", "xattrs", "xattrs-exclude", "xattrs-include",
			},
			longValues: []string{"directory", "file", "files-from"},
		}
	case "chmod", "chown", "chgrp":
		return shOpts{flags: "cfhRv", long: []string{"no-dereference", "recursive"}, longValues: []string{"reference"}}
	case "setfattr":
		return shOpts{flags: "h", values: "nvx", long: []string{"no-dereference"}, longValues: []string{"name", "remove", "value"}}
	case "ln":
		return shOpts{flags: "fLnPrsTv", values: "t", long: []string{"force", "no-dereference", "no-target-directory", "symbolic"}, longValues: []string{"target-directory"}}
	}
	return shOpts{}
}

// shUnseen stands for the arguments of a program that "$@" names, which its function's callers give, and for
// those that xargs adds. It isn't written "$@", which a check reads from the callers (given).
const shUnseen = `"${@}"`

// shMany is a word that can be any number of them: the function's arguments or an array's, all or some, and a
// variable or a command that starts it without quotes, which can be an option too.
var shMany = regexp.MustCompile(`\$\{?[@*]|\[[@*]\]|^\$[A-Za-z0-9_{(]`)

// shSeen says whether args are all there to read, none of them such a word.
func shSeen(args []shWord) bool {
	return !slices.ContainsFunc(args, func(a shWord) bool { return shMany.MatchString(a.text) })
}

// shAfter is the rest of the word raw after its first n characters, quotes aside, with its own quotes.
func shAfter(raw string, n int) string {
	quote := ""
	for i := 0; i < len(raw); i++ {
		c := raw[i : i+1]
		switch {
		case (c == `"` || c == `'`) && quote == "":
			quote = c
		case c == quote:
			quote = ""
		case n == 0:
			return quote + raw[i:]
		default:
			n--
			continue
		}
		if n == 0 {
			return quote + raw[i+1:]
		}
	}
	return ""
}

// given is args with the arguments of each of the function fn's callers in place of its "$@", for a command such
// as find, whose words mean the same wherever they are. Without a caller, "$@" stays.
func (s *carryScript) given(fn string, args []shWord) []shWord {
	var out []shWord
	for _, a := range args {
		if !shAll(unquoted(a.text)) || len(s.callers[fn]) == 0 {
			out = append(out, a)
			continue
		}
		for _, c := range s.callers[fn] {
			_, theirs := command(c)
			out = append(out, theirs...)
		}
	}
	return out
}

// read is args' options and operands. known is false when an option isn't one of o's, or isn't there to read.
func (o shOpts) read(args []shWord) (opts []shOpt, ops []shWord, known bool) {
	known = shSeen(args)
	for i := 0; i < len(args); i++ {
		a := unquoted(args[i].text)
		// next is the word after this one, as an option's value.
		next := func() shWord {
			if i++; i < len(args) {
				return args[i]
			}
			known = false
			return shWord{}
		}
		switch {
		case a == "--":
			return opts, append(ops, args[i+1:]...), known
		case strings.HasPrefix(a, "--"):
			name, _, joined := strings.Cut(a[2:], "=")
			value := shWord{line: args[i].line}
			if joined {
				value.text = shAfter(args[i].text, len("--"+name+"="))
			}
			switch {
			case slices.Contains(o.longValues, name):
				if !joined {
					value = next()
				}
			case !slices.Contains(o.long, name):
				known = false
			}
			opts = append(opts, shOpt{name, value})
		case len(a) > 1 && a[0] == '-':
			for j := 1; j < len(a); j++ {
				value, rest := shWord{line: args[i].line}, a[j+1:]
				switch {
				case strings.IndexByte(o.values, a[j]) >= 0:
					if value.text = shAfter(args[i].text, j+1); rest == "" {
						value = next()
					}
					opts, j = append(opts, shOpt{a[j : j+1], value}), len(a)
				case strings.IndexByte(o.suffix, a[j]) >= 0:
					opts, j = append(opts, shOpt{a[j : j+1], value}), len(a)
				default:
					known = known && strings.IndexByte(o.flags, a[j]) >= 0
					opts = append(opts, shOpt{a[j : j+1], value})
				}
			}
		default:
			ops = append(ops, args[i])
		}
	}
	return opts, ops, known
}

// shValues are the values of each of opts by one of names.
func shValues(opts []shOpt, names ...string) []shWord {
	var out []shWord
	for _, o := range opts {
		if slices.Contains(names, o.name) {
			out = append(out, o.value)
		}
	}
	return out
}

// sortFiles are the files that a sort writes, -o's. known is false for a form that the check can't read.
func sortFiles(args []shWord) (files []shWord, known bool) {
	opts, _, known := shOptsOf("sort").read(args)
	return shValues(opts, "o", "output"), known
}

// sedFiles are the files that a sed edits in place. known is false for a form that the check can't read, a
// program from a file and one that may write a file or run a command among them (sedPlain).
func sedFiles(args []shWord) (files []shWord, known bool) {
	opts, ops, known := shOptsOf("sed").read(args)
	progs := shValues(opts, "e", "expression")
	if len(progs) == 0 {
		if len(ops) == 0 {
			return nil, false
		}
		progs, ops = ops[:1], ops[1:]
	}
	if !known || slices.ContainsFunc(progs, func(p shWord) bool { return !sedPlain(p.text) }) {
		return nil, false
	}
	if len(shValues(opts, "i", "in-place")) > 0 {
		return ops, len(ops) > 0
	}
	return nil, true
}

// tarForm is what a tar does: whether it unpacks and into which folder, nil for the shell's own, or the file that
// it makes its archive in, nil for its standard output. known is false for a form that the check can't read, the
// old one without a dash among them, or one with a second -C, as each holds for the names after it.
func tarForm(args []shWord) (unpacks bool, dir, file *shWord, known bool) {
	if len(args) == 0 || !strings.HasPrefix(unquoted(args[0].text), "-") {
		return false, nil, nil, false
	}
	opts, _, known := shOptsOf("tar").read(args)
	if d := shValues(opts, "C", "directory"); len(d) > 0 {
		dir, known = &d[0], known && len(d) == 1
	}
	if len(shValues(opts, "x", "extract", "get")) > 0 {
		return true, dir, nil, known
	}
	if f := shValues(opts, "f", "file"); len(f) > 0 && len(shValues(opts, "t", "list")) == 0 && unquoted(f[len(f)-1].text) != "-" {
		file = &f[len(f)-1]
	}
	return false, dir, file, known
}

// shChanged are the paths that ln makes or that chmod, chown, chgrp, setfattr or chattr changes. known is false
// for a form that the check can't read: an option that it doesn't know, or no path, as when xargs adds them or
// ln makes its link in the shell's folder.
func shChanged(name string, args []shWord) (paths []shWord, known bool) {
	if name == "chattr" {
		// Its first word is the flags, as +i or a variable has them.
		if len(args) < 2 || !shSeen(args[1:]) || slices.Contains([]string{"-f", "-p", "-R", "-v", "-V"}, unquoted(args[0].text)) {
			return nil, false
		}
		return args[1:], true
	}
	opts, ops, known := shOptsOf(name).read(args)
	switch name {
	case "ln":
		if in := shValues(opts, "t", "target-directory"); len(in) > 0 {
			return in, known
		}
		if len(ops) < 2 {
			return nil, false
		}
		return ops[len(ops)-1:], known
	case "chmod", "chown", "chgrp":
		if len(shValues(opts, "reference")) == 0 && len(ops) > 0 {
			ops = ops[1:]
		}
	}
	return ops, known && len(ops) > 0
}

// shLiteral is what the shell makes of the word raw. fixed is false when that isn't the same in every run, as a
// variable or a command is in it, or when it has a form that isn't read, $'…'.
func shLiteral(raw string) (text string, fixed bool) {
	var b strings.Builder
	double := false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			double = !double
		case c == '\'' && !double:
			j := strings.IndexByte(raw[i+1:], '\'')
			if j < 0 {
				return "", false
			}
			b.WriteString(raw[i+1 : i+1+j])
			i += j + 1
		case c == '\\' && i+1 < len(raw):
			i++
			if double && strings.IndexByte("$`\"\\", raw[i]) < 0 {
				b.WriteByte('\\')
			}
			b.WriteByte(raw[i])
		case c == '`', c == '$' && i+1 < len(raw) && (awkName(raw[i+1]) || strings.IndexByte("0123456789{(@*#?!-$'", raw[i+1]) >= 0):
			return "", false
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// sedPlain says whether the sed program that the word raw holds is known to write no file and run no command: it's
// the same in every run, and each of its commands is one that only edits. w, W, e, s's w and e flags, and
// whatever the check can't read, aren't.
func sedPlain(raw string) bool {
	p, fixed := shLiteral(raw)
	if !fixed {
		return false
	}
	for i := 0; ; {
		for i < len(p) && strings.IndexByte(" \t\n;{}", p[i]) >= 0 {
			i++
		}
		if i >= len(p) {
			return true
		}
		if i = sedAddress(p, i); i < 0 || i >= len(p) {
			return false
		}
		if i = sedCommand(p, i); i < 0 {
			return false
		}
	}
}

// sedAddress is where the command starts after its addresses, from i, or -1.
func sedAddress(p string, i int) int {
	for i >= 0 && i < len(p) {
		switch {
		case strings.IndexByte("0123456789$~+,!IM \t", p[i]) >= 0: // I and M are a regular expression's flags
			i++
		case p[i] == '/':
			i = sedPast(p, i+1, '/', true)
		case p[i] == '\\' && i+1 < len(p):
			i = sedPast(p, i+2, p[i+1], true)
		default:
			return i
		}
	}
	return i
}

// sedPast is the place after the next delim from i that no backslash escapes, and in a regular expression that no
// brackets hold, or -1.
func sedPast(p string, i int, delim byte, regex bool) int {
	for ; i < len(p); i++ {
		switch {
		case p[i] == '\\':
			i++
		case p[i] == delim:
			return i + 1
		case p[i] == '[' && regex:
			i = regexBracket(p, i)
		}
	}
	return -1
}

// regexBracket is the place of the ] that ends the brackets that open at i, a ] first in them and a class such as
// [:space:] being part of them, or i when nothing ends them.
func regexBracket(p string, i int) int {
	j := i + 1
	if j < len(p) && p[j] == '^' {
		j++
	}
	if j < len(p) && p[j] == ']' {
		j++
	}
	for ; j < len(p) && p[j] != '\n'; j++ {
		if p[j] == ']' {
			return j
		}
		if p[j] == '\\' {
			j++
		} else if p[j] == '[' && j+1 < len(p) && strings.IndexByte(":.=", p[j+1]) >= 0 {
			if end := strings.Index(p[j+2:], p[j+1:j+2]+"]"); end >= 0 {
				j += end + 3
			}
		}
	}
	return i
}

// sedCommand is the place after the command at i when it only edits, or -1.
func sedCommand(p string, i int) int {
	c := p[i]
	i++
	switch {
	case c == '{':
		return i
	case c == 's' || c == 'y':
		if i >= len(p) {
			return -1
		}
		delim := p[i]
		if i = sedPast(p, i+1, delim, c == 's'); i < 0 {
			return -1
		}
		if i = sedPast(p, i, delim, false); i < 0 {
			return -1
		}
		for c == 's' && i < len(p) && strings.IndexByte("0123456789gIiMmp", p[i]) >= 0 {
			i++
		}
	case strings.IndexByte("=dDgGhHlnNpPqQxz", c) >= 0:
	case strings.IndexByte(":btT", c) >= 0:
		for i < len(p) && p[i] != ';' && p[i] != '\n' {
			i++
		}
	case strings.IndexByte("aicr#", c) >= 0:
		for i < len(p) && p[i] != '\n' {
			i++
		}
	default:
		return -1
	}
	// Whatever follows ends the command, so a flag that isn't known, such as s's w, is refused.
	for i < len(p) && (p[i] == ' ' || p[i] == '\t') {
		i++
	}
	if i < len(p) && strings.IndexByte(";}\n#", p[i]) < 0 {
		return -1
	}
	return i
}

// awkRuns says whether an awk program may run a command: by system, a pipe, or a function that a variable names.
func awkRuns(text string) bool {
	prev := byte('{')
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '"':
			i, prev = awkString(text, i), '"'
		case c == '/' && strings.IndexByte(awkBeforeRegex, prev) >= 0:
			i, prev = awkRegex(text, i), '/'
		case c == '#':
			i = awkComment(text, i)
		case awkName(c):
			j := i
			for j < len(text) && (awkName(text[j]) || text[j] >= '0' && text[j] <= '9') {
				j++
			}
			if text[i:j] == "system" {
				return true
			}
			i, prev = j, awkAfterWord(text[i:j])
		case strings.HasPrefix(text[i:], "||"):
			i, prev = i+2, '|'
		case c == '|' || c == '@':
			return true
		default:
			if c != ' ' && c != '\t' {
				prev = c
			}
			i++
		}
	}
	return false
}

// Each form of sort, sed and tar is read as the command reads it, so what it writes is found however its options
// are written, and a form that isn't known is refused.
func TestCarryOptions(t *testing.T) {
	t.Parallel()
	const reads, refused = "reads", "refused"
	for cmd, want := range map[string]string{
		`sort -zu -k 1,1 a`: reads, `sort -t $'\t' -k2 a`: reads, `sort -zo x a`: "x", `sort -ox a`: "x", `sort a -o x`: "x",
		`sort --output x a`: "x", `sort -- -o`: reads, `sort --out=x a`: refused, `sort --compress-program=x a`: refused,
		`sed -n '1~2{s/^a* //;p}' a`: reads, `sed 's,^\./,,; s,\.x$,,'`: reads, `sed "s/^'\([^']*\)' .*/\1/p"`: reads,
		`sed '/a/I,$!d' x`: reads, `sed -z 's/%/%25/g; s/\t/%09/g'`: reads, `sed -e p -e d x`: reads, `sed '1a w x' a`: reads,
		`sed -i s/a/b/ x`: "x", `sed -i.bak s/a/b/ x`: "x", `sed --in-place=.bak s/a/b/ x y`: "x y", `sed -ni p x`: "x", `sed x -i -e p`: "x",
		`sed 'w x' a`: refused, `sed 'wx' a`: refused, `sed s/a/b/gw' x' a`: refused, `sed 's|a|b|w x' a`: refused, `sed s/a/b/e a`: refused,
		`sed '1,/w/{p;e x
}' a`: refused, `sed "$p" a`: refused, `sed "s/a/$b/" a`: refused, `sed -f p a`: refused, `sed`: refused, `sed '/a' b`: refused,
		`tar -c --null -T x`: reads, `tar -cf - .`: reads, `tar -tf x`: reads, `tar -czf x .`: "x", `tar -c --file x .`: "x", `tar -cfx .`: "x",
		`tar cf x .`: refused, `tar xf x`: refused, `tar -c --to-command=x`: refused, `tar -c -I x .`: refused,
		`tar -xC x`: "into x", `tar --extract --directory=x`: "into x", `tar -x -C y a -C x b`: refused, `tar -xf y`: "into the shell's folder",
		`sed -e's/\\/a/w x/' a`: refused, `sed --expression='s/\\/a/w x/' a`: refused, `sed -e's/a/b/' a`: reads, `sed "-es/a/b/" a`: reads,
		`sed 's/[/]/x/; s/[^]/]*$//' a`: reads, `sed 's/[[:space:]/]/x/w y' a`: refused, `sed 'y/[/]/' a`: reads, `sort -o"x y" a`: "x y",
		`sort $how x a`: refused, `sort "${@:2}"`: refused, `sort "${a[*]}"`: refused, `tar -c $how x .`: refused,
	} {
		var cmds []shCmd
		shCommands(cmd, 1, "", &cmds, map[string][2]int{})
		if len(cmds) != 1 {
			t.Fatalf("%s reads as %d commands", cmd, len(cmds))
		}
		name, args := command(cmds[0])
		if got := optionForm(name, args); got != want {
			t.Errorf("%s: %s, want %s", cmd, got, want)
		}
		if got := shReadOnly(name, args); got != (want == reads) {
			t.Errorf("%s only reads: %t", cmd, got)
		}
	}
}

// optionForm is what TestCarryOptions wants of a sort, a sed or a tar: the files that it writes, the folder that
// it unpacks into, that it only reads, or that its form is refused.
func optionForm(name string, args []shWord) string {
	var files []shWord
	var known bool
	switch name {
	case "sort":
		files, known = sortFiles(args)
	case "sed":
		files, known = sedFiles(args)
	case "tar":
		unpacks, dir, file, ok := tarForm(args)
		switch {
		case !ok:
		case unpacks && dir == nil:
			return "into the shell's folder"
		case unpacks:
			return "into " + unquoted(dir.text)
		case file != nil:
			files = []shWord{*file}
		}
		known = ok
	}
	if !known {
		return "refused"
	}
	if len(files) == 0 {
		return "reads"
	}
	var names []string
	for _, f := range files {
		names = append(names, unquoted(f.text))
	}
	return strings.Join(names, " ")
}
