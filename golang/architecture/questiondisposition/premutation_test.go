// SPDX-License-Identifier: AGPL-3.0-only

package questiondisposition_test

// #392: a pre-mutation architect question (raised before any result exists,
// e.g. the direction question) had its answer RECORDED but no identity-verified
// way to adjudicate it. The verified owner refused with no_result_transition,
// and the only path left was the unverified `sensei adjudicate-answer`. These
// tests pin the repair: the same owner, the same grant, the same verified
// identity, bound to the task-control projection that carries the question.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closure"
	"github.com/globulario/sensei/golang/architecture/closureprotocol"
	"github.com/globulario/sensei/golang/architecture/convergence"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
	"github.com/globulario/sensei/golang/architecture/identity"
	"github.com/globulario/sensei/golang/architecture/ledger"
	qd "github.com/globulario/sensei/golang/architecture/questiondisposition"
	"github.com/globulario/sensei/golang/architecture/questiongen"
	"github.com/globulario/sensei/golang/architecture/taskcontrol"
	"github.com/globulario/sensei/internal/resulttestkit"
)

type preMutationEnv struct {
	Repo         string
	TaskDir      string
	IdentityRoot string
	QuestionID   string
	BlockerID    string
	AnswerID     string
	Dialogue     architecture.DialogueDocument
}

const preMutationQuestionText = "What current intended architecture must this task preserve?"

