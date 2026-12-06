// SPDX-License-Identifier: AGPL-3.0-only

package governedmutation_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	cp "github.com/globulario/sensei/golang/architecture/closureprotocol"
	gm "github.com/globulario/sensei/golang/architecture/governedmutation"
	"github.com/globulario/sensei/golang/propose"
)

func outwardExclusion() *[]cp.Exclusion {
	return &[]cp.Exclusion{{
		Operation: cp.OperationExecute,
		Effects:   []cp.EffectKind{cp.EffectPush, cp.EffectRemotePublication, cp.EffectDeploy, cp.EffectMessage, cp.EffectOutward},
	}}
}

// readRecordExclusions re-reads the governed record from source, so the check
// is on what landed, not on what was meant to.
func readRecordExclusions(t *testing.T, root, rel, topKey, id string) (string, *[]cp.Exclusion) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string][]struct {
		ID              string          `yaml:"id"`
		AuthorityRuling string          `yaml:"authority_ruling"`
		Exclusions      *[]cp.Exclusion `yaml:"exclusions"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("governed source does not parse: %v", err)
	}
	for _, e := range doc[topKey] {
		if e.ID == id {
			return e.AuthorityRuling, e.Exclusions
		}
	}
	t.Fatalf("record %s not found in %s", id, rel)
	return "", nil
}

func TestGovernedRecordCarriesExclusionsVerbatim(t *testing.T) {
	for _, kind := range []string{"decision", "invariant", "failure_mode", "forbidden_fix"} {
		t.Run(kind, func(t *testing.T) {
			root := repoDir(t)
			p := validProposal(kind)
			p.AuthorityRuling = "question_disposition:abc"
			p.Exclusions = outwardExclusion()
			res, err := gm.Apply(gm.Request{RepositoryRoot: root, Proposal: p})
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			ruling, got := readRecordExclusions(t, root, res.TargetRelPath, res.TopKey, res.CanonicalID)
			if ruling != "question_disposition:abc" {
				t.Fatalf("authority_ruling lost from the governed record: %q", ruling)
			}
			if !cp.ExclusionsEqual(got, outwardExclusion()) {
				t.Fatalf("governed record did not preserve exclusions verbatim: %+v", got)
			}
		})
	}
}

func TestGovernedRecordKeepsExplicitEmptyExclusions(t *testing.T) {
	root := repoDir(t)
	p := validProposal("decision")
	p.AuthorityRuling = "question_disposition:abc"
	p.Exclusions = &[]cp.Exclusion{}
	res, err := gm.Apply(gm.Request{RepositoryRoot: root, Proposal: p})
	if err != nil {
		t.Fatalf("explicit empty exclusions must be accepted: %v", err)
	}
	if _, got := readRecordExclusions(t, root, res.TargetRelPath, res.TopKey, res.CanonicalID); got == nil || len(*got) != 0 {
		t.Fatalf("explicit empty exclusions read back as %v, want declared-empty", got)
	}
	// Re-planning the identical proposal is an exact replay.
	again, err := gm.Plan(gm.Request{RepositoryRoot: root, Proposal: p})
	if err != nil || again.Disposition != gm.DispositionReplay {
		t.Fatalf("identical declared-empty proposal: disposition=%v err=%v, want replay", again.Disposition, err)
	}
}

// An explicit [] and an absent set are different claims. A hand-authored record
// whose ruling has unknown exclusions must not be mistaken for an exact replay
// of a proposal that declares none -- the semantic digest drops empty lists, so
// without an explicit marker the two would collide.
func TestDeclaredEmptyExclusionsNeverReplayUnknown(t *testing.T) {
	root := repoDir(t)
	p := validProposal("decision")
	p.AuthorityRuling = "question_disposition:abc"
	p.Exclusions = &[]cp.Exclusion{}
	planned, err := gm.Plan(gm.Request{RepositoryRoot: root, Proposal: p})
	if err != nil {
		t.Fatal(err)
	}
	// Hand-author the same record with the exclusions key removed.
	var item []map[string]any
	if err := yaml.Unmarshal([]byte(planned.Preview), &item); err != nil {
		t.Fatalf("preview: %v", err)
	}
	delete(item[0], "exclusions")
	body, _ := yaml.Marshal(map[string]any{planned.TopKey: item})
	path := filepath.Join(root, filepath.FromSlash(planned.TargetRelPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = gm.Plan(gm.Request{RepositoryRoot: root, Proposal: p})
	var ce *gm.ContradictionError
	if !errors.As(err, &ce) {
		t.Fatalf("unknown vs declared-empty exclusions on one id must be a contradiction, got %v", err)
	}
}

func TestGovernedWriteRefusesUnknownExclusionsOnARuling(t *testing.T) {
	root := repoDir(t)
	p := validProposal("decision")
	p.AuthorityRuling = "question_disposition:abc"
	p.Exclusions = nil
	_, err := gm.Plan(gm.Request{RepositoryRoot: root, Proposal: p})
	var ve *gm.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("a governed record carrying a ruling with unknown exclusions must be refused, got %v", err)
	}
}

func TestCandidateMayCarryUnknownExclusions(t *testing.T) {
	root := repoDir(t)
	p := propose.Request{
		Kind: "contract_unknown", Title: "Internal checkpoint publish authorized",
		Description: "d", ProposedContract: "c", Evidence: []string{"ruling 156"},
		AuthorityRuling: "sensei-code:ruling-156",
	}
	res, err := gm.Apply(gm.Request{RepositoryRoot: root, Proposal: p})
	if err != nil {
		t.Fatalf("a candidate is not authority and may record unknown exclusions: %v", err)
	}
	if !res.IsCandidate {
		t.Fatal("contract_unknown must stay a candidate")
	}
}
