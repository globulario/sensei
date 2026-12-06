// SPDX-License-Identifier: AGPL-3.0-only

package questiondisposition_test

// #409 (INV-CLOSURE-LIVENESS). An "answered" disposition that names an answer
// id or statement digest the task dialogue no longer carries adjudicates
// nothing, yet it counted as a decision: task control read the question as
// "lifecycle already resolved", and running disposition-question again only
// made the question contested. These tests pin the governed supersession that
// discharges it: the same owner, verified identity and grant, an explicit
// reference to the CURRENT latest receipt, and history that is never deleted.

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closureprotocol"
	"github.com/globulario/sensei/golang/architecture/convergence"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
	qd "github.com/globulario/sensei/golang/architecture/questiondisposition"
	"github.com/globulario/sensei/golang/architecture/taskcontrol"
)

const editedStatement = "Publish stays a pure function of package identity and version."

func recordPre(t *testing.T, env preMutationEnv, req qd.PrepareRequest) qd.RecordResult {
	t.Helper()
	cand, err := qd.Prepare(req)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	res, err := qd.RecordDisposition(context.Background(), qd.RecordRequest{TaskDirectory: env.TaskDir, Candidate: cand})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	return res
}

// withStatement returns a copy of the dialogue whose answer carries a new
// statement: the architect edited it after it was adjudicated.
func withStatement(d architecture.DialogueDocument, answerID, statement string) architecture.DialogueDocument {
	d.Answers = append([]architecture.ArchitectAnswer(nil), d.Answers...)
	for i := range d.Answers {
		if d.Answers[i].ID == answerID {
			d.Answers[i].Statement = statement
		}
	}
	return d
}

func superseding(env preMutationEnv, dialogue architecture.DialogueDocument, supersedes, rationale string) qd.PrepareRequest {
	req := preMutationAnswered(env)
	req.Dialogue = &dialogue
	req.Supersedes = supersedes
	req.Rationale = rationale
	return req
}

func governedDecisions(t *testing.T, env preMutationEnv) (qd.QuestionProjection, map[string]dispositionsemantics.Decision) {
	t.Helper()
	proj, err := qd.ProjectQuestion(env.TaskDir, env.QuestionID)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	return proj, map[string]dispositionsemantics.Decision{env.QuestionID: qd.Semantic(proj)}
}

