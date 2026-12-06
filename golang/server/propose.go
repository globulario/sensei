// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/globulario/sensei/golang/architecture/closureprotocol"
	awarenesspb "github.com/globulario/sensei/golang/pb"
	"github.com/globulario/sensei/golang/propose"
)

// exclusionsFromProto keeps the tri-state across the wire (#385): an unset set
// is UNKNOWN (nil), a set with no items is declared-empty.
func exclusionsFromProto(set *awarenesspb.AuthorityExclusionSet) *[]closureprotocol.Exclusion {
	if set == nil {
		return nil
	}
	out := make([]closureprotocol.Exclusion, 0, len(set.GetItems()))
	for _, it := range set.GetItems() {
		ex := closureprotocol.Exclusion{
			Operation: closureprotocol.OperationKind(it.GetOperation()),
			Mechanism: closureprotocol.MechanismKind(it.GetMechanism()),
			Targets:   it.GetTargets(),
		}
		for _, e := range it.GetEffects() {
			ex.Effects = append(ex.Effects, closureprotocol.EffectKind(e))
		}
		out = append(out, ex)
	}
	return &out
}

// Propose is the agent write path. It validates a typed feedback entry with the
// SAME contract-first rules as `awg propose` (via the shared propose package),
// then writes it as a candidate under <awarenessDir>/candidates/proposals/. It
// NEVER mutates the live corpus and NEVER rebuilds — the proposal is not a graph
// node until a human/CI step promotes it, so the served graph never silently
// mutates durable truth.
//
// Requires the server to be started with -awareness-dir; otherwise Unavailable,
// so a read-only served graph does not gain a write surface by accident.
func (s *server) Propose(_ context.Context, req *awarenesspb.ProposeRequest) (*awarenesspb.ProposeResponse, error) {
	start := time.Now()
	root := strings.TrimSpace(s.awarenessDir)
	if root == "" {
		return nil, status.Error(codes.Unavailable,
			"propose write path is not configured; start the server with -awareness-dir <docs/awareness>")
	}

	pr := propose.Request{
		Kind:              req.GetKind(),
		ID:                req.GetId(),
		Title:             req.GetTitle(),
		Description:       req.GetDescription(),
		Severity:          req.GetSeverity(),
		SourceFiles:       req.GetSourceFiles(),
		RelatedInvariants: req.GetRelatedInvariants(),
		RelatedFailures:   req.GetRelatedFailures(),
		RequiredTests:     req.GetRequiredTests(),
		ForbiddenFixes:    req.GetForbiddenFixes(),
		Evidence:          req.GetEvidence(),
		Repo:              req.GetRepo(),
		Domain:            req.GetDomain(),
		Contract:          req.GetContract(),
		ProposedContract:  req.GetProposedContract(),
		RevisionRequest:   req.GetRevisionRequest(),
		SurvivalEvidence:  req.GetSurvivalEvidence(),
		AuthorityRuling:   req.GetAuthorityRuling(),
		Exclusions:        exclusionsFromProto(req.GetExclusions()),
	}
	propose.Normalize(&pr)
	if errs := propose.Validate(pr); len(errs) > 0 {
		return &awarenesspb.ProposeResponse{
			Status:           awarenesspb.ProposeStatus_PROPOSE_STATUS_REJECTED,
			ValidationErrors: errs,
			Note:             "contract-first validation failed; nothing written",
			GeneratedInMs:    time.Since(start).Milliseconds(),
		}, nil
	}

	// A domain claim must be HONOURED OR REFUSED, never accepted and ignored.
	// The request's domain shapes the stored content AND the generated node id
	// (propose.domainHint), while the write location comes entirely from
	// -awareness-dir. When those disagree, three signals said "sensei-code" and
	// the file landed in services' review queue — with `accepted: true` returned.
	//
	// This server writes to exactly one awareness directory; it cannot route a
	// proposal into a different checkout. So the only honest options are to
	// confirm the claim matches this queue's owner, or to refuse. Refusing is
	// typed as REJECTED with the reason, not a transport error: an agent asking
	// where its proposal went deserves an answer.
	if reason := foreignDomainClaim(root, pr); reason != "" {
		return &awarenesspb.ProposeResponse{
			Status:           awarenesspb.ProposeStatus_PROPOSE_STATUS_REJECTED,
			ValidationErrors: []string{reason},
			Note:             "domain custody could not be honoured; nothing written",
			GeneratedInMs:    time.Since(start).Milliseconds(),
		}, nil
	}

	cand, err := propose.RenderCandidate(pr)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "render candidate: %v", err)
	}

	// The RelPath is package-produced (candidates/proposals/…), but verify the
	// resolved destination stays under awarenessDir before writing.
	cleanRoot := filepath.Clean(root)
	dest := filepath.Join(cleanRoot, filepath.FromSlash(cand.RelPath))
	if dest != cleanRoot && !strings.HasPrefix(dest, cleanRoot+string(os.PathSeparator)) {
		return nil, status.Error(codes.Internal, "candidate path escaped the awareness directory")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, status.Errorf(codes.Internal, "create candidates dir: %v", err)
	}
	if err := os.WriteFile(dest, cand.Content, 0o644); err != nil {
		return nil, status.Errorf(codes.Internal, "write candidate: %v", err)
	}

	return &awarenesspb.ProposeResponse{
		Status:        awarenesspb.ProposeStatus_PROPOSE_STATUS_ACCEPTED,
		CandidatePath: cand.RelPath,
		NodeIds:       cand.NodeIDs,
		Note:          "queued for human review; not a live graph node until promoted into the corpus",
		GeneratedInMs: time.Since(start).Milliseconds(),
	}, nil
}
