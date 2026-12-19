package agentlogin

// Agents' settings files copied into VMs (Codex's config.toml, opencode's
// opencode.json, Claude Code's settings.json) can hold keys: an MCP server's headers or env, a
// provider's apiKey. The proxy can't put those in (it only knows the logins), so the VM's copy gets
// "devvm-redacted" for every value whose key looks like a secret's, every value of an env or headers
// table, and the secrets in arguments, URLs and free text (scrubArgs, scrubURL, scrubText), as
// ~/.claude.json's MCP servers get. Each file is parsed whole, and one that doesn't parse is refused: no line reaches the VM
// unread.
//
// What's kept although its key matches: values that point elsewhere rather than hold a secret (an
// env var's name, {env:X} or ${X}, a path), and non-strings.

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/devvmhq/devvm/internal/agents"
)

var (
	// The key names: *key*, *token*, *secret*, *password*, Authorization (any case).
	redactName = regexp.MustCompile(`(?i)(key|token|secret|passw|^authorization$|^proxy-authorization$|^cookie$)`)
	envName    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	envRef     = regexp.MustCompile(`^(\{(env|file):[^}]*\}|\$\{?[A-Za-z_][A-Za-z0-9_]*\}?)$`)
	// A switch or a port, kept in env tables: true, false or a number of at most five digits.
	plainValue = regexp.MustCompile(`^(?i:true|false|[0-9]{1,5})$`)
	// A setting's word, such as off, name-only or allow: lower-case letters and dashes alone.
	settingWord = regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`)
	// An env variable whose name says it holds a credential, or headers, wherever it is: its
	// value goes whole, a URL too. TOKEN only as a word, as MAX_OUTPUT_TOKENS counts model tokens.
	credName = regexp.MustCompile(`(?i)(key|token($|_)|secret|pass|auth|credential|cookie|header)`)
	// Claude Code's own configuration variables (code.claude.com/docs/en/env-vars), which its
	// settings.json's env keeps unless credName matches: the model's, CLAUDE_CODE_*, DISABLE_*,
	// MAX_* and *_TIMEOUT_MS.
	claudeEnv = regexp.MustCompile(`^(ANTHROPIC_(MODEL|SMALL_FAST_MODEL|DEFAULT_[A-Z0-9]+_MODEL|CUSTOM_MODEL_OPTION)(_[A-Z0-9_]+)?|` +
		`CLAUDE_CODE_[A-Z0-9_]+|DISABLE_[A-Z0-9_]+|MAX_[A-Z0-9_]+|[A-Z0-9_]+_TIMEOUT_MS)$`)
)

// agentSetting: the value at path, under key k, is one of Claude Code's configuration variables in
// its settings' top-level env (claudeEnv), and its name doesn't say it's a credential (credName).
func agentSetting(path, k string) bool {
	return path == "env."+k && claudeEnv.MatchString(k) && !credName.MatchString(k)
}

// RedactMark is what the VM's copy holds in place of a secret.
const RedactMark = "devvm-redacted"

// redactKeep: a value that names where a secret is rather than holding it.
func redactKeep(v string) bool {
	switch {
	case v == "" || v == RedactMark:
		return true
	case envName.MatchString(v): // an env var's name (Codex's env_key)
		return true
	case envRef.MatchString(v):
		return true
	case strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~/") || strings.HasPrefix(v, "./"):
		return true // a path: a helper command or a key file the VM doesn't have
	}
	return false
}

// wholeTable: a table, at path under key k, every string value of which is a secret's, such as an
// MCP server's env or headers.
func wholeTable(path, k string) bool {
	switch strings.ToLower(k) {
	case "env", "environment", "headers", "http_headers":
		return true
	case "set": // Codex's [shell_environment_policy] set = { VAR = "value" }
		return path == "shell_environment_policy.set" || strings.HasSuffix(path, ".shell_environment_policy.set")
	}
	return false
}

// Redact returns an agent's settings file, format "json" (JSONC too, written back as JSON) or
// "toml" (written back without its comments), with its secrets replaced by "devvm-redacted", and
// the replaced values' paths, sorted. A file that doesn't parse is an error: it's refused rather
// than copied unread.
func Redact(format string, data []byte) ([]byte, []string, error) {
	out, r, err := takeOut(format, data)
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(r.paths)
	return out, r.paths, nil
}

// takeOut is Redact, with what it replaced.
func takeOut(format string, data []byte) ([]byte, *redaction, error) {
	v, err := decode(format, data)
	if err != nil {
		return nil, nil, err
	}
	var r redaction
	r.names, r.values = agents.NameTables()
	v = r.value(v, "", nil, "", false)
	if r.size > maxPaths {
		return nil, nil, errManySecrets
	}
	out, err := encode(format, v)
	if err != nil {
		return nil, nil, err
	}
	return out, &r, nil
}

// maxPaths is the most bytes of paths that a redaction keeps, and that the values of a TOML file may
// have together (tomlTooNested): past it, the file is refused.
const maxPaths = 4 << 20

// errManySecrets is Redact's error for a file past maxPaths.
var errManySecrets = errors.New("more secrets than devvm can name")

// replaced keeps path, a value's that r replaced.
func (r *redaction) replaced(path string) {
	if r.size += len(path); r.size <= maxPaths {
		r.paths = append(r.paths, path)
	}
}

// Secret reports whether data, a settings file in format, holds what Redact takes out, or doesn't
// parse in it and Keys finds a key in its text.
func Secret(format string, data []byte) bool {
	if format != "" {
		if _, paths, err := Redact(format, data); err == nil {
			return len(paths) > 0
		}
	}
	return len(Keys("", data)) > 0
}

// envLine is a NAME=VALUE line of a .env file, the value as it's written (envValue).
var envLine = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)

// envValue is a .env file's value without its quotes, or without the comment after it.
func envValue(v string) string {
	if v != "" && (v[0] == '"' || v[0] == '\'') {
		in, _, _ := strings.Cut(v[1:], v[:1])
		return in
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// keyish are names that hold "key", or another of credName's words, but are no credential's: keywords,
// keybinds, keymap, a hotkey, a database's primary_key, or the path of a key's file.
var keyish = regexp.MustCompile(`(?i:^key(word|bind|map|board)|(^|[_-])(hot|short(cut)?|leader)[_-]?key$|_(path|file|dir)$)|^(primary|foreign)_key$`)

// notKey are values that stand for a key, name one to press, or end with a variable in a key's place:
// your-api-key-here, <token>, ctrl+x, ${TOKEN:-}, Bearer $TOKEN.
var notKey = regexp.MustCompile(`(?i:^(<.*>|x{3,}|\.{3,}|\*{3,}|(your|insert|replace|example|changeme|placeholder)([-_ ][a-z]+)*|` +
	`((ctrl|control|cmd|command|alt|option|shift|super|meta|leader|mod)[+-])+([a-z]|f[0-9]+|enter|space|tab|esc|up|down|left|right|\W))$)|` +
	`(^|\s)(\$\{[^}]*\}|\$[A-Z_][A-Z0-9_]*)$`)

// password are names of a password's that credName lacks: MYSQL_PWD.
var password = regexp.MustCompile(`(?i)(^|[_-])pwd($|[_-])`)

// author is the name of who wrote something, such as GIT_AUTHOR_NAME's, which credName's auth finds.
var author = regexp.MustCompile(`(?i)authors?(_|$)`)

// bearer is an Authorization header's scheme, before its key.
var bearer = regexp.MustCompile(`(?i)^(?:bearer|basic|token)\s+`)

// textKey finds a key in a line of a file in no format Redact reads, beside envLine's: a value after a
// credential's name and = or :, in an .npmrc or YAML, or a .netrc's password, which has no name here.
var textKey = regexp.MustCompile(`(?i)(?:([A-Za-z0-9_-]*(?:key|token|secret|passw(?:or)?d|credentials?|auth))["']?\s*[=:]\s*|^\s*(?:machine\s+\S+\s+)?(?:login\s+\S+\s+)?password\s+)["']?([^\s"',;]{8,})`)

// pemKey is the line before a private key's own.
var pemKey = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// isKey reports whether v, a value Redact takes out, under the name k, is a key rather than another
// value of a table of secrets, such as an env's NODE_OPTIONS or a Content-Type header, which Redact
// takes out as it can't tell: its name is a credential's, or it looks like a key. A command that
// prints one isn't. It's a guess, to find copies of a file or a key by: what a VM's copy of a settings
// file holds never rests on it, but on Redact.
func isKey(k, v string) bool {
	if redactKeep(v) || plainValue.MatchString(v) || notKey.MatchString(v) || strings.Contains(v, "$(") || strings.HasPrefix(v, "`") {
		return false
	}
	named := !keyish.MatchString(k) && (credName.MatchString(author.ReplaceAllString(k, "")) || password.MatchString(k))
	return named || secretShape.MatchString(v) || secretLike(v) && !strings.HasPrefix(v, "-")
}

