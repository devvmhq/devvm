package hostgit

import (
	"context"
	"regexp"
	"strings"
)

// ResolvedURLs are urls as git resolves them (git remote get-url does):
// with the url.*.insteadOf of cfg, a repo's own config, never a file it
// includes, and of yours (Resolver). A URL it can't resolve stays as it
// is.
func ResolvedURLs(ctx context.Context, cfg []byte, urls []string) []string {
	out, _ := ConfigOf(ctx, cfg, "--null", "--get-regexp", rewriteKeys)
	var repo [][2]string
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if key, value, ok := strings.Cut(rec, "\n"); ok {
			repo = append(repo, [2]string{key, value})
		}
	}
	return NewResolver(ctx, repo).URLs(ctx, urls)
}

// Resolver resolves a repo's remotes' URLs as git does, with the url.*
// rewrites, insteadOf and pushInsteadOf, of your system and global config
// files (userConfig; never a file they include) and then the repo's own,
// in the order git reads them, each given to git ls-remote --get-url as the
// command's own settings: it reaches nothing, and git reads no repo's
// config. Each URL it resolves is one git.
type Resolver struct {
	fetch, push [][2]string
}

// NewResolver is the Resolver of a repo whose own config's url.* rewrites
// are repo, each a key as git config --list writes it and its value, in
// the config's order; any other key is left out.
func NewResolver(ctx context.Context, repo [][2]string) *Resolver {
	r := &Resolver{}
	files, _ := userConfig(ctx, nil)
	var all [][2]string
	for _, f := range files {
		for _, e := range f.entries {
			if e.Valued {
				all = append(all, [2]string{e.Key, e.Value})
			}
		}
	}
	for _, kv := range append(all, repo...) {
		switch {
		case insteadOfKey.MatchString(kv[0]):
			r.fetch = append(r.fetch, kv)
		case pushInsteadOfKey.MatchString(kv[0]):
			// git ls-remote --get-url applies insteadOf alone, so a
			// pushInsteadOf goes as an insteadOf whose base starts with
			// pushMark, and a URL it rewrote starts with it.
			base := strings.TrimSuffix(strings.TrimPrefix(kv[0], "url."), ".pushinsteadof")
			r.push = append(r.push, [2]string{"url." + pushMark + base + ".insteadof", kv[1]})
		}
	}
	return r
}

// URLs are urls with url.*.insteadOf applied, as git remote get-url gives
// a remote's. A URL git can't resolve stays as it is.
func (r *Resolver) URLs(ctx context.Context, urls []string) []string {
	return resolve(ctx, r.fetch, urls)
}

// HasPushRules reports whether any url.*.pushInsteadOf applies, so
// PushURLs runs git for a remote with no push URL.
func (r *Resolver) HasPushRules() bool { return len(r.push) > 0 }

// PushURLs are the URLs git pushes a remote to, as git remote get-url
// --push --all gives them, from its URLs (urls, and fetched, those URLs as
// URLs resolved them) and its push URLs (pushurls): the push URLs with
// url.*.insteadOf applied; with none, each URL that a url.*.pushInsteadOf
// rewrites, rewritten by that alone; with none of those either, fetched.
// A URL that starts as pushMark does is no rewrite of one.
func (r *Resolver) PushURLs(ctx context.Context, urls, fetched, pushurls []string) []string {
	if len(pushurls) > 0 {
		return r.URLs(ctx, pushurls)
	}
	if len(r.push) == 0 {
		return fetched
	}
	// One that starts as pushMark does already is no rewrite of one.
	var plain []string
	for _, u := range urls {
		if !strings.HasPrefix(u, pushMark) {
			plain = append(plain, u)
		}
	}
	var pushes []string
	for _, got := range resolve(ctx, r.push, plain) {
		if u, ok := strings.CutPrefix(got, pushMark); ok {
			pushes = append(pushes, u)
		}
	}
	if len(pushes) == 0 {
		return fetched
	}
	return pushes
}

// pushMark starts the base of each rewrite a Resolver gives git for a
// url.*.pushInsteadOf: a control character, which no URL git rewrites
// starts with.
const pushMark = "\x01"

// resolve is urls as git ls-remote --get-url resolves each, with the
// rewrites kv, given as the command's own settings after hardened's. A URL
// it can't resolve stays as it is.
func resolve(ctx context.Context, kv [][2]string, urls []string) []string {
	// Passed as the command's pairs, never -c KEY=VALUE, as a URL in a key
	// can hold "=".
	kv = append(hardened(), kv...)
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

// rewriteKeys matches a url.*.insteadOf key and a url.*.pushInsteadOf one,
// as git config --list writes them; insteadOfKey and pushInsteadOfKey each
// alone.
const rewriteKeys = `^url\..*\.(push)?insteadof$`

var (
	insteadOfKey     = regexp.MustCompile(`^url\..*\.insteadof$`)
	pushInsteadOfKey = regexp.MustCompile(`^url\..*\.pushinsteadof$`)
)
