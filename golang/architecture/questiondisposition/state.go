// SPDX-License-Identifier: AGPL-3.0-only

package questiondisposition

import (
	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
)

// OpenQuestionRef identifies a disposable architect question on the latest
// recorded result transition.
type OpenQuestionRef struct {
	QuestionID             string   `json:"question_id" yaml:"question_id"`
	QuestionText           string   `json:"question_text" yaml:"question_text"`
	BlocksClosureDimension string   `json:"blocks_closure_dimension,omitempty" yaml:"blocks_closure_dimension,omitempty"`
	ArchitectRequired      bool     `json:"architect_required" yaml:"architect_required"`
	ScopeDomain            string   `json:"scope_domain,omitempty" yaml:"scope_domain,omitempty"`
	ScopeFiles             []string `json:"scope_files,omitempty" yaml:"scope_files,omitempty"`
}

// OpenQuestionsForLatestTransition lists the architect questions carried by the
// latest result_transition_recorded event, each with its stable id. It reads
// from one verified snapshot and never writes.
func OpenQuestionsForLatestTransition(taskDir string) ([]OpenQuestionRef, error) {
	store := newStore(taskDir)
	chain, err := store.VerifyChain()
	if err != nil {
		return nil, qdErr(CodeChainVerifyFailed, "%v", err)
	}
	_, payload, ok := latestResultTransition(chain)
	if !ok {
		return nil, qdErr(CodeNoResultTransition, "no result_transition_recorded event on the ledger")
	}
	bundle, _, err := loadArchitectQuestions(taskDir, payload)
	if err != nil {
		return nil, err
	}
	var out []OpenQuestionRef
	for _, q := range bundle.Dialogue.OpenQuestions {
		out = append(out, OpenQuestionRef{
			QuestionID:             architecture.StableOpenQuestionID(q),
			QuestionText:           q.QuestionText,
			BlocksClosureDimension: q.BlocksClosureDimension,
			ArchitectRequired:      q.ArchitectRequired,
			ScopeDomain:            q.Scope.Domain,
			ScopeFiles:             append([]string(nil), q.Scope.Files...),
		})
	}
	return out, nil
}

// OpenQuestionsForPreMutation lists the architect questions carried by the
// latest task_control_projected event, for a task with no result yet (#392). It
// reads from one verified snapshot and never writes.
func OpenQuestionsForPreMutation(taskDir string) ([]OpenQuestionRef, error) {
	store := newStore(taskDir)
	chain, err := store.VerifyChain()
	if err != nil {
		return nil, qdErr(CodeChainVerifyFailed, "%v", err)
	}
	controls := taskControlProjections(taskDir, chain)
	if len(controls) == 0 {
		return nil, qdErr(CodeNoResultTransition, "no result_transition_recorded or task_control_projected event on the ledger")
	}
	latest := controls[len(controls)-1].state
	var out []OpenQuestionRef
	for _, cq := range latest.Questions {
		q, _ := findControlQuestion(latest, cq.ID)
		out = append(out, OpenQuestionRef{
			QuestionID: cq.ID, QuestionText: cq.QuestionText, BlocksClosureDimension: q.BlocksClosureDimension,
			ArchitectRequired: cq.RequiredActor == "architect",
		})
	}
	return out, nil
}

// NextAction is the single load-bearing next step for a disposed (or undisposed)
// architect question. It is advisory routing only — this owner never promotes,
// rebuilds, certifies, or completes; the named later owners do.
type NextAction string

const (
	// NextProvideOrRepairAnswer: the question is not yet authoritatively disposed.
	NextProvideOrRepairAnswer NextAction = "provide_or_repair_answer"
	// NextPromoteReusable: an answered reusable_candidate awaits the governed
	// promotion owner (Slice 8.1b). This owner does NOT promote.
	NextPromoteReusable NextAction = "promote_reusable"
	// NextReevaluateTaskLocal: an answered task-local outcome is confined to this
	// task/result; re-evaluate within the task, never a global promotion.
	NextReevaluateTaskLocal NextAction = "reevaluate_task_local"
	// NextAwaitArchitect: a deferred question awaits a later authorized disposition.
	NextAwaitArchitect NextAction = "await_architect"
	// NextAwaitAdjudication: the question is contested (conflicting immutable
	// dispositions); it awaits authorized architect adjudication.
	NextAwaitAdjudication NextAction = "await_architect_adjudication"
	// NextNone: a dismissed question is a durable explanation with no pending step.
	NextNone NextAction = "none"
)

// NextActionFor computes the single next step from a disposition receipt and
// whether the question is contested. Contested always dominates.
func NextActionFor(rc QuestionDispositionReceipt, contested bool) NextAction {
	if contested {
		return NextAwaitAdjudication
	}
	switch rc.Disposition {
	case DispositionAnswered:
		if rc.Reusability == ReusabilityReusableCandidate {
			return NextPromoteReusable
		}
		return NextReevaluateTaskLocal
	case DispositionTaskLocal:
		return NextReevaluateTaskLocal
	case DispositionDeferred:
		return NextAwaitArchitect
	case DispositionDismissed:
		return NextNone
	default:
		return NextNone
	}
}

