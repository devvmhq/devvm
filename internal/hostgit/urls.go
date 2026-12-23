package hostgit

import (
	"context"
	"regexp"
	"strings"
)

// ResolvedURLs are urls as git resolves them (git remote get-url does):
// with the url.*.insteadOf of cfg, a repo's own config, and of your
// global and system config (userInsteadOf), given to git ls-remote
// --get-url as the command's own settings, in the order git reads them;
// it reaches nothing, and git reads no repo's config. A URL it can't
// resolve stays as it is.
func ResolvedURLs(ctx context.Context, cfg []byte, urls []string) []string {
	// Passed as the command's pairs, never -c KEY=VALUE, as a URL in a key
	// can hold "=".
	kv := hardened()
	add := func(out []byte) {
		for rec := range strings.SplitSeq(string(out), "\x00") {
			if key, value, ok := strings.Cut(rec, "\n"); ok {
				kv = append(kv, [2]string{key, value})
			}
		}
	}
	kv = append(kv, userInsteadOf(ctx)...)
	out, _ := ConfigOf(ctx, cfg, "--null", "--get-regexp", insteadOf)
	add(out)
	resolved := make([]string, 0, len(urls))
	for _, u := range urls {
		got, err := command(readLimited(ctx), kv, []string{"ls-remote", "--get-url", "--", u}).Output()
		if s := strings.TrimSpace(string(got)); err == nil && s != "" {
			u = s
		}
		resolved = append(resolved, u)
	}
	return resolved
}

// insteadOf matches a url.*.insteadOf key.
const insteadOf = `^url\..*\.insteadof$`

// userInsteadOf is your url.*.insteadOf, of your system and global config
// (userConfig), as config pairs, in the order git reads them, the
// system's first, as the first of two rewrites for the same prefix is
// git's.
func userInsteadOf(ctx context.Context) [][2]string {
	var kv [][2]string
	files, _ := userConfig(ctx, nil)
	for _, f := range files {
		for _, e := range f.entries {
			if e.Valued && insteadOfKey.MatchString(e.Key) {
				kv = append(kv, [2]string{e.Key, e.Value})
			}
		}
	}
	return kv
}

// insteadOfKey matches a url.*.insteadOf key as git config --list writes
// it (insteadOf).
var insteadOfKey = regexp.MustCompile(insteadOf)
