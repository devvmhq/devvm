package structure

import "go/ast"

// ruleMirrors is checkMirrors's name, as its failures start.
const ruleMirrors = "mirrored-clients"

// mirroredClients finds a file's functions, by siteName, that make an
// HTTP client which may go through the user's mirrors: a fetch.NewClient
// whose Net isn't written there as the zero one, fetch.Net{}.
func mirroredClients(m *module) func(srcFile) map[string]drop {
	return func(f srcFile) map[string]drop {
		pkg := importName(f, m.path+"/internal/fetch")
		if pkg == "" {
			return nil
		}
		return sitesWhere(f, func(n ast.Node) string {
			call, ok := n.(*ast.CallExpr)
			if !ok || callName(call) != pkg+".NewClient" || len(call.Args) == 0 {
				return ""
			}
			if lit, ok := call.Args[0].(*ast.CompositeLit); ok && len(lit.Elts) == 0 {
				if t, ok := lit.Type.(*ast.SelectorExpr); ok && t.Sel.Name == "Net" {
					return ""
				}
			}
			return "makes a client that may go through a mirror"
		})
	}
}

// checkMirrors: outside tests, each HTTP client takes the zero fetch.Net,
// so it never goes through config.toml's [mirrors], but one made in a
// function that mirrorSites lists, with what checks all it downloads; a
// listed function that makes none fails.
func checkMirrors(m *module, r rules) []violation {
	return siteRule{
		ruleMirrors, "mirrorSites", r.mirrorSites, mirroredClients(m),
		"give it fetch.Net{}", "no client that may go through a mirror",
	}.check(m)
}

// devvmMirrorSites are the functions whose clients may go through the
// user's mirrors, each with what checks every file they download, which a
// mirror doesn't choose.
func devvmMirrorSites() map[string]string {
	return map[string]string{
		"internal/build/published.go: PublishedBases.client": "the published base: two of three base keys sign its index, which has each file's SHA-256, and what this machine accepted refuses an older one",
		"internal/ubuntu/ubuntu.go: newClient":               "Ubuntu's listing, checksums, snapshots and lists: its image key and its archive key sign each, and a date bounds it",
		"internal/ubuntu/ubuntu.go: NewImageClient":          "Ubuntu's cloud image: the SHA-256 its signed checksums gave",
		"internal/upgrade/source.go: NewSource":              "devvm's releases: two of three release keys sign SHA256SUMS, which has the archive's SHA-256",
	}
}

// mirrorsDoc is mirrored-clients' row of the checks on owners (ownerDocs).
func mirrorsDoc() ownerDoc {
	return ownerDoc{
		check:     "the structure test's `mirrored-clients`",
		owner:     "`internal/fetch`, whose `NewClient` takes a `Net` first: `config.toml`'s `[mirrors]`, or the zero `Net`, with which each request goes where it's asked. A client that isn't given a literal `fetch.Net{}` may go through a mirror, so it has to be one whose every download is checked by a signature or a SHA-256 that no mirror chooses. `Net` also refuses any request but a plain download to a mirror, whichever client makes it",
		elsewhere: "the functions `devvmMirrorSites` lists, each with what checks its downloads: `PublishedBases.client` in `internal/build/published.go`, `newClient` and `NewImageClient` in `internal/ubuntu/ubuntu.go`, and `NewSource` in `internal/upgrade/source.go`; and tests",
	}
}

// mirrorCases break and keep mirrored-clients.
func mirrorCases() []ruleCase {
	file := func(name, body string) map[string]string {
		return map[string]string{name: "package p\n\nimport web \"example.com/m/internal/fetch\"\n\n" + body}
	}
	const given = "func f(n web.Net) { _ = web.NewClient(n, 1, 2) }\n"
	listed := rules{mirrorSites: map[string]string{"internal/a/a.go: f": "a SHA-256 checks it"}}
	return []ruleCase{
		{
			name: "a client on a Net it's given, its import renamed", files: file("internal/a/a.go", given),
			want: &want{ruleMirrors, "makes a client that may go through a mirror: give it fetch.Net{}, or list internal/a/a.go: f in mirrorSites"},
		},
		{
			name: "a client on a Net in a field", files: file("internal/a/a.go", "type T struct{ n web.Net }\n\nfunc (t T) f() { _ = web.NewClient(t.n, 1, 2) }\n"),
			want: &want{ruleMirrors, "list internal/a/a.go: T.f in mirrorSites"},
		},
		{name: "a client on the zero Net", files: file("internal/a/a.go", "func f() { _ = web.NewClient(web.Net{}, 1, 2) }\n")},
		{name: "a listed client", files: file("internal/a/a.go", given), r: listed},
		{
			name: "a listed function with none", files: file("internal/a/a.go", "func f() {}\n\nvar _ web.Net\n"), r: listed,
			want: &want{ruleMirrors, "internal/a/a.go: f has no client that may go through a mirror: take it out"},
		},
		{name: "a client in a test", files: file("internal/a/a_test.go", given)},
	}
}
