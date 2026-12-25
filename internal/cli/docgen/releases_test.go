package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The shape of the Releases section's own page, which the docs-voice
// skill's Release pages explains: one line that says what each release's
// page holds, then a list with one entry for each release page, each the
// release's biggest change in one or two sentences. entryWords is a
// changelog line's 35 words (lineWords), for the change, and ten more for a
// short second sentence, such as the Lima version a release needs; the
// version's link counts as one word. introWords keeps the page's one
// paragraph to a single line on the page.
const (
	releasesDir    = content + "/docs/releases"
	entrySentences = 2
	entryWords     = lineWords + 10
	introWords     = 25
)

var (
	landingEntry = regexp.MustCompile(`^- \[([0-9][^\]]*)\]\(([^)]+)\.md\): \S`)
	sentenceEnd  = regexp.MustCompile(`[.!?](\s|$)`)
	// metaProse is prose about the project's own rules, the docs'
	// organisation or how the changelog is kept, which a page outside
	// Contributing never holds. scan.sh's meta pattern is the same.
	metaProse = regexp.MustCompile(`(?i)\b(every other page|the one part of the docs|these pages|changelog|release notes|the docs are|the docs (describe|cover)|our (policy|rules|process))\b`)
)

// sentences counts a block's sentences as its full stops, question marks
// and exclamation marks before a space or its end, outside code spans and
// link targets, so a version such as 0.2.2 isn't one.
func sentences(text string) int {
	text = codeSpan.ReplaceAllString(text, "x")
	text = linkTarget.ReplaceAllString(text, "]")
	return len(sentenceEnd.FindAllString(text, -1))
}

// landingBlocks splits a page's body, after its front matter, into its
// paragraphs and list items, each joined onto one line, with its line.
func landingBlocks(page string) (blocks []string, lines []int) {
	body := strings.Split(page, "\n")
	start := 0
	if len(body) > 0 && body[0] == "---" {
		for i := 1; i < len(body); i++ {
			if body[i] == "---" {
				start = i + 1
				break
			}
		}
	}
	for i := start; i < len(body); i++ {
		l := body[i]
		switch {
		case strings.TrimSpace(l) == "":
			continue
		case len(blocks) > 0 && i > 0 && strings.TrimSpace(body[i-1]) != "" && !strings.HasPrefix(l, "- "):
			blocks[len(blocks)-1] += " " + strings.TrimSpace(l)
		default:
			blocks = append(blocks, l)
			lines = append(lines, i+1)
		}
	}
	return blocks, lines
}

// landingProblems lists what breaks the landing page's shape, given the
// release pages, by name without .md, that its list must hold.
func landingProblems(page string, releases []string) []string {
	var problems []string
	fail := func(line int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("%d: %s", line, fmt.Sprintf(format, args...)))
	}
	blocks, lines := landingBlocks(page)
	listed := map[string]int{}
	intros := 0
	for i, b := range blocks {
		if m := metaProse.FindString(b); m != "" {
			fail(lines[i], "%q describes the docs or how the changelog is kept, not devvm: keep the page to the releases", m)
		}
		m := landingEntry.FindStringSubmatch(b)
		switch {
		case m != nil:
			if m[1] != m[2] {
				fail(lines[i], "the entry [%s] links %s.md, not its own page", m[1], m[2])
			}
			listed[m[1]]++
			if n := sentences(b); n < 1 || n > entrySentences {
				fail(lines[i], "the entry for %s has %d sentences, where it has 1 to %d: its release's biggest change, with the rest on its page", m[1], n, entrySentences)
			}
			if w := proseWords(b); w > entryWords {
				fail(lines[i], "the entry for %s is %d words, over %d: its release's biggest change, with the rest on its page", m[1], w, entryWords)
			}
		case strings.HasPrefix(b, "- "):
			fail(lines[i], "only a release's entry, - [VERSION](VERSION.md): …, goes in the list: %q", b)
		case strings.HasPrefix(b, "#") || strings.HasPrefix(b, "<") || strings.HasPrefix(b, "{{") || strings.HasPrefix(b, "|"):
			fail(lines[i], "the page holds one line and the list, nothing else: %q", b)
		default:
			intros++
			if intros > 1 {
				fail(lines[i], "a second paragraph: the page holds one line that says what each release's page holds, then the list")
			}
			if n, w := sentences(b), proseWords(b); n != 1 || w > introWords {
				fail(lines[i], "the page's line is %d sentences and %d words, where it's one sentence of at most %d", n, w, introWords)
			}
		}
	}
	for _, r := range releases {
		if listed[r] != 1 {
			fail(0, "releases/%s.md has %d entries on the page, where it has one", r, listed[r])
		}
	}
	for r := range listed {
		if !slices.Contains(releases, r) {
			fail(0, "the entry for %s has no page in releases/", r)
		}
	}
	return problems
}

