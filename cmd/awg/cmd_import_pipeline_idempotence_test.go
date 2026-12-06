// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
)

// TestImportRefreshPipelineIsIdempotentAcrossAnUnrelatedCommit is the seam
// test for the refresh pipeline as a whole. #403, #408 and #415 had one shape:
// one step broke the next step's precondition. A refresh dirtied or added
// files under the human corpus, so a later standalone infer-claims, which
// cites those files as doc facts, refused to bind a revision. Each fix had
// per-step tests; this test runs the sequence a user runs, so the next bug of
// that shape fails here even if it lives in a step no per-step test covers.
//
// A committed checkout holding a machine-adopted intent is refreshed at the
// deepest depth that needs no credential, committed, given an unrelated
// commit, and refreshed again with the same command. The second refresh must:
//
//	(a) change or add nothing outside the derived roots
//	    (docs/awareness/generated/**, docs/awareness/candidates/**, .sensei/**);
//	(b) leave a tree that standalone infer-claims with docs binds to a
//	    resolved revision;
//	(c) adopt no intent mined from Sensei's scaffolded CLAUDE.md/AGENTS.md.
func TestImportRefreshPipelineIsIdempotentAcrossAnUnrelatedCommit(t *testing.T) {
	root := writeGovernedDirectionImportFixture(t)
	plantMachineAdoptedIntent(t, root)
	commitAll(t, root, "adopt intent")
	fullDepthRefresh(t, root)
	commitAll(t, root, "import")
	if _, err := os.Stat(filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("refresh did not scaffold CLAUDE.md, so (c) would prove nothing: %v", err)
	}
	// Unrelated to every intent: a new source file with a new exported
	// function. It moves HEAD and changes source-derived outputs, including the
	// bootstrap API candidates, which are machine-written and never cited.
	state, err := os.ReadFile(filepath.Join(root, "state.go"))
	if err != nil {
		t.Fatal(err)
	}
	pkg := strings.SplitN(string(state), "\n", 2)[0]
	writeFile(t, filepath.Join(root, "unrelated.go"), pkg+"\n\nfunc Unrelated(n int) bool { return n >= 0 }\n")
	commitAll(t, root, "unrelated change")
	fullDepthRefresh(t, root)

	// (a) Every path the second refresh changed or added, tracked or not, lies
	// in a derived root. Untracked directories are listed collapsed, which is
	// still exact: a collapsed path is a prefix of everything below it.
	rewroteDerived := false
	for _, line := range strings.Split(gitStatusPorcelain(t, root), "\n") {
		if line == "" {
			continue
		}
		path := strings.TrimSpace(line[2:])
		if strings.HasPrefix(path, "docs/awareness/generated/") || strings.HasPrefix(path, "docs/awareness/candidates/") || strings.HasPrefix(path, ".sensei/") {
			rewroteDerived = true
			continue
		}
		t.Errorf("second refresh changed a path outside the derived roots: %q\n%s", line, gitIn(t, root, "diff", "--", path))
	}
	// Precondition for the #403 shape: the refresh did rewrite committed
	// derived outputs, so (b) runs against a tree that differs from HEAD.
	if !rewroteDerived {
		t.Error("second refresh rewrote no derived output; the fixture no longer exercises the #403 seam")
	}

	// (c) No adopted intent cites the scaffolded Sensei sections.
	for path, raw := range readIntentFiles(t, root) {
		if strings.Contains(string(raw), "CLAUDE.md") || strings.Contains(string(raw), "AGENTS.md") {
			t.Errorf("intent mined from the scaffolded Sensei section: %s\n%s", filepath.Base(path), raw)
		}
	}

	// (b) Standalone infer-claims with docs binds a resolved revision.
	out := filepath.Join(t.TempDir(), "claims.yaml")
	code, stderr := standaloneInferClaimsAfterRefresh(t, root, out)
	if code != 0 {
		t.Fatalf("standalone infer-claims after the second refresh refused: code=%d stderr=%s", code, stderr)
	}
	doc, err := architecture.LoadClaimDocument(out)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Binding.RevisionStatus != architecture.RevisionResolved || doc.Binding.Revision == "" {
		t.Fatalf("binding=%+v, want a resolved revision", doc.Binding)
	}
}
