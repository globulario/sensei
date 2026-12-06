// SPDX-License-Identifier: AGPL-3.0-only

package coldsource

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readScaffoldTemplate reads one of the real snippets `sensei init` appends, so
// these tests track the shipped template rather than a hand-copied fixture.
func readScaffoldTemplate(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "cmd", "awg", "templates", name))
	if err != nil {
		t.Fatalf("read scaffold template %s: %v", name, err)
	}
	return string(b)
}

// excerptsFromFile gathers docs excerpts and keeps only those cited from rel.
func excerptsFromFile(t *testing.T, dir, rel string) []IntentExcerpt {
	t.Helper()
	var out []IntentExcerpt
	for _, e := range GatherIntentExcerpts(dir, []string{"docs"}, nil, 0) {
		if strings.HasPrefix(e.Citation, "file:"+rel+":") {
			out = append(out, e)
		}
	}
	return out
}

// TestGatherSkipsFullScaffoldedSnippet proves the whole real `## Sensei`
// snippet — including the `# ...` shell comments inside its bash fence —
// yields no intents, while a genuine following `## Other` section is still
// mined (issue #415). AGENTS.md is scanned by the same path and covered too.
func TestGatherSkipsFullScaffoldedSnippet(t *testing.T) {
	for _, tc := range []struct{ file, tmpl string }{
		{"CLAUDE.md", "claude-md-snippet.md"},
		{"AGENTS.md", "agent-snippet.md"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			snippet := readScaffoldTemplate(t, tc.tmpl)
			if !strings.HasPrefix(snippet, "## Sensei") {
				t.Fatalf("template %s no longer starts with ## Sensei", tc.tmpl)
			}
			writeFile(t, dir, tc.file,
				"# Project\n\n"+snippet+"\n## Other\n\nThe scheduler must never run two jobs for one lease.\n")
			var own bool
			for _, e := range excerptsFromFile(t, dir, tc.file) {
				if strings.Contains(e.Text, "scheduler must never run two jobs") {
					own = true
					continue
				}
				t.Errorf("scaffolded Sensei charter mined as intent via %s: %q", e.Citation, e.Text)
			}
			if !own {
				t.Fatal("genuine ## Other section after the Sensei snippet was not mined")
			}
		})
	}
}

// TestTildeFenceHashLineIsNotHeading proves a `#` line inside a ~~~ fence does
// not end the Sensei section, and that a shorter tilde run does not close it.
func TestTildeFenceHashLineIsNotHeading(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "CLAUDE.md",
		"## Sensei\n\n~~~~sh\n# comment\n~~~\n# still inside the fence\nYou must never bypass authority.\n~~~~\nRequired tests must pass.\n")
	if ex := excerptsFromFile(t, dir, "CLAUDE.md"); len(ex) != 0 {
		t.Fatalf("lines in the Sensei section were mined: %+v", ex)
	}
}

// TestHeadingAfterClosedFenceEndsSection proves a real heading after a closed
// fence still ends the Sensei section.
func TestHeadingAfterClosedFenceEndsSection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "CLAUDE.md",
		"## Sensei\n\n```bash\n# Sensei must be consulted\n```\nYou must consult Sensei.\n\n# Project rules\nThe scheduler must never run two jobs.\n")
	ex := excerptsFromFile(t, dir, "CLAUDE.md")
	if len(ex) != 1 || !strings.Contains(ex[0].Text, "scheduler must never run two jobs") {
		t.Fatalf("want only the post-section rule, got %+v", ex)
	}
}

// TestFencedSenseiHeadingDoesNotOpenSection proves a `## Sensei` line inside a
// fence (e.g. a doc quoting the snippet) does not swallow the repo's own rules.
func TestFencedSenseiHeadingDoesNotOpenSection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "README.md",
		"# Readme\n\n```markdown\n## Sensei\n```\nThe scheduler must never run two jobs.\n")
	if ex := excerptsFromFile(t, dir, "README.md"); len(ex) != 1 {
		t.Fatalf("want the repo rule after the fenced example, got %+v", ex)
	}
}

// TestMarkdownFenceTracker pins the CommonMark fence rules the heading helper
// relies on.
func TestMarkdownFenceTracker(t *testing.T) {
	var f mdFence
	steps := []struct {
		line    string
		heading bool
	}{
		{"# Top", true},
		{"   ## Indented three", true},
		{"    # four spaces is code", false},
		{"#nospace", false},
		{"```go", false},
		{"# in fence", false},
		{"~~~", false}, // other char does not close
		{"# still in fence", false},
		{"``", false},  // too short to close
		{"```", false}, // closes
		{"## After", true},
		{"~~~~", false},
		{"~~~", false}, // shorter than opener: does not close
		{"# inside", false},
		{"~~~~~", false}, // longer closes
		{"# out", true},
		{"``` a ` b", false}, // backtick in info string: not a fence
		{"# not fenced", true},
	}
	for i, s := range steps {
		if got := f.heading(s.line); got != s.heading {
			t.Errorf("step %d %q: heading=%v want %v", i, s.line, got, s.heading)
		}
	}
}
