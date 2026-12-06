// SPDX-License-Identifier: AGPL-3.0-only

package convergence

import (
	"reflect"
	"testing"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
	"github.com/globulario/sensei/golang/architecture/questiongen"
)

// handAdjudicated is recordedAnswerDialogue after the UNVERIFIED
// `sensei adjudicate-answer` ran on a copy outside the task and the result was
// copied back in by hand (#404): the dialogue says the answer was adjudicated,
// and no question-disposition receipt says so.
func handAdjudicated(t *testing.T, status string) architecture.DialogueDocument {
	t.Helper()
	doc := recordedAnswerDialogue()
	opts := questiongen.AdjudicateAnswerOptions{AnswerID: "a.1", Status: status}
	if status == architecture.AnswerGovernanceSuperseded {
		doc.Answers = append(doc.Answers, architecture.ArchitectAnswer{ID: "a.2", AnswersQuestions: []string{"q.1"}, Statement: "keep it pure, always",
			Classifications: []string{architecture.AnswerTypeIntentStatement}, GovernanceStatus: architecture.AnswerGovernanceRecorded,
			RecordedAt: "2026-07-16T00:00:00Z", Author: architecture.AnswerAuthor{Role: "project_architect"}})
		opts.SupersededByAnswer = "a.2"
	}
	out, _, err := questiongen.AdjudicateAnswer(doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func answerByID(t *testing.T, doc architecture.DialogueDocument, id string) architecture.ArchitectAnswer {
	t.Helper()
	for _, a := range doc.Answers {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("answer %s missing", id)
	return architecture.ArchitectAnswer{}
}

// (1) In a task, an adjudication with no disposition receipt behind it is
// demoted to recorded -- non-probative -- and the question it claimed to
// discharge is open again. Rejection and supersession are adjudications too:
// the governed owner never produces them, so in a task they are always
// unverified.
func TestTaskDialogueDemotesAdjudicationWithoutDispositionReceipt(t *testing.T) {
	for _, status := range []string{architecture.AnswerGovernanceAcceptedForQuestion, architecture.AnswerGovernanceRejected, architecture.AnswerGovernanceSuperseded} {
		t.Run(status, func(t *testing.T) {
			in := handAdjudicated(t, status)
			before, _ := architecture.MarshalCanonicalDialogueDocumentYAML(in)
			got, demoted, err := TaskDialogueView(in, nil)
			if err != nil {
				t.Fatal(err)
			}
			a := answerByID(t, got, "a.1")
			if a.GovernanceStatus != architecture.AnswerGovernanceRecorded || a.SupersededByAnswer != "" {
				t.Fatalf("an unverified %s adjudication was honoured: %+v", status, a)
			}
			if q := got.OpenQuestions[0]; q.Status != architecture.QuestionStatusAnswered || len(q.ResolvedByAnswers) != 0 {
				t.Fatalf("the question still reads as discharged by an unverified adjudication: %+v", q)
			}
			if !reflect.DeepEqual(demoted, []string{"a.1"}) {
				t.Fatalf("demoted = %v, want [a.1]", demoted)
			}
			after, _ := architecture.MarshalCanonicalDialogueDocumentYAML(in)
			if string(before) != string(after) {
				t.Fatal("the view mutated the caller's dialogue")
			}
		})
	}
}

// (2) The same hand-set acceptance WITH an uncontested governed decision naming
// that exact answer and statement digest is exactly what
// ApplyGovernedAdjudications would have produced, so it stands.
func TestTaskDialogueKeepsAdjudicationBackedByGovernedDecision(t *testing.T) {
	in := handAdjudicated(t, architecture.AnswerGovernanceAcceptedForQuestion)
	decisions := map[string]dispositionsemantics.Decision{"q.1": {State: dispositionsemantics.Answered, ReceiptDigestSHA256: "r",
		AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("keep it pure")}}
	got, demoted, err := TaskDialogueView(in, decisions)
	if err != nil {
		t.Fatal(err)
	}
	if len(demoted) != 0 || answerByID(t, got, "a.1").GovernanceStatus != architecture.AnswerGovernanceAcceptedForQuestion ||
		got.OpenQuestions[0].Status != architecture.QuestionStatusResolved {
		t.Fatalf("a receipt-backed adjudication was demoted: demoted=%v dialogue=%+v", demoted, got)
	}
	// And it equals what the governed fold produces from the recorded answer.
	folded := ApplyGovernedAdjudications(recordedAnswerDialogue(), decisions)
	g, _ := architecture.MarshalCanonicalDialogueDocumentYAML(got)
	f, _ := architecture.MarshalCanonicalDialogueDocumentYAML(folded)
	if string(g) != string(f) {
		t.Fatalf("receipt-backed view differs from the governed fold:\n%s\n---\n%s", g, f)
	}
}

// (3) A decision naming a different statement digest -- or a contested one, or
// one about a different answer -- does not validate a hand-set acceptance.
func TestDecisionForAnotherStatementDoesNotValidateHandSetAcceptance(t *testing.T) {
	for name, d := range map[string]dispositionsemantics.Decision{
		"other_statement": {State: dispositionsemantics.Answered, ReceiptDigestSHA256: "r", AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("something else")},
		"other_answer":    {State: dispositionsemantics.TaskLocal, ReceiptDigestSHA256: "r", AnswerID: "a.2", AnswerBytesDigestSHA256: statementDigest("keep it pure")},
		"contested":       {State: dispositionsemantics.Answered, Contested: true, ReceiptDigestSHA256: "r", AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("keep it pure")},
		"dismissed":       {State: dispositionsemantics.Dismissed, ReceiptDigestSHA256: "r"},
	} {
		got, demoted, err := TaskDialogueView(handAdjudicated(t, architecture.AnswerGovernanceAcceptedForQuestion), map[string]dispositionsemantics.Decision{"q.1": d})
		if err != nil {
			t.Fatal(err)
		}
		if answerByID(t, got, "a.1").GovernanceStatus != architecture.AnswerGovernanceRecorded || got.OpenQuestions[0].Status != architecture.QuestionStatusAnswered ||
			!reflect.DeepEqual(demoted, []string{"a.1"}) {
			t.Fatalf("%s: a hand-set acceptance was validated by a decision that does not name it: %+v", name, got)
		}
	}
}

// (4) Offline (no task) evaluation is unchanged: a dialogue adjudicated with
// adjudicate-answer keeps its adjudication when convergence runs on it outside
// a task.
func TestOfflineDialogueKeepsItsAdjudication(t *testing.T) {
	for _, status := range []string{architecture.AnswerGovernanceAcceptedForQuestion, architecture.AnswerGovernanceRejected, architecture.AnswerGovernanceSuperseded} {
		in := handAdjudicated(t, status)
		got, demoted, err := governedDialogueView(in, Options{})
		if err != nil {
			t.Fatal(err)
		}
		g, _ := architecture.MarshalCanonicalDialogueDocumentYAML(got)
		w, _ := architecture.MarshalCanonicalDialogueDocumentYAML(in)
		if string(g) != string(w) || len(demoted) != 0 {
			t.Fatalf("%s: offline evaluation changed the dialogue (demoted=%v)", status, demoted)
		}
	}
	// The task flag is what turns the demotion on.
	_, demoted, err := governedDialogueView(handAdjudicated(t, architecture.AnswerGovernanceAcceptedForQuestion), Options{TaskGoverned: true})
	if err != nil || !reflect.DeepEqual(demoted, []string{"a.1"}) {
		t.Fatalf("task evaluation did not demote: %v %v", demoted, err)
	}
}

// The governed fold must leave a dialogue exactly as it was when an
// adjudication cannot be applied. questiongen.AdjudicateAnswer writes into the
// document's slices before normalizing, so folding into the caller's own
// slices left a failed adjudication half-applied -- an accepted answer and a
// resolved question with no valid dialogue behind them.
func TestGovernedFoldNeverLeavesAPartialAdjudication(t *testing.T) {
	in := recordedAnswerDialogue()
	// accepted_for_question needs a resolved binding; this one cannot resolve,
	// so normalizing the adjudicated document fails.
	in.Binding = architecture.ClaimDocumentBinding{RevisionStatus: architecture.RevisionUnavailable, GraphDigestStatus: architecture.GraphDigestUnavailable}
	ok := map[string]dispositionsemantics.Decision{"q.1": {State: dispositionsemantics.Answered, ReceiptDigestSHA256: "r",
		AnswerID: "a.1", AnswerBytesDigestSHA256: statementDigest("keep it pure")}}
	got := ApplyGovernedAdjudications(in, ok)
	for name, doc := range map[string]architecture.DialogueDocument{"returned": got, "caller's": in} {
		if doc.OpenQuestions[0].Status != architecture.QuestionStatusAnswered || doc.Answers[0].GovernanceStatus != architecture.AnswerGovernanceRecorded {
			t.Fatalf("%s dialogue carries a half-applied adjudication: %+v", name, doc)
		}
	}
}

// A demotion is an input to the iteration: a task whose dialogue carried an
// unverified adjudication must not replay an iteration computed before it was
// demoted, and a task without one keeps its existing input identity.
func TestDemotionIsBoundIntoTheSemanticInputIdentity(t *testing.T) {
	m := InputManifest{DialogueDigestSHA256: "d"}
	plain := semanticInputDigest(m)
	m.UnverifiedAdjudicationsDemoted = []string{"a.1"}
	if semanticInputDigest(m) == plain {
		t.Fatal("a demotion does not change the semantic input identity")
	}
	m.UnverifiedAdjudicationsDemoted = nil
	if semanticInputDigest(m) != plain {
		t.Fatal("an empty demotion set changed the input identity of an unaffected task")
	}
}
