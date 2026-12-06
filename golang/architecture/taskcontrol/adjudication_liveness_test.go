// SPDX-License-Identifier: AGPL-3.0-only

package taskcontrol

import (
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closure"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
)

// #392 (INV-CLOSURE-LIVENESS at the authority level). The architect's answers
// were recorded but not adjudicated. A recorded answer is non-probative, so the
// blockers correctly stay open -- but the next action was advance_convergence,
// which replays (replay_no_new_iteration) and discharges nothing. The obligation
// that does discharge them, adjudication through the identity-verified
// question-disposition owner, must be named instead.
func TestRecordedUnadjudicatedAnswerNamesAdjudicationNotConvergence(t *testing.T) {
	const qid = "question.direction.intended"
	dialogue := architecture.DialogueDocument{
		OpenQuestions: []architecture.OpenQuestion{{
			ID: qid, QuestionText: "What current intended architecture must this task preserve?",
			BlocksClosureDimension: "direction", BlocksClosureBlockers: []string{"blocker.direction.intended_missing"},
			AcceptedAnswerTypes: []string{architecture.AnswerTypeIntentStatement}, ArchitectRequired: true,
			Priority: architecture.QuestionPriorityHigh, Status: architecture.QuestionStatusAnswered,
		}},
		Answers: []architecture.ArchitectAnswer{{
			ID: "answer.1", AnswersQuestions: []string{qid}, Statement: "Publish stays pure.",
			Classifications: []string{architecture.AnswerTypeIntentStatement}, GovernanceStatus: architecture.AnswerGovernanceRecorded,
		}},
	}
	report := closure.Report{
		Dimensions: []closure.DimensionAssessment{{Dimension: "direction", Required: true, Applicable: true, State: "open"}},
		Blockers: []closure.Blocker{
			{ID: "blocker.direction.intended_missing", Dimension: "direction", Severity: "high", Code: "closure.direction.intended_missing",
				Summary: "evolve requires current intended basis", RequiredNextAction: "promote_architectural_knowledge"},
			{ID: "blocker.direction.question_unresolved", Dimension: "direction", Severity: "high", Code: "closure.direction.question_unresolved",
				Summary: "question remains unresolved", QuestionIDs: []string{qid}, RequiredNextAction: "answer_open_question"},
		},
	}
	state, err := Project(Inputs{TaskID: "task.persona", BindingHealthy: true, Dialogue: dialogue, Closure: report})
	if err != nil {
		t.Fatal(err)
	}
	if state.NextAction.Kind != ActionAdjudicateAnswer || state.NextAction.TargetID != qid {
		t.Fatalf("a recorded-but-unadjudicated answer must name adjudication: %+v", state.NextAction)
	}
	if !strings.Contains(state.NextAction.CommandHint, "sensei disposition-question") || !strings.Contains(state.NextAction.CommandHint, "answer.1") {
		t.Fatalf("adjudication must be routed to the identity-verified owner for the recorded answer: %q", state.NextAction.CommandHint)
	}
	if strings.Contains(state.NextAction.CommandHint, "adjudicate-answer") {
		t.Fatalf("adjudication must never be routed to the unverified command: %q", state.NextAction.CommandHint)
	}
	for _, q := range state.Questions {
		if q.ID == qid && q.ResolutionClass != ClassAdjudicationRequired {
			t.Fatalf("a recorded answer is not a resolved question lifecycle: class %s", q.ResolutionClass)
		}
	}

	// A CONTESTED governed decision adjudicates nothing; adjudication is still
	// the obligation, and it is discharged by superseding the latest contested
	// receipt (#409) -- another plain disposition would only deepen the contest.
	contested := map[string]dispositionsemantics.Decision{qid: {State: dispositionsemantics.Answered, Contested: true, ReceiptDigestSHA256: "r"}}
	state, err = Project(Inputs{TaskID: "task.persona", BindingHealthy: true, Dialogue: dialogue, Closure: report, Dispositions: contested})
	if err != nil {
		t.Fatal(err)
	}
	if state.NextAction.Kind != ActionSupersedeDisposition {
		t.Fatalf("a contested decision must not discharge the adjudication obligation: %+v", state.NextAction)
	}

	// Once the verified owner HAS adjudicated, the obligation is discharged at the
	// authority; advancing convergence now folds the decision in, so it is a real
	// path rather than a replay.
	decided := map[string]dispositionsemantics.Decision{qid: {State: dispositionsemantics.TaskLocal, ReceiptDigestSHA256: "r", AnswerID: "answer.1",
		AnswerBytesDigestSHA256: statementDigest("Publish stays pure.")}}
	state, err = Project(Inputs{TaskID: "task.persona", BindingHealthy: true, Dialogue: dialogue, Closure: report, Dispositions: decided})
	if err != nil {
		t.Fatal(err)
	}
	if state.NextAction.Kind == ActionAdjudicateAnswer || state.NextAction.Kind == ActionSupersedeDisposition {
		t.Fatalf("an adjudicated answer must not be re-demanded: %+v", state.NextAction)
	}
}
