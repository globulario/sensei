// SPDX-License-Identifier: AGPL-3.0-only

package questiondisposition_test

import (
	"context"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/convergence"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
	qd "github.com/globulario/sensei/golang/architecture/questiondisposition"
	"github.com/globulario/sensei/golang/architecture/questiongen"
	"github.com/globulario/sensei/golang/architecture/taskcontrol"
)

// #404 (INV-CLOSURE-LIVENESS). A task dialogue that arrives carrying an
// unverified adjudication -- adjudicate-answer run on a copy outside the task,
// then copied back by hand -- is demoted to recorded in the task's view, and
// the next action is adjudicate_answer. That action must be a real discharge
// path: the verified owner adjudicates the very answer the file still marks
// adjudicated, and once its receipt exists the task's view holds the answer
// accepted and the blocker discharged.
func TestUnverifiedAdjudicationIsDischargedThroughTheVerifiedOwner(t *testing.T) {
	for _, status := range []string{architecture.AnswerGovernanceAcceptedForQuestion, architecture.AnswerGovernanceRejected} {
		t.Run(status, func(t *testing.T) {
			env := seedPreMutation(t, true)
			handSet, _, err := questiongen.AdjudicateAnswer(env.Dialogue, questiongen.AdjudicateAnswerOptions{AnswerID: env.AnswerID, Status: status})
			if err != nil {
				t.Fatal(err)
			}
			blocker := closureBlocker(env)

			view, demoted, err := convergence.TaskDialogueView(handSet, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(demoted) != 1 || demoted[0] != env.AnswerID {
				t.Fatalf("demoted = %v, want [%s]", demoted, env.AnswerID)
			}
			before, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.e2e", BindingHealthy: true, Dialogue: view, Closure: blocker})
			if err != nil {
				t.Fatal(err)
			}
			if before.NextAction.Kind != taskcontrol.ActionAdjudicateAnswer {
				t.Fatalf("an unverified %s must leave adjudication as the next action: %+v", status, before.NextAction)
			}

			// The owner reads the dialogue file as it is -- still marked
			// adjudicated -- and must not refuse the answer for it.
			req := preMutationAnswered(env)
			req.Dialogue = &handSet
			cand, err := qd.Prepare(req)
			if err != nil {
				t.Fatalf("the named discharge path refused an answer carrying an unverified %s: %v", status, err)
			}
			if _, err := qd.RecordDisposition(context.Background(), qd.RecordRequest{TaskDirectory: env.TaskDir, Candidate: cand}); err != nil {
				t.Fatalf("record: %v", err)
			}
			proj, err := qd.ProjectQuestion(env.TaskDir, env.QuestionID)
			if err != nil || !proj.Disposed || proj.Contested {
				t.Fatalf("projection = %+v, %v", proj, err)
			}
			decisions := map[string]dispositionsemantics.Decision{env.QuestionID: qd.Semantic(proj)}

			after, demoted, err := convergence.TaskDialogueView(handSet, decisions)
			if err != nil {
				t.Fatal(err)
			}
			if status == architecture.AnswerGovernanceAcceptedForQuestion && len(demoted) != 0 {
				t.Fatalf("a receipt-backed acceptance was demoted: %v", demoted)
			}
			if after.Answers[0].GovernanceStatus != architecture.AnswerGovernanceAcceptedForQuestion || after.OpenQuestions[0].Status != architecture.QuestionStatusResolved {
				t.Fatalf("the governed adjudication did not take: %+v", after)
			}
			state, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.e2e", BindingHealthy: true, Dialogue: after, Closure: blocker, Dispositions: decisions})
			if err != nil {
				t.Fatal(err)
			}
			if state.Summary.ActiveRootBlockers != 0 || state.NextAction.Kind == taskcontrol.ActionAdjudicateAnswer {
				t.Fatalf("after governed adjudication: next=%+v blockers=%+v", state.NextAction, state.Blockers)
			}
		})
	}
}
