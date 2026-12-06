// SPDX-License-Identifier: AGPL-3.0-only

package questionpromotion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	cp "github.com/globulario/sensei/golang/architecture/closureprotocol"
	qd "github.com/globulario/sensei/golang/architecture/questiondisposition"
)

// The #385 specimen: an internal checkpoint publish only -- push, remote
// publication, deploy, messaging and any other outward action excluded.
func specimenRulingExclusions() *[]cp.Exclusion {
	return &[]cp.Exclusion{
		{Operation: cp.OperationExecute, Effects: []cp.EffectKind{
			cp.EffectPush, cp.EffectRemotePublication, cp.EffectDeploy, cp.EffectMessage, cp.EffectOutward}},
		{Operation: cp.OperationDelete, Targets: []string{"docs/awareness/"}},
	}
}

func promotedRecordExclusions(t *testing.T, repo string) (string, *[]cp.Exclusion) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, "docs", "awareness", "invariants.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Invariants []struct {
			ID              string          `yaml:"id"`
			AuthorityRuling string          `yaml:"authority_ruling"`
			Exclusions      *[]cp.Exclusion `yaml:"exclusions"`
		} `yaml:"invariants"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, inv := range doc.Invariants {
		if inv.ID == "invariant.promoted.reload_validates" {
			return inv.AuthorityRuling, inv.Exclusions
		}
	}
	t.Fatal("promoted record not in source")
	return "", nil
}

func governedSourceUntouched(t *testing.T, repo string) {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(repo, "docs", "awareness", "invariants.yaml"))
	if strings.Contains(string(data), "invariant.promoted.reload_validates") {
		t.Fatal("a refused promotion wrote governed source")
	}
}

// Absent exclusions on the authority ruling are UNKNOWN, never "none": the
// ruling stays unpromotable.
func TestPromotionRefusesRulingWithUnknownExclusions(t *testing.T) {
	p := seedDisposition(t, qd.DispositionAnswered, qd.ReusabilityReusableCandidate, nil)
	res, err := Promote(context.Background(), p.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeIneligibleDisposition {
		t.Fatalf("outcome = %s (%s), want %s", res.Outcome, res.Detail, OutcomeIneligibleDisposition)
	}
	governedSourceUntouched(t, p.Repo)
}

// A proposal that omits the exclusions its ruling declared is unknown, and is
// refused rather than read as "no exclusions".
func TestPromotionRefusesProposalWithUnknownExclusions(t *testing.T) {
	p := seedDisposition(t, qd.DispositionAnswered, qd.ReusabilityReusableCandidate, specimenRulingExclusions())
	p.Proposal.Exclusions = nil
	res, err := Promote(context.Background(), p.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == OutcomeCommitted || res.Outcome == OutcomeExactReplay {
		t.Fatalf("a proposal with unknown exclusions was promoted (%s)", res.Outcome)
	}
	governedSourceUntouched(t, p.Repo)
}

// "All X except Y" must never be weakened to "all X": a proposal that drops or
// narrows any exclusion of its ruling is refused.
func TestPromotionRefusesDroppedOrNarrowedExclusions(t *testing.T) {
	cases := map[string]*[]cp.Exclusion{
		"dropped all": {},
		"dropped one": {(*specimenRulingExclusions())[0]},
		"narrowed effects": {
			{Operation: cp.OperationExecute, Effects: []cp.EffectKind{cp.EffectPush}},
			(*specimenRulingExclusions())[1],
		},
		"narrowed by adding a target": {
			{Operation: cp.OperationExecute, Effects: (*specimenRulingExclusions())[0].Effects, Targets: []string{"x"}},
			(*specimenRulingExclusions())[1],
		},
	}
	for name, proposed := range cases {
		t.Run(name, func(t *testing.T) {
			p := seedDisposition(t, qd.DispositionAnswered, qd.ReusabilityReusableCandidate, specimenRulingExclusions())
			p.Proposal.Exclusions = proposed
			res, err := Promote(context.Background(), p.request())
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != OutcomeScopeRefusal {
				t.Fatalf("outcome = %s (%s), want %s", res.Outcome, res.Detail, OutcomeScopeRefusal)
			}
			governedSourceUntouched(t, p.Repo)
		})
	}
}

// The ruling's exclusions land in the promoted governed record verbatim,
// bound to the ruling that declared them.
func TestPromotionPreservesExclusionsVerbatim(t *testing.T) {
	p := seedDisposition(t, qd.DispositionAnswered, qd.ReusabilityReusableCandidate, specimenRulingExclusions())
	// Same set, different order: equal by content, so it is not a weakening.
	ex := *specimenRulingExclusions()
	p.Proposal.Exclusions = &[]cp.Exclusion{ex[1], ex[0]}
	res, err := Promote(context.Background(), p.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeCommitted {
		t.Fatalf("outcome = %s (%s), want committed", res.Outcome, res.Detail)
	}
	ruling, got := promotedRecordExclusions(t, p.Repo)
	if ruling != "question_disposition:"+p.DispositionDigest {
		t.Fatalf("authority_ruling = %q, want the disposition it was promoted from", ruling)
	}
	if !cp.ExclusionsEqual(got, specimenRulingExclusions()) {
		t.Fatalf("promoted record exclusions = %+v, want the ruling's verbatim", got)
	}
}

// An explicit empty set is a declaration ("this ruling excludes nothing") and
// is promotable; it lands as an explicit empty set, not as absence.
func TestPromotionAcceptsExplicitEmptyExclusions(t *testing.T) {
	p := seedPromotable(t)
	res, err := Promote(context.Background(), p.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeCommitted {
		t.Fatalf("outcome = %s (%s), want committed", res.Outcome, res.Detail)
	}
	if _, got := promotedRecordExclusions(t, p.Repo); got == nil || len(*got) != 0 {
		t.Fatalf("promoted record exclusions = %v, want declared-empty", got)
	}
}

// A proposal may not claim a ruling other than the disposition being promoted.
func TestPromotionRefusesForeignAuthorityRuling(t *testing.T) {
	p := seedPromotable(t)
	p.Proposal.AuthorityRuling = "sensei-code:ruling-999"
	res, err := Promote(context.Background(), p.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeIneligibleDisposition {
		t.Fatalf("outcome = %s (%s), want %s", res.Outcome, res.Detail, OutcomeIneligibleDisposition)
	}
}
