package vm

import (
	"context"
	"slices"

	"github.com/devvmhq/devvm/internal/hostgit"
)

// A --clone copy reads the repo's remotes once (remoteSet), from the
// records it reads of the repo's own config and its worktree's
// (configRecords, never an included file's), so what leaves a VM's refs
// out (vms) and what sends the remotes' URLs (readRemotes) see the same
// remotes, by git's names, dots and slashes included, and resolve each URL
// once. A VM that writes the config can give it any number of remotes,
// URLs and url.* rules, and git's resolving of each URL takes longer with
// each rule, so both are bounded: at most remoteURLsMax URLs resolved,
// each one git, for the whole copy, its submodules' and a workspace's
// other repos' included (urlBudget), as each repo's config is one a VM can
// write; and at most repoRulesMax of each repo's rules, of repoRulesBytes
// in all, past which none of its URLs is resolved.

// remoteURLsMax is the most URLs a copy resolves, each one git.
const remoteURLsMax = 1000

// urlBudget is how many more gits a copy may run to resolve URLs, which
// every repo it copies shares (target.urlBudget).
type urlBudget struct{ left int }

// newURLBudget is a copy's whole budget.
func newURLBudget() *urlBudget { return &urlBudget{left: remoteURLsMax} }

// urlBudget is the budget that every copy of t's command spends: its
// repo's, each submodule's and each of a workspace's repos.
func (t *target) urlBudget() *urlBudget {
	if t.urls == nil {
		t.urls = newURLBudget()
	}
	return t.urls
}

// repoRulesMax and repoRulesBytes are the most url.*.insteadOf and
// pushInsteadOf rules a remoteSet takes from the repo's config, and the
// most bytes of their keys and values: far past what a repo needs, and few
// enough that each git stays quick.
const (
	repoRulesMax   = 100
	repoRulesBytes = 16 << 10
)

// remoteSet is a repo's remotes as a copy reads them: each remote's URLs
// and push URLs, by name in the config's order, the repo's url.* rules,
// their Resolver with yours (nil when the repo's are past repoRulesMax or
// repoRulesBytes), each URL it resolved, and the copy's budget of gits.
type remoteSet struct {
	names    []string
	recs     map[string]*remoteRecs
	rules    [][2]string
	res      *hostgit.Resolver
	resolved map[string]string
	budget   *urlBudget
}

// remoteRecs are a remote's URLs and push URLs as its config gives them,
// in order, and whether one has no value (bad), which git refuses. An
// empty one clears the list so far, as git's docs say, so a later config
// can replace an earlier one's.
type remoteRecs struct {
	urls, pushurls []string
	bad            bool
}

// newRemoteSet is the remoteSet of a repo whose config's keys are recs,
// which spends budget, its copy's (nil for one of its own).
func newRemoteSet(ctx context.Context, recs []configRec, budget *urlBudget) *remoteSet {
	if budget == nil {
		budget = newURLBudget()
	}
	return (&remoteSet{budget: budget}).reread(ctx, recs)
}

// reread is the remoteSet of a repo whose config's keys are now recs,
// given s, the set an earlier read of it made (nil for none, with a budget
// of its own): when the repo's rules are still s's, each URL s resolved is
// resolved already, and each URL the new set resolves is s's too (they
// share what's resolved), so a config that hasn't changed costs no git
// again, however many times it's read again from s. It spends s's
// budget, so a copy runs at most remoteURLsMax in all, however the config
// changes between its reads.
func (s *remoteSet) reread(ctx context.Context, recs []configRec) *remoteSet {
	n := &remoteSet{recs: map[string]*remoteRecs{}, resolved: map[string]string{}, budget: newURLBudget()}
	if s != nil {
		n.budget = s.budget
	}
	size := 0
	for _, r := range recs {
		section, sub, name, ok := configKey(r.key)
		switch {
		case !ok:
		case section == "url" && !r.bare && (name == "insteadof" || name == "pushinsteadof"):
			n.rules = append(n.rules, [2]string{r.key, r.value})
			size += len(r.key) + len(r.value)
		case section == "remote" && (name == "url" || name == "pushurl"):
			n.add(sub, name, r)
		}
	}
	switch {
	case len(n.rules) > repoRulesMax || size > repoRulesBytes:
	case s != nil && s.res != nil && slices.Equal(s.rules, n.rules):
		n.res, n.resolved = s.res, s.resolved
	default:
		n.res = hostgit.NewResolver(ctx, n.rules)
	}
	return n
}

// add adds r, the remote sub's url or pushurl (name).
func (s *remoteSet) add(sub, name string, r configRec) {
	rr := s.recs[sub]
	if rr == nil {
		rr = &remoteRecs{}
		s.recs[sub] = rr
		s.names = append(s.names, sub)
	}
	list := &rr.urls
	if name == "pushurl" {
		list = &rr.pushurls
	}
	switch {
	case r.bare: // git refuses a URL with no value
		rr.bad = true
	case r.value == "":
		*list = nil
	default:
		*list = append(*list, r.value)
	}
}

