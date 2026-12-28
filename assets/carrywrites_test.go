package assets

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// carry.sh's writes are held to what a run that stops anywhere needs, so that no stop leaves half a file in a
// place of the VM's, or a file beside one, which the run that goes on may never take away. Two rules, which
// TestCarryWrites checks on every command of the script that copies, renames, links, unpacks, changes a file's
// owner, mode or attributes, or writes through a redirect:
//
//   - W1: a copy keeps all that a file has (cp -a), but for inPlain's, text that the run makes again.
//   - W2: a copy goes to the carry's own lists in W or to a name that the run makes fresh; content goes there
//     too, or is an empty mark of the carry's own, or one of ownWrites; an append or a command's errors go to
//     those or the carry's own files; tar unpacks and ln makes a link there, but for placeLinks'; a rename is
//     mv -T, which puts such a name in place, or moves a place whole into staging, on one file system; a
//     change of owner, mode or attributes is to such a name, but for inPlaceMeta's; and a name ending
//     .devvm-carry beside a place is only beside's functions'.
//
// The check reads the script's commands with the little of bash that carry.sh uses (shCommands), and follows
// a destination's variables to a literal root (resolve): the carry's lists (W), staging (A, G, the staging
// folders of S, a name ending .new, .next or .tmp in S or M, and a name ending .devvm-carry), the carry's own
// (S and M), and every other path, which is a place. It refuses a command that it doesn't know: cp, install, mv,
// ln, chmod, chown, chgrp, setfattr, chattr, tar, awk, tee, truncate, touch, dd, sort -o and sed -i have their
// writes read, as does a program that env, timeout, nice, nohup, command, builtin, flock, xargs, runuser,
// unshare or find's -exec runs, or that a variable names; bash and sh with a script string that it reads, the
// package tools, mount and the removals and new folders are outside the rules (carrySystemTools); and any other
// command that isn't read-only (shReadOnly) or a function of the script fails, naming it.
//
// TestCarryWrites and TestCarryErrexit are guards against the mistakes made in this script before, read by a
// small lexer of their own. They aren't a proof about every bash script.
//
// What they don't read:
//
//   - in awk, a function's parameter with the name of a -v value or of a variable that the program sets, which
//     is taken for that one;
//   - in bash, a value that read, printf -v or mapfile gives a path's variable, and one that a nameref, ${x:=…},
//     ((…)) or a name joined to its option, as in read -ax, gives any variable, an awk program's too;
//   - an option in a quoted variable or a parameter, such as sort "$how" with -o in it, which is taken for a
//     file's name.
//
// And they refuse some forms that are right, with a message about another fault: xargs -I's {} as a path, and a
// sed program with [*], [@], $* or $@ in it, which is taken for an array's words or the arguments.

// shWord is a word of a command as the script has it, quotes and all, with where it starts.
type shWord struct {
	text string
	at   int // its offset in the script
	line int
}

// shRedir is one of a command's redirects: its descriptor as written, "" for the operator's own, its
// operator, such as ">>", and its target.
type shRedir struct {
	fd, op string
	to     shWord
}

// shCmd is a simple command: the function that it's in, "" for the script's own lines, its words and its
// redirects.
type shCmd struct {
	fn     string
	line   int
	words  []shWord
	redirs []shRedir
	// What errexit makes of it, as shFlow reads it: off, bash ignores errexit where it runs, by its place in its
	// function; checked, a || after it, or the condition or the ! that it's in, reads its status; passed, a ||
	// hands its status to its function's caller by a return; tail, its status is its function's; pattern, it's a
	// case's pattern, which runs nothing; nested, a bash or sh -c of its function's runs it, with errexit of its
	// own.
	off, checked, passed, tail, pattern, nested bool
}

// shLexer reads a script's simple commands: quotes, $(…), ${…}, $((…)) and ((…)), [[ … ]], subshells,
// groups, case's patterns, heredocs, here-strings, process substitution and functions, each command in the
// function it's in. A shell string that a nested bash -c runs is read as commands of its function.
type shLexer struct {
	src      string
	i, line  int
	fn       string
	groups   []string // for each group that's open, the function that it ends, or ""
	cmds     *[]shCmd
	spans    map[string][2]int // each function's text, from its name to its last brace
	heredocs []string          // the ends of the heredocs whose bodies follow the line
	flow     *shFlow
}

var (
	shFunction   = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	shAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	shSets       = regexp.MustCompile(`^(?:-v)?([A-Za-z_][A-Za-z0-9_]*)(?:\[[^]]*\])?(?:\+?=|$)`)
	shLeading    = regexp.MustCompile(`^\$(?:\{([A-Za-z_][A-Za-z0-9_]*|[0-9])\}|([A-Za-z_][A-Za-z0-9_]*|[0-9]))(.*)$`)
	carryStaged  = regexp.MustCompile(`\.(new|next|tmp)$`)
	carryBeside  = regexp.MustCompile(`\.devvm-carry$`)
	awkAssign    = regexp.MustCompile(`(?m)(?:^|[;{(\s])([A-Za-z_][A-Za-z0-9_]*)\s*=([^=;\n}][^;\n}]*)`)
)

// shCommands adds src's commands to cmds, src starting at line in the function fn, and each function's span
// to spans.
func shCommands(src string, line int, fn string, cmds *[]shCmd, spans map[string][2]int) {
	l := &shLexer{src: src, line: line, fn: fn, cmds: cmds, spans: spans, flow: newFlow(cmds)}
	l.list(0)
	l.flow.close()
}

// list reads commands up to stop, a closing parenthesis, or to the end.
func (l *shLexer) list(stop byte) {
	var cur *shCmd
	cases := 0
	end := func() {
		if cur != nil {
			l.done(*cur)
			cur = nil
		}
	}
	for l.i < len(l.src) {
		switch c := l.src[l.i]; {
		case c == ' ' || c == '\t':
			l.i++
		case strings.HasPrefix(l.src[l.i:], "\\\n"):
			l.i += 2
			l.line++
		case c == '\n':
			end()
			l.flow.sep("\n")
			l.i++
			l.line++
			l.bodies()
		case c == '#':
			for l.i < len(l.src) && l.src[l.i] != '\n' {
				l.i++
			}
		case l.redirecting():
			cur = l.redirect(cur)
		case c == ';' || c == '&' || c == '|':
			end()
			op := l.src[l.i : l.i+1]
			if strings.HasPrefix(l.src[l.i:], ";;") || strings.HasPrefix(l.src[l.i:], "&&") || strings.HasPrefix(l.src[l.i:], "||") {
				op = l.src[l.i : l.i+2]
			}
			l.flow.sep(op)
			l.i += len(op)
		case strings.HasPrefix(l.src[l.i:], "(("):
			at, line := l.i, l.line
			l.balanced()
			cur = l.add(cur, shWord{l.src[at:l.i], at, line}, &cases)
		case c == '(':
			end()
			l.i++
			l.flow.sub(false)
			l.list(')')
			l.flow.pop()
		case c == ')':
			end()
			l.i++
			if l.flow.pattern() {
				continue
			}
			if stop == ')' && cases == 0 {
				return
			}
		default:
			cur = l.add(cur, l.word(false), &cases)
		}
	}
	end()
}

// add puts w in cur, or starts a command with it, unless it opens or closes a group or a function, or is a
// word of bash's own before a command.
func (l *shLexer) add(cur *shCmd, w shWord, cases *int) *shCmd {
	if cur == nil {
		if l.starts(w) {
			return nil
		}
		if w.text == "fi" || w.text == "done" || w.text == "esac" {
			l.flow.word(w.text)
		}
		cur = &shCmd{fn: l.fn, line: w.line}
	}
	cur.words = append(cur.words, w)
	if len(cur.words) == 1 {
		switch w.text {
		case "case":
			*cases++
		case "esac":
			*cases--
		case "[[":
			l.test(cur)
		}
	}
	return cur
}

// test reads the words of a [[ … ]], in which parentheses, < and > are a pattern's or a comparison's.
func (l *shLexer) test(cur *shCmd) {
	for l.i < len(l.src) && l.src[l.i] != '\n' {
		if c := l.src[l.i]; c == ' ' || c == '\t' {
			l.i++
			continue
		}
		w := l.word(true)
		cur.words = append(cur.words, w)
		if w.text == "]]" {
			return
		}
	}
}

// starts says whether w, at a command's start, is a group's brace, a function's name or a word of bash's own
// that a command follows, and takes it.
func (l *shLexer) starts(w shWord) bool {
	switch w.text {
	case "{":
		l.groups = append(l.groups, "")
		l.flow.group("")
		return true
	case "}":
		if n := len(l.groups); n > 0 {
			if fn := l.groups[n-1]; fn != "" {
				l.spans[fn] = [2]int{l.spans[fn][0], l.i}
				l.fn = ""
			}
			l.groups = l.groups[:n-1]
			l.flow.pop()
		}
		return true
	case "if", "then", "else", "elif", "do", "while", "until", "!":
		l.flow.word(w.text)
		return true
	}
	if !shFunction.MatchString(w.text) || !strings.HasPrefix(l.src[l.i:], "()") {
		return false
	}
	l.i += 2
	for l.i < len(l.src) && (l.src[l.i] == ' ' || l.src[l.i] == '\t') {
		l.i++
	}
	if l.i < len(l.src) && l.src[l.i] == '{' {
		l.i++
		l.groups = append(l.groups, w.text)
		l.fn = w.text
		l.spans[w.text] = [2]int{w.at, 0}
		l.flow.group(w.text)
	}
	return true
}

// word reads a word. In a test, parentheses, < and > are part of it.
func (l *shLexer) word(test bool) shWord {
	at, line := l.i, l.line
	for l.i < len(l.src) {
		c := l.src[l.i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == ';':
			return shWord{l.src[at:l.i], at, line}
		case c == '\\':
			if l.i+1 < len(l.src) && l.src[l.i+1] == '\n' {
				l.line++
			}
			l.i = min(l.i+2, len(l.src))
		case c == '\'':
			l.single()
		case c == '"':
			l.double()
		case c == '$':
			l.dollar()
		case c == '(' && shAssignment.MatchString(l.src[at:l.i]) && strings.HasSuffix(l.src[at:l.i], "="):
			l.balanced() // an array's values
		case !test && strings.IndexByte("&|<>()", c) >= 0:
			return shWord{l.src[at:l.i], at, line}
		default:
			l.i++
		}
	}
	return shWord{l.src[at:l.i], at, line}
}

