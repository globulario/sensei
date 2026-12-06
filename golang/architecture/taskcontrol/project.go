// SPDX-License-Identifier: AGPL-3.0-only

package taskcontrol

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/globulario/sensei/golang/architecture"
	"github.com/globulario/sensei/golang/architecture/closure"
	"github.com/globulario/sensei/golang/architecture/dispositionsemantics"
	"github.com/globulario/sensei/golang/architecture/lifecycleaction"
	"github.com/globulario/sensei/golang/architecture/probe"
	"gopkg.in/yaml.v3"
)

type Inputs struct {
	TaskID         string
	Iteration      int
	Binding        architecture.ClaimDocumentBinding
	Permission     PermissionSummary
	Closure        closure.Report
	Dialogue       architecture.DialogueDocument
	Claims         architecture.ClaimDocument
	Probes         probe.ProbeDocument
	Results        *probe.ResultDocument
	BindingHealthy bool
	BindingErrors  []string
	GeneratedAt    string
	Receipts       []string
	DominanceEdges []DominanceEdge
	// GovernedMutation carries the ledger-derived lifecycle disposition, supplied by
	// the caller for a TYPED governed task and left zero for a task on the file
	// protocol. The action for a governed task is selected from this, never from
	// the permission scalar: once permission.modify was narrowed to mean "may
	// consume a NEW capability", reading it as an instruction produced two wrong
	// answers -- "admitted" told an agent to edit before consuming, and a spent
	// capability asked for another admission.
	GovernedMutation GovernedMutationDisposition
	// Dispositions is the governed decision about each question, keyed by
	// question ID, folded from the verified task ledger by the caller.
	//
	// The projection reads documents it is handed and never the filesystem, so
	// the fold happens at the call site. An absent entry is the zero Decision,
	// which decides nothing — what every caller that does not supply this gets.
	Dispositions map[string]dispositionsemantics.Decision
}

func Project(in Inputs) (TaskControlState, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return TaskControlState{}, errors.New("task ID is required")
	}
	state := TaskControlState{
		SchemaVersion: SchemaVersion, GeneratedBy: GeneratedBy, Binding: in.Binding,
		TaskID: strings.TrimSpace(in.TaskID), Iteration: in.Iteration,
		GeneratedAt: strings.TrimSpace(in.GeneratedAt), Permission: in.Permission,
		Receipts: clean(in.Receipts),
	}
	if in.BindingHealthy {
		state.BindingHealth = "current"
	} else {
		state.BindingHealth = "stale"
	}
	claimByID := make(map[string]architecture.Claim, len(in.Claims.Claims))
	for _, claim := range in.Claims.Claims {
		claimByID[claim.ID] = claim
	}
	probeByQuestion := map[string][]probe.EvidenceProbe{}
	resultByProbe := map[string]probe.ProbeResult{}
	if in.Results != nil {
		for _, result := range in.Results.Results {
			resultByProbe[result.ProbeID] = result
		}
	}
	for _, p := range in.Probes.Probes {
		probeByQuestion[p.QuestionID] = append(probeByQuestion[p.QuestionID], p)
		state.Probes = append(state.Probes, classifyProbe(p, resultByProbe[p.ID], in.Binding, in.Probes.Binding))
	}
	recordedAnswers := recordedAnswersByQuestion(in.Dialogue.Answers)
	questionByID := map[string]ClassifiedQuestion{}
	for _, q := range in.Dialogue.OpenQuestions {
		cq := classifyQuestion(q, probeByQuestion[q.ID], resultByProbe, in.Dispositions[q.ID], recordedAnswers[q.ID])
		questionByID[q.ID] = cq
		state.Questions = append(state.Questions, cq)
	}
	dimensionRequired := map[string]bool{}
	dimensionUncertifiable := map[string]bool{}
	for _, dim := range in.Closure.Dimensions {
		dimensionRequired[dim.Dimension] = dim.Required && dim.Applicable
		dimensionUncertifiable[dim.Dimension] = dim.State == closure.StateUncertifiable
	}
	duplicateOf := duplicateBlockers(in.Closure.Blockers, claimByID)
	dominator, err := dominanceRoots(in.Closure.Blockers, in.DominanceEdges)
	if err != nil {
		state.Limitations = append(state.Limitations, ReasonDominanceCycle)
		in.BindingHealthy = false
	}
	groupMembers := map[string][]string{}
	groupForBlocker := map[string]string{}
	for _, blocker := range in.Closure.Blockers {
		groupID := blockerGroupID(state.TaskID, blocker, claimByID)
		groupForBlocker[blocker.ID] = groupID
		groupMembers[groupID] = append(groupMembers[groupID], blocker.ID)
	}
	probeIDsByBlocker := map[string][]string{}
	for _, p := range in.Probes.Probes {
		for _, blockerID := range p.ClosureBlockerIDs {
			probeIDsByBlocker[blockerID] = append(probeIDsByBlocker[blockerID], p.ID)
		}
	}
	for _, blocker := range in.Closure.Blockers {
		cb := ClassifiedBlocker{
			ID: blocker.ID, Dimension: blocker.Dimension, Severity: blocker.Severity,
			Code: blocker.Code, Statement: blocker.Summary, Consequence: blocker.RequiredNextAction,
			GroupID: groupForBlocker[blocker.ID], QuestionIDs: clean(blocker.QuestionIDs),
			ProbeIDs: clean(probeIDsByBlocker[blocker.ID]), ClaimIDs: clean(blocker.ClaimIDs),
			NodeIDs: clean(blocker.NodeIDs), Files: clean(blocker.Files),
			LoadBearing: dimensionRequired[blocker.Dimension],
		}
		switch {
		case !in.BindingHealthy || dimensionUncertifiable[blocker.Dimension]:
			cb.Disposition = ClassUncertifiable
			cb.ReasonCodes = append(cb.ReasonCodes, in.BindingErrors...)
		case duplicateOf[blocker.ID] != "":
			cb.Disposition = ClassDuplicate
			cb.DuplicateOf = duplicateOf[blocker.ID]
		case dominator[blocker.ID] != "" && dominator[blocker.ID] != blocker.ID:
			cb.Disposition = ClassDominated
			cb.DominatorID = dominator[blocker.ID]
		case !cb.LoadBearing:
			cb.Disposition = ClassNonBlockingUnknown
		default:
			cb.Disposition = blockerClassFromQuestions(cb.QuestionIDs, questionByID)
		}
		state.Blockers = append(state.Blockers, cb)
	}
	state.Questions = classifyDominatedQuestions(state.Questions, state.Blockers)
	for i := range state.Questions {
		var groupIDs []string
		for _, blockerID := range state.Questions[i].BlockerIDs {
			if groupID := groupForBlocker[blockerID]; groupID != "" {
				groupIDs = append(groupIDs, groupID)
			}
		}
		groupIDs = clean(groupIDs)
		if len(groupIDs) > 0 {
			state.Questions[i].GroupID = groupIDs[0]
		}
		questionByID[state.Questions[i].ID] = state.Questions[i]
	}
	state.Groups = buildGroups(state.Blockers, state.Questions, state.Probes, groupMembers, groupForBlocker)
	sortState(&state)
	state.Summary = summarize(state.Blockers, state.Groups)
	state.Evidence = summarizeEvidence(state.Probes)
	state.PrimaryBlocker = primaryBlocker(state.Blockers)
	state.PrimaryQuestion = primaryQuestion(state.Questions)
	state.NextAction = selectNextAction(state, in.BindingHealthy, in.GovernedMutation)
	if err := validateAccounting(state); err != nil {
		state.Limitations = append(state.Limitations, err.Error())
		state.NextAction = NextAction{Kind: ActionProvideMissingInput, Summary: "repair task-control accounting before proceeding"}
	}
	state.Limitations = clean(append(state.Limitations, in.BindingErrors...))
	state.ReceiptDigestSHA256 = StateDigest(state)
	return state, nil
}

