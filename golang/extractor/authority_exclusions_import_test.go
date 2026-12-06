// SPDX-License-Identifier: AGPL-3.0-only

package extractor_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cp "github.com/globulario/sensei/golang/architecture/closureprotocol"
	gm "github.com/globulario/sensei/golang/architecture/governedmutation"
	"github.com/globulario/sensei/golang/extractor"
	"github.com/globulario/sensei/golang/propose"
	"github.com/globulario/sensei/golang/rdf"
	"github.com/globulario/sensei/internal/repofixture"
)

// writeAndImport writes the proposal through the governed-mutation owner (the
// same path `sensei propose` and promotion use) and compiles the resulting
// corpus, so the test covers proposal -> YAML -> graph end to end.
func writeAndImport(t *testing.T, p propose.Request) (string, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs", "awareness"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := gm.Apply(gm.Request{RepositoryRoot: root, Proposal: p})
	if err != nil {
		t.Fatalf("governed write: %v", err)
	}
	var buf bytes.Buffer
	if _, _, err := extractor.ImportAwarenessDirWithOpts(filepath.Join(root, "docs", "awareness"), &buf,
		extractor.ImportDirOptions{RepositoryIdentity: repofixture.DefaultDomain}); err != nil {
		t.Fatalf("import: %v", err)
	}
	return buf.String(), rdf.MintIRI(rdf.ClassDecision, res.CanonicalID)
}

func rulingDecision(ex *[]cp.Exclusion) propose.Request {
	return propose.Request{
		Kind: "decision", Title: "Internal checkpoint publish is authorized",
		Description:       "human authority ruling 156",
		RelatedInvariants: []string{"awareness.some_invariant"},
		AuthorityRuling:   "sensei-code:ruling-156",
		Exclusions:        ex,
	}
}

func TestAuthorityExclusionsFlowIntoTheGraph(t *testing.T) {
	out, subj := writeAndImport(t, rulingDecision(&[]cp.Exclusion{{
		Operation: cp.OperationExecute, Mechanism: cp.MechanismRuntimeAdapter,
		Effects: []cp.EffectKind{cp.EffectPush, cp.EffectDeploy},
		Targets: []string{"origin"},
	}}))
	assertValidNT(t, out)
	for _, want := range []string{
		subj + " " + rdf.IRI(rdf.PropAuthorityRuling) + ` "sensei-code:ruling-156"`,
		subj + " " + rdf.IRI(rdf.PropExclusionsDeclared) + ` "true"`,
		subj + " " + rdf.IRI(rdf.PropHasExclusion) + " ",
		rdf.IRI(rdf.PropExcludedOperation) + ` "execute"`,
		rdf.IRI(rdf.PropExcludedMechanism) + ` "runtime_adapter"`,
		rdf.IRI(rdf.PropExcludedEffect) + ` "push"`,
		rdf.IRI(rdf.PropExcludedEffect) + ` "deploy"`,
		rdf.IRI(rdf.PropExcludedTarget) + ` "origin"`,
		"<" + rdf.ClassAuthorityExclusion + ">",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("graph is missing %s in:\n%s", want, out)
		}
	}
}

// Declared-empty is visible in the graph (declared, no exclusion nodes);
// unknown leaves no declaration at all, so a query can tell them apart.
func TestAuthorityExclusionsAbsentVersusEmptyInTheGraph(t *testing.T) {
	empty, subj := writeAndImport(t, rulingDecision(&[]cp.Exclusion{}))
	if !strings.Contains(empty, subj+" "+rdf.IRI(rdf.PropExclusionsDeclared)+` "true"`) {
		t.Fatalf("declared-empty exclusions are not visible in the graph:\n%s", empty)
	}
	if strings.Contains(empty, rdf.IRI(rdf.PropHasExclusion)) {
		t.Fatalf("declared-empty exclusions emitted an exclusion node:\n%s", empty)
	}

	// A record with no ruling carries no declaration: unknown, never "none".
	plain := rulingDecision(nil)
	plain.AuthorityRuling = ""
	out, _ := writeAndImport(t, plain)
	if strings.Contains(out, rdf.IRI(rdf.PropExclusionsDeclared)) {
		t.Fatalf("a record without declared exclusions was compiled as declaring them:\n%s", out)
	}
}