// QuestionProjection is the derived disposition state of one question, folded
// from the verified ledger.
type QuestionProjection struct {
	QuestionID       string
	Disposed         bool
	Latest           QuestionDispositionReceipt
	Contested        bool
	ContestedDigests []string
	NextAction       NextAction
}

// ProjectQuestion folds the disposition state of a single question from one
// verified ledger snapshot. Conflicting immutable dispositions mark it contested;
// the latest (highest-sequence) disposition drives the projection otherwise. A
// governed supersession (#409) retires every receipt before it, so a linear
// supersession chain is one uncontested decision: its latest link.
func ProjectQuestion(taskDir, questionID string) (QuestionProjection, error) {
	list, err := ListRecordedDispositions(taskDir)
	if err != nil {
		return QuestionProjection{}, err
	}
	receipts := make([]QuestionDispositionReceipt, 0, len(list))
	for _, rd := range list {
		receipts = append(receipts, rd.Receipt)
	}
	fold := foldQuestion(receipts, questionID)
	proj := QuestionProjection{QuestionID: questionID}
	if len(fold) == 0 {
		proj.NextAction = NextProvideOrRepairAnswer
		return proj, nil
	}
	proj.Disposed = true
	proj.Latest = fold[len(fold)-1]
	for _, rc := range fold {
		proj.ContestedDigests = append(proj.ContestedDigests, rc.ReceiptDigestSHA256)
	}
	proj.Contested = len(proj.ContestedDigests) > 1
	proj.NextAction = NextActionFor(proj.Latest, proj.Contested)
	return proj, nil
}

// foldQuestion returns, in sequence order, the distinct receipts that are in
// force for one question, given every disposition receipt on the ledger in
// sequence order. One receipt is a decision; more than one is a contest. Its
// last element is the question's latest receipt, the one a supersession must
// name.
//
// A result-stage disposition binds a later, more specific world than a
// pre-mutation one (#392): once any exists for the question, only result-stage
// receipts are folded, so the two stages never read as contested.
//
// A receipt supersedes validly only when it names the receipt immediately
// before it -- the latest when it was recorded, which RecordDisposition
// enforces under expected-head protection. Naming the latest means the owner
// decided with the whole history in view, so a valid supersession retires every
// earlier receipt, including both sides of a contest (#409). A receipt that
// names nothing, or names anything else, retires nothing and contests what is
// in force, exactly as before supersession existed. Nothing is deleted: the
// retired receipts stay on the ledger.
func foldQuestion(receipts []QuestionDispositionReceipt, questionID string) []QuestionDispositionReceipt {
	stage := StagePreMutation
	for _, rc := range receipts {
		if rc.QuestionID == questionID && rc.Stage == StageResult {
			stage = StageResult
			break
		}
	}
	var chain []QuestionDispositionReceipt
	seen := map[string]bool{}
	for _, rc := range receipts {
		if rc.QuestionID != questionID || rc.Stage != stage || seen[rc.ReceiptDigestSHA256] {
			continue
		}
		seen[rc.ReceiptDigestSHA256] = true
		chain = append(chain, rc)
	}
	start := 0
	for i := 1; i < len(chain); i++ {
		if chain[i].Supersedes != "" && chain[i].Supersedes == chain[i-1].ReceiptDigestSHA256 {
			start = i
		}
	}
	return chain[start:]
}

// Semantic reduces a verified projection to what it MEANS, for consumers that
// act on the decision without needing the ledger machinery behind it.
//
// The interpretation lives in dispositionsemantics rather than here because
// convergence must consume it too, and this package reaches admission, which
// reaches convergence.
func Semantic(proj QuestionProjection) dispositionsemantics.Decision {
	if !proj.Disposed {
		return dispositionsemantics.Decision{}
	}
	return dispositionsemantics.Decision{
		State:                   dispositionsemantics.State(proj.Latest.Disposition),
		Contested:               proj.Contested,
		ReceiptDigestSHA256:     proj.Latest.ReceiptDigestSHA256,
		AnswerID:                proj.Latest.AnswerID,
		AnswerBytesDigestSHA256: proj.Latest.AnswerBytesDigestSHA256,
	}
}

// RecordedDecisions returns the meaning of every disposition receipt on the
// ledger, in sequence order.
//
// For consumers that must know whether the authority has spoken at all — a
// cached projection built before a receipt existed cannot be current — without
// caring what any individual decision said.
func RecordedDecisions(taskDir string) ([]dispositionsemantics.Decision, error) {
	list, err := ListRecordedDispositions(taskDir)
	if err != nil {
		return nil, err
	}
	out := make([]dispositionsemantics.Decision, 0, len(list))
	for _, rd := range list {
		out = append(out, dispositionsemantics.Decision{
			State:               dispositionsemantics.State(rd.Receipt.Disposition),
			ReceiptDigestSHA256: rd.Receipt.ReceiptDigestSHA256,
		})
	}
	return out, nil
}
