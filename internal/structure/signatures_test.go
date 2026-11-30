package structure

import (
	"go/ast"
	"slices"
	"strconv"
	"strings"
)

// verifiers are the standard library's functions that check a signature,
// by package.
func verifiers() map[string][]string {
	return map[string][]string{
		"crypto/ed25519": {"Verify", "VerifyWithOptions"},
		"crypto/rsa":     {"VerifyPKCS1v15", "VerifyPSS"},
		"crypto/ecdsa":   {"Verify", "VerifyASN1"},
	}
}

// certChecks are crypto/x509's methods that check a signature, matched by
// name alone, on any value, as no other code has methods of these names
// (a certificate's chain is Verify's, which checks a chain, not one of
// devvm's own signatures).
func certChecks() []string {
	return []string{"CheckSignature", "CheckSignatureFrom", "CheckCRLSignature"}
}

// blake2bPkg is minisign's prehash, which nothing but a minisign check
// needs.
const blake2bPkg = "golang.org/x/crypto/blake2b"

// checkSignatures: outside tests, r.signatureOwner's folder and those
// below it, and the files r.signatureFree lists, no code checks a
// signature itself: it calls none of verifiers' functions, imports none
// of their packages with a dot, calls no method named as certChecks'
// are, and doesn't import blake2b, so every minisign check, a release's two of three
// among them, goes through the owner, with its key's role, its kind and
// its trusted comment. A listed file that checks no signature fails too,
// so the list stays current. "" checks none.
func checkSignatures(m *module, r rules) []violation {
	if r.signatureOwner == "" {
		return nil
	}
	var vs []violation
	used := map[string]bool{}
	for _, f := range m.files {
		if f.test || f.dir == r.signatureOwner || strings.HasPrefix(f.dir, r.signatureOwner+"/") {
			continue
		}
		var found []ast.Node
		var what []string
		for _, imp := range f.ast.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == blake2bPkg {
				found, what = append(found, imp), append(what, "imports "+blake2bPkg)
			}
		}
		names := map[string][]string{}
		for p, fns := range verifiers() {
			switch n := importName(f, p); n {
			case "", "_":
			case ".":
				for _, imp := range f.ast.Imports {
					if v, err := strconv.Unquote(imp.Path.Value); err == nil && v == p {
						found, what = append(found, imp), append(what, "imports "+p+" with a dot")
					}
				}
			default:
				names[n] = fns
			}
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && slices.Contains(names[id.Name], sel.Sel.Name) {
				found, what = append(found, sel), append(what, "calls "+id.Name+"."+sel.Sel.Name)
			} else if slices.Contains(certChecks(), sel.Sel.Name) {
				found, what = append(found, sel), append(what, "calls "+sel.Sel.Name)
			}
			return true
		})
		if len(found) == 0 {
			continue
		}
		if _, free := r.signatureFree[f.name]; free {
			used[f.name] = true
			continue
		}
		for i, n := range found {
			vs = append(vs, violation{ruleOwners, m.pos(n), what[i] + ", checking a signature itself: check it with " + r.signatureOwner + ", which names the key's role and kind, or list the file in signatureFree with why"})
		}
	}
	for name := range r.signatureFree {
		if !used[name] {
			vs = append(vs, violation{ruleOwners, name, "is in signatureFree but checks no signature: take it out"})
		}
	}
	return vs
}

// signatureCases: checkSignatures' failures and what it leaves alone.
func signatureCases() []ruleCase {
	r := rules{signatureOwner: "internal/minisign"}
	free := rules{signatureOwner: "internal/minisign", signatureFree: map[string]string{"internal/ubuntu/pgp.go": "x"}}
	ed := "package x\n\nimport \"crypto/ed25519\"\n\nfunc f(k ed25519.PublicKey, m, s []byte) bool { return ed25519.Verify(k, m, s) }\n"
	return []ruleCase{
		{
			name:  "ed25519.Verify outside the owner",
			files: map[string]string{"internal/upgrade/a.go": ed},
			r:     r, want: &want{ruleOwners, "calls ed25519.Verify, checking a signature itself"},
		},
		{
			name:  "rsa.VerifyPKCS1v15, its import renamed",
			files: map[string]string{"internal/x/a.go": "package x\n\nimport (\n\t\"crypto\"\n\tr \"crypto/rsa\"\n)\n\nfunc f(k *r.PublicKey, h, s []byte) error { return r.VerifyPKCS1v15(k, crypto.SHA256, h, s) }\n"},
			r:     r, want: &want{ruleOwners, "calls r.VerifyPKCS1v15"},
		},
		{
			name:  "ecdsa.VerifyASN1",
			files: map[string]string{"internal/x/a.go": "package x\n\nimport \"crypto/ecdsa\"\n\nfunc f() { _ =ecdsa.VerifyASN1 }\n"},
			r:     r, want: &want{ruleOwners, "calls ecdsa.VerifyASN1"},
		},
		{
			name:  "blake2b imported outside the owner",
			files: map[string]string{"internal/x/a.go": "package x\n\nimport \"golang.org/x/crypto/blake2b\"\n\nfunc f() { _ =blake2b.Sum512 }\n"},
			r:     r, want: &want{ruleOwners, "imports golang.org/x/crypto/blake2b"},
		},
		{
			name:  "a listed file that checks none",
			files: map[string]string{"internal/ubuntu/pgp.go": "package ubuntu\n"},
			r:     free, want: &want{ruleOwners, "is in signatureFree but checks no signature"},
		},
		{
			name:  "a verifier's package imported with a dot",
			files: map[string]string{"internal/x/a.go": "package x\n\nimport . \"crypto/ed25519\"\n\nfunc f(k PublicKey, m, s []byte) bool { return Verify(k, m, s) }\n"},
			r:     r, want: &want{ruleOwners, "imports crypto/ed25519 with a dot"},
		},
		{
			name:  "a certificate's signature checked",
			files: map[string]string{"internal/x/a.go": "package x\n\nimport \"crypto/x509\"\n\nfunc f(c, p *x509.Certificate) error { return c.CheckSignatureFrom(p) }\n"},
			r:     r, want: &want{ruleOwners, "calls CheckSignatureFrom"},
		},
		{
			name:  "a folder whose name starts with the owner's",
			files: map[string]string{"internal/minisignish/a.go": ed},
			r:     r, want: &want{ruleOwners, "calls ed25519.Verify"},
		},
		{
			name: "the owner, the folder below it, a listed file, a test, and making keys",
			files: map[string]string{
				"internal/minisign/m.go":              ed,
				"internal/minisign/minisigntest/t.go": "package minisigntest\n\nimport \"golang.org/x/crypto/blake2b\"\n\nfunc f() { _ =blake2b.Sum512 }\n",
				"internal/ubuntu/pgp.go":              "package ubuntu\n\nimport \"crypto/rsa\"\n\nfunc f() { _ =rsa.VerifyPSS }\n",
				"internal/upgrade/a_test.go":          ed,
				"internal/trust/ca.go":                "package trust\n\nimport \"crypto/ecdsa\"\n\nfunc f() { _ =ecdsa.GenerateKey }\n",
			},
			r: free,
		},
	}
}