// seedPreMutation seeds a task ledger with recorded authority and a
// task_control_projected event carrying one load-bearing direction question,
// but NO result_transition_recorded event: the question is pre-mutation. The
// architect's answer is recorded (governance_status recorded) in the task
// dialogue and has not been adjudicated.
func seedPreMutation(t *testing.T, enroll bool, dropGrants ...string) preMutationEnv {
	t.Helper()
	r, err := resulttestkit.Seed(t.TempDir(), resulttestkit.Options{Direction: "evolve", Epoch: seedEpoch})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	copyGovernedPolicy(t, r.Repo, dropGrants...)
	if enroll {
		if _, err := identity.Enroll(identity.EnrollOptions{Root: identity.Root(r.Repo), Now: enrollNow}); err != nil {
			t.Fatalf("enroll: %v", err)
		}
	}

	const questionID = "question.direction.intended"
	const blockerID = "blocker.direction.0123456789ab"
	dialogue := architecture.DialogueDocument{
		SchemaVersion: "1", CompiledBy: "test",
		Binding: architecture.ClaimDocumentBinding{
			RepositoryDomain: resulttestkit.Domain, Revision: "0123456789abcdef", RevisionStatus: architecture.RevisionResolved,
			GraphDigestSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", GraphDigestStatus: architecture.GraphDigestResolved,
		},
		OpenQuestions: []architecture.OpenQuestion{{
			ID: questionID, QuestionText: preMutationQuestionText,
			Scope:                  architecture.ClaimScope{Repository: resulttestkit.Domain, Domain: resulttestkit.Domain, Files: []string{"src/model.go"}},
			BlocksClosureDimension: "direction", BlocksClosureBlockers: []string{blockerID},
			AcceptedAnswerTypes: []string{architecture.AnswerTypeIntentStatement},
			ReasonsOpen:         []string{"evolve requires current intended basis"}, Priority: architecture.QuestionPriorityHigh,
			RiskIfUnresolved: "direction undefined", ArchitectRequired: true,
			Status: architecture.QuestionStatusAwaitingArchitect, CreatedAt: "2026-07-16T00:00:00Z",
		}},
	}
	dialogue, rep, err := questiongen.RecordAnswer(dialogue, questiongen.RecordAnswerOptions{
		QuestionID: questionID, Statement: "Publish stays a pure function of package identity.",
		Classifications: []string{architecture.AnswerTypeIntentStatement}, AuthorRole: "project_architect",
		RecordedAt: "2026-07-16T01:00:00Z",
	})
	if err != nil {
		t.Fatalf("record answer: %v", err)
	}

	control := taskcontrol.TaskControlState{
		SchemaVersion: taskcontrol.SchemaVersion, GeneratedBy: taskcontrol.GeneratedBy, TaskID: r.TaskID,
		Questions: []taskcontrol.ClassifiedQuestion{{
			ID: questionID, QuestionText: preMutationQuestionText, BlockerIDs: []string{blockerID},
			ResolutionClass: taskcontrol.ClassAdjudicationRequired, BlockingEffect: "load_bearing", RequiredActor: "architect",
		}},
		Blockers: []taskcontrol.ClassifiedBlocker{{ID: blockerID, Dimension: "direction", Severity: "high",
			Code: "closure.direction.question_unresolved", Consequence: "answer_open_question", LoadBearing: true,
			QuestionIDs: []string{questionID}, Disposition: taskcontrol.ClassArchitectJudgementRequired}},
	}
	controlBytes, err := taskcontrol.MarshalYAML(control)
	if err != nil {
		t.Fatal(err)
	}
	store := ledger.NewStore(r.TaskDir, ledger.WithPayloadValidator(func(et closureprotocol.LedgerEventType, mt string, data []byte) error {
		return ledger.ValidateTaskEventPayload(et, data)
	}))
	ref, err := store.StoreArtifactBytes(controlBytes, "application/yaml")
	if err != nil {
		t.Fatal(err)
	}
	head, err := ledgerHead(r.TaskDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(context.Background(), ledger.AppendRequest{
		TaskID: r.TaskID, SessionID: r.SessionID, ExpectedHeadDigestSHA256: head,
		EventType: closureprotocol.LedgerEventTaskControlProjected,
		Payload: ledger.TaskEventPayload{SchemaVersion: ledger.EventPayloadSchemaVersion, EventType: closureprotocol.LedgerEventTaskControlProjected,
			TaskID: r.TaskID, SessionID: r.SessionID, Artifacts: map[string]closureprotocol.LedgerPayloadRef{"task_control": ref}},
		PayloadMediaType: "application/yaml", ProducerID: "test", ProducedAt: seedEpoch,
	}); err != nil {
		t.Fatalf("append task_control_projected: %v", err)
	}
	return preMutationEnv{
		Repo: r.Repo, TaskDir: r.TaskDir, IdentityRoot: identity.Root(r.Repo),
		QuestionID: questionID, BlockerID: blockerID, AnswerID: rep.AnswerID, Dialogue: dialogue,
	}
}

func preMutationAnswered(env preMutationEnv) qd.PrepareRequest {
	d := env.Dialogue
	return qd.PrepareRequest{
		TaskDirectory: env.TaskDir, RepositoryRoot: env.Repo, IdentityRoot: env.IdentityRoot,
		QuestionID: env.QuestionID, Disposition: qd.DispositionAnswered, Reusability: qd.ReusabilityTaskLocal,
		Rationale: "the recorded intended basis is accepted for this task", AnswerID: env.AnswerID,
		Dialogue: &d,
	}
}

// (1) The verified owner adjudicates a pre-mutation answer, and the decision
// discharges the question blocker once it is folded into the task's view.
func TestPreMutationAnswerIsAdjudicatedThroughTheVerifiedOwner(t *testing.T) {
	env := seedPreMutation(t, true)
	cand, err := qd.Prepare(preMutationAnswered(env))
	if err != nil {
		t.Fatalf("a pre-mutation answer must be adjudicable through the verified owner: %v", err)
	}
	rc := cand.Receipt
	if rc.Stage != qd.StagePreMutation {
		t.Fatalf("stage = %q, want %q", rc.Stage, qd.StagePreMutation)
	}
	if rc.ResultBindingDigestSHA256 != "" || rc.ResultTransitionReceiptDigestSHA256 != "" {
		t.Fatal("a pre-mutation disposition must not claim a result binding")
	}
	if rc.AuthorityGrantID != qd.GrantQuestionDisposition || rc.AuthorityRoleID == "" {
		t.Fatalf("authority = %s/%s, want the question-disposition grant and a verified role", rc.AuthorityGrantID, rc.AuthorityRoleID)
	}
	if rc.AnswerID != env.AnswerID || rc.AnswerBytesDigestSHA256 == "" {
		t.Fatalf("receipt does not bind the recorded answer: %+v", rc)
	}
	res, err := qd.RecordDisposition(context.Background(), qd.RecordRequest{TaskDirectory: env.TaskDir, Candidate: cand})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if res.Outcome != qd.OutcomeRecorded {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	assertDispositionEventShape(t, env.TaskDir)

	// Retry is an exact replay, never a contested second record.
	again, err := qd.Prepare(preMutationAnswered(env))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := qd.RecordDisposition(context.Background(), qd.RecordRequest{TaskDirectory: env.TaskDir, Candidate: again})
	if err != nil || replay.Outcome != qd.OutcomeReplayed {
		t.Fatalf("retry outcome = %v, %v; want replayed", replay.Outcome, err)
	}
	if n := countDispositionEvents(t, env.TaskDir); n != 1 {
		t.Fatalf("disposition events = %d, want 1", n)
	}

	proj, err := qd.ProjectQuestion(env.TaskDir, env.QuestionID)
	if err != nil || !proj.Disposed || proj.Contested {
		t.Fatalf("projection = %+v, %v", proj, err)
	}
	decision := qd.Semantic(proj)
	decisions := map[string]dispositionsemantics.Decision{env.QuestionID: decision}

	// Before the governed fold the task names adjudication; after it, the
	// question is resolved by the accepted answer and its blocker is discharged.
	blocker := closureBlocker(env)
	before, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.e2e", BindingHealthy: true,
		Dialogue: env.Dialogue, Closure: blocker})
	if err != nil {
		t.Fatal(err)
	}
	if before.NextAction.Kind != taskcontrol.ActionAdjudicateAnswer {
		t.Fatalf("before adjudication next = %+v, want %s", before.NextAction, taskcontrol.ActionAdjudicateAnswer)
	}
	folded := convergence.ApplyGovernedAdjudications(env.Dialogue, decisions)
	if got := folded.OpenQuestions[0].Status; got != architecture.QuestionStatusResolved {
		t.Fatalf("folded question status = %s, want resolved", got)
	}
	after, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.e2e", BindingHealthy: true,
		Dialogue: folded, Closure: blocker, Dispositions: decisions})
	if err != nil {
		t.Fatal(err)
	}
	if after.Summary.ActiveRootBlockers != 0 {
		t.Fatalf("the adjudicated question's blocker is still an active root: %+v", after.Blockers)
	}
	if after.NextAction.Kind == taskcontrol.ActionAdjudicateAnswer || after.NextAction.Kind == taskcontrol.ActionAdvanceConvergence {
		t.Fatalf("after adjudication next = %+v", after.NextAction)
	}
}