// taskState is the task-control projection the task reads: the governed task
// view of the dialogue, then classification.
func taskState(t *testing.T, env preMutationEnv, dialogue architecture.DialogueDocument, decisions map[string]dispositionsemantics.Decision) taskcontrol.TaskControlState {
	t.Helper()
	view, _, err := convergence.TaskDialogueView(dialogue, decisions)
	if err != nil {
		t.Fatal(err)
	}
	state, err := taskcontrol.Project(taskcontrol.Inputs{TaskID: "task.e2e", BindingHealthy: true,
		Dialogue: view, Closure: closureBlocker(env), Dispositions: decisions})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func assertSupersessionNamed(t *testing.T, state taskcontrol.TaskControlState, env preMutationEnv, latest string) {
	t.Helper()
	next := state.NextAction
	if next.Kind != taskcontrol.ActionSupersedeDisposition || next.TargetID != env.QuestionID {
		t.Fatalf("next action = %+v, want %s for %s", next, taskcontrol.ActionSupersedeDisposition, env.QuestionID)
	}
	for _, want := range []string{"sensei disposition-question", "--supersedes " + latest, "--answer-id " + env.AnswerID} {
		if !strings.Contains(next.CommandHint, want) {
			t.Fatalf("command hint %q does not contain %q", next.CommandHint, want)
		}
	}
	for _, q := range state.Questions {
		if q.ID != env.QuestionID {
			continue
		}
		if q.ResolutionClass != taskcontrol.ClassAdjudicationRequired || q.SupersedesReceiptDigestSHA256 != latest {
			t.Fatalf("question class=%s supersedes=%q; want %s naming %s", q.ResolutionClass, q.SupersedesReceiptDigestSHA256, taskcontrol.ClassAdjudicationRequired, latest)
		}
		for _, basis := range q.AnswerabilityBasis {
			if strings.Contains(basis, "already resolved") {
				t.Fatalf("a decision naming another statement read as resolved: %v", q.AnswerabilityBasis)
			}
		}
	}
}

func assertDischarged(t *testing.T, env preMutationEnv, dialogue architecture.DialogueDocument, decisions map[string]dispositionsemantics.Decision) {
	t.Helper()
	state := taskState(t, env, dialogue, decisions)
	if state.Summary.ActiveRootBlockers != 0 {
		t.Fatalf("blocker still active after supersession: %+v", state.Blockers)
	}
	switch state.NextAction.Kind {
	case taskcontrol.ActionSupersedeDisposition, taskcontrol.ActionAdjudicateAnswer, taskcontrol.ActionAdvanceConvergence:
		t.Fatalf("after supersession next = %+v", state.NextAction)
	}
}

// (1) The statement was edited after the disposition. Task control names
// supersession of the exact latest receipt, and the superseding receipt,
// recorded by the verified owner under the grant, discharges the blocker
// without deleting the superseded receipt.
func TestEditedStatementNamesSupersessionThatDischargesTheBlocker(t *testing.T) {
	env := seedPreMutation(t, true)
	first := recordPre(t, env, preMutationAnswered(env))
	edited := withStatement(env.Dialogue, env.AnswerID, editedStatement)

	_, decisions := governedDecisions(t, env)
	assertSupersessionNamed(t, taskState(t, env, edited, decisions), env, first.ReceiptDigestSHA256)

	res := recordPre(t, env, superseding(env, edited, first.ReceiptDigestSHA256, "the edited intended basis is accepted"))
	if res.Outcome != qd.OutcomeRecorded || len(res.ContestedPriorDigests) != 0 {
		t.Fatalf("supersession outcome = %s contested=%v; want recorded, uncontested", res.Outcome, res.ContestedPriorDigests)
	}
	if res.SupersededReceiptDigestSHA256 != first.ReceiptDigestSHA256 {
		t.Fatalf("superseded = %q, want %q", res.SupersededReceiptDigestSHA256, first.ReceiptDigestSHA256)
	}
	rc, err := qd.LoadRecordedDisposition(env.TaskDir, res.ReceiptDigestSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Receipt.Supersedes != first.ReceiptDigestSHA256 || rc.Receipt.AuthorityGrantID != qd.GrantQuestionDisposition || rc.Receipt.AuthorityRoleID == "" {
		t.Fatalf("superseding receipt = %+v", rc.Receipt)
	}
	// History is preserved: the superseded receipt is still on the ledger.
	if _, err := qd.LoadRecordedDisposition(env.TaskDir, first.ReceiptDigestSHA256); err != nil {
		t.Fatalf("supersession deleted history: %v", err)
	}
	if n := countDispositionEvents(t, env.TaskDir); n != 2 {
		t.Fatalf("disposition events = %d, want 2", n)
	}
	assertDispositionEventShape(t, env.TaskDir)

	proj, decisions := governedDecisions(t, env)
	if proj.Contested || proj.Latest.ReceiptDigestSHA256 != res.ReceiptDigestSHA256 {
		t.Fatalf("projection = contested %v latest %s", proj.Contested, proj.Latest.ReceiptDigestSHA256)
	}
	assertDischarged(t, env, edited, decisions)

	// A retry of the superseding command is an exact replay.
	cand, err := qd.Prepare(superseding(env, edited, first.ReceiptDigestSHA256, "the edited intended basis is accepted"))
	if err != nil {
		t.Fatalf("retrying the recorded supersession was refused: %v", err)
	}
	replay, err := qd.RecordDisposition(context.Background(), qd.RecordRequest{TaskDirectory: env.TaskDir, Candidate: cand})
	if err != nil || replay.Outcome != qd.OutcomeReplayed {
		t.Fatalf("retry = %v, %v; want replayed", replay.Outcome, err)
	}
}

// (2) A supersession must name the CURRENT latest receipt for the question;
// anything else is a stale supersession and appends nothing.
func TestSupersessionNamingANonLatestReceiptIsRefused(t *testing.T) {
	env := seedPreMutation(t, true)

	// Nothing recorded yet: there is nothing to supersede.
	_, err := qd.Prepare(superseding(env, env.Dialogue, strings.Repeat("a", 64), "supersede nothing"))
	assertCode(t, err, qd.CodeStaleSupersession)

	first := recordPre(t, env, preMutationAnswered(env))
	second := recordPre(t, env, superseding(env, env.Dialogue, first.ReceiptDigestSHA256, "restated"))

	for name, digest := range map[string]string{
		"superseded_receipt": first.ReceiptDigestSHA256,
		"unknown_receipt":    strings.Repeat("b", 64),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := qd.Prepare(superseding(env, env.Dialogue, digest, "stale "+name))
			assertCode(t, err, qd.CodeStaleSupersession)
		})
	}
	t.Run("malformed_reference", func(t *testing.T) {
		_, err := qd.Prepare(superseding(env, env.Dialogue, "not-a-digest", "malformed"))
		if err == nil {
			t.Fatal("a malformed supersedes reference was accepted")
		}
	})
	if n := countDispositionEvents(t, env.TaskDir); n != 2 {
		t.Fatalf("a refused supersession appended: events = %d, want 2", n)
	}
	proj, _ := governedDecisions(t, env)
	if proj.Contested || proj.Latest.ReceiptDigestSHA256 != second.ReceiptDigestSHA256 {
		t.Fatalf("projection = contested %v latest %s", proj.Contested, proj.Latest.ReceiptDigestSHA256)
	}
}

