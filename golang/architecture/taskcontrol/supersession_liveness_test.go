// SPDX-License-Identifier: AGPL-3.0-only

package taskcontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closure"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
)

func statementDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// #409 (INV-CLOSURE-LIVENESS). A governed decision exists for the question but
// names an answer or statement the dialogue no longer carries, so it
// adjudicated nothing and the recorded answer stays recorded. That is not a
// resolved lifecycle: the one path out is a governed supersession of the
// decision's receipt, named with the exact receipt to supersede.
func TestDecisionNamingAnotherAnswerNamesSupersession(t *testing.T) {
	const qid = "question.direction.intended"
	const receipt = "1111111111111111111111111111111111111111111111111111111111111111"
	dialogue := architecture.DialogueDocument{
		OpenQuestions: []architecture.OpenQuestion{{
			ID: qid, QuestionText: "What current intended architecture must this task preserve?",
			BlocksClosureDimension: "direction", BlocksClosureBlockers: []string{"blocker.direction.question_unresolved"},
			AcceptedAnswerTypes: []string{architecture.AnswerTypeIntentStatement}, ArchitectRequired: true,
			Priority: architecture.QuestionPriorityHigh, Status: architecture.QuestionStatusAnswered,
		}},
		Answers: []architecture.ArchitectAnswer{{
			ID: "answer.1", AnswersQuestions: []string{qid}, Statement: "Publish stays pure, edited.",
			Classifications: []string{architecture.AnswerTypeIntentStatement}, GovernanceStatus: architecture.AnswerGovernanceRecorded,
		}},
	}
	report := closure.Report{
		Dimensions: []closure.DimensionAssessment{{Dimension: "direction", Required: true, Applicable: true, State: "open"}},
		Blockers: []closure.Blocker{{ID: "blocker.direction.question_unresolved", Dimension: "direction", Severity: "high",
			Code: "closure.direction.question_unresolved", Summary: "question remains unresolved",
			QuestionIDs: []string{qid}, RequiredNextAction: "answer_open_question"}},
	}
	for name, decision := range map[string]dispositionsemantics.Decision{
		"edited_statement": {State: dispositionsemantics.Answered, ReceiptDigestSHA256: receipt,
			AnswerID: "answer.1", AnswerBytesDigestSHA256: statementDigest("Publish stays pure.")},
		"other_answer": {State: dispositionsemantics.TaskLocal, ReceiptDigestSHA256: receipt,
			AnswerID: "answer.0", AnswerBytesDigestSHA256: statementDigest("Publish stays pure, edited.")},
		"contested": {State: dispositionsemantics.Answered, Contested: true, ReceiptDigestSHA256: receipt,
			AnswerID: "answer.1", AnswerBytesDigestSHA256: statementDigest("Publish stays pure, edited.")},
	} {
		t.Run(name, func(t *testing.T) {
			state, err := Project(Inputs{TaskID: "task.supersede", BindingHealthy: true, Dialogue: dialogue, Closure: report,
				Dispositions: map[string]dispositionsemantics.Decision{qid: decision}})
			if err != nil {
				t.Fatal(err)
			}
			if state.NextAction.Kind != ActionSupersedeDisposition || state.NextAction.TargetID != qid {
				t.Fatalf("next = %+v, want %s", state.NextAction, ActionSupersedeDisposition)
			}
			for _, want := range []string{"sensei disposition-question", "--supersedes " + receipt, "--answer-id answer.1"} {
				if !strings.Contains(state.NextAction.CommandHint, want) {
					t.Fatalf("hint %q lacks %q", state.NextAction.CommandHint, want)
				}
			}
			if strings.Contains(state.NextAction.CommandHint, "adjudicate-answer") {
				t.Fatalf("routed to the unverified command: %q", state.NextAction.CommandHint)
			}
			q := state.Questions[0]
			if q.ResolutionClass != ClassAdjudicationRequired || q.SupersedesReceiptDigestSHA256 != receipt {
				t.Fatalf("question = %+v", q)
			}
			if state.Summary.ActiveRootBlockers == 0 {
				t.Fatal("a decision that adjudicated nothing discharged the blocker")
			}
		})
	}

	// The decision names exactly the recorded answer and its statement: the
	// next convergence fold adjudicates it, so nothing is superseded.
	matching := dispositionsemantics.Decision{State: dispositionsemantics.Answered, ReceiptDigestSHA256: receipt,
		AnswerID: "answer.1", AnswerBytesDigestSHA256: statementDigest("Publish stays pure, edited.")}
	state, err := Project(Inputs{TaskID: "task.supersede", BindingHealthy: true, Dialogue: dialogue, Closure: report,
		Dispositions: map[string]dispositionsemantics.Decision{qid: matching}})
	if err != nil {
		t.Fatal(err)
	}
	if state.NextAction.Kind == ActionSupersedeDisposition || state.NextAction.Kind == ActionAdjudicateAnswer {
		t.Fatalf("a decision matching the recorded answer demanded %+v", state.NextAction)
	}
}
