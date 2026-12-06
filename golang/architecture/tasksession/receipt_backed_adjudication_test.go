// SPDX-License-Identifier: AGPL-3.0-only

package tasksession

import (
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closure"
	"github.com/globulario/sensei/golang/architecture/questiongen"
	"github.com/globulario/sensei/golang/architecture/taskcontrol"
)

// #404: a dialogue adjudicated OUTSIDE the task with the unverified
// `sensei adjudicate-answer` and copied back in by hand carries
// accepted_for_question with no disposition receipt behind it. The task's view
// demotes it to recorded, so task control names adjudication through the
// identity-verified owner -- a live discharge path, never a dead end and never
// a delivered answer.
func TestHandCopiedAdjudicationNamesAdjudicationThroughTheVerifiedOwner(t *testing.T) {
	const qid, aid = "question.direction.intended", "answer.1"
	recorded := architecture.DialogueDocument{
		SchemaVersion: "1",
		Binding: architecture.ClaimDocumentBinding{RepositoryDomain: "github.com/example/project", Revision: strings.Repeat("a", 40),
			RevisionStatus: architecture.RevisionResolved, GraphDigestSHA256: strings.Repeat("b", 64), GraphDigestStatus: architecture.GraphDigestResolved},
		OpenQuestions: []architecture.OpenQuestion{{
			ID: qid, QuestionText: "What current intended architecture must this task preserve?",
			BlocksClosureDimension: "direction", BlocksClosureBlockers: []string{"blocker.direction.0123456789ab"},
			AcceptedAnswerTypes: []string{architecture.AnswerTypeIntentStatement}, ArchitectRequired: true, ReasonsOpen: []string{"intended basis missing"},
			RiskIfUnresolved: "drift", CreatedAt: "2026-07-16T00:00:00Z",
			Priority: architecture.QuestionPriorityHigh, Status: architecture.QuestionStatusAnswered,
		}},
		Answers: []architecture.ArchitectAnswer{{
			ID: aid, AnswersQuestions: []string{qid}, Statement: "Publish stays pure.", RecordedAt: "2026-07-16T00:00:00Z",
			Author:          architecture.AnswerAuthor{Role: "project_architect"},
			Classifications: []string{architecture.AnswerTypeIntentStatement}, GovernanceStatus: architecture.AnswerGovernanceRecorded,
		}},
	}
	handSet, _, err := questiongen.AdjudicateAnswer(recorded, questiongen.AdjudicateAnswerOptions{AnswerID: aid, Status: architecture.AnswerGovernanceAcceptedForQuestion})
	if err != nil {
		t.Fatal(err)
	}
	report := closure.Report{
		Dimensions: []closure.DimensionAssessment{{Dimension: "direction", Required: true, Applicable: true, State: "open"}},
		Blockers: []closure.Blocker{{ID: "blocker.direction.0123456789ab", Dimension: "direction", Severity: "high", Code: "closure.direction.question_unresolved",
			Summary: "question remains unresolved", QuestionIDs: []string{qid}, RequiredNextAction: "answer_open_question"}},
	}

	// A task with no disposition ledger: nothing adjudicated the answer.
	view, decisions, err := taskDialogueView(t.TempDir(), handSet)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range view.Answers {
		if a.ID == aid && a.GovernanceStatus != architecture.AnswerGovernanceRecorded {
			t.Fatalf("a hand-copied adjudication with no receipt was honoured: %s", a.GovernanceStatus)
		}
	}
	state, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.handcopy", BindingHealthy: true, Dialogue: view, Closure: report, Dispositions: decisions})
	if err != nil {
		t.Fatal(err)
	}
	if state.NextAction.Kind != taskcontrol.ActionAdjudicateAnswer || state.NextAction.TargetID != qid {
		t.Fatalf("the demoted answer must name adjudication as the next action: %+v", state.NextAction)
	}
	if !strings.Contains(state.NextAction.CommandHint, "sensei disposition-question") || !strings.Contains(state.NextAction.CommandHint, aid) {
		t.Fatalf("adjudication must be routed to the identity-verified owner for the demoted answer: %q", state.NextAction.CommandHint)
	}
}