// (3) Supersession is a disposition: without the grant, or without a verified
// identity, the owner refuses it exactly as it refuses a first disposition.
func TestSupersessionWithoutGrantOrIdentityIsRefused(t *testing.T) {
	t.Run("no_grant", func(t *testing.T) {
		env := seedPreMutation(t, true)
		first := recordPre(t, env, preMutationAnswered(env))
		copyGovernedPolicy(t, env.Repo, qd.GrantQuestionDisposition)
		_, err := qd.Prepare(superseding(env, withStatement(env.Dialogue, env.AnswerID, editedStatement), first.ReceiptDigestSHA256, "no grant"))
		assertCode(t, err, qd.CodeAuthorityNotGranted)
		if n := countDispositionEvents(t, env.TaskDir); n != 1 {
			t.Fatalf("events = %d, want 1", n)
		}
	})
	t.Run("no_identity", func(t *testing.T) {
		env := seedPreMutation(t, true)
		first := recordPre(t, env, preMutationAnswered(env))
		if err := os.RemoveAll(env.IdentityRoot); err != nil {
			t.Fatal(err)
		}
		_, err := qd.Prepare(superseding(env, withStatement(env.Dialogue, env.AnswerID, editedStatement), first.ReceiptDigestSHA256, "no identity"))
		assertCode(t, err, qd.CodeActorNotEnrolled)
		if n := countDispositionEvents(t, env.TaskDir); n != 1 {
			t.Fatalf("events = %d, want 1", n)
		}
	})
}

// (4) Two receipts that do not form a chain stay contested, exactly as before.
// Task control names supersession of the latest of them, and that supersession
// resolves the contest; naming the earlier one is stale.
func TestContestedReceiptsAreResolvedBySupersession(t *testing.T) {
	env := seedPreMutation(t, true)
	first := recordPre(t, env, preMutationAnswered(env))
	edited := withStatement(env.Dialogue, env.AnswerID, editedStatement)
	req := preMutationAnswered(env)
	req.Dialogue = &edited
	second := recordPre(t, env, req)
	if second.Outcome != qd.OutcomeContested {
		t.Fatalf("a second receipt without supersedes = %s, want contested", second.Outcome)
	}
	proj, decisions := governedDecisions(t, env)
	if !proj.Contested {
		t.Fatal("two non-chained receipts must stay contested")
	}
	assertSupersessionNamed(t, taskState(t, env, edited, decisions), env, second.ReceiptDigestSHA256)

	_, err := qd.Prepare(superseding(env, edited, first.ReceiptDigestSHA256, "supersede the earlier contested receipt"))
	assertCode(t, err, qd.CodeStaleSupersession)

	res := recordPre(t, env, superseding(env, edited, second.ReceiptDigestSHA256, "the edited basis settles the contest"))
	if res.Outcome != qd.OutcomeRecorded || len(res.ContestedPriorDigests) != 0 {
		t.Fatalf("supersession outcome = %s contested=%v", res.Outcome, res.ContestedPriorDigests)
	}
	proj, decisions = governedDecisions(t, env)
	if proj.Contested || proj.Latest.ReceiptDigestSHA256 != res.ReceiptDigestSHA256 {
		t.Fatalf("supersession did not resolve the contest: contested %v latest %s", proj.Contested, proj.Latest.ReceiptDigestSHA256)
	}
	if n := countDispositionEvents(t, env.TaskDir); n != 3 {
		t.Fatalf("events = %d, want 3 (history preserved)", n)
	}
	assertDischarged(t, env, edited, decisions)
}