// take adds the keys in s, which the VM's copy holds as out, to the keys: the key alone, without the
// text around it, as it's what another file would hold. That's each credential in it (credentials),
// or what RedactMark stands for in out, without a header's scheme.
func (r *redaction) take(s, out string) {
	keys := credentials(s)
	if before, after, ok := strings.Cut(out, RedactMark); len(keys) == 0 && ok &&
		strings.HasPrefix(s, before) && strings.HasSuffix(s[len(before):], after) {
		keys = []string{bearer.ReplaceAllString(strings.TrimSuffix(s[len(before):], after), "")}
	}
	r.taken = append(r.taken, keys...)
}

// credentials are the keys in s that tell themselves by where they are: in a URL, as its password,
// its user alone, or a value or folder that scrubURL takes out, after a Bearer or Basic, or with a
// known key's shape.
func credentials(s string) []string {
	var keys []string
	for _, raw := range urlInText.FindAllString(s, -1) {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if pass, ok := u.User.Password(); ok && pass != "" {
			keys = append(keys, pass)
		} else if name := u.User.Username(); secretLike(name) {
			keys = append(keys, name)
		}
		q := u.Query()
		for _, k := range slices.Sorted(maps.Keys(q)) {
			for _, v := range q[k] {
				if v != "" && (secretName.MatchString(k) || secretLike(v)) {
					keys = append(keys, v)
				}
			}
		}
		for seg := range strings.SplitSeq(u.Path, "/") {
			if secretLike(seg) {
				keys = append(keys, seg)
			}
		}
	}
	for _, m := range schemeInText.FindAllStringSubmatch(s, -1) {
		if strings.ContainsAny(m[1], "0123456789+/=") && !strings.HasPrefix(m[1], "/") && !strings.HasPrefix(m[1], "~/") {
			keys = append(keys, m[1])
		}
	}
	for _, m := range shapeInText.FindAllStringSubmatch(s, -1) {
		keys = append(keys, strings.TrimPrefix(m[0], m[1]))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// Keys returns the keys in data, an agent's settings file, each without the text around it (take):
// in the values that Redact takes out and that are keys (isKey), and those it scrubs one out of. For
// a file of another format (""), such as a .env, or one that doesn't parse, it's those in its lines.
func Keys(format string, data []byte) []string {
	if format != "" {
		if _, r, err := takeOut(format, data); err == nil {
			return r.taken
		}
	}
	var r redaction
	pem := false // the line after pemKey, the key's first
	for line := range strings.Lines(string(data)) {
		m, t := envLine.FindStringSubmatch(line), textKey.FindStringSubmatch(line)
		if m != nil {
			m[2] = envValue(m[2])
		}
		switch {
		case pem:
			r.take(strings.TrimSpace(line), RedactMark)
		case m != nil && isKey(m[1], m[2]):
			r.take(m[2], RedactMark)
		case m == nil && t != nil && strings.ContainsAny(t[2], "0123456789") && isKey(cmp.Or(t[1], "password"), t[2]):
			r.take(t[2], RedactMark) // with a digit, as a word of prose or code has none
		default:
			r.taken = append(r.taken, credentials(line)...)
		}
		pem = pemKey.MatchString(line)
	}
	return r.taken
}

// redaction is one file's: the paths of the values it replaced, the keys among them as they were
// (taken, for Keys alone), and the tables whose keys are names you choose (agents.NameTables).
type redaction struct {
	paths, taken  []string
	size          int // the bytes of every path it replaced (replaced)
	names, values [][]string
}

// named reports how the keys of the table at keys, its parents' keys from the file's top, are
// judged: as names when what's under them is a table (tables), such as an MCP server's, or a
// table or a setting's word (values), such as a skill's off (settingWord), while any other value is still judged by its key. A name doesn't make what's
// under it a secret, as a secret-looking key does, though the fields of a table under it are
// judged as anywhere else, and a name that's a table of secrets' key, such as env, still makes it
// one (wholeTable): a server named env loses its settings rather than a real env keeping its
// secrets. A * stands for any key but a list's.
func (r *redaction) named(keys []string) (tables, values bool) {
	at := func(p []string) bool {
		if len(p) != len(keys) {
			return false
		}
		for i, s := range p {
			if (s != "*" || keys[i] == "[]") && s != keys[i] {
				return false
			}
		}
		return true
	}
	return slices.ContainsFunc(r.names, at), slices.ContainsFunc(r.values, at)
}

func joinPath(path, k string) string {
	if path == "" {
		return k
	}
	return path + "." + k
}

// value returns v, at path (key k of its parent, and keys from the file's top), with its
// secrets taken out. secret: every string in v is one, as v is under a
// secret-looking key or in a table of secrets (secretIn).
func (r *redaction) value(v any, path string, keys []string, k string, secret bool) any {
	switch t := v.(type) {
	case string:
		return r.str(t, path, k, secret)
	case map[string]any:
		tables, values := r.named(keys)
		for ck, x := range t {
			_, table := x.(map[string]any)
			in := secretIn(path, k, ck, x)
			if word, _ := x.(string); (tables || values) && table || values && settingWord.MatchString(word) {
				in = !table && wholeTable(path, k) // a name you chose (named)
			}
			t[ck] = r.value(x, joinPath(path, ck), append(slices.Clip(keys), ck), ck, secret || in)
		}
	case []map[string]any: // TOML's [[tables]]
		for i, x := range t {
			r.value(x, fmt.Sprintf("%s[%d]", path, i), append(slices.Clip(keys), "[]"), k, secret)
		}
	case []any:
		return r.list(t, path, keys, k, secret)
	}
	return v
}

// secretIn: x, under key ck of the table at path (its parent's key k), is a secret, or a table or a
// list of them. A table is when it's under a secret-looking key, but key bindings (opencode's
// keybinds), and every value of a table of secrets (wholeTable) is one.
func secretIn(path, k, ck string, x any) bool {
	if _, ok := x.(map[string]any); ok {
		name := strings.ToLower(ck)
		return redactName.MatchString(ck) && !strings.Contains(name, "keybind") && !strings.Contains(name, "keymap")
	}
	return redactName.MatchString(ck) || wholeTable(path, k)
}

// str returns s, at path under key k, as the VM's copy holds it. A URL in a table of secrets, such
// as an env's base URL, is only scrubbed; under a secret-looking key it goes whole. Claude Code's
// configuration variables stay (agentSetting). In free text, such as a hook's command, only the
// keys and credentials go (scrubText).
func (r *redaction) str(s, path, k string, secret bool) string {
	isURL := strings.Contains(s, "://")
	named := redactName.MatchString(k) || credName.MatchString(k)
	keep := redactKeep(s) || plainValue.MatchString(s) || (isURL && !named) || agentSetting(path, k)
	if (secret && !keep) || secretShape.MatchString(s) { // a known key's shape, wherever it is
		r.replaced(path)
		if isKey(k, s) {
			r.take(s, RedactMark)
		}
		return RedactMark
	}
	out := s
	if isURL && !strings.ContainsFunc(s, unicode.IsSpace) { // else text holding URLs (scrubText)
		out = scrubURL(out)
	}
	if out = scrubText(out); out != s {
		r.replaced(path)
		r.take(s, out)
	}
	return out
}

// list returns l, at path: every string in it replaced when they're secrets, else as arguments
// are (scrubArgs); the tables and lists in it each checked.
func (r *redaction) list(l []any, path string, keys []string, k string, secret bool) []any {
	changed, was := false, slices.Clone(l)
	for i, x := range l {
		s, ok := x.(string)
		if !ok || !secret {
			continue
		}
		if !redactKeep(s) {
			l[i], changed = RedactMark, true
		} else if t := scrubText(s); t != s {
			l[i], changed = t, true
		}
	}
	if !secret {
		if out, ok := scrubList(l); ok {
			l, changed = out, true
		}
	}
	if changed {
		r.replaced(path)
		for i, x := range was {
			// What isn't in a table of secrets was told by its argument's name, or its look.
			if s, ok := x.(string); ok && l[i] != x && (!secret || isKey(k, s)) {
				out, _ := l[i].(string)
				r.take(s, out)
			}
		}
	}
	for i, x := range l {
		if _, ok := x.(string); !ok {
			l[i] = r.value(x, fmt.Sprintf("%s[%d]", path, i), append(slices.Clip(keys), "[]"), k, secret)
		}
	}
	return l
}
