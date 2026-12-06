// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/adoption"
	"gopkg.in/yaml.v3"
)

// plantMachineAdoptedIntent writes an intent exactly as `sensei intent-mine
// --adopt` leaves it: machine_adopted, bound to the current HEAD, carrying a
// wall-clock decision_timestamp and no graph digest yet. Its text holds a
// normative line, so documentation-fact extraction cites the file.
func plantMachineAdoptedIntent(t *testing.T, root string) string {
	t.Helper()
	rev, status := gitHeadRevision(root)
	if status != "resolved" || rev == "" {
		t.Fatalf("HEAD revision status=%s", status)
	}
	path := filepath.Join(root, "docs", "awareness", "intent_state_validated.yaml")
	writeFile(t, path, "# Machine-adopted by `sensei intent-mine --adopt`.\n"+`status: machine_adopted
promotion_status: machine_adopted
assertion_origin: model_inferred
epistemic_status: supported
architectural_plane: intended
decision_actor: sensei.intent_mine
decision_context: delegated_machine_adoption
decision_policy: adoption.intent.strong_grounding.v1
decision_timestamp: "2026-01-01T00:00:00Z"
valid_for_revision: `+rev+`
review_status: not_human_reviewed
id: intent.state_validated
level: contract
title: State is validated before it is written
intent: Apply must reject invalid state before it mutates Value.
expressed_by:
  - state.go
`)
	return path
}

// fullDepthRefresh runs `sensei import --refresh --depth full` with the
// deterministic echo drafter, so the intent-mine --adopt stage runs without a
// credential.
func fullDepthRefresh(t *testing.T, root string) {
	t.Helper()
	code, _, stderr := captureStdoutStderr(t, func() int {
		return runImport([]string{"--refresh", root, "--domain", "github.com/example/gin", "--depth", "full", "--drafter", "echo"})
	})
	if code != 0 {
		t.Fatalf("full-depth refresh code=%d stderr=%s", code, stderr)
	}
}

func readIntentFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "docs", "awareness", "intent_*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[path] = raw
	}
	return out
}

func gitStatusPorcelain(t *testing.T, root string, pathspec ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"status", "--porcelain", "--"}, pathspec...)...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// refreshTwiceWithMachineAdoptedIntent reproduces #408: a committed checkout
// holding a machine-adopted intent is refreshed at full depth and committed,
// a source change unrelated to the intent is committed, and it is refreshed
// again. It returns the root, the intent path, and the intent bytes committed
// after the first refresh.
func refreshTwiceWithMachineAdoptedIntent(t *testing.T) (string, string, []byte) {
	t.Helper()
	root := writeGovernedDirectionImportFixture(t)
	intent := plantMachineAdoptedIntent(t, root)
	commitAll(t, root, "adopt intent")
	fullDepthRefresh(t, root)
	commitAll(t, root, "import")
	// The first refresh scaffolds files (CLAUDE.md) that the second refresh's
	// intent-mine stage reads and may newly adopt intents from. Settle those
	// so the measured refresh below has no intent-affecting change at all.
	fullDepthRefresh(t, root)
	commitAll(t, root, "settle import")
	if st := gitStatusPorcelain(t, root); st != "" {
		t.Fatalf("fixture not clean after settling: %s", st)
	}
	committed, err := os.ReadFile(intent)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "limits.go"), `package gin
func Limit(n int) error {
	if n < 0 { return errInvalid }
	Max = n
	return nil
}
var Max int
`)
	commitAll(t, root, "add limits")
	fullDepthRefresh(t, root)
	return root, intent, committed
}

// TestFullDepthRefreshLeavesUnchangedMachineAdoptedIntentsByteIdentical pins
// #408: when a refresh's only possible change to an adopted intent is its
// receipt stamp, the file stays byte-identical and the receipt still validates.
func TestFullDepthRefreshLeavesUnchangedMachineAdoptedIntentsByteIdentical(t *testing.T) {
	root, intent, committed := refreshTwiceWithMachineAdoptedIntent(t)
	before := readIntentFiles(t, root)
	if st := gitStatusPorcelain(t, root, "docs/awareness/intent_*.yaml"); st != "" {
		t.Fatalf("refresh rewrote unchanged adopted intents:\n%s\n%s", st, before[intent])
	}
	if !bytes.Equal(before[intent], committed) {
		t.Fatalf("intent changed:\nbefore:\n%s\nafter:\n%s", committed, before[intent])
	}
	var receipt adoption.Receipt
	if err := yaml.Unmarshal(before[intent], &receipt); err != nil {
		t.Fatal(err)
	}
	if err := adoption.ValidateMachineAdoption(receipt); err != nil {
		t.Fatalf("kept receipt no longer validates: %v\n%s", err, before[intent])
	}
	// A further refresh at the same HEAD is a no-op too.
	fullDepthRefresh(t, root)
	after := readIntentFiles(t, root)
	for path, raw := range before {
		if !bytes.Equal(raw, after[path]) {
			t.Fatalf("%s changed on an idempotent refresh", path)
		}
	}
}