// (5) A linear supersession chain folds to one uncontested decision, its latest
// link; a receipt appended beside the chain without naming its head contests it.
func TestLinearSupersessionChainFoldsToItsLatestLink(t *testing.T) {
	env := seedPreMutation(t, true)
	r1 := recordPre(t, env, preMutationAnswered(env))
	r2 := recordPre(t, env, superseding(env, env.Dialogue, r1.ReceiptDigestSHA256, "restated once"))
	r3 := recordPre(t, env, superseding(env, env.Dialogue, r2.ReceiptDigestSHA256, "restated twice"))
	proj, decisions := governedDecisions(t, env)
	if proj.Contested || proj.Latest.ReceiptDigestSHA256 != r3.ReceiptDigestSHA256 {
		t.Fatalf("chain fold = contested %v latest %s, want uncontested %s", proj.Contested, proj.Latest.ReceiptDigestSHA256, r3.ReceiptDigestSHA256)
	}
	if !decisions[env.QuestionID].Decided() {
		t.Fatal("a linear chain must be one decision")
	}
	if proj.NextAction != qd.NextReevaluateTaskLocal {
		t.Fatalf("next = %s", proj.NextAction)
	}

	beside := preMutationAnswered(env)
	beside.Rationale = "an independent ruling that names no prior"
	if res := recordPre(t, env, beside); res.Outcome != qd.OutcomeContested {
		t.Fatalf("a receipt beside the chain = %s, want contested", res.Outcome)
	}
	if proj, _ := governedDecisions(t, env); !proj.Contested {
		t.Fatal("a receipt that does not extend the chain must contest it")
	}
}

// (6) The supersedes field is omitempty: every receipt recorded before #409
// keeps its digest byte for byte.
func TestReceiptDigestsWithoutSupersessionAreUnchanged(t *testing.T) {
	result := validReceipt()
	pre := validReceipt()
	pre.Stage = qd.StagePreMutation
	pre.ResultBindingDigestSHA256 = ""
	pre.ResultTransitionReceiptDigestSHA256 = ""
	pre.Reusability = qd.ReusabilityTaskLocal
	for name, tc := range map[string]struct {
		rc   qd.QuestionDispositionReceipt
		want string
	}{
		"result_stage": {result, "fa08d2bf5f9ed12b99968ab10f93ce54e75275a3beb6ba282a98478911538b8b"},
		"pre_mutation": {pre, "a4ced7206a805ee0e686c65dee5e3aa61ec6b3ec9361d02e6a50a3a84466147e"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := qd.Digest(tc.rc)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("receipt digest moved: %s, want %s", got, tc.want)
			}
			raw, err := closureprotocol.CanonicalJSON(tc.rc)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "supersede") {
				t.Fatalf("an unsuperseding receipt serializes a supersedes field: %s", raw)
			}
		})
	}
	sup := validReceipt()
	sup.Supersedes = "not-a-digest"
	if err := qd.Validate(sup); err == nil {
		t.Fatal("a malformed supersedes reference validated")
	}
	sup.Supersedes = strings.Repeat("c", 64)
	if err := qd.Validate(sup); err != nil {
		t.Fatalf("a well-formed supersedes reference was rejected: %v", err)
	}
}
