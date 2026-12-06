// SPDX-License-Identifier: AGPL-3.0-only

package propose

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	cp "github.com/globulario/sensei/golang/architecture/closureprotocol"
)

// The #385 specimen: an internal checkpoint publish only, excluding push,
// remote publication, deploy, messaging and any other outward action.
func specimenExclusions() *[]cp.Exclusion {
	return &[]cp.Exclusion{{
		Operation: cp.OperationExecute,
		Effects:   []cp.EffectKind{cp.EffectPush, cp.EffectRemotePublication, cp.EffectDeploy, cp.EffectMessage, cp.EffectOutward},
	}}
}

func rulingProposal(ex *[]cp.Exclusion) Request {
	return Request{
		Kind: "contract_unknown", Title: "Internal checkpoint publish authorized",
		Description:      "the human authority authorized an internal checkpoint publish inside the governed worktree",
		ProposedContract: "an internal checkpoint publish inside the governed worktree is authorized",
		Evidence:         []string{"ruling 156"},
		SourceFiles:      []string{"internal/authority/resolution.go"},
		AuthorityRuling:  "sensei-code:ruling-156",
		Exclusions:       ex,
	}
}

// decodeCandidate reads a rendered candidate back the way a reviewer's tooling
// would, so the round trip is through the bytes, not the struct.
func decodeCandidate(t *testing.T, content []byte) Request {
	t.Helper()
	var doc struct {
		Proposal Request `yaml:"proposal"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		t.Fatalf("candidate does not parse: %v\n%s", err, content)
	}
	return doc.Proposal
}

func TestExclusions_RoundTripThroughCandidateYAML(t *testing.T) {
	r := rulingProposal(specimenExclusions())
	Normalize(&r)
	if errs := Validate(r); len(errs) > 0 {
		t.Fatalf("valid ruling proposal refused: %v", errs)
	}
	c, err := RenderCandidate(r)
	if err != nil {
		t.Fatal(err)
	}
	back := decodeCandidate(t, c.Content)
	if back.AuthorityRuling != "sensei-code:ruling-156" {
		t.Fatalf("authority_ruling lost: %q", back.AuthorityRuling)
	}
	if !cp.ExclusionsEqual(back.Exclusions, specimenExclusions()) {
		t.Fatalf("exclusions not preserved verbatim through the candidate:\n%s", c.Content)
	}
}

func TestExclusions_ExplicitEmptyIsDistinctFromAbsent(t *testing.T) {
	empty := rulingProposal(&[]cp.Exclusion{})
	Normalize(&empty)
	ce, err := RenderCandidate(empty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ce.Content), "exclusions: []") {
		t.Fatalf("an explicit empty exclusion set must render as exclusions: []:\n%s", ce.Content)
	}
	if back := decodeCandidate(t, ce.Content); back.Exclusions == nil || len(*back.Exclusions) != 0 {
		t.Fatalf("explicit empty exclusions read back as %v, want declared-empty", back.Exclusions)
	}
	if errs := ValidatePromotable(empty); len(errs) > 0 {
		t.Fatalf("explicit empty exclusions must be promotable, got %v", errs)
	}

	absent := rulingProposal(nil)
	Normalize(&absent)
	ca, err := RenderCandidate(absent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ca.Content), "exclusions") {
		t.Fatalf("absent exclusions must stay absent (unknown), not be invented:\n%s", ca.Content)
	}
	if back := decodeCandidate(t, ca.Content); back.Exclusions != nil {
		t.Fatalf("absent exclusions read back as declared %v", *back.Exclusions)
	}
	// A candidate may carry unknown exclusions (it is not authority) ...
	if errs := Validate(absent); len(errs) > 0 {
		t.Fatalf("a candidate with unknown exclusions must still be queueable, got %v", errs)
	}
	// ... but it is never promotable while they are unknown.
	if errs := ValidatePromotable(absent); len(errs) == 0 {
		t.Fatal("an authority ruling with unknown exclusions was reported promotable; absent must never read as 'no exclusions'")
	}
}

func TestExclusions_JSONPreservesAbsentVersusEmpty(t *testing.T) {
	var absent, empty Request
	if err := json.Unmarshal([]byte(`{"kind":"decision","authority_ruling":"r"}`), &absent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"kind":"decision","authority_ruling":"r","exclusions":[]}`), &empty); err != nil {
		t.Fatal(err)
	}
	if absent.Exclusions != nil {
		t.Fatal("absent JSON exclusions decoded as declared")
	}
	if empty.Exclusions == nil {
		t.Fatal("explicit [] JSON exclusions decoded as unknown")
	}
	out, _ := json.Marshal(empty)
	if !strings.Contains(string(out), `"exclusions":[]`) {
		t.Fatalf("explicit empty exclusions dropped on re-marshal: %s", out)
	}
}

func TestExclusions_ValidationIsTyped(t *testing.T) {
	cases := []struct {
		name string
		req  Request
	}{
		{"exclusions without a ruling", func() Request { r := rulingProposal(specimenExclusions()); r.AuthorityRuling = ""; return r }()},
		{"unknown operation", rulingProposal(&[]cp.Exclusion{{Operation: "publish"}})},
		{"missing operation", rulingProposal(&[]cp.Exclusion{{Effects: []cp.EffectKind{cp.EffectPush}}})},
		{"unknown effect", rulingProposal(&[]cp.Exclusion{{Operation: cp.OperationExecute, Effects: []cp.EffectKind{"tweet"}}})},
		{"unknown mechanism", rulingProposal(&[]cp.Exclusion{{Operation: cp.OperationExecute, Mechanism: "carrier_pigeon"}})},
		{"ruling on a required_test", Request{Kind: "required_test", ID: "a_test.go:TestX", Title: "t",
			RelatedInvariants: []string{"inv.x"}, AuthorityRuling: "r", Exclusions: &[]cp.Exclusion{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.req
			Normalize(&r)
			if errs := Validate(r); len(errs) == 0 {
				t.Fatal("expected a typed refusal, got none")
			}
		})
	}
}