func classifyDominatedQuestions(questions []ClassifiedQuestion, blockers []ClassifiedBlocker) []ClassifiedQuestion {
	questionByBlocker := map[string][]string{}
	blockerByID := map[string]ClassifiedBlocker{}
	for _, blocker := range blockers {
		blockerByID[blocker.ID] = blocker
		for _, questionID := range blocker.QuestionIDs {
			questionByBlocker[blocker.ID] = append(questionByBlocker[blocker.ID], questionID)
		}
	}
	for i := range questions {
		var targets []string
		allReduced := len(questions[i].BlockerIDs) > 0
		duplicateOnly := true
		for _, blockerID := range questions[i].BlockerIDs {
			blocker := blockerByID[blockerID]
			targetBlocker := blocker.DominatorID
			if targetBlocker == "" {
				targetBlocker = blocker.DuplicateOf
			}
			if targetBlocker == "" {
				allReduced = false
				break
			}
			if blocker.Disposition != ClassDuplicate {
				duplicateOnly = false
			}
			for _, targetQuestion := range questionByBlocker[targetBlocker] {
				if targetQuestion != questions[i].ID {
					targets = append(targets, targetQuestion)
				}
			}
		}
		targets = clean(targets)
		if !allReduced || len(targets) == 0 {
			continue
		}
		questions[i].ResolutionClass = ClassDominated
		if duplicateOnly {
			questions[i].ResolutionClass = ClassDuplicate
		}
		questions[i].BlockingEffect = "reduced"
		questions[i].DominantQuestionID = targets[0]
		questions[i].RequiredActor = "none"
		questions[i].AnswerabilityBasis = clean(append(questions[i].AnswerabilityBasis, "explicit blocker relationship routes this question through "+targets[0]))
	}
	return questions
}

func classifyProbe(p probe.EvidenceProbe, result probe.ProbeResult, taskBinding, probeBinding architecture.ClaimDocumentBinding) ClassifiedProbe {
	cp := ClassifiedProbe{ID: p.ID, QuestionID: p.QuestionID, Kind: p.ProbeKind, SafetyClass: p.SafetyClass}
	for _, step := range p.Steps {
		if step.Target != "" {
			cp.TargetFiles = append(cp.TargetFiles, step.Target)
		}
		if step.Command != "" {
			cp.Disposition = ProbeRejected
			cp.ReasonCodes = append(cp.ReasonCodes, "task.probe.command_forbidden")
		}
	}
	if result.ProbeID != "" {
		cp.Disposition = result.ResultStatus
		return normalizeClassifiedProbe(cp)
	}
	if cp.Disposition == ProbeRejected {
		return normalizeClassifiedProbe(cp)
	}
	switch {
	case !bindingEqual(taskBinding, probeBinding):
		cp.Disposition = ProbeRejected
		cp.ReasonCodes = append(cp.ReasonCodes, "task.probe.input_stale")
	case p.Status == probe.StatusSuperseded:
		cp.Disposition = ProbeSuperseded
	case p.Status == probe.StatusUnavailable:
		cp.Disposition = ProbeUnavailable
	case p.SafetyClass != probe.SafetyStaticRead || p.ApprovalGate != probe.GateNone || !p.AutomaticExecutionAllowed:
		cp.Disposition = ProbeRejected
		cp.ReasonCodes = append(cp.ReasonCodes, "task.probe.safety_not_automatic")
	case p.ProbeKind != probe.KindSourceReceiptVerification:
		cp.Disposition = ProbeRejected
		cp.ReasonCodes = append(cp.ReasonCodes, "task.probe.kind_unsupported")
	default:
		cp.Disposition = ProbeEligible
	}
	return normalizeClassifiedProbe(cp)
}

