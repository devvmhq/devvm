package hostgit

// wildSteps is the most steps the matches of one lookup take in all
// (wildmatch's spent), each a character of the pattern or the text
// compared, past which every match is undecided: so neither a pattern nor
// a text can make a lookup's matches long, however many stars the one has
// and however long the other is, and what wildmatch remembers of a match
// stays as small.
const wildSteps = 1 << 20

// wildmatch reports whether text matches pattern as git matches the
// glob of an includeIf condition, with WM_PATHNAME (gitignore(5)): a ?, a
// * or a bracket expression matches no slash, ** matches across folders
// only as a whole part of the path, at its start, between two slashes or
// at its end ("**/", "/**/", "/**"), and is a * anywhere else; a
// backslash makes the next character literal; a bracket expression takes
// ! or ^ for not, ranges, and the POSIX classes such as [:alpha:]. icase
// matches ASCII letters in either case (WM_CASEFOLD), but for an escaped
// character or one in a bracket expression, which git compares as it is
// with the text's in lower case. A bracket that doesn't close, or names a
// class git doesn't know, matches nothing.
//
// It walks as git's own does (dowild), and gives the same answer, but
// remembers what each place in the pattern gave against each place in the
// text (from), as git's walk tries the same pair again and again when one
// star follows another, which takes it exponential time in the stars. Each
// character it looks at, of the pattern or the text, is a step that adds
// one to *spent, and once that's past wildSteps, it stops and decided is
// false: a lookup's matches cost at most wildSteps steps in all, and
// remember at most as many pairs.
func wildmatch(pattern, text string, icase bool, spent *int) (match, decided bool) {
	w := &wild{p: pattern, t: text, icase: icase, spent: spent}
	r := w.dowild(0, 0)
	return r == wmMatch, r != wmUndecided
}

// dowild's results, as git's: a match, no match here, and no match
// further on in the text, for any star (abortAll) or for the stars
// before a ** (abortToStarStar); and devvm's own, a match past wildSteps
// (undecided), which ends the walk.
const (
	wmMatch = iota
	wmNoMatch
	wmAbortAll
	wmAbortToStarStar
	wmUndecided
)

// wild is one match of wildmatch: its pattern and text, what each pair of
// places in them gave (memo, by from), and the lookup's steps.
type wild struct {
	p, t  string
	icase bool
	memo  map[uint64]uint8
	spent *int
}

// step takes one step, and reports whether the lookup's matches are past
// wildSteps.
func (w *wild) step() bool {
	*w.spent++
	return *w.spent > wildSteps
}

// from is dowild of the pattern from pi against the text from ti, each
// pair walked once.
func (w *wild) from(pi, ti int) int {
	key := uint64(pi)<<32 | uint64(ti) //nolint:gosec // both at most a config value's length
	if r, ok := w.memo[key]; ok {
		return int(r)
	}
	r := w.dowild(pi, ti)
	if w.memo == nil {
		w.memo = map[uint64]uint8{}
	}
	w.memo[key] = uint8(r) //nolint:gosec // one of dowild's results
	return r
}

// at is s's byte at i, 0 past its end, as git's strings end.
func at(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

func isUpper(c byte) bool { return 'A' <= c && c <= 'Z' }

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }

func lower(c byte) byte {
	if isUpper(c) {
		return c + 'a' - 'A'
	}
	return c
}

// fold is c as compared: in lower case with icase.
func fold(c byte, icase bool) byte {
	if icase {
		return lower(c)
	}
	return c
}

// globSpecial reports whether c starts a glob element (git's
// is_glob_special).
func globSpecial(c byte) bool { return c == '*' || c == '?' || c == '[' || c == '\\' }

// dowild matches the pattern from start against the text from ti, as
// git's dowild does, with WM_PATHNAME: start is where git's call starts
// its pattern, which a ** looks before.
func (w *wild) dowild(start, ti int) int {
	p, t := w.p, w.t
	for pi := start; pi < len(p); pi, ti = pi+1, ti+1 {
		if w.step() {
			return wmUndecided
		}
		pc, tc := p[pi], at(t, ti)
		if ti >= len(t) && pc != '*' {
			return wmAbortAll
		}
		if w.icase {
			pc, tc = lower(pc), lower(tc)
		}
		switch pc {
		case '\\':
			// The next character as it is, compared with the text's.
			pi++
			if pi >= len(p) || tc != p[pi] {
				return wmNoMatch
			}
		case '?':
			if tc == '/' {
				return wmNoMatch
			}
		case '*':
			r, next, nt := w.star(start, pi, ti)
			if r >= 0 {
				return r
			}
			pi, ti = next, nt
		case '[':
			next, ok := bracket(p, pi, tc, w.icase)
			if next < 0 {
				return wmAbortAll
			}
			// Each of the expression's characters is a step.
			if *w.spent += next - pi; *w.spent > wildSteps {
				return wmUndecided
			}
			if !ok {
				return wmNoMatch
			}
			pi = next
		default:
			if tc != pc {
				return wmNoMatch
			}
		}
	}
	if ti < len(t) {
		return wmNoMatch
	}
	return wmMatch
}