// (2) Without the grant, or without a verified identity, the owner refuses —
// and an answer's existence never substitutes for either.
func TestPreMutationAdjudicationWithoutGrantOrIdentityIsRefused(t *testing.T) {
	t.Run("no_grant", func(t *testing.T) {
		env := seedPreMutation(t, true, qd.GrantQuestionDisposition)
		_, err := qd.Prepare(preMutationAnswered(env))
		assertCode(t, err, qd.CodeAuthorityNotGranted)
	})
	t.Run("no_identity", func(t *testing.T) {
		env := seedPreMutation(t, false)
		_, err := qd.Prepare(preMutationAnswered(env))
		assertCode(t, err, qd.CodeActorNotEnrolled)
	})
	t.Run("foreign_identity_root", func(t *testing.T) {
		env := seedPreMutation(t, true)
		req := preMutationAnswered(env)
		req.IdentityRoot = filepath.Join(t.TempDir(), "nobody")
		if err := os.MkdirAll(req.IdentityRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := qd.Prepare(req)
		assertCode(t, err, qd.CodeActorNotEnrolled)
	})
	t.Run("answer_not_recorded_for_question", func(t *testing.T) {
		env := seedPreMutation(t, true)
		req := preMutationAnswered(env)
		req.AnswerID = "answer.not.recorded"
		_, err := qd.Prepare(req)
		assertCode(t, err, qd.CodeAnswerNotRecorded)
	})
	t.Run("answer_bytes_differ_from_recorded_statement", func(t *testing.T) {
		env := seedPreMutation(t, true)
		req := preMutationAnswered(env)
		req.AnswerBytes = []byte("a different statement than the architect recorded")
		_, err := qd.Prepare(req)
		assertCode(t, err, qd.CodeDigestMismatch)
	})
	t.Run("question_not_in_task_control", func(t *testing.T) {
		env := seedPreMutation(t, true)
		req := preMutationAnswered(env)
		req.QuestionID = "question.unknown"
		_, err := qd.Prepare(req)
		assertCode(t, err, qd.CodeQuestionNotFound)
	})
	for _, env := range []preMutationEnv{seedPreMutation(t, true, qd.GrantQuestionDisposition), seedPreMutation(t, false)} {
		if n := countDispositionEvents(t, env.TaskDir); n != 0 {
			t.Fatalf("a refused adjudication appended %d disposition event(s)", n)
		}
	}
}

// closureBlocker is the closure report a recorded-but-unadjudicated direction
// answer leaves: the question's own blocker, load-bearing on a required dimension.
func closureBlocker(env preMutationEnv) closure.Report {
	return closure.Report{
		Dimensions: []closure.DimensionAssessment{{Dimension: "direction", Required: true, Applicable: true, State: "open", BlockerIDs: []string{env.BlockerID}}},
		Blockers: []closure.Blocker{{ID: env.BlockerID, Dimension: "direction", Severity: "high", Code: "closure.direction.question_unresolved",
			Summary: "question remains unresolved", QuestionIDs: []string{env.QuestionID}, RequiredNextAction: "answer_open_question"}},
	}
}

// A pre-mutation ruling (#392) records the same typed exclusions (#385) as a
// result-stage one: declared ones survive, an explicit empty set is declared
// "none", and an omitted set stays unknown -- never read as "none".
func TestPreMutationDispositionDeclaresExclusions(t *testing.T) {
	cases := []struct {
		name       string
		exclusions *[]closureprotocol.Exclusion
		wantCount  int
		declared   bool
	}{
		{"declared", &[]closureprotocol.Exclusion{{Operation: closureprotocol.OperationExecute, Effects: []closureprotocol.EffectKind{closureprotocol.EffectPush, closureprotocol.EffectOutward}}}, 1, true},
		{"declared empty", &[]closureprotocol.Exclusion{}, 0, true},
		{"unknown", nil, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := seedPreMutation(t, true)
			req := preMutationAnswered(env)
			req.Exclusions = tc.exclusions
			cand, err := qd.Prepare(req)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			got := cand.Receipt.DeclaredExclusions()
			if (got != nil) != tc.declared {
				t.Fatalf("declared = %v, want %v", got != nil, tc.declared)
			}
			if got != nil && len(*got) != tc.wantCount {
				t.Fatalf("exclusions = %+v, want %d", *got, tc.wantCount)
			}
		})
	}
}