// recordedAnswersByQuestion indexes the answers whose governance status is
// still `recorded` -- written down, never adjudicated -- by the question they
// answer.
func recordedAnswersByQuestion(answers []architecture.ArchitectAnswer) map[string][]architecture.ArchitectAnswer {
	out := map[string][]architecture.ArchitectAnswer{}
	for _, a := range answers {
		if a.GovernanceStatus != architecture.AnswerGovernanceRecorded || len(a.AnswersQuestions) == 0 {
			continue
		}
		out[a.AnswersQuestions[0]] = append(out[a.AnswersQuestions[0]], a)
	}
	return out
}

// acceptsRecordedAnswer reports whether a single uncontested decision names one
// of the recorded answers exactly: its id and the digest of its current
// statement. Only then will the governed fold adjudicate it; any other decision
// adjudicates nothing, however settled it looks.
func acceptsRecordedAnswer(decided dispositionsemantics.Decision, recorded []architecture.ArchitectAnswer) bool {
	answerID, statementDigest, ok := decided.AcceptedAnswer()
	if !ok {
		return false
	}
	for _, a := range recorded {
		if a.ID == answerID && sha256Hex(a.Statement) == statementDigest {
			return true
		}
	}
	return false
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func classifyQuestion(q architecture.OpenQuestion, probes []probe.EvidenceProbe, results map[string]probe.ProbeResult, decided dispositionsemantics.Decision, recordedAnswers []architecture.ArchitectAnswer) ClassifiedQuestion {
	cq := ClassifiedQuestion{
		ID: q.ID, BlockingEffect: "load_bearing", Priority: q.Priority,
		QuestionText: q.QuestionText, BlockerIDs: clean(q.BlocksClosureBlockers),
		ClaimIDs: clean(q.BlocksClaims),
	}
	for _, p := range probes {
		cq.ProbeIDs = append(cq.ProbeIDs, p.ID)
	}
	cq.ProbeIDs = clean(cq.ProbeIDs)
	// #392: a RECORDED answer is non-probative; the question is not resolved
	// until a governed disposition adjudicates it. Reading `answered` as a
	// resolved lifecycle made the blocker look delivered while the selector
	// fell through to advance_convergence, which replays and discharges
	// nothing. A contested decision adjudicates nothing either.
	//
	// #409: nor does a decision naming another answer or statement digest
	// (e.g. the statement was edited after it). It counted as a decision, so
	// the question read as "lifecycle already resolved" with no way out, and a
	// second plain disposition only contests it. When any decision exists, the
	// discharge is a governed supersession of its latest receipt.
	if q.Status == architecture.QuestionStatusAnswered && len(recordedAnswers) > 0 && !acceptsRecordedAnswer(decided, recordedAnswers) {
		var ids []string
		for _, a := range recordedAnswers {
			ids = append(ids, a.ID)
		}
		cq.ResolutionClass, cq.RequiredActor = ClassAdjudicationRequired, "architect"
		cq.AwaitingAdjudicationAnswerIDs = clean(ids)
		cq.AnswerabilityBasis = []string{"answer " + cq.AwaitingAdjudicationAnswerIDs[0] + " is recorded but not adjudicated by the question-disposition owner"}
		if decided.Recorded() && decided.ReceiptDigestSHA256 != "" {
			cq.SupersedesReceiptDigestSHA256 = decided.ReceiptDigestSHA256
			why := "names another answer or statement"
			if decided.IsContested() {
				why = "is contested"
			}
			cq.AnswerabilityBasis = append(cq.AnswerabilityBasis, "governed disposition receipt "+decided.ReceiptDigestSHA256+" "+why+"; it must be superseded")
		}
		return cq
	}
	switch q.Status {
	case architecture.QuestionStatusAnswered, architecture.QuestionStatusResolved, architecture.QuestionStatusSuperseded:
		cq.ResolutionClass, cq.RequiredActor = ClassMechanicallyAnswerable, "system"
		cq.AnswerabilityBasis = []string{"question lifecycle is already resolved"}
		return cq
	}
	// A governed disposition is a decision that has already been taken about this
	// question, by an actor, with a rationale, recorded in the task ledger. Read
	// here so the projection stops demanding an answer nobody intends to give
	// (#230): the dismissal path existed and was recorded, and nothing consulted
	// it.
	//
	// What the decision MEANS is dispositionsemantics'' to answer; what it does
	// to a task-control class is this package''s. A contested or unrecognised
	// decision decides nothing, and an `answered` receipt leaves the dialogue
	// document authoritative, so neither predicate fires for them.
	switch {
	case decided.DismissesEvidenceDemand():
		cq.ResolutionClass, cq.RequiredActor, cq.BlockingEffect = ClassGovernedDisposed, "none", "non_blocking"
		cq.AnswerabilityBasis = []string{"dismissed by governed disposition receipt " + decided.DecisionReceipt()}
		return cq
	case decided.RequiresArchitectJudgement():
		cq.ResolutionClass, cq.RequiredActor = ClassArchitectJudgementRequired, "architect"
		cq.AnswerabilityBasis = []string{"deferred by governed disposition receipt " + decided.DecisionReceipt()}
		return cq
	}
	for _, p := range probes {
		if result := results[p.ID]; result.ProbeID != "" {
			cq.AnswerabilityBasis = append(cq.AnswerabilityBasis, result.ResultStatus+" static observation "+result.ID+" awaits closure interpretation")
			continue
		}
		if p.Status == probe.StatusProposed && p.SafetyClass == probe.SafetyStaticRead && p.AutomaticExecutionAllowed && p.ApprovalGate == probe.GateNone && p.ProbeKind == probe.KindSourceReceiptVerification {
			cq.ResolutionClass, cq.RequiredActor = ClassStaticProbeAnswerable, "system"
			cq.AnswerabilityBasis = append(cq.AnswerabilityBasis, "eligible static-read probe "+p.ID)
		}
	}
	if cq.ResolutionClass != "" {
		return cq
	}
	if q.ArchitectRequired && hasNormativeAnswerType(q.AcceptedAnswerTypes) {
		cq.ResolutionClass, cq.RequiredActor = ClassArchitectJudgementRequired, "architect"
		cq.AnswerabilityBasis = []string{"repository-local evidence cannot select the required normative direction"}
		return cq
	}
	if len(q.BlocksClosureBlockers) == 0 {
		cq.ResolutionClass, cq.RequiredActor, cq.BlockingEffect = ClassNonBlockingUnknown, "none", "non_blocking"
		cq.AnswerabilityBasis = []string{"question is not linked to a closure blocker"}
		return cq
	}
	cq.ResolutionClass, cq.RequiredActor = ClassActiveUnresolved, "evidence_provider"
	cq.AnswerabilityBasis = clean(append(cq.AnswerabilityBasis, "no completed determining evidence or eligible static probe"))
	return cq
}

func duplicateBlockers(blockers []closure.Blocker, claims map[string]architecture.Claim) map[string]string {
	first := map[string]string{}
	out := map[string]string{}
	for _, blocker := range blockers {
		key := blockerIdentity(blocker, claims)
		if prior := first[key]; prior != "" {
			out[blocker.ID] = prior
		} else {
			first[key] = blocker.ID
		}
	}
	return out
}

func blockerIdentity(b closure.Blocker, claims map[string]architecture.Claim) string {
	return strings.Join([]string{b.Dimension, b.Code, b.RequiredNextAction, blockerSubject(b, claims), strings.Join(clean(b.ClaimIDs), ","), strings.Join(clean(b.NodeIDs), ","), strings.Join(clean(b.Files), ",")}, "\x1f")
}

func blockerGroupID(taskID string, b closure.Blocker, claims map[string]architecture.Claim) string {
	parts := []string{taskID, b.Dimension, b.Code, blockerSubject(b, claims), b.RequiredNextAction}
	sum := sha1.Sum([]byte(strings.Join(parts, "|")))
	return "blocker-group." + hex.EncodeToString(sum[:])[:16]
}

func blockerSubject(b closure.Blocker, claims map[string]architecture.Claim) string {
	var subjects []string
	for _, id := range b.ClaimIDs {
		if claim, ok := claims[id]; ok {
			subjects = append(subjects, claim.Statement.Subject+"|"+claim.Statement.Predicate+"|"+claim.ArchitecturalPlane)
		}
	}
	if len(subjects) == 0 {
		subjects = append(subjects, b.NodeIDs...)
	}
	if len(subjects) == 0 {
		subjects = append(subjects, b.Files...)
	}
	return strings.Join(clean(subjects), ",")
}

func dominanceRoots(blockers []closure.Blocker, edges []DominanceEdge) (map[string]string, error) {
	known := map[string]bool{}
	for _, blocker := range blockers {
		known[blocker.ID] = true
	}
	parent := map[string]string{}
	for _, edge := range edges {
		if !known[edge.DominatorID] || !known[edge.DominatedID] || edge.DominatorID == edge.DominatedID || strings.TrimSpace(edge.ReasonCode) == "" {
			return nil, errors.New(ReasonDominanceCycle)
		}
		if prior := parent[edge.DominatedID]; prior != "" && prior != edge.DominatorID {
			return nil, errors.New(ReasonDominanceCycle)
		}
		parent[edge.DominatedID] = edge.DominatorID
	}
	out := map[string]string{}
	for id := range known {
		seen := map[string]bool{id: true}
		root := id
		for parent[root] != "" {
			root = parent[root]
			if seen[root] {
				return nil, errors.New(ReasonDominanceCycle)
			}
			seen[root] = true
		}
		out[id] = root
	}
	return out, nil
}

// firstUndeliveredRootBlocker returns the first active load-bearing root
// blocker that no question covers, and the party closure registers as able to
// discharge its action.
func firstUndeliveredRootBlocker(state TaskControlState) (*ClassifiedBlocker, string) {
	byID := map[string]*ClassifiedBlocker{}
	for i := range state.Blockers {
		byID[state.Blockers[i].ID] = &state.Blockers[i]
	}
	for _, g := range state.Groups {
		b := byID[g.RootBlockerID]
		if b == nil || !b.LoadBearing || len(b.QuestionIDs) > 0 || len(g.QuestionIDs) > 0 ||
			b.Disposition == ClassDominated || b.Disposition == ClassDuplicate || b.Disposition == ClassMechanicallyAnswerable {
			continue
		}
		if party, ok := closure.DischargePaths[b.Consequence]; ok {
			return b, party
		}
	}
	return nil, ""
}

// firstBlockerWithConsequence returns the first non-dominated, non-duplicate
// blocker whose required next action is the given one.
func firstBlockerWithConsequence(blockers []ClassifiedBlocker, action string) string {
	for _, b := range blockers {
		if b.Consequence == action && b.Disposition != ClassDominated && b.Disposition != ClassDuplicate {
			return b.ID
		}
	}
	return ""
}

func blockerClassFromQuestions(ids []string, questions map[string]ClassifiedQuestion) string {
	best := ClassActiveUnresolved
	for _, id := range ids {
		switch questions[id].ResolutionClass {
		case ClassStaticProbeAnswerable:
			return ClassStaticProbeAnswerable
		case ClassArchitectJudgementRequired, ClassAdjudicationRequired:
			// Adjudicating a recorded answer is an architect judgement made
			// through the verified owner; the blocker accounts as one.
			best = ClassArchitectJudgementRequired
		case ClassMechanicallyAnswerable:
			if best == ClassActiveUnresolved {
				best = ClassMechanicallyAnswerable
			}
		case ClassUncertifiable:
			return ClassUncertifiable
		}
	}
	return best
}

func buildGroups(blockers []ClassifiedBlocker, questions []ClassifiedQuestion, probes []ClassifiedProbe, members map[string][]string, groupFor map[string]string) []BlockerGroup {
	byID := map[string]ClassifiedBlocker{}
	for _, blocker := range blockers {
		byID[blocker.ID] = blocker
	}
	questionGroups := map[string][]string{}
	for _, q := range questions {
		for _, blockerID := range q.BlockerIDs {
			questionGroups[groupFor[blockerID]] = append(questionGroups[groupFor[blockerID]], q.ID)
		}
	}
	probeGroups := map[string][]string{}
	questionByID := map[string]ClassifiedQuestion{}
	for _, q := range questions {
		questionByID[q.ID] = q
	}
	for _, p := range probes {
		for _, blockerID := range questionByID[p.QuestionID].BlockerIDs {
			probeGroups[groupFor[blockerID]] = append(probeGroups[groupFor[blockerID]], p.ID)
		}
	}
	var out []BlockerGroup
	for groupID, ids := range members {
		ids = clean(ids)
		root := ids[0]
		var files, consequences []string
		for _, id := range ids {
			b := byID[id]
			files = append(files, b.Files...)
			consequences = append(consequences, b.Consequence)
			if b.Disposition != ClassDuplicate && b.Disposition != ClassDominated && blockerLess(b, byID[root]) {
				root = id
			}
		}
		var dependent []string
		for _, id := range ids {
			if id != root {
				dependent = append(dependent, id)
			}
		}
		out = append(out, BlockerGroup{ID: groupID, RootBlockerID: root, DependentBlockerIDs: clean(dependent), QuestionIDs: clean(questionGroups[groupID]), ProbeIDs: clean(probeGroups[groupID]), AffectedFiles: clean(files), AdmissionConsequences: clean(consequences)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func summarize(blockers []ClassifiedBlocker, groups []BlockerGroup) Summary {
	s := Summary{TotalBlockers: len(blockers)}
	byID := make(map[string]ClassifiedBlocker, len(blockers))
	for _, blocker := range blockers {
		byID[blocker.ID] = blocker
		switch blocker.Disposition {
		case ClassMechanicallyAnswerable:
			s.MechanicallyResolved++
		case ClassStaticProbeAnswerable:
			s.StaticProbeAnswerable++
		case ClassArchitectJudgementRequired:
			s.ArchitectJudgementRequired++
		case ClassNonBlockingUnknown:
			s.NonBlockingUnknown++
		case ClassDominated:
			s.Dominated++
		case ClassDuplicate:
			s.Duplicate++
		case ClassActiveUnresolved:
			s.ActiveUnresolved++
		case ClassUncertifiable:
			s.Uncertifiable++
		}
	}
	for _, group := range groups {
		root := byID[group.RootBlockerID]
		if root.LoadBearing && root.Disposition != ClassDominated && root.Disposition != ClassDuplicate && root.Disposition != ClassMechanicallyAnswerable {
			s.ActiveRootBlockers++
		}
	}
	return s
}

func summarizeEvidence(probes []ClassifiedProbe) EvidenceProgress {
	s := EvidenceProgress{Total: len(probes)}
	for _, p := range probes {
		switch p.Disposition {
		case ProbeEligible:
			s.Eligible++
		case ProbeCompleted:
			s.Completed++
		case ProbeInconclusive:
			s.Inconclusive++
		case ProbeFailed:
			s.Failed++
		case ProbeRejected:
			s.Rejected++
		case ProbeUnavailable:
			s.Unavailable++
		}
	}
	return s
}

func primaryBlocker(blockers []ClassifiedBlocker) *ClassifiedBlocker {
	var candidates []ClassifiedBlocker
	for _, blocker := range blockers {
		if blocker.LoadBearing && blocker.Disposition != ClassDuplicate && blocker.Disposition != ClassDominated && blocker.Disposition != ClassMechanicallyAnswerable {
			candidates = append(candidates, blocker)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool { return blockerLess(candidates[i], candidates[j]) })
	return &candidates[0]
}

func primaryQuestion(questions []ClassifiedQuestion) *ClassifiedQuestion {
	var candidates []ClassifiedQuestion
	for _, q := range questions {
		if q.ResolutionClass == ClassArchitectJudgementRequired {
			candidates = append(candidates, q)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if priorityRank(candidates[i].Priority) != priorityRank(candidates[j].Priority) {
			return priorityRank(candidates[i].Priority) < priorityRank(candidates[j].Priority)
		}
		if len(candidates[i].BlockerIDs) != len(candidates[j].BlockerIDs) {
			return len(candidates[i].BlockerIDs) > len(candidates[j].BlockerIDs)
		}
		return candidates[i].ID < candidates[j].ID
	})
	return &candidates[0]
}

// GovernedMutationDisposition is what a typed governed chain says about the
// mutation step. Zero means "not a typed governed task": the file protocol's
// established behaviour is preserved untouched.
type GovernedMutationDisposition struct {
	// Governed is true only when typed authority resolved on this chain.
	Governed bool
	// CapabilityAvailable is true when a decision binds and its single-use
	// capability has NOT been consumed.
	CapabilityAvailable bool
	// CapabilityConsumed is true when the capability was validly spent.
	//
	// It deliberately does NOT imply that an application remains to be done.
	// Whether the mutation was already applied is the recovery question the
	// application bridge owns, and this projection must not answer it.
	CapabilityConsumed bool
	// Disposition is the full lifecycle fact the owner decides from. The two
	// booleans above are retained for callers that only ask about the mutation
	// grant; the ACTION comes from here.
	Disposition lifecycleaction.Disposition
}

// SelectNextActionFor re-selects the next action for an already-projected state
// under a current governance disposition. It exists so a caller refreshing a
// cached projection cannot leave the action describing a superseded permission.
func SelectNextActionFor(state TaskControlState, gov GovernedMutationDisposition) NextAction {
	return selectNextAction(state, state.BindingHealth == "current", gov)
}

func selectNextAction(state TaskControlState, bindingHealthy bool, gov GovernedMutationDisposition) NextAction {
	if !bindingHealthy {
		return NextAction{Kind: ActionRepairBinding, Summary: "repair the stale or invalid task binding"}
	}
	if state.Evidence.Eligible > 0 {
		return NextAction{Kind: ActionRunStaticEvidence, TargetID: firstEligibleProbe(state.Probes), Summary: "execute the next bounded static evidence batch", CommandHint: "sensei advance-task --active"}
	}
	// R-CLOSURE-01 (INV-CLOSURE-LIVENESS): Sensei's own obstructions come
	// first. A tooling defect is reported as Sensei's, and stale extraction is
	// refreshed before any participant is asked something the refresh may
	// change or retire. Neither is presented as a participant's missing input.
	if id := firstBlockerWithConsequence(state.Blockers, closure.ActionReportToolingDefect); id != "" {
		return NextAction{Kind: ActionReportToolingDefect, TargetID: id, Summary: "Sensei cannot offer a path out of this blocker; report the governance tooling defect to the Sensei maintainer"}
	}
	if id := firstBlockerWithConsequence(state.Blockers, closure.ActionRefreshExtraction); id != "" {
		return NextAction{Kind: ActionRefreshExtraction, TargetID: id, Summary: "re-extract the claims whose source changed since extraction, then reassess (a refresh may confirm, contradict, replace or retire them)", CommandHint: "sensei import --refresh"}
	}
	for _, q := range state.Questions {
		if q.ResolutionClass == ClassActiveUnresolved {
			return NextAction{Kind: ActionProvideExternalEvidence, TargetID: q.ID, Summary: "provide the missing evidence for the primary unresolved question"}
		}
	}
	if state.PrimaryQuestion != nil {
		return NextAction{Kind: ActionAnswerArchitectQuestion, TargetID: state.PrimaryQuestion.ID, Summary: state.PrimaryQuestion.QuestionText}
	}
	// #392 (INV-CLOSURE-LIVENESS): a recorded-but-unadjudicated answer is
	// discharged only by adjudication through the identity-verified
	// question-disposition owner. advance_convergence would replay and
	// discharge nothing, and the unverified `adjudicate-answer` refuses a
	// task-governed question, so this is the one path out.
	for _, q := range state.Questions {
		if q.ResolutionClass != ClassAdjudicationRequired || len(q.AwaitingAdjudicationAnswerIDs) == 0 {
			continue
		}
		if q.SupersedesReceiptDigestSHA256 != "" {
			// #409: a decision exists but adjudicated none of the recorded
			// answers. Only a governed supersession of its latest receipt
			// discharges it; a plain disposition would contest it.
			return NextAction{
				Kind: ActionSupersedeDisposition, TargetID: q.ID,
				Summary: "supersede governed disposition " + q.SupersedesReceiptDigestSHA256 + ", which adjudicated none of the recorded answers to \"" + q.QuestionText +
					"\", by adjudicating " + q.AwaitingAdjudicationAnswerIDs[0] + " through the identity-verified question-disposition owner (an acceptance message is not adjudication)",
				CommandHint: "sensei disposition-question --question " + q.ID + " --supersedes " + q.SupersedesReceiptDigestSHA256 +
					" --disposition answered --answer-id " + q.AwaitingAdjudicationAnswerIDs[0] + " --reusability task_local|reusable_candidate --rationale <why>",
			}
		}
		return NextAction{
			Kind: ActionAdjudicateAnswer, TargetID: q.ID,
			Summary: "adjudicate the recorded answer " + q.AwaitingAdjudicationAnswerIDs[0] + " to \"" + q.QuestionText +
				"\" through the identity-verified question-disposition owner (a recorded answer is non-probative; an acceptance message is not adjudication)",
			CommandHint: "sensei disposition-question --question " + q.ID + " --disposition answered --answer-id " + q.AwaitingAdjudicationAnswerIDs[0] +
				" --reusability task_local|reusable_candidate --rationale <why>",
		}
	}
	if state.Summary.ActiveRootBlockers > 0 {
		// INV-CLOSURE-LIVENESS: an obligation must reach its responsible party.
		if b, party := firstUndeliveredRootBlocker(state); b != nil {
			switch party {
			case closure.PartyArchitect:
				return NextAction{Kind: ActionArchitectDecisionRequired, TargetID: b.ID, Summary: "architect decision required (" + b.Consequence + "): " + b.Statement}
			case closure.PartyImplementor:
				return NextAction{Kind: ActionImplementorActionRequired, TargetID: b.ID, Summary: "implementor action required (" + b.Consequence + "): " + b.Statement}
			}
		}
		return NextAction{Kind: ActionAdvanceConvergence, TargetID: state.TaskID, Summary: "advance one convergence iteration with the current evidence"}
	}
	// A TYPED governed task selects from the ledger disposition. The permission
	// scalar answers "may a new capability be consumed" and is not an
	// instruction; both of its old readings were wrong once it meant that.
	if gov.Governed {
		// The lifecycle owner decides; this adapter only presents. Reconstructing
		// an action from the permission scalar is what made three readers give
		// three answers for the same state.
		switch a := lifecycleaction.Select(gov.Disposition); a {
		case lifecycleaction.ConsumeCapability:
			return NextAction{Kind: ActionConsumeCapability, TargetID: state.TaskID, Summary: "run consume-admission to spend the single-use capability for this exact operation set, before applying any mutation"}
		case lifecycleaction.VerifyAdmission:
			return NextAction{Kind: ActionVerifyAdmission, TargetID: state.TaskID, Summary: "run verify-admission to reconcile and record the consumed operation"}
		case lifecycleaction.VerifyScope:
			return NextAction{Kind: ActionVerifyAdmission, TargetID: state.TaskID, Summary: "run verify-admission to verify the scope of the observed change"}
		case lifecycleaction.RecordResultTransition:
			return NextAction{Kind: ActionRecordResultTransition, TargetID: state.TaskID, Summary: "record the result transition, rebuilding and binding the result architecture"}
		case lifecycleaction.MechanicalRepair:
			return NextAction{Kind: ActionMechanicalRepair, TargetID: state.TaskID, Summary: "perform the mechanical repair the scope verification requires"}
		case lifecycleaction.DecideAdmission:
			return NextAction{Kind: ActionDecideAdmission, TargetID: state.TaskID, Summary: "decide admission for the exact scope"}
		case lifecycleaction.ResolveAuthority:
			return NextAction{Kind: ActionResolveAuthority, TargetID: state.TaskID, Summary: "resolve typed authority for this task"}
		case lifecycleaction.None:
			return NextAction{Kind: ActionNone, TargetID: state.TaskID, Summary: "admission refused; no legal advance from this state"}
		default:
			// Blocked, or Unavailable inside a branch that already asserted the
			// task IS governed -- a contradiction between this adapter's claim
			// and the owner's verdict. Compatibility lives in the `else` branch
			// below, reached only when this adapter does not claim governance;
			// falling through from HERE would let a state nothing should act on
			// reach the ordinary selection and complete the task. Never
			// admission, mutation, completion -- and never the action this
			// state previously carried.
			return NextAction{Kind: ActionNone, TargetID: state.TaskID, Summary: "the governed lifecycle state is inconsistent or unrecognised; no action is safe until it is resolved"}
		}
	} else {
		// File protocol: established behaviour, unchanged.
		if strings.Contains(state.Permission.Modify, "admitted") {
			return NextAction{Kind: ActionPerformAdmittedEdit, TargetID: state.TaskID, Summary: "perform only the admitted edit"}
		}
		if state.Permission.Modify == "waiting" {
			return NextAction{Kind: ActionRequestMutation, TargetID: state.TaskID, Summary: "request mutation admission for the exact scope"}
		}
	}
	return NextAction{Kind: ActionCompleteTask, TargetID: state.TaskID, Summary: "complete the task and preserve final receipts"}
}

func validateAccounting(state TaskControlState) error {
	s := state.Summary
	accounted := s.MechanicallyResolved + s.StaticProbeAnswerable + s.ArchitectJudgementRequired + s.NonBlockingUnknown + s.Dominated + s.Duplicate + s.ActiveUnresolved + s.Uncertifiable
	if accounted != s.TotalBlockers {
		return fmt.Errorf("task.control.accounting_mismatch: blockers=%d accounted=%d", s.TotalBlockers, accounted)
	}
	for _, q := range state.Questions {
		if q.ResolutionClass == "" {
			return fmt.Errorf("task.control.accounting_mismatch: question %s has no resolution_class", q.ID)
		}
	}
	for _, p := range state.Probes {
		if p.Disposition == "" {
			return fmt.Errorf("task.control.accounting_mismatch: probe %s has no disposition", p.ID)
		}
	}
	if state.NextAction.Kind == "" {
		return errors.New(ReasonNoPrimaryAction)
	}
	return nil
}

func MarshalYAML(state TaskControlState) ([]byte, error) {
	state.ReceiptDigestSHA256 = StateDigest(state)
	return yaml.Marshal(Envelope{TaskControl: state})
}

func UnmarshalYAML(data []byte) (TaskControlState, error) {
	var env Envelope
	if err := yaml.Unmarshal(data, &env); err != nil {
		return TaskControlState{}, err
	}
	if env.TaskControl.SchemaVersion != SchemaVersion {
		return TaskControlState{}, errors.New("missing or unsupported task_control schema")
	}
	if env.TaskControl.ReceiptDigestSHA256 != StateDigest(env.TaskControl) {
		return TaskControlState{}, errors.New("task control digest mismatch")
	}
	return env.TaskControl, nil
}

func StateDigest(state TaskControlState) string {
	state = normalizeDigestState(state)
	state.ReceiptDigestSHA256 = ""
	raw, _ := json.Marshal(state)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func normalizeDigestState(state TaskControlState) TaskControlState {
	state.Permission.ExactScope = nilIfEmpty(state.Permission.ExactScope)
	state.Blockers = nilBlockersIfEmpty(state.Blockers)
	for i := range state.Blockers {
		state.Blockers[i].QuestionIDs = nilIfEmpty(state.Blockers[i].QuestionIDs)
		state.Blockers[i].ProbeIDs = nilIfEmpty(state.Blockers[i].ProbeIDs)
		state.Blockers[i].ClaimIDs = nilIfEmpty(state.Blockers[i].ClaimIDs)
		state.Blockers[i].NodeIDs = nilIfEmpty(state.Blockers[i].NodeIDs)
		state.Blockers[i].Files = nilIfEmpty(state.Blockers[i].Files)
		state.Blockers[i].ReasonCodes = nilIfEmpty(state.Blockers[i].ReasonCodes)
	}
	state.Questions = nilQuestionsIfEmpty(state.Questions)
	for i := range state.Questions {
		state.Questions[i].AnswerabilityBasis = nilIfEmpty(state.Questions[i].AnswerabilityBasis)
		state.Questions[i].BlockerIDs = nilIfEmpty(state.Questions[i].BlockerIDs)
		state.Questions[i].ClaimIDs = nilIfEmpty(state.Questions[i].ClaimIDs)
		state.Questions[i].ProbeIDs = nilIfEmpty(state.Questions[i].ProbeIDs)
		state.Questions[i].AwaitingAdjudicationAnswerIDs = nilIfEmpty(state.Questions[i].AwaitingAdjudicationAnswerIDs)
	}
	state.Probes = nilProbesIfEmpty(state.Probes)
	for i := range state.Probes {
		state.Probes[i].ReasonCodes = nilIfEmpty(state.Probes[i].ReasonCodes)
		state.Probes[i].TargetFiles = nilIfEmpty(state.Probes[i].TargetFiles)
	}
	state.Groups = nilGroupsIfEmpty(state.Groups)
	for i := range state.Groups {
		state.Groups[i].DependentBlockerIDs = nilIfEmpty(state.Groups[i].DependentBlockerIDs)
		state.Groups[i].QuestionIDs = nilIfEmpty(state.Groups[i].QuestionIDs)
		state.Groups[i].ProbeIDs = nilIfEmpty(state.Groups[i].ProbeIDs)
		state.Groups[i].AffectedFiles = nilIfEmpty(state.Groups[i].AffectedFiles)
		state.Groups[i].AdmissionConsequences = nilIfEmpty(state.Groups[i].AdmissionConsequences)
	}
	state.Limitations = nilIfEmpty(state.Limitations)
	state.Receipts = nilIfEmpty(state.Receipts)
	return state
}

func nilIfEmpty(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return values
}

func nilBlockersIfEmpty(values []ClassifiedBlocker) []ClassifiedBlocker {
	if len(values) == 0 {
		return nil
	}
	return values
}

func nilQuestionsIfEmpty(values []ClassifiedQuestion) []ClassifiedQuestion {
	if len(values) == 0 {
		return nil
	}
	return values
}

func nilProbesIfEmpty(values []ClassifiedProbe) []ClassifiedProbe {
	if len(values) == 0 {
		return nil
	}
	return values
}

func nilGroupsIfEmpty(values []BlockerGroup) []BlockerGroup {
	if len(values) == 0 {
		return nil
	}
	return values
}

func hasNormativeAnswerType(types []string) bool {
	for _, typ := range types {
		switch typ {
		case architecture.AnswerTypeDesiredDirection, architecture.AnswerTypeExceptionAuthorization, architecture.AnswerTypeIntentStatement, architecture.AnswerTypeGovernedDecisionCandidate:
			return true
		}
	}
	return false
}

func bindingEqual(a, b architecture.ClaimDocumentBinding) bool { return a == b }

func normalizeClassifiedProbe(p ClassifiedProbe) ClassifiedProbe {
	p.TargetFiles = clean(p.TargetFiles)
	p.ReasonCodes = clean(p.ReasonCodes)
	return p
}

func sortState(state *TaskControlState) {
	sort.SliceStable(state.Blockers, func(i, j int) bool { return state.Blockers[i].ID < state.Blockers[j].ID })
	sort.SliceStable(state.Questions, func(i, j int) bool { return state.Questions[i].ID < state.Questions[j].ID })
	sort.SliceStable(state.Probes, func(i, j int) bool { return state.Probes[i].ID < state.Probes[j].ID })
}

func blockerLess(a, b ClassifiedBlocker) bool {
	if severityRank(a.Severity) != severityRank(b.Severity) {
		return severityRank(a.Severity) < severityRank(b.Severity)
	}
	if dispositionRank(a.Disposition) != dispositionRank(b.Disposition) {
		return dispositionRank(a.Disposition) < dispositionRank(b.Disposition)
	}
	return a.ID < b.ID
}

func severityRank(v string) int {
	switch v {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium", "warning":
		return 2
	default:
		return 3
	}
}
func priorityRank(v string) int {
	switch v {
	case architecture.QuestionPriorityCritical:
		return 0
	case architecture.QuestionPriorityHigh:
		return 1
	case architecture.QuestionPriorityMedium:
		return 2
	default:
		return 3
	}
}
func dispositionRank(v string) int {
	switch v {
	case ClassUncertifiable:
		return 0
	case ClassArchitectJudgementRequired:
		return 1
	case ClassActiveUnresolved:
		return 2
	case ClassStaticProbeAnswerable:
		return 3
	default:
		return 4
	}
}

func firstEligibleProbe(probes []ClassifiedProbe) string {
	for _, p := range probes {
		if p.Disposition == ProbeEligible {
			return p.ID
		}
	}
	return ""
}

func clean(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}