// single reads a single-quoted string, from its quote.
func (l *shLexer) single() {
	for l.i++; l.i < len(l.src) && l.src[l.i] != '\''; l.i++ {
		if l.src[l.i] == '\n' {
			l.line++
		}
	}
	l.i++
}

// ansi reads $'…', from its quote.
func (l *shLexer) ansi() {
	for l.i++; l.i < len(l.src); l.i++ {
		switch l.src[l.i] {
		case '\\':
			l.i++
		case '\'':
			l.i++
			return
		}
	}
}

// double reads a double-quoted string, from its quote, and the commands of each $(…) in it.
func (l *shLexer) double() {
	for l.i++; l.i < len(l.src); {
		switch l.src[l.i] {
		case '"':
			l.i++
			return
		case '\\':
			if l.i+1 < len(l.src) && l.src[l.i+1] == '\n' {
				l.line++
			}
			l.i += 2
		case '$':
			l.dollar()
		case '\n':
			l.line++
			l.i++
		default:
			l.i++
		}
	}
}

// dollar reads what a $ starts: $(…)'s commands, ${…}, $((…)), $'…' or a name.
func (l *shLexer) dollar() {
	l.i++
	switch {
	case strings.HasPrefix(l.src[l.i:], "(("):
		l.balanced()
	case strings.HasPrefix(l.src[l.i:], "("):
		l.i++
		l.flow.sub(true)
		l.list(')')
		l.flow.pop()
	case strings.HasPrefix(l.src[l.i:], "{"):
		l.nested('{', '}')
	case strings.HasPrefix(l.src[l.i:], "'"):
		l.ansi()
	}
}

// balanced reads from a parenthesis to the one that closes it, with what's quoted in between.
func (l *shLexer) balanced() { l.nested('(', ')') }

// nested reads from open to the closing one that matches it, with what's quoted in between.
func (l *shLexer) nested(open, closing byte) {
	depth := 0
	for l.i < len(l.src) {
		switch l.src[l.i] {
		case open:
			depth++
			l.i++
		case closing:
			depth--
			l.i++
			if depth == 0 {
				return
			}
		case '\'':
			l.single()
		case '"':
			l.double()
		case '$':
			l.dollar()
		case '\\':
			l.i += 2
		case '\n':
			l.line++
			l.i++
		default:
			l.i++
		}
	}
}

// redirecting says whether a redirect starts here: a descriptor's number, if any, then < or >, or &>.
func (l *shLexer) redirecting() bool {
	j := l.i
	for j < len(l.src) && l.src[j] >= '0' && l.src[j] <= '9' {
		j++
	}
	if j < len(l.src) && (l.src[j] == '<' || l.src[j] == '>') {
		return true
	}
	return strings.HasPrefix(l.src[l.i:], "&>")
}

