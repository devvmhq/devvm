package assets

import (
	"cmp"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// carry.sh runs under set -e, so a command that fails ends the run, and the next run goes on from its marks as
// it does after a stop. But bash ignores errexit for every command it runs, however deep in the functions that
// it calls, in an if's, elif's, while's or until's condition, after !, in a pipeline before && or ||, in a
// $(…), in what runs apart with &, and after set +e, and set -e can't turn it on again there. A command that
// fails there goes on as if it hadn't. So TestCarryErrexit holds the script to one rule, E1: every command that
// changes something and runs where errexit is off has its status read, by a || after it, by the condition or
// the ! it's in, or, as the last of its function or handed on by a return, by every caller that runs where
// errexit is off. A function that changes something, and whose callers need its answer, gives it in a variable
// and returns 0, so that it runs where errexit holds, as fit's judges, ready, sources and lend_state do.
//
// A command changes something unless it's read-only: bash's own words and the commands that only read, which
// shReadOnly lists, each but in its forms that write; dpkg, apt-get and systemctl run to ask; an awk program
// that prints to no file; a function of the script that changes nothing; and env, timeout, nice, nohup,
// command, builtin, flock, xargs and find's -exec, -execdir, -ok and -okdir running a program that's
// read-only, or none. So a redirect's write (but to /dev/null), a copy, a rename, a removal, eval, a script that
// bash, sh, runuser or unshare runs, a program that a variable names when it isn't known, or names one that
// changes something, and any command the check doesn't know all count. A || reads a status unless what it runs
// is a return of a failure, which hands the status to the function's caller. A loop's status is never read as
// its commands', as each turn's failure but the last goes on unseen, and a $(…)'s never is.
//
// It's a guard against the mistakes made in this script before, as TestCarryWrites is, whose comment lists what
// the two don't read. It isn't a proof about every bash script.

// shFlow follows what errexit makes of each command, as the lexer reads it: whether bash ignores errexit
// where the command runs, by its place alone, and whether its status is read.
type shFlow struct {
	cmds  *[]shCmd
	parts []*shPart // the compound commands open, innermost last; the first is the script's own
	plusE bool      // the function being read has run set +e
}

// shPart is a compound command being read, or the script's own list.
type shPart struct {
	kind    string  // fn, {, (, $(, if, loop or case, or "" for the script's own
	off     bool    // errexit is off in all of it, as far as its start says
	list    *shList // the list being read; nil in a loop's or a case's head
	cmds    []int   // its commands, for the pipeline it's part of
	result  []int   // the commands whose status is its own
	pattern bool    // a case's, reading a pattern
}

// shList is a list being read: the pipeline, the and-or list before it, and the status of the last whole one.
type shList struct {
	off, cond, bang, open bool  // open: an operator waits for its command, so a newline doesn't end the list
	pipe, ptail, chain    []int // the pipeline's commands, those whose status is its, and the and-or list's
	tail, ors             []int // the last whole and-or list's, and what a || before the next command read
}

func newFlow(cmds *[]shCmd) *shFlow {
	f := &shFlow{cmds: cmds}
	f.parts = []*shPart{{}}
	f.open(false)
	return f
}

func (f *shFlow) top() *shPart { return f.parts[len(f.parts)-1] }

// off is whether errexit is off in what starts here.
func (f *shFlow) off() bool {
	p := f.top()
	if p.list != nil {
		return p.list.off
	}
	return p.off
}

// open starts a list of the innermost part: a condition, or a body.
func (f *shFlow) open(cond bool) {
	p := f.top()
	p.list = &shList{off: p.off || cond, cond: cond}
}

// close ends the innermost part's list, and gives the commands whose status is the list's. A condition's are
// read.
func (f *shFlow) close() []int {
	l := f.top().list
	if l == nil {
		return nil
	}
	f.sep(";")
	f.top().list = nil
	if l.cond {
		f.mark(l.tail, func(c *shCmd) { c.checked = true })
		return nil
	}
	return l.tail
}

// push starts a compound command, after a || that it runs, if any, which reads the status before it. A $(…)
// is part of a word of the command after the ||.
func (f *shFlow) push(kind string, off bool) {
	if kind != "$(" {
		f.handled(false)
	}
	f.parts = append(f.parts, &shPart{kind: kind, off: off})
}

// pop ends the innermost compound command, which is part of the pipeline it's in, but for a function's body,
// whose last commands give the function's status, and a $(…).
func (f *shFlow) pop() {
	p := f.top()
	if len(f.parts) == 1 {
		return
	}
	tail := f.close()
	if p.kind != "loop" {
		p.result = append(p.result, tail...)
	}
	f.parts = f.parts[:len(f.parts)-1]
	switch p.kind {
	case "fn":
		f.mark(p.result, func(c *shCmd) { c.tail = true })
		f.plusE = false
	case "$(":
	default:
		q := f.top()
		q.cmds = append(q.cmds, p.cmds...)
		if l := q.list; l != nil {
			l.pipe, l.ptail, l.open = append(l.pipe, p.cmds...), append(l.ptail, p.result...), false
		}
	}
}

func (f *shFlow) mark(at []int, set func(*shCmd)) {
	for _, i := range at {
		set(&(*f.cmds)[i])
	}
}

// handled settles what the last || read: handed to the function's caller when what it runs is a return of
// a failure, read otherwise.
func (f *shFlow) handled(ret bool) {
	l := f.top().list
	if l == nil || l.ors == nil {
		return
	}
	f.mark(l.ors, func(c *shCmd) {
		if ret {
			c.passed = true
		} else {
			c.checked = true
		}
	})
	l.ors = nil
}

// cmd takes the command at i, once it's read.
func (f *shFlow) cmd(i int) {
	c, p := &(*f.cmds)[i], f.top()
	if p.kind == "case" && p.pattern {
		c.pattern = true
		return
	}
	c.off = f.off() || f.plusE
	name, args := command(*c)
	f.handled(name == "return" && (len(args) == 0 || args[0].text != "0"))
	if name == "set" && len(args) == 1 && args[0].text == "+e" {
		f.plusE = true
	}
	if len(c.words) > 0 && (c.words[0].text == "for" || c.words[0].text == "case") {
		f.parts = append(f.parts, &shPart{kind: map[bool]string{true: "loop", false: "case"}[c.words[0].text == "for"], off: c.off, cmds: []int{i}, pattern: c.words[0].text == "case"})
		return
	}
	p.cmds = append(p.cmds, i)
	if l := p.list; l != nil {
		l.pipe, l.ptail, l.open = append(l.pipe, i), append(l.ptail, i), false
	}
}

// sep takes an operator after a command: |, &&, ||, &, ;, ;; or a newline.
func (f *shFlow) sep(op string) {
	p := f.top()
	l := p.list
	if l == nil {
		return
	}
	switch op {
	case "|":
		l.open = true
		return
	case "&&", "||":
		f.mark(l.pipe, func(c *shCmd) { c.off = true })
		l.chain = append(l.chain, l.ptail...)
		if op == "||" {
			l.ors, l.chain = l.chain, nil
		}
		l.pipe, l.ptail, l.bang, l.open = nil, nil, false, true
		return
	case "\n":
		if l.open {
			return
		}
	}
	if l.bang {
		f.mark(l.pipe, func(c *shCmd) { c.off = true })
	}
	if op == "&" {
		// What runs apart is never waited for.
		f.mark(l.pipe, func(c *shCmd) { c.off = true })
		l.ptail = nil
	}
	if len(l.pipe) > 0 || len(l.chain) > 0 {
		l.tail = slices.Concat(l.chain, l.ptail)
	}
	l.pipe, l.ptail, l.chain, l.bang, l.open = nil, nil, nil, false, false
	if op == ";;" && p.kind == "case" {
		p.result = append(p.result, f.close()...)
		p.pattern = true
	}
}

// word takes a word of bash's own at a command's start.
func (f *shFlow) word(w string) {
	p := f.top()
	switch w {
	case "if":
		f.push("if", f.off())
		f.open(true)
	case "while", "until":
		f.push("loop", f.off())
		f.open(true)
	case "then", "do":
		f.close()
		f.open(false)
	case "elif", "else":
		p.result = append(p.result, f.close()...)
		f.open(w == "elif")
	case "fi", "done", "esac":
		f.pop()
	case "!":
		f.handled(false)
		if p.list != nil {
			p.list.bang = true
		}
	}
}

// group starts a group, or a function's body with fn its name.
func (f *shFlow) group(fn string) {
	if fn != "" {
		f.push("fn", false)
	} else {
		f.push("{", f.off())
	}
	f.open(false)
}

// sub starts a subshell, or a $(…) or a process's substitution, whose status nothing reads, with opaque.
func (f *shFlow) sub(opaque bool) {
	if opaque {
		f.push("$(", true)
	} else {
		f.push("(", f.off())
	}
	f.open(false)
}

// pattern ends a case's pattern at its ), and starts its list.
func (f *shFlow) pattern() bool {
	p := f.top()
	if p.kind != "case" || !p.pattern {
		return false
	}
	p.pattern = false
	f.open(false)
	return true
}

// changes says whether c changes something, as E1 has it, or calls a function that does.
func (k *carryErrexit) changes(c shCmd) bool {
	if c.pattern {
		return false
	}
	for _, r := range c.redirs {
		if r.writes() {
			return true
		}
	}
	name, args := command(c)
	return k.runs(c.fn, name, args, 0)
}

// runs says whether the program name, run with args in the function fn, changes something: a function of the
// script that does; a program that a variable names, as each of its values, or any when one isn't known; one
// that a wrapper or find runs, as itself; and any program that isn't read-only (shReadOnly), so that a command
// the check doesn't know counts as a change, eval among them.
func (k *carryErrexit) runs(fn, name string, args []shWord, depth int) bool {
	name = unquoted(name)
	if name == "" || strings.HasPrefix(name, "((") {
		return false
	}
	if _, ok := k.spans[name]; ok {
		return k.changing[name]
	}
	if strings.Contains(name, "$") {
		if shAll(name) {
			args = append(slices.Clip(args), shWord{text: shUnseen})
		}
		return slices.ContainsFunc(k.resolve(fn, k.program(fn, name), 0), func(v string) bool {
			return strings.Contains(v, "$") || depth == 4 || k.runs(fn, v, args, depth+1)
		})
	}
	// A program that changes files or the system but for its options that only ask.
	asks := func(opts ...string) bool {
		return slices.ContainsFunc(args, func(a shWord) bool { return slices.Contains(opts, a.text) })
	}
	switch name {
	case "cp", "mv", "rm", "mkdir", "ln", "chown", "chgrp", "chmod", "chattr", "setfattr", "touch", "tee", "mount",
		"ldconfig", "update-ca-certificates", "update-alternatives", "apt-mark",
		// The scripts that these run can change anything.
		"bash", "sh", "runuser", "unshare":
		return true
	case "dpkg":
		return !asks("--compare-versions", "--print-architecture")
	case "apt-get":
		return !asks("-s", "--print-uris", "indextargets")
	case "systemctl":
		return !asks("is-active")
	case "find":
		args = k.given(fn, args)
		return slices.ContainsFunc(shFindRuns(args), func(inner []shWord) bool {
			return len(inner) == 0 || k.runs(fn, unquoted(inner[0].text), inner[1:], depth+1)
		}) || !shReadOnly(name, slices.DeleteFunc(slices.Clone(args), func(a shWord) bool {
			return slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, a.text)
		}))
	case "awk":
		prog, _ := awkProgram(args)
		if prog == nil {
			return true
		}
		text, whole := k.awkText(fn, prog.text)
		return !whole || awkRuns(text) || len(awkPrints(text)) > 0
	}
	if slices.Contains(shWrappers(), name) {
		inner, ok := shWrapped(name, args)
		return !ok || len(inner) > 0 && k.runs(fn, unquoted(inner[0].text), inner[1:], depth+1)
	}
	return !k.readOnly(name, args)
}

