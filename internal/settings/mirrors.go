package settings

import (
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/agents"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/proxy"
)

// KeyMirrors is config.toml's table of mirrors: a host, and the address of
// the mirror that stands for it.
const KeyMirrors = "mirrors"

// signedArchive reports whether host's mirror may be at an http:// address,
// as ubuntu-mirror may: Ubuntu's archives and its snapshot service, where
// Ubuntu's archive key signs the lists that everything else is checked by.
func signedArchive(host string) bool {
	switch host {
	case "archive.ubuntu.com", "ports.ubuntu.com", "security.ubuntu.com", "snapshot.ubuntu.com":
		return true
	}
	return false
}

// Net is how devvm's own downloads on this machine reach the network:
// through config.toml's [mirrors], or the zero Net when it sets none. One
// that can't be read fails each download (fetch.BrokenNet) rather than
// this, so a command that downloads nothing still runs.
func Net(d paths.Dirs) fetch.Net {
	cf, err := decodeConfig(d.ConfigFile())
	if err != nil {
		return fetch.BrokenNet(err)
	}
	table, _, err := readMirrors(cf.Mirrors.hosts)
	if err != nil {
		return fetch.BrokenNet(err) // decodeConfig checked it: never
	}
	n, err := fetch.NewNet(table, hostForm)
	if err != nil {
		return fetch.BrokenNet(err)
	}
	return n
}

// hostForm is a host in the one form [mirrors] compares it in.
func hostForm(host string) string { return proxy.NormHost(host).String() }

// readMirrors reads [mirrors] as TOML decoded it: each host in hostForm
// with its mirror's address. It refuses the first entry, by the host as
// it's written, that names no host or one twice, whose host devvm sends a
// login or a key to, whose address devvm can't use, or whose mirror is
// itself on a host of the table, where a redirect would go round; key is
// that entry's, as config.toml names it.
func readMirrors(written map[string]any) (table map[string]string, key string, err error) {
	table = map[string]string{}
	at := map[string]string{} // each mirror's own host
	entries := mirrorEntries("", written)
	logins := loginHosts()
	for _, e := range entries {
		h := proxy.NormHost(e.name)
		if _, isAddr := h.Addr(); isAddr || !h.OK() {
			return nil, e.key(), msg.MirrorHostInvalid(e.name)
		}
		if _, ok := table[h.String()]; ok {
			return nil, e.key(), msg.MirrorHostTwice(h.String())
		}
		if slices.Contains(logins, h.String()) {
			return nil, e.key(), msg.MirrorHostLogin(h.String())
		}
		address, ok := e.value.(string)
		u, isURL := serverURL(address)
		switch {
		case !ok || !isURL || strings.ContainsAny(address, "?#") || !proxy.NormHost(u.Hostname()).OK():
			return nil, e.key(), msg.MirrorAddressInvalid(h.String())
		case u.Scheme != "https" && !signedArchive(h.String()):
			return nil, e.key(), msg.MirrorNeedsHTTPS(h.String())
		}
		table[h.String()], at[h.String()] = address, hostForm(u.Hostname())
	}
	for _, e := range entries {
		h := hostForm(e.name)
		if _, ok := table[at[h]]; ok {
			return nil, e.key(), msg.MirrorLoops(at[h], h)
		}
	}
	return table, "", nil
}

// mirrorTable is [mirrors] as TOML decoded it, which readMirrors reads.
type mirrorTable struct{ hosts map[string]any }

// UnmarshalTOML refuses anything but a table: TOML itself passes over
// another value for a map without a word, and devvm would then go round
// the mirror it was meant to name.
func (t *mirrorTable) UnmarshalTOML(v any) error {
	hosts, ok := v.(map[string]any)
	if !ok {
		return errText("not a table of hosts and their mirrors: write [mirrors], then \"github.com\" = \"https://host/path\" on a line of its own")
	}
	t.hosts = hosts
	return nil
}

// A mirrorEntry is a line of [mirrors]: the host as it's written, and what
// it's set to.
type mirrorEntry struct {
	name  string
	value any
}

// key is e's key in config.toml.
func (e mirrorEntry) key() string { return KeyMirrors + "." + e.name }

// mirrorEntries are in's entries, sorted by their names, which start with
// prefix: TOML reads github.com = "…", without its quotes, as com in a
// table github, and either way of writing it names the one host. A table
// that's empty, or under a name with a dot of its own, as
// [mirrors."github.com"] is, isn't that: it's the host's value, which
// readMirrors refuses.
func mirrorEntries(prefix string, in map[string]any) []mirrorEntry {
	var out []mirrorEntry
	for k, v := range in {
		if t, ok := v.(map[string]any); ok && len(t) > 0 && !strings.Contains(k, ".") {
			out = append(out, mirrorEntries(prefix+k+".", t)...)
			continue
		}
		out = append(out, mirrorEntry{prefix + k, v})
	}
	slices.SortFunc(out, func(a, b mirrorEntry) int { return strings.Compare(a.name, b.name) })
	return out
}

// loginHosts are the hosts devvm sends an agent's login or a provider's
// API key to, which have no mirror: the providers' APIs and the agents'
// token endpoints.
func loginHosts() []string {
	var hosts []string
	for _, p := range agents.Providers {
		hosts = append(hosts, p.Hosts...)
	}
	for _, e := range agentlogin.Endpoints() {
		hosts = append(hosts, e.Host)
	}
	return hosts
}