// redirect reads a redirect into cur, or into a command of its own when it comes first.
func (l *shLexer) redirect(cur *shCmd) *shCmd {
	if cur == nil {
		cur = &shCmd{fn: l.fn, line: l.line}
	}
	at := l.i
	for l.i < len(l.src) && l.src[l.i] >= '0' && l.src[l.i] <= '9' {
		l.i++
	}
	fd, op := l.src[at:l.i], ""
	for _, o := range []string{"&>>", "&>", "<<<", "<<-", "<<", ">>", ">|", ">&", "<&", "<>", ">", "<"} {
		if strings.HasPrefix(l.src[l.i:], o) {
			op = o
			break
		}
	}
	l.i += len(op)
	for l.i < len(l.src) && (l.src[l.i] == ' ' || l.src[l.i] == '\t') {
		l.i++
	}
	var to shWord
	if strings.HasPrefix(l.src[l.i:], "<(") || strings.HasPrefix(l.src[l.i:], ">(") {
		to = shWord{l.src[l.i : l.i+2], l.i, l.line}
		l.i += 2
		l.flow.sub(true)
		l.list(')')
		l.flow.pop()
	} else {
		to = l.word(false)
	}
	if op == "<<" || op == "<<-" {
		l.heredocs = append(l.heredocs, strings.Trim(to.text, `'"\`))
	}
	cur.redirs = append(cur.redirs, shRedir{fd, op, to})
	return cur
}

// bodies skips the bodies of the heredocs of the line that has just ended.
func (l *shLexer) bodies() {
	for _, end := range l.heredocs {
		for l.i < len(l.src) {
			n := strings.IndexByte(l.src[l.i:], '\n')
			if n < 0 {
				n = len(l.src) - l.i
			}
			line := l.src[l.i : l.i+n]
			l.i = min(l.i+n+1, len(l.src))
			l.line++
			if strings.TrimLeft(line, "\t") == end {
				break
			}
		}
	}
	l.heredocs = nil
}

// done keeps c, and reads the commands of a script that it has a nested bash or sh run.
func (l *shLexer) done(c shCmd) {
	*l.cmds = append(*l.cmds, c)
	l.flow.cmd(len(*l.cmds) - 1)
	for k := 0; k+2 < len(c.words); k++ {
		w, flags, s := c.words[k].text, c.words[k+1].text, c.words[k+2]
		if (w == "bash" || w == "sh") && strings.HasPrefix(flags, "-") && strings.Contains(flags, "c") &&
			len(s.text) >= 2 && s.text[0] == '\'' && s.text[len(s.text)-1] == '\'' {
			n := len(*l.cmds)
			shCommands(s.text[1:len(s.text)-1], s.line, c.fn, l.cmds, map[string][2]int{})
			for i := n; i < len(*l.cmds); i++ {
				(*l.cmds)[i].nested = true
			}
		}
	}
}

// unquoted is a word without its quotes.
func unquoted(s string) string { return strings.NewReplacer(`"`, "", `'`, "").Replace(s) }

// command is c's name and arguments, past the assignments before it and exec.
func command(c shCmd) (string, []shWord) {
	w := c.words
	for len(w) > 0 && shAssignment.MatchString(w[0].text) {
		w = w[1:]
	}
	if len(w) > 0 && w[0].text == "exec" {
		w = w[1:]
	}
	if len(w) == 0 {
		return "", nil
	}
	return w[0].text, w[1:]
}

// shReadOnly says whether the program name, run with args, changes nothing but what it prints and the shell's
// own state, for both checks: bash's own words and the commands carry.sh reads with. sed, sort and tar are it
// only in a form that's known to write no file (sedFiles, sortFiles, tarForm), find without its actions, and
// dpkg-deb in the forms that read. trap is the script's to judge (readOnly). A command that a check doesn't
// read, that isn't one of these and isn't a function of the script, fails TestCarryWrites and counts as a change
// in TestCarryErrexit, so each new one is read before it's trusted.
func shReadOnly(name string, args []shWord) bool {
	has := func(match func(string) bool) bool {
		return slices.ContainsFunc(args, func(a shWord) bool { return match(unquoted(a.text)) })
	}
	is := func(opts ...string) func(string) bool {
		return func(a string) bool { return slices.Contains(opts, a) }
	}
	switch name {
	case ":", "true", "false", "[[", "[", "test", "local", "return", "break", "continue", "exit", "shift", "set",
		"export", "declare", "readonly", "unset", "read", "cd", "umask", "wait", "echo", "printf", "for",
		"case", "esac", "done", "fi", "sync",
		"cat", "grep", "head", "tail", "wc", "tr", "paste", "comm", "cmp", "md5sum", "sha256sum", "stat", "readlink",
		"dirname", "df", "id", "sleep", "getfattr", "jq", "dpkg-query", "pwd":
		return true
	case "apt-cache":
		return has(is("madison", "policy", "show")) && !has(is("gencaches"))
	case "sed":
		files, known := sedFiles(args)
		return known && len(files) == 0
	case "sort":
		files, known := sortFiles(args)
		return known && len(files) == 0
	case "tar":
		unpacks, _, file, known := tarForm(args)
		return known && !unpacks && file == nil
	case "find":
		return shSeen(args) && !has(is("-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls"))
	case "dpkg-deb":
		return len(args) > 0 && is("--fsys-tarfile", "--info", "-I", "--field", "-f", "--contents", "-c")(args[0].text)
	}
	return strings.HasPrefix(name, "((")
}

// readOnly is shReadOnly in the script, where a trap is it when it runs one of the script's functions, whose own
// commands are checked, or takes one back. The commands of another trap's string aren't read.
func (s *carryScript) readOnly(name string, args []shWord) bool {
	if name != "trap" {
		return shReadOnly(name, args)
	}
	if len(args) == 0 || args[0].text == "-" {
		return true
	}
	_, ok := s.spans[args[0].text]
	return ok
}

// writes says whether a redirect writes to a file other than /dev/null: a > or >> of any kind, <>, and a >&
// whose word isn't a descriptor's number or -.
func (r shRedir) writes() bool {
	to := unquoted(r.to.text)
	switch {
	case to == "/dev/null":
		return false
	case r.op == ">&":
		return strings.Trim(to, "0123456789-") != ""
	}
	return r.op == "<>" || !strings.HasPrefix(r.op, "<")
}

// shWrapped is the program that a command name runs, with its arguments, past its own options, for env,
// timeout, nice, nohup, command, builtin, flock, xargs, runuser and unshare: nil when it runs none, as command
// -v, flock on a descriptor and xargs with no program, which echoes. What xargs adds to its program's arguments
// is there as shUnseen. readable is false when it runs a string through a shell (flock's or runuser's -c), which
// neither check reads.
func shWrapped(name string, args []shWord) (inner []shWord, readable bool) {
	inner, readable = shInner(name, args)
	if name == "xargs" && len(inner) > 0 {
		inner = append(slices.Clip(inner), shWord{text: shUnseen, line: inner[0].line})
	}
	return inner, readable
}

// shInner is shWrapped, with no more arguments than the script has.
func shInner(name string, args []shWord) (inner []shWord, readable bool) {
	takes := map[string][]string{
		"env":     {"-u", "-C", "--unset", "--chdir"},
		"timeout": {"-k", "-s", "--kill-after", "--signal"},
		"nice":    {"-n", "--adjustment"},
		"flock":   {"-w", "-E", "--timeout", "--conflict-exit-code"},
		"xargs":   {"-d", "-n", "-I", "-L", "-P", "-s", "-E", "-a", "--delimiter", "--max-args", "--max-lines", "--max-procs", "--arg-file"},
		"runuser": {"-u", "-g", "-G", "-s", "--user", "--group", "--supp-group", "--shell"},
		"unshare": {"--propagation", "--setgroups", "-S", "-G", "--setuid", "--setgid", "-R", "-w", "--root", "--wd"},
	}[name]
	// timeout's first word that isn't an option is its time, and flock's the lock.
	first := name == "timeout" || name == "flock"
	for i := 0; i < len(args); i++ {
		switch a := unquoted(args[i].text); {
		case a == "--":
			return args[i+1:], true
		case slices.Contains(takes, a):
			i++
		case name == "command" && (a == "-v" || a == "-V"):
			return nil, true
		case (name == "flock" || name == "runuser") && (a == "-c" || a == "--command"):
			return nil, false
		case strings.HasPrefix(a, "-"), name == "env" && strings.Contains(a, "="):
		case first:
			first = false
		default:
			return args[i:], true
		}
	}
	return nil, true
}

// shAll says whether p, unquoted, is "$@" or "$*", every argument of the function.
func shAll(p string) bool { return p == "$@" || p == "$*" }

// program is the path to resolve for a program that the word name names in the function fn: name unquoted, but
// "$@" and "$*", whose program is the function's first argument, $1, unless the function shifts its arguments,
// when it's not known.
func (s *carryScript) program(fn, name string) string {
	p := unquoted(name)
	if !shAll(p) {
		return p
	}
	if slices.ContainsFunc(s.cmds, func(c shCmd) bool { n, _ := command(c); return c.fn == fn && n == "shift" }) {
		return p
	}
	return "$1"
}

// shWrappers are the commands that shWrapped reads through.
func shWrappers() []string {
	return []string{"env", "timeout", "nice", "nohup", "command", "builtin", "flock", "xargs", "runuser", "unshare"}
}

// shFindRuns is each program that a find command runs, by -exec, -execdir, -ok or -okdir, up to its ; or +.
func shFindRuns(args []shWord) [][]shWord {
	var out [][]shWord
	for i := 0; i < len(args); i++ {
		if !slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, args[i].text) {
			continue
		}
		j := i + 1
		for j < len(args) && !slices.Contains([]string{`\;`, `';'`, `";"`, ";", "+"}, args[j].text) {
			j++
		}
		out = append(out, args[i+1:j])
		i = j
	}
	return out
}

// carryScript is a script as the check reads it.
type carryScript struct {
	cmds    []shCmd
	spans   map[string][2]int
	vars    map[string]map[string][]string // each function's variables, "" for the script's own, with each value as written
	callers map[string][]shCmd             // each function's calls
	sets    map[string]int                 // for each name, the words anywhere that may set a variable of it (shSets): p=, p+=, p[0]= and p itself, as read, local and printf -v have it
}

func readCarry(src string) *carryScript {
	s := &carryScript{spans: map[string][2]int{}, vars: map[string]map[string][]string{}, callers: map[string][]shCmd{}, sets: map[string]int{}}
	shCommands(src, 1, "", &s.cmds, s.spans)
	for _, c := range s.cmds {
		s.assigned(c)
		for _, w := range c.words {
			if m := shSets.FindStringSubmatch(unquoted(w.text)); m != nil {
				s.sets[m[1]]++
			}
		}
		if name, _ := command(c); name != "" {
			s.callers[name] = append(s.callers[name], c)
		}
	}
	return s
}

// assigned notes the variables that c sets: by assignments before a command or local's, and a for loop's
// words.
func (s *carryScript) assigned(c shCmd) {
	set := func(name, value string) {
		if s.vars[c.fn] == nil {
			s.vars[c.fn] = map[string][]string{}
		}
		s.vars[c.fn][name] = append(s.vars[c.fn][name], value)
	}
	assign := func(w shWord) {
		name, value, _ := strings.Cut(w.text, "=")
		// An append keeps the root of what's there.
		if shAssignment.MatchString(w.text) && !strings.HasSuffix(name, "+") {
			set(name, value)
		}
	}
	i := 0
	for ; i < len(c.words) && shAssignment.MatchString(c.words[i].text); i++ {
		assign(c.words[i])
	}
	if i < len(c.words) && slices.Contains([]string{"local", "export", "declare", "readonly"}, c.words[i].text) {
		for _, w := range c.words[i+1:] {
			assign(w)
		}
	}
	if len(c.words) > 2 && c.words[0].text == "for" && c.words[2].text == "in" {
		for _, w := range c.words[3:] {
			set(c.words[1].text, w.text)
		}
	}
}

// resolve is what path p, in the function fn, can be, each followed to a literal root: a variable that the
// function sets is each of its values, and a parameter is each caller's argument, up to four steps. One that
// doesn't resolve stays as it is, a place.
func (s *carryScript) resolve(fn, p string, depth int) []string {
	if out := s.resolveFrom(fn, p, depth, map[[2]string]bool{}); len(out) > 0 {
		return out
	}
	return []string{p}
}

// resolveFrom is resolve, with seen the paths followed on the way here: a path that comes back to one of them,
// as a function that calls itself with its own parameter does, gives nothing more.
func (s *carryScript) resolveFrom(fn, p string, depth int, seen map[[2]string]bool) []string {
	m := shLeading.FindStringSubmatch(p)
	// A root such as W is what the script sets it to, but in a function that sets its own.
	own := m != nil && fn != "" && len(s.vars[fn][m[1]+m[2]]) > 0
	if carryClassOf(p) != carryPlace && !own || depth == 4 || m == nil {
		return []string{p}
	}
	if seen[[2]string{fn, p}] {
		return nil
	}
	seen[[2]string{fn, p}] = true
	defer delete(seen, [2]string{fn, p})
	name, rest := m[1]+m[2], m[3]
	var out []string
	followed := false
	if name[0] >= '0' && name[0] <= '9' {
		n := int(name[0] - '0')
		for _, c := range s.callers[fn] {
			// The caller's argument in that place, or, past a "$@" of its own, its own parameter there.
			_, args := command(c)
			for i := 0; i < n && i < len(args); i++ {
				a := unquoted(args[i].text)
				if shAll(a) {
					a = "$" + strconv.Itoa(n-i)
				} else if i < n-1 {
					continue
				}
				followed = true
				out = append(out, s.resolveFrom(c.fn, a+rest, depth+1, seen)...)
				break
			}
		}
	} else {
		for _, v := range s.vars[fn][name] {
			followed = true
			out = append(out, s.resolveFrom(fn, unquoted(v)+rest, depth+1, seen)...)
		}
	}
	// Nothing sets it: it stays, a place. Every way it's set came back: nothing.
	if !followed {
		return []string{p}
	}
	return out
}

// carryClass is what a path is to the carry.
type carryClass int

const (
	carryPlace   carryClass = iota // a place of the VM's
	carryScratch                   // the carry's lists, in W, which every run empties first
	carryStaging                   // what goes in place, or aside, before it's there
	carryOwn                       // the carry's own files: its marks, lists and logs
)

// carryUnder says whether p is one of roots or below one.
func carryUnder(p string, roots ...string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return p == r || strings.HasPrefix(p, r+"/") })
}

// carryClassOf is p's class. A name ending .new, .next or .tmp is staging only in the carry's own folders, S and
// M: in a place it's a name the user may have, and a file left beside one. A name ending .devvm-carry is the
// carry's own name, staging wherever it is, and beside a place only where beside allows it.
func carryClassOf(p string) carryClass {
	switch {
	case carryUnder(p, "$W"):
		return carryScratch
	case carryUnder(p, "$A", "$G", "$S/links.new", "$S/since/$n.tmp", "$S/state"), strings.HasPrefix(p, "$S/etc.new"),
		strings.HasPrefix(p, "$S/undone."), carryOwnStaged(p), carryBeside.MatchString(p):
		return carryStaging
	case carryUnder(p, "$S", "$M"):
		return carryOwn
	}
	return carryPlace
}

// carryOwnStaged says whether p is a name ending .new, .next or .tmp in the carry's own folders.
func carryOwnStaged(p string) bool {
	return carryStaged.MatchString(p) && carryUnder(p, "$S", "$M")
}

// carryFresh says whether a copy can go to p: the carry's lists, or a staging name that the run makes fresh.
// Not G, A, S/state or S/since/N.tmp: what's there is renamed whole into its place later, so half a copy there
// is half a file in place.
func carryFresh(p string) bool {
	return carryUnder(p, "$W", "$S/links.new") || carryOwnStaged(p) || carryBeside.MatchString(p) ||
		strings.HasPrefix(p, "$S/etc.new") || strings.HasPrefix(p, "$S/undone.")
}

// carryBesidePlace says whether p is a .devvm-carry name beside a place, a file in the user's folders until it's
// renamed.
func carryBesidePlace(p string) bool {
	stem, ok := strings.CutSuffix(p, ".devvm-carry")
	return ok && carryClassOf(stem) == carryPlace
}

// carryMount is the file system that p is on: carried, the root overlay, or "" when its root doesn't say.
func carryMount(p string) string {
	switch {
	case carryUnder(p, "$C", "$A"):
		return "carried"
	case carryUnder(p, "$R", "$W", "$S", "$M", "$G"):
		return "root"
	}
	return ""
}

// carryAllowed is an entry of one of the check's tables: a command, or a write's destination, by its function
// and its text, and why it's allowed. An ownWrites entry's why is the mark after it, and a beside entry has no
// text, as it allows its function.
type carryAllowed struct {
	fn, text, why string
}

// carryTable is one of the check's tables, and which of its entries allowed a command.
type carryTable struct {
	name    string
	entries []carryAllowed
	used    map[int]bool
}

func (t *carryTable) allows(fn, text string) bool {
	for i, e := range t.entries {
		if e.fn == fn && e.text == text {
			t.used[i] = true
			return true
		}
	}
	return false
}

// carryTables are the commands that the rules allow by name, each with why.
type carryTables struct {
	inPlain, placeLinks, inPlaceMeta, ownWrites, locks, beside, programs []carryAllowed
}

func carryWritesAllowed() carryTables {
	return carryTables{
		// W1's: plain copies of text that the run makes again, never in place.
		inPlain: []carryAllowed{
			{"sources", `cp "$d/${f##*/}" "$W/parts/"`, "a source of the stack's, for apt to read with the user's one by one"},
			{"sources", `cp "$f" "$W/parts/"`, "a source of the user's, for apt to read beside the stack's"},
			{"reopen", `cp "$S/named.$f" "$S/undone.$f"`, "the report's lines of a step, which the later run reads"},
		},
		placeLinks: []carryAllowed{
			{"nix_installs", `ln -s "$p" "$line"`, "a root of Nix's for a store path, by a new name checked free just before, which nothing reads half made: one call makes a link whole"},
		},
		inPlaceMeta: []carryAllowed{
			{"like", `chown --reference="$1" "$2"`, "put and give_links give a folder in place the user's owner: one attribute that a stop before or after leaves whole, which the step's mark has done again"},
			{"like", `setfattr -x "$a" "$2"`, "the same, for an attribute that the user's folder hasn't"},
			{"like", `chmod --reference="$1" "$2"`, "the same, for the user's mode"},
			{"like", `setfattr -n "${a%%=*}" -v "${a#*=}" "$2"`, "the same, for an attribute of the user's"},
			{"triggers", `chattr "$f" "$n"`, "the flag that chattr had set on the user's file, one attribute that a stop before or after leaves whole, which did.triggers has the step set again"},
		},
		// The carry's own files written in place by a step whose mark comes after them, so a stop has the step do
		// it again; each why is that mark.
		ownWrites: []carryAllowed{
			{"settle_mixed", `"$S/mixed/${f##*/}"`, "planned"},
			{"wishes", `"$S/packages"`, "planned"},
			{"wishes", `(S "/packages")`, "planned"},
			{"wishes", `(S "/keys")`, "planned"},
			{"plan", `"$S/numbers"`, "planned"},
			{"plan", `"$S/decided"`, "planned"},
			{"decide", `(S "/named.plan")`, "planned"},
			{"decide", `(S "/flags")`, "planned"},
			{"accounts", `named`, "did.accounts"},
			{"late", `"$S/late.one"`, "late.ready"},
			{"lay_late", `"$S/late.place"`, "late.tops"},
			{"installs", `"$S/was"`, "scripts"},
			{"resolve", `"$S/out"`, "resolved"},
			{"finish", `"$M/report"`, "carry.done"},
			{"finish", `"$S/result"`, "carry.done"},
		},
		locks: []carryAllowed{
			{"main", `"$R/run/devvm-carry.lock"`, "the lock between runs, a file that only flock reads, never its content"},
		},
		// The functions that stage beside their target, by function: whole_file stages in W instead, so that a stop
		// leaves nothing in the user's folders.
		beside: []carryAllowed{
			{"write", "", "new contents in a copy of the target's own owner and mode, which whole_file doesn't keep; write deletes its staging name first on every call"},
			{"skeleton", "", "a home's new file, made as the user, inside their home, where W isn't theirs to write"},
		},
		// The programs that a variable names which the check can't follow to a name, each with what it is.
		programs: []carryAllowed{
			{"nixed", `"$nixbin/$c"`, "the new system's own nix-env or nix, which write the store and the profile as Nix does, outside the rules as the package tools are (carrySystemTools)"},
		},
	}
}

// carryFault is a command that breaks a rule.
type carryFault struct {
	line           int
	fn, rule, text string
}

func (f carryFault) String() string {
	return fmt.Sprintf("carry.sh:%d: %s: %s: %s: %s", f.line, f.fn, f.rule, f.text, carryTodo(f.rule))
}

// carryTodo is what to do about a fault of rule.
func carryTodo(rule string) string {
	switch rule {
	case "W1":
		return "copy with cp -a, which keeps all that a file has, or list it in inPlain with why"
	case "W2/cp":
		return "copy with whole_file, or into $W and mv -T it in place"
	case "W2/write":
		return "write into $W or a staging name and mv -T it in place, or list the carry's own file in ownWrites with the mark after it"
	case "W2/append":
		return "append to a file of $W, a staging name or the carry's own"
	case "W2/log":
		return "send a command's errors to $W, a staging name or the carry's own files"
	case "W2/tar":
		return "unpack into $W or a staging folder, and mv -T it in place"
	case "W2/ln":
		return "make the link in $W or a staging folder and mv -T it in place, or list it in placeLinks with why"
	case "W2/mv":
		return "rename with mv -T or mv -n -T a name of $W, a staging name or the carry's own, on one file system"
	case "W2/meta":
		return "change a copy in $W or a staging name before it's in place, or list it in inPlaceMeta with why"
	case "W2/beside":
		return "stage in $W, as whole_file does, or list the function in beside with why"
	case "W2/unknown":
		return "read what the command writes in TestCarryWrites, or add it to shReadOnly when it writes nothing"
	case "E1":
		return "check its status (|| die …), or have its function run where errexit holds and answer in a variable"
	}
	return "take the entry out: it allows no command"
}

// carryCheck is a run of the rules over a script.
type carryCheck struct {
	*carryScript
	inPlain, placeLinks, inPlaceMeta, ownWrites, locks, beside, programs *carryTable
	faults                                                               []carryFault
}

// checkCarryWrites is every fault of src's commands, and each entry of the tables that allows none.
func checkCarryWrites(src string, tables carryTables) []carryFault {
	table := func(name string, entries []carryAllowed) *carryTable {
		return &carryTable{name: name, entries: entries, used: map[int]bool{}}
	}
	k := &carryCheck{
		carryScript: readCarry(src),
		inPlain:     table("inPlain", tables.inPlain), placeLinks: table("placeLinks", tables.placeLinks),
		inPlaceMeta: table("inPlaceMeta", tables.inPlaceMeta), ownWrites: table("ownWrites", tables.ownWrites),
		locks: table("locks", tables.locks), beside: table("beside", tables.beside), programs: table("programs", tables.programs),
	}
	for _, c := range k.cmds {
		k.command(c)
	}
	for _, t := range []*carryTable{k.inPlain, k.placeLinks, k.inPlaceMeta, k.ownWrites, k.locks, k.beside, k.programs} {
		for i, e := range t.entries {
			if !t.used[i] {
				k.faults = append(k.faults, carryFault{0, e.fn, "table", strings.TrimSpace(t.name + " lists " + e.text)})
			}
		}
	}
	return k.faults
}

func (k *carryCheck) fault(line int, fn, rule, text string) {
	k.faults = append(k.faults, carryFault{line, fn, rule, text})
}

// command checks c's writes.
func (k *carryCheck) command(c shCmd) {
	name, args := command(c)
	words := []string{name}
	for _, a := range args {
		words = append(words, a.text)
	}
	text := strings.Join(words, " ")
	if !c.pattern {
		k.run(c, name, args, text, 0)
	}
	empty := name == ":" && len(args) == 0 || name == "printf" && len(args) == 1 && (args[0].text == `""` || args[0].text == "''")
	for _, r := range c.redirs {
		to := unquoted(r.to.text)
		if !r.writes() {
			continue
		}
		out, kind := r.fd == "" || r.fd == "1", "log"
		switch {
		case r.op == "&>" || r.op == "<>" || out && (r.op == ">" || r.op == ">|" || r.op == ">&"):
			kind = "write"
		case r.op == "&>>" || out && r.op == ">>":
			kind = "append"
		}
		k.lands(c.fn, r.to.line, kind, r.to.text, to, empty, text+" "+r.fd+r.op+" "+r.to.text)
	}
}

// carrySystemTools are the programs that write the new system as packages do, which W1 and W2 don't hold: the
// carry runs each where its plan says, and its stop cases check a run that stops there. mount, which binds a
// file over another for a copy's reads, and the removals and new folders, which no stop leaves half done, are
// outside the rules too.
func carrySystemTools() []string {
	return []string{
		"dpkg", "apt-get", "apt-mark", "systemctl", "update-alternatives", "ldconfig", "update-ca-certificates",
		"mount", "rm", "rmdir", "mkdir",
	}
}

// run checks what the program name writes, run with args in c: a program that a variable names as each of its
// values, one that a wrapper or find runs as itself, and one that the check doesn't read, isn't read-only
// (shReadOnly), isn't outside the rules (carrySystemTools) and isn't a function of the script, as a fault.
func (k *carryCheck) run(c shCmd, raw string, args []shWord, text string, depth int) {
	name := unquoted(raw)
	if _, ok := k.spans[name]; ok || name == "" || strings.HasPrefix(name, "((") {
		return // a function's own commands are checked where they are, and an arithmetic test writes nothing
	}
	if strings.Contains(name, "$") {
		if k.programs.allows(c.fn, raw) {
			return
		}
		if shAll(name) {
			args = append(slices.Clip(args), shWord{text: shUnseen, line: c.line})
		}
		for _, v := range k.resolve(c.fn, k.program(c.fn, name), 0) {
			if strings.Contains(v, "$") || depth == 4 {
				k.fault(c.line, c.fn, "W2/unknown", text+", a program that "+raw+" names")
				return
			}
			k.run(c, v, args, text, depth+1)
		}
		return
	}
	switch name {
	case "cp", "install":
		k.cp(c, args, text)
	case "mv":
		k.mv(c, args, text)
	case "ln":
		k.inScratch(c, name, args, text, "W2/ln", k.placeLinks)
	case "chmod", "chown", "chgrp", "setfattr", "chattr":
		k.inScratch(c, name, args, text, "W2/meta", k.inPlaceMeta)
	case "tar":
		k.tar(c, args, text)
	case "awk":
		k.awk(c, args, text)
	case "tee", "truncate", "touch", "dd", "sort", "sed":
		k.writes(c, name, args, text)
	case "bash", "sh":
		// A script string that the lexer reads as the function's own commands (shLexer.done).
		if len(args) < 2 || !strings.HasPrefix(args[0].text, "-") || !strings.Contains(args[0].text, "c") || !strings.HasPrefix(args[1].text, "'") {
			k.fault(c.line, c.fn, "W2/unknown", text+", a script that the check can't read")
		}
	case "find":
		args = k.given(c.fn, args)
		for _, inner := range shFindRuns(args) {
			if len(inner) > 0 {
				k.run(c, inner[0].text, inner[1:], text, depth+1)
			}
		}
		if !shReadOnly(name, slices.DeleteFunc(slices.Clone(args), func(a shWord) bool {
			return slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir", "-delete"}, a.text)
		})) {
			k.fault(c.line, c.fn, "W2/unknown", text+", a find that writes a file, or whose words the check can't read")
		}
	default:
		switch {
		case slices.Contains(shWrappers(), name):
			if inner, ok := shWrapped(name, args); !ok {
				k.fault(c.line, c.fn, "W2/unknown", text+", a string that a shell runs")
			} else if len(inner) > 0 {
				k.run(c, inner[0].text, inner[1:], text, depth+1)
			}
		case slices.Contains(carrySystemTools(), name), k.readOnly(name, args):
		default:
			k.fault(c.line, c.fn, "W2/unknown", text)
		}
	}
}

// writes checks a command that writes the files it names: tee's and truncate's operands, touch's but a time's or
// a reference's, dd's of=, sort's -o and sed -i's files. A sed or sort in a form that isn't known is a fault, and
// so is a command whose files aren't all there to read, as xargs gives them.
func (k *carryCheck) writes(c shCmd, name string, args []shWord, text string) {
	kind, empty := "write", name == "touch"
	var files []shWord
	var known bool
	switch name {
	case "sed":
		files, known = sedFiles(args)
	case "sort":
		files, known = sortFiles(args)
	default:
		known = shSeen(args)
		for i := 0; i < len(args); i++ {
			a := unquoted(args[i].text)
			switch {
			case name == "tee" && (a == "-a" || a == "--append"):
				kind = "append"
			case name == "dd" && strings.HasPrefix(a, "of="):
				files = append(files, shWord{text: strings.TrimPrefix(args[i].text, "of="), line: args[i].line})
			case slices.Contains(map[string][]string{"truncate": {"-s", "-r"}, "touch": {"-r", "-d", "-t"}}[name], a):
				i++
			case strings.HasPrefix(a, "-"), name == "dd":
			default:
				files = append(files, args[i])
			}
		}
	}
	if !known {
		k.fault(c.line, c.fn, "W2/unknown", text+", a form of "+name+" that the check can't read")
		return
	}
	for _, f := range files {
		k.lands(c.fn, f.line, kind, f.text, unquoted(f.text), empty, text)
	}
}

// operands are a command's arguments past its options.
func operands(args []shWord) (flags []string, ops []string) {
	for _, a := range args {
		if len(ops) == 0 && strings.HasPrefix(a.text, "-") {
			flags = append(flags, a.text)
			continue
		}
		ops = append(ops, unquoted(a.text))
	}
	return flags, ops
}

func (k *carryCheck) cp(c shCmd, args []shWord, text string) {
	flags, ops := operands(args)
	if !slices.Equal(flags, []string{"-a"}) && !k.inPlain.allows(c.fn, text) {
		k.fault(c.line, c.fn, "W1", text)
	}
	dest := ""
	for i, a := range args {
		switch t := unquoted(a.text); {
		case t == "-t" && i+1 < len(args):
			dest = unquoted(args[i+1].text)
		case strings.HasPrefix(t, "--target-directory="):
			dest = strings.TrimPrefix(t, "--target-directory=")
		}
	}
	if dest == "" && len(ops) >= 2 {
		dest = ops[len(ops)-1]
	}
	if dest == "" {
		k.fault(c.line, c.fn, "W2/cp", text)
		return
	}
	alts := k.resolve(c.fn, dest, 0)
	if k.besides(c.fn, c.line, alts, text) {
		return
	}
	for _, p := range alts {
		if !carryFresh(p) {
			k.fault(c.line, c.fn, "W2/cp", text+", to "+p)
			return
		}
	}
}

// besides faults a .devvm-carry name beside a place among ps, unless beside lists fn, and says whether it did.
func (k *carryCheck) besides(fn string, line int, ps []string, text string) bool {
	for _, p := range ps {
		if carryBesidePlace(p) && !k.beside.allows(fn, "") {
			k.fault(line, fn, "W2/beside", text+", beside "+strings.TrimSuffix(p, ".devvm-carry"))
			return true
		}
	}
	return false
}

func (k *carryCheck) mv(c shCmd, args []shWord, text string) {
	flags, ops := operands(args)
	if f := strings.Join(flags, " "); f != "-T" && f != "-n -T" || len(ops) != 2 {
		k.fault(c.line, c.fn, "W2/mv", text)
		return
	}
	from, to := k.resolve(c.fn, ops[0], 0), k.resolve(c.fn, ops[1], 0)
	if k.besides(c.fn, c.line, slices.Concat(from, to), text) {
		return
	}
	is := func(ps []string, classes ...carryClass) bool {
		return !slices.ContainsFunc(ps, func(p string) bool { return !slices.Contains(classes, carryClassOf(p)) })
	}
	ownName, aside := is(from, carryScratch, carryStaging, carryOwn), is(from, carryPlace) && is(to, carryStaging)
	if !ownName && !aside {
		k.fault(c.line, c.fn, "W2/mv", text+", from "+strings.Join(from, " or "))
		return
	}
	for _, a := range from {
		for _, b := range to {
			if x, y := carryMount(a), carryMount(b); x != "" && y != "" && x != y {
				k.fault(c.line, c.fn, "W2/mv", text+", from "+x+" to "+y)
				return
			}
		}
	}
}

// inScratch checks that each path that name makes a link at, or changes the owner, mode or attributes of
// (shChanged), is the carry's lists or staging, unless allowed lists the command.
func (k *carryCheck) inScratch(c shCmd, name string, args []shWord, text, rule string, allowed *carryTable) {
	paths, known := shChanged(name, args)
	if !known {
		k.fault(c.line, c.fn, "W2/unknown", text+", a form of "+name+" that the check can't read")
		return
	}
	var alts []string
	for _, p := range paths {
		alts = append(alts, k.resolve(c.fn, unquoted(p.text), 0)...)
	}
	if k.besides(c.fn, c.line, alts, text) {
		return
	}
	for _, p := range alts {
		if cls := carryClassOf(p); cls != carryScratch && cls != carryStaging {
			if !allowed.allows(c.fn, text) {
				k.fault(c.line, c.fn, rule, text+", on "+p)
			}
			return
		}
	}
}

// tar checks where an unpack goes, and where an archive that tar makes into a file (-f, --file) goes, as a write.
func (k *carryCheck) tar(c shCmd, args []shWord, text string) {
	unpacks, dir, file, known := tarForm(args)
	switch {
	case !known:
		k.fault(c.line, c.fn, "W2/unknown", text+", a form of tar that the check can't read")
		return
	case !unpacks:
		if file != nil {
			k.lands(c.fn, file.line, "write", file.text, unquoted(file.text), false, text)
		}
		return
	case dir == nil:
		k.fault(c.line, c.fn, "W2/tar", text+", in whatever folder the shell is in")
		return
	}
	alts := k.resolve(c.fn, unquoted(dir.text), 0)
	if k.besides(c.fn, c.line, alts, text) {
		return
	}
	for _, p := range alts {
		if cls := carryClassOf(p); cls != carryScratch && cls != carryStaging {
			k.fault(c.line, c.fn, "W2/tar", text+", into "+p)
			return
		}
	}
}

// lands checks a write of kind (write, append or log) to target, as raw has it: content goes to scratch or
// staging, or is an empty mark of the carry's own, or is one of ownWrites; the others go to those or the
// carry's own, or are the lock.
func (k *carryCheck) lands(fn string, line int, kind, raw, target string, empty bool, text string) {
	alts := k.resolve(fn, target, 0)
	if k.besides(fn, line, alts, text) {
		return
	}
	fits := func(own bool) bool {
		return !slices.ContainsFunc(alts, func(p string) bool {
			cls := carryClassOf(p)
			return cls == carryPlace || cls == carryOwn && !own
		})
	}
	switch {
	case kind == "write" && (fits(empty) || fits(true) && k.ownWrites.allows(fn, raw)):
		return
	case kind != "write" && (fits(true) || k.locks.allows(fn, raw)):
		return
	}
	k.fault(line, fn, "W2/"+kind, text+", to "+strings.Join(alts, " or "))
}

// awkPrint is a print or printf of an awk program to a file: where it is, its arguments, its operator and its
// destination's expression.
type awkPrint struct {
	at             int
	printf         bool
	args, op, dest string
}

// awk checks what an awk program prints to files, its destinations read by the program's -v values and its own
// assignments. One that the check can't read, or that may run a command (awkRuns), is a fault.
func (k *carryCheck) awk(c shCmd, args []shWord, cmd string) {
	prog, vars := awkProgram(args)
	if prog == nil {
		k.fault(c.line, c.fn, "W2/unknown", cmd+", an awk whose program the check can't read")
		return
	}
	text, whole := k.awkText(c.fn, prog.text)
	if !whole || awkRuns(text) {
		k.fault(c.line, c.fn, "W2/unknown", cmd+", an awk program that may run a command, or that the check can't read whole")
		return
	}
	assigns := map[string][]string{}
	for _, m := range awkAssign.FindAllStringSubmatch(text, -1) {
		assigns[m[1]] = append(assigns[m[1]], m[2])
	}
	for _, p := range awkPrints(text) {
		kind := "write"
		if p.op == ">>" {
			kind = "append"
		}
		dest := strings.TrimSpace(p.dest)
		empty := p.printf && strings.TrimSpace(p.args) == `""`
		k.lands(c.fn, prog.line+strings.Count(text[:p.at], "\n"), kind, dest, awkValue(dest, vars, assigns, 0), empty, "awk … "+p.op+" "+dest)
	}
}

// awkProgram is the program of an awk command with args, and its -v values: nil when it's from a file, or an
// option before it isn't -F or -v.
func awkProgram(args []shWord) (*shWord, map[string]string) {
	vars := map[string]string{}
	for i := 0; i < len(args); i++ {
		switch a := args[i].text; {
		case a == "-F":
			i++
		case strings.HasPrefix(a, "-F"):
		case a == "-v" && i+1 < len(args):
			n, v, _ := strings.Cut(unquoted(args[i+1].text), "=")
			vars[n] = v
			i++
		case strings.HasPrefix(unquoted(a), "-"):
			return nil, vars
		default:
			return &args[i], vars
		}
	}
	return nil, vars
}

// awkText is an awk program's text, its quoted parts in order, and after them the value of each variable
// that it names, as one that holds awk's functions does, read the same way. whole is false when it has a part in
// neither, as in double quotes, or a variable that the script doesn't set, or whose name more than one word
// anywhere in it may set (sets).
func (s *carryScript) awkText(fn, raw string) (text string, whole bool) {
	return s.awkTextFrom(fn, raw, 0)
}

func (s *carryScript) awkTextFrom(fn, raw string, depth int) (text string, whole bool) {
	var b, more strings.Builder
	whole = true
	for i := 0; i < len(raw); {
		switch raw[i] {
		case '\'':
			j := strings.IndexByte(raw[i+1:], '\'')
			if j < 0 {
				j = len(raw) - i - 1
			}
			b.WriteString(raw[i+1 : i+1+j])
			i += j + 2
		case '$':
			j := i + 1
			for j < len(raw) && (raw[j] == '{' || raw[j] == '_' || raw[j] >= 'a' && raw[j] <= 'z' || raw[j] >= 'A' && raw[j] <= 'Z' || raw[j] >= '0' && raw[j] <= '9') {
				j++
			}
			name := strings.Trim(raw[i+1:j], "{}")
			found := false
			for _, scope := range []string{fn, ""} {
				if v := s.vars[scope][name]; len(v) > 0 {
					if len(v) == 1 && s.sets[name] == 1 && depth < 4 {
						var value string
						value, found = s.awkTextFrom(scope, v[0], depth+1)
						more.WriteString("\n" + value)
					}
					break
				}
			}
			whole = whole && found
			i = j
		default:
			whole = whole && raw[i] == '"'
			i++
		}
	}
	return b.String() + more.String(), whole
}

// awkPrints finds each print and printf of an awk program that goes to a file: a > or >> outside parentheses,
// strings and regular expressions, before the statement ends.
func awkPrints(text string) []awkPrint {
	var out []awkPrint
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
			if id := text[i:j]; id == "print" || id == "printf" {
				p, end := awkStatement(text, j)
				if p.op != "" {
					p.at, p.printf = i, id == "printf"
					out = append(out, p)
				}
				i, prev = end, ';'
				continue
			}
			i, prev = j, awkAfterWord(text[i:j])
		default:
			if c != ' ' && c != '\t' {
				prev = c
			}
			i++
		}
	}
	return out
}