// carryErrexit is a run of E1 over a script.
type carryErrexit struct {
	*carryScript
	called   map[string][]int // the commands that call each function, a variable's name followed to its values
	changing map[string]bool  // the functions that change something, themselves or by a call
	off      map[string]*int  // for each function that runs where errexit is off, a command that calls it so
	read     map[int]bool     // whether a command's status is read, once known
}

// checkCarryErrexit is every command of src that breaks E1.
func checkCarryErrexit(src string) []carryFault {
	k := carryErrexitRun(src)
	var faults []carryFault
	for i, c := range k.cmds {
		if !k.changes(c) || !k.runsOff(i) || k.reads(i) {
			continue
		}
		name, args := command(c)
		words := []string{name}
		for _, a := range args {
			words = append(words, a.text)
		}
		for _, r := range c.redirs {
			words = append(words, r.fd+r.op, r.to.text)
		}
		faults = append(faults, carryFault{c.line, c.fn, "E1", strings.TrimSpace(strings.Join(words, " ")) + ", " + k.why(i)})
	}
	return faults
}

// carryErrexitRun reads src, and which of its functions change something and run where errexit is off.
func carryErrexitRun(src string) *carryErrexit {
	k := &carryErrexit{carryScript: readCarry(src), called: map[string][]int{}, changing: map[string]bool{}, off: map[string]*int{}, read: map[int]bool{}}
	for i, c := range k.cmds {
		for _, fn := range k.calls(c) {
			k.called[fn] = append(k.called[fn], i)
		}
	}
	for more := true; more; {
		more = false
		for _, c := range k.cmds {
			if c.fn != "" && !k.changing[c.fn] && k.changes(c) {
				k.changing[c.fn], more = true, true
			}
		}
	}
	for more := true; more; {
		more = false
		for fn, at := range k.called {
			if k.off[fn] != nil {
				continue
			}
			if i := slices.IndexFunc(at, func(i int) bool { return k.runsOff(i) }); i >= 0 {
				k.off[fn], more = &at[i], true
			}
		}
	}
	return k
}