// resolve is urls as git resolves them (the Resolver's URLs), each once
// for the whole set, and ok false when they can't be: the repo's rules
// are past their bound, or the URLs it hasn't resolved yet past what's
// left.
func (s *remoteSet) resolve(ctx context.Context, urls []string) ([]string, bool) {
	if s.res == nil {
		return nil, false
	}
	var todo []string
	for _, u := range urls {
		if _, done := s.resolved[u]; !done && !slices.Contains(todo, u) {
			todo = append(todo, u)
		}
	}
	if !s.take(len(todo)) {
		return nil, false
	}
	for i, got := range s.res.URLs(ctx, todo) {
		s.resolved[todo[i]] = got
	}
	out := make([]string, len(urls))
	for i, u := range urls {
		out[i] = s.resolved[u]
	}
	return out, true
}

// take takes n gits of what's left of the copy's budget, and reports
// whether there were that many.
func (s *remoteSet) take(n int) bool {
	if n > s.budget.left {
		return false
	}
	s.budget.left -= n
	return true
}

// fetchURLs are the remote name's URLs as git resolves them, and ok false
// for a remote with none, one with no value, or one whose URLs can't be
// resolved (resolve).
func (s *remoteSet) fetchURLs(ctx context.Context, name string) ([]string, bool) {
	rr := s.recs[name]
	if rr == nil || rr.bad || len(rr.urls) == 0 {
		return nil, false
	}
	return s.resolve(ctx, rr.urls)
}

// pushURLs are the remote name's push URLs as git push resolves them,
// from its URLs, fetch as resolved: its push URLs resolved (resolve);
// with none, those that a pushInsteadOf rewrites (the Resolver's
// PushURLs), one git for each URL; else fetch. ok is false when their
// gits are past what's left.
func (s *remoteSet) pushURLs(ctx context.Context, name string, fetch []string) ([]string, bool) {
	rr := s.recs[name]
	switch {
	case len(rr.pushurls) > 0:
		return s.resolve(ctx, rr.pushurls)
	case !s.res.HasPushRules():
		return fetch, true
	case !s.take(len(rr.urls)):
		return nil, false
	}
	return s.res.PushURLs(ctx, rr.urls, fetch, nil), true
}

// vms are the remote-tracking namespaces ("refs/remotes/NAME/") of the
// remotes any of whose URLs, as git resolves them, reaches a devvm VM
// (vmHost): another VM's work, which no seed sends; and of those with
// URLs that can't be resolved, which might. Their URLs don't go either
// (readRemotes). A remote with no URL reaches nothing.
func (s *remoteSet) vms(ctx context.Context) []string {
	var vms []string
	for _, name := range s.names {
		rr := s.recs[name]
		if rr.bad || len(rr.urls) == 0 {
			continue
		}
		fetch, ok := s.resolve(ctx, rr.urls)
		if !ok || slices.ContainsFunc(fetch, func(u string) bool { return vmHost(urlHost(u)) }) {
			vms = append(vms, "refs/remotes/"+name+"/")
		}
	}
	return vms
}

// vmRemotes are the repo at dir's remotes' vms, read now, from the same
// records as a copy's (configRecords), but read by devvm itself
// (gitrepo's Config and WorktreeConfig, each a regular file read through
// no link), so no git opens a file of a repo that devvm clone fetch or
// devvm rm reads, where a FIFO would hold it. Its URLs are resolved
// within budget, the command's (target.urlBudget), which each of its
// reads of each repo spends, so a VM that writes each repo's config can't
// make one command run more gits than a copy may. None when its config
// can't be read.
func vmRemotes(ctx context.Context, dir string, budget *urlBudget) []string {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return nil
	}
	defer func() { _ = r.Close() }()
	cfg, err := r.Config()
	if err != nil {
		return nil
	}
	recs, err := configList(hostgit.ConfigOf(ctx, cfg, "--null", "--list"))
	if err != nil {
		return nil
	}
	if gitBool(lastValue(recs, "extensions.worktreeconfig")) {
		wt, err := r.WorktreeConfig()
		if err != nil {
			return nil
		}
		more, err := configList(hostgit.ConfigOf(ctx, wt, "--null", "--list"))
		if err != nil {
			return nil
		}
		recs = append(recs, more...)
	}
	return newRemoteSet(ctx, recs, budget).vms(ctx)
}

// lastValue is the last value recs give key, "" for none.
func lastValue(recs []configRec, key string) string {
	v := ""
	for _, r := range recs {
		if r.key == key {
			v = r.value
		}
	}
	return v
}