// awkBeforeRegex are the characters after which a / starts a regular expression, not a division.
const awkBeforeRegex = "(,~!{};&|\n=?:"

// awkAfterWord is what stands for an awk program's word before a /: a ( after one that a regular expression can
// follow, or a name's letter.
func awkAfterWord(word string) byte {
	if slices.Contains([]string{"return", "print", "printf", "in", "case"}, word) {
		return '('
	}
	return 'a'
}

func awkName(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// awkStatement reads a print's statement from i, after the word: its arguments and, when it has one, its
// redirect, to the statement's end, which it returns. A newline ends it, but after a backslash, a comma, && or
// ||, and after ? or :, as gawk has it.
func awkStatement(text string, i int) (awkPrint, int) {
	var p awkPrint
	depth, start, dest := 0, i, -1
	prev := byte('(')
	for i < len(text) {
		c := text[i]
		switch {
		case c == '"':
			i, prev = awkString(text, i), '"'
			continue
		case c == '/' && strings.IndexByte(awkBeforeRegex, prev) >= 0:
			i, prev = awkRegex(text, i), '/'
			continue
		case c == '#':
			i = awkComment(text, i)
			continue
		case strings.HasPrefix(text[i:], "\\\n"):
			i += 2
			continue
		case strings.HasPrefix(text[i:], "||"):
			i, prev = i+2, '|'
			continue
		case c == '\n' && strings.IndexByte(",&|?:", prev) >= 0:
			i++
			continue
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			if depth == 0 {
				return p.ended(text, start, dest, i), i
			}
			depth--
		case depth == 0 && strings.IndexByte(";}\n|", c) >= 0:
			return p.ended(text, start, dest, i), i
		case depth == 0 && c == '>' && dest < 0:
			p.op, p.args = ">", text[start:i]
			if strings.HasPrefix(text[i:], ">>") {
				p.op = ">>"
			}
			i += len(p.op)
			dest = i
			continue
		}
		if c != ' ' && c != '\t' {
			prev = c
		}
		i++
	}
	return p.ended(text, start, dest, i), i
}

func (p awkPrint) ended(text string, start, dest, end int) awkPrint {
	if dest < 0 {
		p.args = text[start:end]
		return p
	}
	p.dest = text[dest:end]
	return p
}

// awkComment is the place of the newline that ends the comment at i.
func awkComment(text string, i int) int { return i + strings.IndexByte(text[i:]+"\n", '\n') }

func awkString(text string, i int) int {
	for i++; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return i
}

func awkRegex(text string, i int) int {
	for i++; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '[':
			i = regexBracket(text, i)
		case '/':
			return i + 1
		case '\n':
			return i
		}
	}
	return i
}