// TestStandaloneInferClaimsWithDocsSucceedsAfterFullDepthRefresh is the
// end-to-end half of #408: the adopted intent holds a normative line and is
// cited as a doc fact, so it must still match HEAD for infer-claims to bind.
func TestStandaloneInferClaimsWithDocsSucceedsAfterFullDepthRefresh(t *testing.T) {
	root, _, _ := refreshTwiceWithMachineAdoptedIntent(t)
	out := filepath.Join(t.TempDir(), "claims.yaml")
	code, stderr := standaloneInferClaimsAfterRefresh(t, root, out)
	if code != 0 {
		t.Fatalf("standalone infer-claims after full-depth refresh code=%d stderr=%s", code, stderr)
	}
	doc, err := architecture.LoadClaimDocument(out)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Binding.RevisionStatus != architecture.RevisionResolved || doc.Binding.Revision == "" {
		t.Fatalf("binding=%+v, want a resolved revision", doc.Binding)
	}
}

// TestFullDepthRefreshRestampsAChangedMachineAdoptedIntent: a real content
// change is still written and re-stamped to the current HEAD.
func TestFullDepthRefreshRestampsAChangedMachineAdoptedIntent(t *testing.T) {
	root, intent, committed := refreshTwiceWithMachineAdoptedIntent(t)
	commitAll(t, root, "second import")
	changed := bytes.Replace(committed, []byte("Apply must reject invalid state"), []byte("Apply must reject malformed state"), 1)
	if bytes.Equal(changed, committed) {
		t.Fatal("fixture text not found")
	}
	if err := os.WriteFile(intent, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, root, "edit intent")
	head, _ := gitHeadRevision(root)
	fullDepthRefresh(t, root)
	raw, err := os.ReadFile(intent)
	if err != nil {
		t.Fatal(err)
	}
	var receipt adoption.Receipt
	if err := yaml.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if err := adoption.ValidateMachineAdoption(receipt); err != nil {
		t.Fatalf("re-stamped receipt invalid: %v", err)
	}
	if receipt.ValidForRevision != head {
		t.Fatalf("changed intent not re-stamped: valid_for_revision=%s want %s\n%s", receipt.ValidForRevision, head, raw)
	}
	if !strings.Contains(string(raw), "Apply must reject malformed state") {
		t.Fatalf("content change lost:\n%s", raw)
	}
}

// TestFinalizeMachineAdoptedIntentKeepsStampOnlyForUnchangedContent pins the
// finalizer rule directly: the first finalization stamps and binds content, a
// later one at a new revision and graph changes nothing, and a content edit
// is re-stamped with the current snapshot.
func TestFinalizeMachineAdoptedIntentKeepsStampOnlyForUnchangedContent(t *testing.T) {
	awareness := t.TempDir()
	path := filepath.Join(awareness, "intent_route.yaml")
	writeFile(t, path, `status: machine_adopted
promotion_status: machine_adopted
assertion_origin: model_inferred
epistemic_status: supported
architectural_plane: intended
decision_actor: sensei.intent_mine
decision_context: delegated_machine_adoption
decision_policy: adoption.intent.strong_grounding.v1
decision_timestamp: "2025-01-01T00:00:00Z"
valid_for_revision: rev1
review_status: not_human_reviewed
id: intent.route
level: contract
title: Route
intent: Route behavior must remain stable.
`)
	digestA, digestB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if err := finalizeMachineAdoptedIntentReceipts(awareness, "rev1", digestA, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), intentContentDigestKey+":") {
		t.Fatalf("first finalization did not bind content:\n%s", first)
	}
	if err := finalizeMachineAdoptedIntentReceipts(awareness, "rev2", digestB, "2026-02-02T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("unchanged intent re-stamped:\nbefore:\n%s\nafter:\n%s", first, second)
	}
	var kept adoption.Receipt
	if err := yaml.Unmarshal(second, &kept); err != nil {
		t.Fatal(err)
	}
	if err := adoption.ValidateMachineAdoption(kept); err != nil || kept.ValidForRevision != "rev1" || kept.ValidForGraphDigest != digestA {
		t.Fatalf("kept receipt=%+v err=%v", kept, err)
	}

	edited := bytes.Replace(second, []byte("must remain stable"), []byte("must remain backward compatible"), 1)
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := finalizeMachineAdoptedIntentReceipts(awareness, "rev3", digestB, "2026-03-03T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	third, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var restamped adoption.Receipt
	if err := yaml.Unmarshal(third, &restamped); err != nil {
		t.Fatal(err)
	}
	if restamped.ValidForRevision != "rev3" || restamped.ValidForGraphDigest != digestB || restamped.DecisionTimestamp != "2026-03-03T00:00:00Z" {
		t.Fatalf("edited intent not re-stamped: %+v", restamped)
	}
	if bytes.Equal(third, edited) || !strings.Contains(string(third), "backward compatible") {
		t.Fatalf("edited content not kept and re-stamped:\n%s", third)
	}
}