// The Releases section's page lists each release page once, each entry
// one or two sentences within entryWords, under a single line.
func TestReleasesIndex(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(releasesDir, "_index.md"))
	if err != nil {
		t.Fatal(err)
	}
	pages, err := filepath.Glob(filepath.Join(releasesDir, "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	var releases []string
	for _, p := range pages {
		if name := strings.TrimSuffix(filepath.Base(p), ".md"); name != "_index" {
			releases = append(releases, name)
		}
	}
	if len(releases) == 0 {
		t.Fatalf("no release pages in %s", releasesDir)
	}
	for _, p := range landingProblems(string(data), releases) {
		t.Errorf("releases/_index.md:%s", p)
	}
}

// Each of the landing page's rules fails a page that breaks it, and a good
// one passes.
func TestReleasesIndexProblems(t *testing.T) {
	const (
		front = "---\ntitle: Releases\n---\n\n"
		intro = "Each release's page tells the full story of every change.\n\n"
		one   = "- [1.0.0](1.0.0.md): a new VM boots faster. It needs Lima 3.\n"
	)
	rels := []string{"1.0.0"}
	long := "- [1.0.0](1.0.0.md): " + strings.Repeat("word ", entryWords) + "end.\n"
	for _, tc := range []struct {
		name, page string
		releases   []string
		want       string // part of the one problem, or "" for none
	}{
		{"good", front + intro + one, rels, ""},
		{"no intro", front + one, rels, ""},
		{"code and versions aren't sentences", front + intro + "- [1.0.0](1.0.0.md): `a. b. c.` works on 0.2.2.\n", rels, ""},
		{"three sentences", front + intro + "- [1.0.0](1.0.0.md): One. Two. Three.\n", rels, "3 sentences"},
		{"no sentence", front + intro + "- [1.0.0](1.0.0.md): a fix\n", rels, "0 sentences"},
		{"long entry", front + intro + long, rels, "words, over"},
		{"wrapped entry counts whole", front + intro + "- [1.0.0](1.0.0.md): One.\n  Two. Three.\n", rels, "3 sentences"},
		{"entry links another page", front + intro + "- [1.0.0](0.9.0.md): A fix.\n", rels, "not its own page"},
		{"missing release", front + intro + one, []string{"1.0.0", "1.1.0"}, "releases/1.1.0.md has 0 entries"},
		{"entry without a page", front + intro + one + "- [2.0.0](2.0.0.md): A fix.\n", rels, "no page in releases/"},
		{"another list item", front + intro + one + "- see GitHub.\n", rels, "only a release's entry"},
		{"a heading", front + intro + "## Older\n\n" + one, rels, "nothing else"},
		{"a second paragraph", front + intro + one + "\nEvery page is current.\n", rels, "a second paragraph"},
		{"a long intro", front + "Each release has a page. It tells the story.\n\n" + one, rels, "2 sentences"},
		{"meta prose", front + "The changelog keeps one line for each change.\n\n" + one, rels, "describes the docs"},
	} {
		got := landingProblems(tc.page, tc.releases)
		switch {
		case tc.want == "" && len(got) > 0:
			t.Errorf("%s: problems %q, want none", tc.name, got)
		case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)):
			t.Errorf("%s: problems %q, want one with %q", tc.name, got, tc.want)
		}
	}
}