// awkValue is the text that an awk expression of strings and variables makes, a -v variable as the shell has
// it and one the program sets by its one assignment: "?" stands for what it can't tell.
func awkValue(expr string, vars map[string]string, assigns map[string][]string, depth int) string {
	e := strings.TrimSpace(expr)
	for len(e) > 1 && e[0] == '(' && e[len(e)-1] == ')' && !strings.Contains(e[1:len(e)-1], ")") {
		e = strings.TrimSpace(e[1 : len(e)-1])
	}
	var b strings.Builder
	for i := 0; i < len(e); {
		switch c := e[i]; {
		case c == '"':
			j := awkString(e, i)
			b.WriteString(e[i+1 : max(j-1, i+1)])
			i = j
		case awkName(c):
			j := i
			for j < len(e) && (awkName(e[j]) || e[j] >= '0' && e[j] <= '9') {
				j++
			}
			id := e[i:j]
			i = j
			v, known := vars[id]
			switch {
			case i < len(e) && e[i] == '[':
				i += strings.IndexByte(e[i:], ']') + 1
				b.WriteString("?")
			case known && len(assigns[id]) == 0:
				b.WriteString(v)
			case !known && len(assigns[id]) == 1 && depth < 4:
				b.WriteString(awkValue(assigns[id][0], vars, assigns, depth+1))
			default:
				b.WriteString("?")
			}
		case c == ' ' || c == '\t':
			i++
		default:
			b.WriteString("?")
			i++
		}
	}
	return b.String()
}

