package cosign

import (
	"fmt"
	"regexp"
	"strings"
)

// The tap's formulas are Ruby that Homebrew runs, and Homebrew trusts the
// SHA-256s in them alone, so neither builder's container writes what the
// tap gets: the co-signer renders each formula itself from two signed
// inputs, the template in the tag's commit (Built.Formula), which the
// maintainer's tag signs, and SHA256SUMS, which two of three keys sign,
// as scripts/release.sh's formula function does. The rebuild's own
// formulas, which that function wrote in its container, must be the
// same bytes (compareBuild), so a difference between the two renderers
// is caught at the release that has one.

// formulaClass is formula name's Ruby class and the formula it conflicts
// with, as release.sh's formula function names them.
func formulaClass(name string) ([2]string, bool) {
	switch name {
	case "devvm":
		return [2]string{"Devvm", "devvmhq/tap/devvm-rc"}, true
	case "devvm-rc":
		return [2]string{"DevvmRc", "devvmhq/tap/devvm"}, true
	}
	return [2]string{}, false
}

// placeholder is a template's @NAME@ that's still there.
var placeholder = regexp.MustCompile(`@[A-Z0-9_]+@`)

// renderFormula is the formula name (devvm or devvm-rc) for release v of
// repo, from template and m, v's SHA256SUMS: each line that isn't a
// comment gets the class, the conflicting formula, and each platform's
// archive's URL and SHA-256, and a placeholder left, or an archive
// SHA256SUMS doesn't list, is an error.
func renderFormula(template []byte, name, repo string, v version, m Manifest) ([]byte, error) {
	class, ok := formulaClass(name)
	if !ok {
		return nil, fmt.Errorf("no formula %s", name)
	}
	base := "https://github.com/" + repo + "/releases/download/v" + v.raw
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(string(template), "\n"), "\n") {
		if !strings.HasPrefix(line, "#") {
			line = strings.ReplaceAll(strings.ReplaceAll(line, "@CLASS@", class[0]), "@CONFLICTS@", class[1])
			for _, osName := range []string{"darwin", "linux"} {
				for _, arch := range []string{"arm64", "amd64"} {
					p := strings.ToUpper(osName + "_" + arch)
					archive := "devvm-" + v.raw + "-" + osName + "-" + arch + ".tar.gz"
					if strings.Contains(line, "@SHA256_"+p+"@") {
						sum, listed := m.Files[archive]
						if !listed {
							return nil, fmt.Errorf("the formula %s needs %s, which %s doesn't list", name, archive, m.Name)
						}
						line = strings.ReplaceAll(line, "@SHA256_"+p+"@", sum)
					}
					line = strings.ReplaceAll(line, "@URL_"+p+"@", base+"/"+archive)
				}
			}
			if placeholder.MatchString(line) {
				return nil, fmt.Errorf("the formula %s has a placeholder left: %s", name, line)
			}
		}
		b.WriteString(line + "\n")
	}
	return []byte(b.String()), nil
}

// releaseNotes is the entry for v in changelog, CHANGELOG.md, as
// scripts/publish.sh takes it: the lines after "## <v>" up to the next
// "## ", without the blank lines at either end; an error when there's
// none.
func releaseNotes(changelog []byte, v string) (string, error) {
	var b strings.Builder
	on, started, blank := false, false, 0
	for _, line := range strings.Split(string(changelog), "\n") {
		if line == "## "+v {
			on = true
			continue
		}
		if !on {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			break
		}
		if strings.TrimSpace(line) == "" {
			blank++
			continue
		}
		if started {
			b.WriteString(strings.Repeat("\n", blank))
		}
		b.WriteString(line + "\n")
		started, blank = true, 0
	}
	if !started {
		return "", fmt.Errorf("CHANGELOG.md has no entry ## %s", v)
	}
	return b.String(), nil
}