// star matches the stars at pi, in the pattern dowild walks from start,
// against the text at ti: a result (r >= 0), or -1 and where the pattern
// and the text go on, at a slash each that the walk's step consumes, for
// a single star followed by a slash, which matches up to the text's next
// one.
func (w *wild) star(start, pi, ti int) (r, next, nt int) {
	p, t := w.p, w.t
	slashes := false
	if at(p, pi+1) == '*' {
		prev := pi - 1
		pi += 2
		for at(p, pi) == '*' {
			pi++
		}
		if (prev < start || p[prev] == '/') && (pi >= len(p) || p[pi] == '/' || p[pi] == '\\' && at(p, pi+1) == '/') {
			// "**/" matching no folder, then any number of them.
			if at(p, pi) == '/' {
				if m := w.from(pi+1, ti); m == wmMatch || m == wmUndecided {
					return m, 0, 0
				}
			}
			slashes = true
		}
	} else {
		pi++
	}
	if pi >= len(p) {
		// A trailing ** matches everything, a trailing * only what has
		// no more slashes.
		if slashes {
			return wmMatch, 0, 0
		}
		switch w.slash(ti) {
		case -2:
			return wmUndecided, 0, 0
		case -1:
			return wmMatch, 0, 0
		}
		return wmNoMatch, 0, 0
	}
	if !slashes && p[pi] == '/' {
		switch s := w.slash(ti); s {
		case -2:
			return wmUndecided, 0, 0
		case -1:
			return wmNoMatch, 0, 0
		default:
			return -1, pi, ti + s
		}
	}
	for ti < len(t) {
		if w.step() {
			return wmUndecided, 0, 0
		}
		if !globSpecial(p[pi]) {
			// What the star takes runs up to the pattern's next literal.
			pc := fold(p[pi], w.icase)
			for ti < len(t) && (slashes || t[ti] != '/') && fold(t[ti], w.icase) != pc {
				if w.step() {
					return wmUndecided, 0, 0
				}
				ti++
			}
			if ti >= len(t) {
				// The literal isn't in the rest of the text, which a star
				// before this one starting further on can't change.
				return wmAbortAll, 0, 0
			}
			if fold(t[ti], w.icase) != pc {
				return wmNoMatch, 0, 0
			}
		}
		m := w.from(pi, ti)
		if m != wmNoMatch {
			if !slashes || m != wmAbortToStarStar {
				return m, 0, 0
			}
		} else if !slashes && t[ti] == '/' {
			return wmAbortToStarStar, 0, 0
		}
		ti++
	}
	return wmAbortAll, 0, 0
}

// slash is how far the text's next slash is from ti, -1 for none, and
// -2 once the lookup's matches are past wildSteps, each character looked
// at a step.
func (w *wild) slash(ti int) int {
	for i := ti; i < len(w.t); i++ {
		if w.step() {
			return -2
		}
		if w.t[i] == '/' {
			return i - ti
		}
	}
	return -1
}

// bracket matches the bracket expression at pi against tc, the text's
// character as compared, as git does: where the expression's closing ]
// is, and whether it matched; -1 for one that doesn't close, or names a
// class git doesn't know. Its own characters are compared as they are,
// and with icase a range also takes tc in upper case.
func bracket(p string, pi int, tc byte, icase bool) (int, bool) {
	pi++
	pc := at(p, pi)
	negated := pc == '!' || pc == '^'
	if negated {
		pi++
		pc = at(p, pi)
	}
	var prev byte
	matched := false
	for {
		switch {
		case pc == 0:
			return -1, false
		case pc == '\\':
			pi++
			pc = at(p, pi)
			if pc == 0 {
				return -1, false
			}
			matched = matched || tc == pc
		case pc == '-' && prev != 0 && at(p, pi+1) != 0 && at(p, pi+1) != ']':
			pi++
			pc = p[pi]
			if pc == '\\' {
				pi++
				pc = at(p, pi)
				if pc == 0 {
					return -1, false
				}
			}
			up := tc - ('a' - 'A')
			matched = matched || prev <= tc && tc <= pc || icase && isLower(tc) && prev <= up && up <= pc
			pc = 0
		case pc == '[' && at(p, pi+1) == ':':
			s := pi + 2
			e := s
			for at(p, e) != 0 && p[e] != ']' {
				e++
			}
			if at(p, e) == 0 {
				return -1, false
			}
			if e-s-1 < 0 || p[e-1] != ':' {
				// No class: a literal [, as git takes it.
				matched = matched || tc == '['
				pc = '['
				break
			}
			in, ok := inClass(p[s:e-1], tc, icase)
			if !ok {
				return -1, false
			}
			matched = matched || in
			pi = e
			pc = 0
		default:
			matched = matched || tc == pc
		}
		prev = pc
		pi++
		pc = at(p, pi)
		if pc == ']' {
			break
		}
	}
	return pi, matched != negated && tc != '/'
}

// inClass reports whether c is in the POSIX class name, as git's own
// character classes have it, and whether git knows the class; with icase,
// [:upper:] takes a lower-case letter too.
func inClass(name string, c byte, icase bool) (in, ok bool) {
	isDigit := '0' <= c && c <= '9'
	isAlpha := isLower(c) || isUpper(c)
	isSpace := c == ' ' || c == '\t' || c == '\n' || c == '\r'
	isPrint := c >= 0x20 && c <= 0x7e
	switch name {
	case "alnum":
		return isAlpha || isDigit, true
	case "alpha":
		return isAlpha, true
	case "blank":
		return c == ' ' || c == '\t', true
	case "cntrl":
		return c < 0x20 || c == 0x7f, true
	case "digit":
		return isDigit, true
	case "graph":
		return isPrint && !isSpace, true
	case "lower":
		return isLower(c), true
	case "print":
		return isPrint, true
	case "punct":
		return isPrint && !isSpace && !isAlpha && !isDigit, true
	case "space":
		return isSpace, true
	case "upper":
		return isUpper(c) || icase && isLower(c), true
	case "xdigit":
		return isDigit || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F', true
	}
	return false, false
}
