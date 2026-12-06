// SPDX-License-Identifier: AGPL-3.0-only

package convergence

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
)

// recordedAnswerDialogue is a VALID task dialogue: an invalid one only ever
// "adjudicated" because questiongen.AdjudicateAnswer wrote into the caller's
// slices before its normalization failed (#404).
func recordedAnswerDialogue() architecture.DialogueDocument {
	return architecture.DialogueDocument{
		SchemaVersion: "1",
		Binding:       testRequest().Binding,
		OpenQuestions: []architecture.OpenQuestion{{ID: "q.1", QuestionText: "intended?", Status: architecture.QuestionStatusAnswered,
			BlocksClosureDimension: "direction", BlocksClosureBlockers: []string{"blocker.direction.0123456789ab"}, Priority: architecture.QuestionPriorityHigh,
			AcceptedAnswerTypes: []string{architecture.AnswerTypeIntentStatement}, ReasonsOpen: []string{"intended basis missing"},
			RiskIfUnresolved: "drift", ArchitectRequired: true, CreatedAt: "2026-07-16T00:00:00Z"}},
		Answers: []architecture.ArchitectAnswer{{ID: "a.1", AnswersQuestions: []string{"q.1"}, Statement: "keep it pure",
			Classifications: []string{architecture.AnswerTypeIntentStatement}, GovernanceStatus: architecture.AnswerGovernanceRecorded,
			RecordedAt: "2026-07-16T00:00:00Z", Author: architecture.AnswerAuthor{Role: "project_architect"}}},
	}
}

func statementDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// #392: the governed decision -- never the dialogue's own governance field, and
// never an acceptance message -- is what adjudicates a recorded answer in the
// task's view, and only when it names exactly the recorded answer.
func TestGovernedAdjudicationResolvesOnlyTheExactRecordedAnswer(t *testing.T) {
	ok := dispositionsemantics.Decision{State: dispositionsemantics.TaskLocal, ReceiptDigestSHA256: "r",
		AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("keep it pure")}
	got := ApplyGovernedAdjudications(recordedAnswerDialogue(), map[string]dispositionsemantics.Decision{"q.1": ok})
	if got.OpenQuestions[0].Status != architecture.QuestionStatusResolved {
		t.Fatalf("governed adjudication did not resolve the question: %s", got.OpenQuestions[0].Status)
	}
	if got.Answers[0].GovernanceStatus != architecture.AnswerGovernanceAcceptedForQuestion {
		t.Fatalf("answer governance = %s", got.Answers[0].GovernanceStatus)
	}

	for name, d := range map[string]dispositionsemantics.Decision{
		"no_decision":      {},
		"contested":        {State: dispositionsemantics.Answered, Contested: true, ReceiptDigestSHA256: "r", AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("keep it pure")},
		"dismissed":        {State: dispositionsemantics.Dismissed, ReceiptDigestSHA256: "r"},
		"other_answer":     {State: dispositionsemantics.Answered, ReceiptDigestSHA256: "r", AnswerID: "a.2", AnswerBytesDigestSHA256: statementDigest("keep it pure")},
		"edited_statement": {State: dispositionsemantics.Answered, ReceiptDigestSHA256: "r", AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("something else")},
	} {
		got := ApplyGovernedAdjudications(recordedAnswerDialogue(), map[string]dispositionsemantics.Decision{"q.1": d})
		if got.OpenQuestions[0].Status != architecture.QuestionStatusAnswered || got.Answers[0].GovernanceStatus != architecture.AnswerGovernanceRecorded {
			t.Fatalf("%s: the answer was adjudicated without an exact governed decision: %+v", name, got)
		}
	}
}