// calls is the functions that c runs, by name or by a variable whose values are their names.
func (k *carryErrexit) calls(c shCmd) []string {
	name, _ := command(c)
	if c.pattern || c.nested || name == "" {
		return nil
	}
	var out []string
	for _, n := range k.resolve(c.fn, unquoted(name), 0) {
		if _, ok := k.spans[n]; ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// runsOff says whether errexit is off where the command at i runs: by its place, or as its function runs so,
// unless it's a nested bash's.
func (k *carryErrexit) runsOff(i int) bool {
	c := k.cmds[i]
	return c.off || !c.nested && k.off[c.fn] != nil
}

// reads says whether the status of the command at i is read where errexit is off: by its place, or as the
// last of its function, or handed to its caller by a return, by every caller that runs where errexit is off,
// a function's call to itself aside. A caller where errexit holds ends the run on it.
func (k *carryErrexit) reads(i int) bool {
	c := k.cmds[i]
	if c.checked {
		return true
	}
	if !c.tail && !c.passed || len(k.called[c.fn]) == 0 {
		return false
	}
	if r, ok := k.read[i]; ok {
		return r
	}
	k.read[i] = false
	r := true
	for _, at := range k.called[c.fn] {
		if k.cmds[at].fn != c.fn && k.runsOff(at) && !k.reads(at) {
			r = false
		}
	}
	k.read[i] = r
	return r
}

// why says where errexit is off for the command at i.
func (k *carryErrexit) why(i int) string {
	c := k.cmds[i]
	where := "where errexit is off by its place"
	if !c.off {
		at := k.cmds[*k.off[c.fn]]
		where = fmt.Sprintf("where errexit is off, as %s runs so from %s at line %d", c.fn, cmp.Or(at.fn, "the script"), at.line)
	}
	return where + ", and nothing reads its status"
}

// TestCarryErrexit holds carry.sh to E1, so that no command that changes something fails unseen where bash
// ignores errexit. Its fixture breaks the script one command at a time, each break failing with the rule.
func TestCarryErrexit(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(FS, "guest/carry.sh")
	must(t, err)
	src := string(b)
	for _, f := range checkCarryErrexit(src) {
		t.Error(f)
	}
	for _, br := range carryErrexitBreaks() {
		t.Run(br.name, func(t *testing.T) {
			t.Parallel()
			faults := checkCarryErrexit(breakCarry(t, src, carryBreak{br.name, br.fn, br.old, br.new, "E1"}))
			i := slices.IndexFunc(faults, func(f carryFault) bool { return f.fn == br.at && strings.HasPrefix(f.text, br.want+", ") })
			if i < 0 {
				t.Fatalf("%s made %s in %s fails E1 on no %s in %s, but %v", br.old, br.new, br.fn, br.want, br.at, faults)
			}
			t.Log(faults[i])
		})
	}
}

// carryErrexitBreak is a break of carry.sh, old made new in the function fn, which must fail E1 on the command
// want, as the fault has it, in the function at.
type carryErrexitBreak struct {
	name, fn, old, new, at, want string
}

// carryErrexitBreaks are the ways that carry.sh had of running a change where errexit is off, each put back,
// and others that the rule's parts stand for: a function whose callers read its status, a command before &&,
// an unchecked step of a function that every caller checks, set +e and a function that a variable names.
func carryErrexitBreaks() []carryErrexitBreak {
	breaks := []carryErrexitBreak{
		{"fit's judge read by its status", "fit", `"$judge" ${kept[@]+"${kept[@]}"} "$@"
  if [[ -n $fits ]]; then`, `if "$judge" ${kept[@]+"${kept[@]}"} "$@"; then`, "installed", `mv -T "$W/half" "$S/installing"`},
		{"ready read by its status", "installs", `ready
    if [[ -z $down ]]; then`, `if ready; then`, "lend", `mkdir -m 700 "$S/links.new"`},
		{"lend_state read by its status", "installed", `lend_state
    if [[ -n $lent ]]; then`, `if lend_state; then`, "lend_state", `mkdir -p "$S/state/old" "$S/state/new"`},
		{"sources read by its status", "bring", `sources
    if [[ -z $down ]]; then update; fi`, `if sources; then update; fi`, "displaced", `printf '%s\t%s\t.\n' "$p" "$n" >> "$S/displaced"`},
		{"a removal before &&", "put", `if twins "$s" "$n"; then
        rm -f "$s"
        return 0
      fi`, `! twins "$s" "$n" || { rm -f "$s" && return 0; }`, "put", `rm -f "$s"`},
		{
			"manage's log unchecked", "manage", `printf '\n# %s\n' "$*" >> "$M/packages.log" || die "can't write to move/packages.log"`,
			`printf '\n# %s\n' "$*" >> "$M/packages.log"`, "manage", `printf '\n# %s\n' "$*" >> "$M/packages.log"`,
		},
		{"hashes' list unchecked", "hashes", `names < "$2" > "$W/list" || return 1`, `names < "$2" > "$W/list"`, "hashes", `names < "$2" > "$W/list"`},
		{"after set +e", "ended", `give_back || true`, `give_back`, "ended", `give_back`},
		{"a step that a variable names", "step", `"$1"`, `"$1" || true`, "accounts", `: > "$S/named.accounts"`},
	}
	// Other ways to change something, each put first in hashes, which callers run where errexit is off; and a
	// program that a variable names that's no function, or that no value names.
	const first = `names < "$2" > "$W/list" || return 1`
	for _, cmd := range []string{
		`eval 'rm -f "$S/x"'`, `dd of="$S/x"`, `sed -i 's/a/b/' "$S/x"`, `install -m 600 "$W/y" "$S/x"`,
		`truncate -s 0 "$S/x"`, `rmdir "$S/d"`, `mkfifo "$S/f"`, `command rm -f "$S/x"`, `nohup rm -f "$S/x"`,
		`nice -n 5 rm -f "$S/x"`, `flock "$S/l" rm -f "$S/x"`, `flock "$S/l" -c 'rm -f x'`, `gzip -d "$S/x.gz"`,
		`patch -p1 < "$W/p"`, `"$tool" -f "$S/x"`, `sort -o "$S/x" "$W/y"`, `tar -cf "$S/x" .`,
		`find "$W" -fprint "$S/x"`, `find "$W" -exec "$tool" {} +`, `dpkg-deb -x "$W/a.deb" "$S/x"`,
		`sed --in-place=.bak 's/a/b/' "$S/x"`, `sed -n 'w x' "$W/y"`, `sort -uo "$S/x" "$W/y"`, `sort -o"$S/x" "$W/y"`,
		`tar xf "$W/a"`, `tar -c --file "$S/x" .`, `awk 'BEGIN { system("rm x") }'`, `awk '{ print | "cat > x" }' "$W/y"`,
		`awk -f "$W/prog" "$W/y"`, `trap 'rm -f x' EXIT`, `echo a >& "$S/x"`, `echo a <> "$S/x"`,
	} {
		breaks = append(breaks, carryErrexitBreak{cmd, "hashes", first, cmd + "\n  " + first, "hashes", cmd})
	}
	breaks = append(breaks, carryErrexitBreak{
		"a program that a variable names", "hashes", first, "local f=rm\n  \"$f\" -f \"$S/x\"\n  " + first, "hashes", `"$f" -f "$S/x"`,
	})
	return breaks
}

// In each of these forms, the check reads where bash ignores errexit and which statuses are read, through
// conditions, lists, groups, subshells, loops, cases, $(…), what runs apart, set +e, returns, function's last
// commands and the functions that a variable names, and reads what changes something as E1 has it.
func TestCarryErrexitReader(t *testing.T) {
	t.Parallel()
	for src, want := range map[string][]string{
		"f() { cp -a a \"$W/b\"; }\ng() { if f; then :; fi; }\n":               nil,
		"f() { cp -a a \"$W/b\"; : > \"$W/c\"; }\ng() { if f; then :; fi; }\n": {`cp -a a "$W/b"`},
		"f() { cp -a a \"$W/b\"; : > \"$W/c\"; }\ng() { f; }\n":                nil,
		"f() {\n  rm -f x && return 0\n}\n":                                    {`rm -f x`},
		"f() { rm -f x || true; }\n":                                           nil,
		"f() { { rm -f x; rm -f y; } || die; }\n":                              {`rm -f x`},
		"f() { ( rm -f x; rm -f y ) || die; }\n":                               {`rm -f x`},
		"f() { x=$(rm -f y) || die; }\n":                                       {`rm -f y`},
		"f() { ! rm x || :; }\n":                                               nil,
		"f() {\n  while rm x; do :; done\n}\n":                                 nil,
		"f() {\n  while rm x; rm y; do :; done\n}\n":                           {`rm x`},
		"f() { until mkdir x; do :; done; }\n":                                 nil,
		"f() {\n  set +e\n  rm x\n}\n":                                         {`rm x`},
		"f() { : > \"$W/a\" & }\n":                                             {`: > "$W/a"`},
		"f() { while read -r a; do :; done < <(rm x); }\n":                     {`rm x`},
		"f() { rm x | tee y || die; }\n":                                       nil,
		"f() { rm x | tee y && :; }\n":                                         {`rm x`, `tee y`},
		"g() { cp -a a \"$W/b\"; : > \"$W/c\"; }\nf() {\n  case $1 in\n  g) : ;;\n  esac\n}\nh() { f || true; }\n":      nil,
		"f() {\n  case $1 in\n  a) rm x ;;\n  *) rm y; : ;;\n  esac\n}\nh() { f || true; }\n":                           {`rm y`},
		"f() { \"$1\" || true; }\ng() { cp -a a \"$W/b\"; : > \"$W/c\"; }\nh() { f g; }\n":                              {`cp -a a "$W/b"`},
		"f() {\n  if [[ -n $x ]]; then rm y; elif [[ -n $z ]]; then rm z; else :; fi\n}\ng() { f || true; }\n":          nil,
		"f() {\n  if rm x; [[ -n $x ]]; then :; fi\n}\n":                                                                {`rm x`},
		"f() {\n  for a in b; do rm \"$a\"; done\n}\ng() { f || true; }\n":                                              {`rm "$a"`},
		"f() { rm x || return 1; }\ng() { f; }\nh() { g || true; }\n":                                                   nil,
		"f() { rm x || return 1; }\ng() { f; :; }\nh() { g || true; }\n":                                                {`rm x`, `f`},
		"f() { rm x || return 0; :; }\ng() { f || true; }\n":                                                            nil,
		"f() { rm x ||\n    die y; }\n":                                                                                 nil,
		"f() { rm x |\n    tee y || die; }\n":                                                                           nil,
		"f() { env A=1 \"$@\"; :; }\ng() { f || true; }\n":                                                              {`env A=1 "$@"`},
		"f() { env pwd -P; timeout 5 cat x; :; }\ng() { f || true; }\n":                                                 nil,
		"f() { timeout -k 6 5 rm x; :; }\ng() { f || true; }\n":                                                         {`timeout -k 6 5 rm x`},
		"f() { dpkg --compare-versions a gt b; apt-get -s install x; systemctl is-active u; :; }\ng() { f || true; }\n": nil,
		"f() { dpkg --configure -a; apt-get install x; systemctl start u; :; }\ng() { f || true; }\n":                   {`dpkg --configure -a`, `apt-get install x`, `systemctl start u`},
		"f() { awk '{ print > \"x\" }' y; awk '{ print }' y > /dev/null; :; }\ng() { f || true; }\n":                    {`awk '{ print > "x" }' y`},
		"f() { awk '{ print $1,\n $2 > \"x\" }' y; :; }\ng() { f || true; }\n":                                          {"awk '{ print $1,\n $2 > \"x\" }' y"},
		"f() { awk '{ print $1 \\\n $2 > \"x\" }' y; :; }\ng() { f || true; }\n":                                        {"awk '{ print $1 \\\n $2 > \"x\" }' y"},
		"f() { awk '{ print a &&\n b > \"x\" }' y; :; }\ng() { f || true; }\n":                                          {"awk '{ print a &&\n b > \"x\" }' y"},
		"f() { awk '{ print a ||\n b > \"x\" }' y; :; }\ng() { f || true; }\n":                                          {"awk '{ print a ||\n b > \"x\" }' y"},
		"f() { awk '{ print $1\n if ($2 > 1) next }' y; :; }\ng() { f || true; }\n":                                     nil,
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { f || true; }\n":                                                 nil,
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { p='{ print > \"x\" }'; f || true; }\n":                          {`awk "$p" y`},
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { p+=x; f || true; }\n":                                           {`awk "$p" y`},
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { read -r p; f || true; }\n":                                      {`awk "$p" y`},
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { printf -v p x; f || true; }\n":                                  {`awk "$p" y`},
		"p='{ print }'\nf() { awk \"$p\" y; :; }\ng() { local p; f || true; }\n":                                        {`awk "$p" y`},
		"f() { echo x >&2; echo y 2>&1 > /dev/null; :; }\ng() { f || true; }\n":                                         nil,
		"f() { if g; then :; fi; }\ng() { : > \"$W/a\"; echo; }\n":                                                      {`: > "$W/a"`},
		"f() { [[ -d x ]] || bash -euc 'rm y; rm z'; :; }\ng() { f || true; }\n":                                        {`bash -euc 'rm y; rm z'`},
		"f() { eval x; gzip -d y; :; }\ng() { f || true; }\n":                                                           {`eval x`, `gzip -d y`},
		"f() { nohup pwd; command -v x; flock -n 9; xargs -0 < z; ((n > 0)); :; }\ng() { f || true; }\n":                nil,
		"f() { \"$@\"; :; }\ng() { f rm x || true; }\n":                                                                 {`"$@"`},
		"f() { \"$@\"; :; }\ng() { f cat x || true; }\n":                                                                nil,
		"f() { shift; \"$@\"; :; }\ng() { f a cat || true; }\n":                                                         {`"$@"`},
		"f() { local t=$1; \"$t\"; :; }\ng() { f cat || true; f \"$x\" || true; }\n":                                    {`"$t"`},
		"f() { find . -exec cat {} +; find . -delete; :; }\ng() { f || true; }\n":                                       {`find . -delete`},
	} {
		var got []string
		for _, f := range checkCarryErrexit(src) {
			got = append(got, strings.Split(f.text, ", where ")[0])
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q fails E1 on %q, want %q", src, got, want)
		}
	}
}