// TestCarryWrites holds carry.sh's writes to W1 and W2, so that no stop leaves half a file in a place of the
// VM's, or a file beside one. Its fixture breaks the script one command at a time, as the carry's mutation run
// did to its copies and as reviews found: each break fails with its rule named, and so does an entry of the
// tables that allows nothing.
func TestCarryWrites(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(FS, "guest/carry.sh")
	must(t, err)
	src := string(b)
	for _, f := range checkCarryWrites(src, carryWritesAllowed()) {
		t.Error(f)
	}
	for _, br := range carryBreaks() {
		t.Run(br.name, func(t *testing.T) {
			t.Parallel()
			faults := checkCarryWrites(breakCarry(t, src, br), carryWritesAllowed())
			i := slices.IndexFunc(faults, func(f carryFault) bool { return f.rule == br.rule })
			if i < 0 {
				t.Fatalf("%s made %s in %s fails no %s, but %v", br.old, br.new, br.fn, br.rule, faults)
			}
			t.Log(faults[i])
		})
	}
}

// carryBreak changes one command of a function of carry.sh, which must then fail rule.
type carryBreak struct {
	name, fn, old, new, rule string
}

// carryBreaks are the mutation run's copies, each at its site in the script now: for the nine whose copy and
// rename whole_file holds, in it; then the other ways to break each rule, and an entry of each table that allows
// nothing.
func carryBreaks() []carryBreak {
	const (
		wholeCp  = `cp -a "$1" "$W/whole"`
		plainCp  = `cp "$1" "$W/whole"`
		wholeMv  = `mv -T "$W/whole" "$2"`
		mvAsCp   = `cp -a "$W/whole" "$2"`
		besideCp = `cp -a "$L/$1" "$W/beside"`
	)
	return []carryBreak{
		{"c0155", "write", `cp -a "$1" "$tmp"`, `cp "$1" "$tmp"`, "W1"},
		{"c0156", "write", `mv -T "$tmp" "$1"`, `cp -a "$tmp" "$1"`, "W2/cp"},
		{"c0187", "beside", `cp -a "$L/$1" "$W/beside"`, `cp "$L/$1" "$W/beside"`, "W1"},
		{"c0205", "put", `cp -a "$l" "$W/mode"`, `cp "$l" "$W/mode"`, "W1"},
		{"c0206", "put", `mv -T "$W/mode" "$s"`, `cp -a "$W/mode" "$s"`, "W2/cp"},
		{"c0221", "mix", `cp -a "$s" "$W/mixed"`, `cp "$s" "$W/mixed"`, "W1"},
		{"c0222", "mix", `mv -T "$W/mixed" "$s"`, `cp -a "$W/mixed" "$s"`, "W2/cp"},
		{"c0279", "late", `mv -T "$W/ready" "$S/late.ready"`, `cp -a "$W/ready" "$S/late.ready"`, "W2/cp"},
		{"c0305 missing_from", "whole_file", wholeCp, plainCp, "W1"},
		{"c0306 missing_from", "whole_file", wholeMv, mvAsCp, "W2/cp"},
		{"c0320", "records", `cp -a "$f" "$W/info/$key.postrm"`, `cp "$f" "$W/info/$key.postrm"`, "W1"},
		{"c0323", "records", `mv -T "$W/info/$f" "$R/var/lib/dpkg/info/${f#./}"`, `cp -a "$W/info/$f" "$R/var/lib/dpkg/info/${f#./}"`, "W2/cp"},
		{"c0372 give_state", "whole_file", wholeCp, plainCp, "W1"},
		{"c0373 give_state", "whole_file", wholeMv, mvAsCp, "W2/cp"},
		{"c0402 give_links", "whole_file", wholeMv, mvAsCp, "W2/cp"},
		{"c0551 look_etc", "whole_file", wholeCp, plainCp, "W1"},
		{"c0590 joined_etc", "whole_file", wholeCp, plainCp, "W1"},
		{"c0592 joined_etc", "whole_file", wholeCp, plainCp, "W1"},
		{"c0593 joined_etc", "whole_file", wholeMv, mvAsCp, "W2/cp"},
		{"content into a place", "mix", `cat "$W/mix" > "$W/mixed"`, `cat "$W/mix" > "$n"`, "W2/write"},
		{"copy into a place", "beside", `cp -a "$L/$1" "$W/beside"`, `cp -a "$L/$1" "$R/etc/x"`, "W2/cp"},
		{"plain mv", "lay", `mv -T "$1" "$name"`, `mv "$1" "$name"`, "W2/mv"},
		{"mv across mounts", "lay", `mv -T "$1" "$name"`, `mv -T "$1" "$R/x"`, "W2/mv"},
		{"mv of a place", "give_state", `mv -T "$old" "$d"`, `mv -T "$d" "$d.x"`, "W2/mv"},
		{"an empty place", "accounts", `: > "$S/named.accounts"`, `: > "$R/etc/shadow"`, "W2/write"},
		{"an append to a place", "note", `printf '%s\n' "$2" >> "$S/named.$1"`, `printf x >> "$R/etc/hosts"`, "W2/append"},
		{"errors into a place", "readable", `2> "$W/said"`, `2> "$R/var/log/said"`, "W2/log"},
		{"awk into a place", "decide", `> (S "/flags")`, `> (R "/etc/flags")`, "W2/write"},
		{"tar into a place", "copy", `--numeric-owner --warning=no-timestamp -C "$4"`, `--numeric-owner --warning=no-timestamp -C "$R"`, "W2/tar"},
		{"a link in a place", "nix_installs", `ln -s "$p" "$line"`, `ln -s X "$R/etc/y"`, "W2/ln"},
		{"a mode in a place", "write", `chmod 644 "$tmp"`, `chmod 600 "$R/etc/x"`, "W2/meta"},
		// Each other way to write into a place of the VM's, and forms that the check refuses to guess at.
		{"sed --in-place with a suffix", "beside", besideCp, `sed --in-place=.bak 's/a/b/' "$R/etc/x"`, "W2/write"},
		{"a sed w command joined", "beside", besideCp, `sed -n "w$R/etc/x" "$W/y"`, "W2/unknown"},
		{"s's w flag after another", "beside", besideCp, `sed "s/a/b/gw $R/etc/x" "$W/y"`, "W2/unknown"},
		{"s's w flag, another delimiter", "beside", besideCp, `sed 's|a|b|w x' "$W/y"`, "W2/unknown"},
		{"sort -uo", "beside", besideCp, `sort -uo "$R/etc/x" "$W/y"`, "W2/write"},
		{"sort -o joined", "beside", besideCp, `sort -o"$R/etc/x" "$W/y"`, "W2/write"},
		{"tar --extract", "beside", besideCp, `tar --extract -C "$R" -f "$W/a"`, "W2/tar"},
		{"tar without a dash", "beside", besideCp, `tar xf "$W/a" -C "$R"`, "W2/unknown"},
		{"tar --file", "beside", besideCp, `tar -c --file "$R/etc/x" .`, "W2/write"},
		{"awk's system", "beside", besideCp, `awk 'BEGIN { system("cp x /etc/y") }'`, "W2/unknown"},
		{"awk's pipe", "beside", besideCp, `awk '{ print | "cat > /etc/y" }' "$W/y"`, "W2/unknown"},
		{"awk's program from a file", "beside", besideCp, `awk -f "$W/prog" "$W/y"`, "W2/unknown"},
		{"a trap's string", "beside", besideCp, `trap 'cp -a x /etc/y' EXIT`, "W2/unknown"},
		{"chmod of a place among others", "beside", besideCp, `chmod 600 "$R/etc/x" "$W/y"`, "W2/meta"},
		{"chown of a place among others", "beside", besideCp, `chown 0:0 "$R/etc/x" "$W/y"`, "W2/meta"},
		{"ln -t", "beside", besideCp, `ln -s -t "$R/etc" "$W/y"`, "W2/ln"},
		{"ln into the shell's folder", "beside", besideCp, `ln -sf "$W/y"`, "W2/unknown"},
		{">& into a place", "beside", besideCp, `echo a >& "$R/etc/x"`, "W2/write"},
		{"<> of a place", "beside", besideCp, `echo a <> "$R/etc/x"`, "W2/write"},
		{"tee into a place", "beside", besideCp, `tee "$R/etc/x" < "$W/y" > /dev/null`, "W2/write"},
		{"tee's append to a place", "beside", besideCp, `tee -a "$R/etc/x" < "$W/y"`, "W2/append"},
		{"sed -i of a place", "beside", besideCp, `sed -i 's/a/b/' "$R/etc/x"`, "W2/write"},
		{"a sed w command", "beside", besideCp, `sed -n 'w '"$R/etc/x" "$W/y"`, "W2/unknown"},
		{"install into a place", "beside", besideCp, `install -m 644 "$W/y" "$R/etc/x"`, "W2/cp"},
		{"install is no cp -a", "beside", besideCp, `install -m 644 "$W/y" "$W/x"`, "W1"},
		{"dd into a place", "beside", besideCp, `dd if="$W/y" of="$R/etc/x" 2> /dev/null`, "W2/write"},
		{"truncate of a place", "beside", besideCp, `truncate -s 0 "$R/etc/x"`, "W2/write"},
		{"touch in a place", "beside", besideCp, `touch -r "$W/y" "$R/etc/x"`, "W2/write"},
		{"sort -o into a place", "beside", besideCp, `sort -o "$R/etc/x" "$W/y"`, "W2/write"},
		{"cp through env", "beside", besideCp, `env LC_ALL=C cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"cp through xargs", "beside", besideCp, `xargs -0 cp -a -t "$R/etc" < "$W/list"`, "W2/cp"},
		{"cp through find -exec", "beside", besideCp, `find "$W" -name y -exec cp -a {} "$R/etc/x" \;`, "W2/cp"},
		{"cp through command", "beside", besideCp, `command cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"cp through nohup", "beside", besideCp, `nohup cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"cp through nice", "beside", besideCp, `nice -n 5 cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"cp through timeout", "beside", besideCp, `timeout -k 5 60 cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"cp through flock", "beside", besideCp, `flock -w 60 "$W/lock" cp -a "$W/y" "$R/etc/x"`, "W2/cp"},
		{"a string flock's shell runs", "beside", besideCp, `flock "$W/lock" -c 'cp -a x y'`, "W2/unknown"},
		{"a staging name in a place", "beside", besideCp, `cp -a "$W/y" "$R/etc/x.tmp"`, "W2/cp"},
		{"the carry's name beside a place", "beside", besideCp, `cp -a "$W/y" "$R/etc/x.devvm-carry"`, "W2/beside"},
		{"W set to a place", "beside", besideCp, `local W=$R/etc; cp -a "$S/y" "$W/x"`, "W2/cp"},
		{"a program the check doesn't read", "beside", besideCp, `gzip -d "$R/etc/x.gz"`, "W2/unknown"},
		{"eval", "beside", besideCp, `eval 'cp -a x y'`, "W2/unknown"},
		{"a program no variable names", "beside", besideCp, `"$tool" "$W/y" "$R/etc/x"`, "W2/unknown"},
		{"a script the check can't read", "beside", besideCp, `bash "$W/y"`, "W2/unknown"},
		{"inPlain's stale entry", "reopen", `cp "$S/named.$f" "$S/undone.$f"`, `cp -a "$S/named.$f" "$S/undone.$f"`, "table"},
		{"beside's stale entry", "write", `local tmp=$1.devvm-carry f`, `local tmp=$W/write f`, "table"},
		{"programs' stale entry", "nixed", `"$nixbin/$c"`, `"$nixbin/nix-env"`, "table"},
		{"inPlaceMeta's stale entry", "triggers", `chattr "$f" "$n"`, `chattr "$f" "$W/x"`, "table"},
		{"ownWrites' stale entry", "finish", `} > "$S/result"`, `} > "$S/result.new"`, "table"},
		{"locks' stale entry", "main", `exec 9>> "$R/run/devvm-carry.lock"`, `exec 9>> "$W/lock"`, "table"},
	}
}

// breakCarry is src with br's change, which must find its command once in its function.
func breakCarry(t *testing.T, src string, br carryBreak) string {
	t.Helper()
	span, ok := readCarry(src).spans[br.fn]
	if !ok || span[1] <= span[0] {
		t.Fatalf("carry.sh has no function %s", br.fn)
	}
	body := src[span[0]:span[1]]
	if n := strings.Count(body, br.old); n != 1 {
		t.Fatalf("%s has %s %d times, want once", br.fn, br.old, n)
	}
	return src[:span[0]] + strings.Replace(body, br.old, br.new, 1) + src[span[1]:]
}

// The check reads each of these forms as bash and awk do, follows a destination to its root, and puts each root
// in its class: a write that a quote, a heredoc, a nested script, an awk program or a caller hides here is still
// read, and what isn't a write isn't one.
func TestCarryWritesReader(t *testing.T) {
	t.Parallel()
	for src, want := range map[string][]string{
		"f() {\n  cat > \"$W/a\" << EOF\ncp x \"$R/b\"\nEOF\n  : > \"$S/m\"\n}\n":                                     nil,
		"f() {\n  : # cp x \"$R/y\"\n}\n":                                                                             nil,
		"f() {\n  runuser -- bash -euc '\n    cat > \"$1\"' - x\n}\n":                                                 {"W2/write"},
		"f() {\n  awk -v D=\"$R\" '{ if (a > b) print \"y\"; print $1 > (D \"/x\") }' in\n}\n":                        {"W2/write"},
		"f() {\n  awk -v d=\"$W/\" '{ l = d \"x\"; print > l }' in\n}\n":                                              nil,
		"f() {\n  awk '{ print \"a\" >> (S \"/x\") }' in\n}\n":                                                        {"W2/append"},
		"f() {\n  [[ $x =~ ^(a|b)$ ]] && cp -a \"$W/x\" \"$R/y\"\n}\n":                                                {"W2/cp"},
		"f() {\n  x=\"$(cp -a \"$a\" \"$R/b\")\"\n}\n":                                                                {"W2/cp"},
		"f() {\n  local d=$W/x\n  cp -a a \"$d\"\n}\n":                                                                nil,
		"f() { cp -a a \"$1\"; }\ng() { f \"$R/x\"; }\n":                                                              {"W2/cp"},
		"f() { cp -a a \"$1\"; }\ng() { f \"$W/x\"; }\n":                                                              nil,
		"f() {\n  for o in \"$S/state/old\"/*; do mv -T \"$o\" \"$R/x\"; done\n}\n":                                   nil,
		"f() { mv -T \"$R/a\" \"$R/b\"; }\n":                                                                          {"W2/mv"},
		"f() { mv -T \"$R/a\" \"$S/state/a\"; }\n":                                                                    nil,
		"f() { mv -T \"$A/a\" \"$S/b\"; }\n":                                                                          {"W2/mv"},
		"f() { echo > \"$S/m\"; }\n":                                                                                  {"W2/write"},
		"f() { echo x >> \"$S/l\"; }\n":                                                                               nil,
		"f() { cat 2> \"$R/l\"; }\n":                                                                                  {"W2/log"},
		"f() { cat > /dev/null 2>&1 >&2 9>&- < \"$R/in\"; }\n":                                                        nil,
		"f() { while read -r p; do :; done < <(cp -a a \"$R/b\"); }\n":                                                {"W2/cp"},
		"f() {\n  case $1 in\n  a | b) cp -a x \"$R/y\" ;;\n  esac\n}\n":                                              {"W2/cp"},
		"f() { n=$((i + 1)); ((n > 0)) || cp x \"$W/y\"; }\n":                                                         {"W1"},
		"f() { local a=() b=$R/x; cp -a y \"$b\"; }\n":                                                                {"W2/cp"},
		"f() { tar -x -C \"$G\"; tar -c -C \"$R\" .; }\n":                                                             nil,
		"f() { tar -x --xattrs -C \"$R\"; }\n":                                                                        {"W2/tar"},
		"f() { chattr +i \"$R/x\"; }\n":                                                                               {"W2/meta"},
		"f() { ln -s a \"$W/b\"; ln -s a \"$R/b\"; }\n":                                                               {"W2/ln"},
		"f() { cp -a a \"$R/x.devvm-carry\"; }\n":                                                                     {"W2/beside"},
		"f() { cp -a a \"$S/x.devvm-carry\"; cp -a a \"$S/x.tmp\"; cp -a a \"$M/x.new\"; }\n":                         nil,
		"f() { cp -a a \"$R/x.next\"; }\n":                                                                            {"W2/cp"},
		"f() { local W=$R; cp -a a \"$W/x\"; }\n":                                                                     {"W2/cp"},
		"f() { g \"$@\"; }\ng() { local c=$1; shift; env -u X \"$c\" \"$@\"; }\nh() { f cp a \"$R/x\"; }\n":           {"W1", "W2/cp"},
		"f() { \"$@\" > /dev/null; }\ng() { f rm x; f dpkg -i y; f cat y; }\n":                                        nil,
		"f() { \"$@\"; }\ng() { f sort -o x y; f sed -i p y; f find x -fprint y; }\n":                                 {"W2/unknown", "W2/unknown", "W2/unknown"},
		"f() { sort \"${a[@]}\"; tar -c \"$@\" .; ln -s a; chmod 600; xargs -0 chown 0:0; }\n":                        {"W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown"},
		"f() { xargs -0 touch; xargs truncate -s 0; xargs tee \"$W/z\"; xargs -0 chmod 600 \"$W/z\"; xargs stat; }\n": {"W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown"},
		"f() { sort \"${@:2}\"; sort \"${@}\"; find \"${@:2}\" x; apt-cache \"${@:2}\"; sed $h -e p x; tar -c $h x .; }\n": {
			"W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown", "W2/unknown",
		},
		"f() { local p=$1; awk \"$p\" x; }\n":                                                {"W2/unknown"},
		"f() { local p='{ print }'; p+=' { print > \"x\" }'; awk \"$p\" x; }\n":              {"W2/unknown"},
		"f() { local p=\"{ print > \\\"x\\\" }\"; awk \"$p\" x; }\n":                         {"W2/unknown"},
		"a='{ system(\"rm x\") }'\nf() { local p=$a; awk \"$p\" x; }\n":                      {"W2/unknown"},
		"a='{ print > \"/etc/x\" }'\nf() { local p='1; '$a; awk \"$p\" x; }\n":               {"W2/write"},
		"a='{ print }'\nf() { local p='1; '$a; awk \"$p\" x; awk '1; '\"$a\" x; }\n":         nil,
		"f() { awk '{ x = /\"/ ? 1 : 0; system(\"rm x\") }' x; }\n":                          {"W2/unknown"},
		"f() { awk '{ sub(/[^/\"]*$/, \"\"); print > \"/etc/x\" }' x; }\n":                   {"W2/write"},
		"f() { awk '{ sub(/[]/\"]/, \"\"); return /[[:alpha:]/\"]/; system(\"x\") }' x; }\n": {"W2/unknown"},
		// A print goes on past a newline where awk has it go on, and ends at any other.
		"f() { awk '{ print $1,\n $2 > \"/etc/x\" }' in; }\n":                             {"W2/write"},
		"f() { awk '{ print $1, # a 5\" one\n\n $2 > \"/etc/x\" }' in; }\n":               {"W2/write"},
		"f() { awk '{ print $1 \\\n $2 > \"/etc/x\" }' in; }\n":                           {"W2/write"},
		"f() { awk '{ print a &&\n b > \"/etc/x\" }' in; }\n":                             {"W2/write"},
		"f() { awk '{ print a ||\n b > \"/etc/x\" }' in; }\n":                             {"W2/write"},
		"f() { awk '{ print a || b > \"/etc/x\" }' in; }\n":                               {"W2/write"},
		"f() { awk '{ print a ? b :\n c > \"/etc/x\" }' in; }\n":                          {"W2/write"},
		"f() { awk '{ print $1\n if ($2 > 1) next }\n $1 > 2 { print \"a,\"\n }' in; }\n": nil,
		"f() { awk '{ # a 5\" one\n print > \"/etc/x\" }' in; }\n":                        {"W2/write"},
		"f() { awk -v o=\"$W/a\" '{ o = \"/etc/x\"; print > o }' in; }\n":                 {"W2/write"},
		// An awk program in a variable that anything else in the script may set isn't known.
		"p=\"\"\ng() { p='{ system(\"rm x\") }'; }\nf() { awk \"$p\" x; }\n":                                             {"W2/unknown"},
		"p='{ print }'\ng() { p+='{ print > \"x\" }'; }\nf() { awk \"$p\" x; }\n":                                        {"W2/unknown"},
		"p='{ print }'\ng() { read -r p < x; }\nf() { awk \"$p\" x; }\n":                                                 {"W2/unknown"},
		"p='{ print }'\ng() { printf -v p x; }\nf() { awk \"$p\" x; }\n":                                                 {"W2/unknown"},
		"p='{ print }'\ng() { local p; f; }\nf() { awk \"$p\" x; }\n":                                                    {"W2/unknown"},
		"p='{ print }'\ng() { read -r 'p[0]'; }\nf() { awk \"$p\" x; }\n":                                                {"W2/unknown"},
		"p='{ print }'\ng() { local pp=$p; }\nf() { awk \"$p\" x; }\n":                                                   nil,
		"f() { xargs -0 find < x; }\ng() { f a; }\n":                                                                     {"W2/unknown"},
		"f() { awk '{ a = b / c; d = \"e\" / f; print }' x; }\n":                                                         nil,
		"f() { echo a >&2 2>&1 9>&- >&\"$W/a\" <> \"$W/b\"; echo a >& \"$R/x\"; echo a <> \"$R/x\"; }\n":                 {"W2/write", "W2/write"},
		"f() { trap g EXIT; trap - EXIT; trap 'cp -a x y' EXIT; }\ng() { :; }\n":                                         {"W2/unknown"},
		"f() { awk '/a|b/ || $1 ~ /x|y/ { print \"a|b\" }' x; awk \"$1\" x; awk -i inplace 1 x; }\n":                     {"W2/unknown", "W2/unknown"},
		"f() { ln -s a \"$R/b\" \"$W\"; ln -s -t \"$W\" a; setfattr -n a -v b \"$W/x\"; }\n":                             nil,
		"f() { x=1; }\ng() { f; ((x > 0)) || true; command -v cp; flock -n 9; xargs -0 < \"$W/l\"; }\n":                  nil,
		"f() { runuser -u u -- unshare -m sh -c 'cat > \"$R/x\"'; }\n":                                                   {"W2/write"},
		"f() { runuser -u u -c 'cat > x'; }\n":                                                                           {"W2/unknown"},
		"f() { tar -c -f \"$R/x\" .; find . -fprint \"$R/y\"; dpkg-deb -x a \"$R\"; }\n":                                 {"W2/write", "W2/unknown", "W2/unknown"},
		"f() { tar -czf \"$W/x\" .; tar --file=\"$R/y\" -c .; tar -cf - .; }\n":                                          {"W2/write"},
		"f() { find . -delete; find . -exec rm {} +; dpkg-deb --fsys-tarfile a; apt-cache policy; }\n":                   nil,
		"f() { apt-cache gencaches; }\n":                                                                                 {"W2/unknown"},
		"f() { sed -e 's/a/b/' -i \"$W/x\" \"$R/y\"; sort --output=\"$R/z\" a; dd of=\"$W/w\"; }\n":                      {"W2/write", "W2/write"},
		"f() { truncate -r a \"$W/x\"; touch -d now \"$S/m\"; tee \"$W/t\"; }\n":                                         nil,
		"f() { cp -a a \"$G/x\"; mv -T \"$W/x\" \"$G/x\"; }\n":                                                           {"W2/cp"},
		"f() { echo \"$(printf '%s' x)\" > \"$S/x\"; }\ng() { :; }\n":                                                    {"W2/write"},
		"shown() { :; }\nf() {\n  printf '%s\\n' \"$(shown \"$1\"): $2, so yours\" >> \"$S/n\"\n  cp -a a \"$R/x\"\n}\n": {"W2/cp"},
	} {
		var got []string
		for _, f := range checkCarryWrites(src, carryTables{}) {
			got = append(got, f.rule)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q fails %v, want %v", src, got, want)
		}
	}
}
