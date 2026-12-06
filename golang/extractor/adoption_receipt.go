// SPDX-License-Identifier: AGPL-3.0-only

package extractor

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/globulario/sensei/golang/architecture/adoption"
	"github.com/globulario/sensei/golang/architecture/closureprotocol"
	"github.com/globulario/sensei/golang/rdf"
)

// emitAdoptionReceipt is the only RDF mapping for adoption provenance. Long
// evidence bodies remain in YAML; the graph carries compact, queryable receipt
// fields and exact source identifiers.
func emitAdoptionReceipt(e *rdf.Emitter, subj, class, id string, raw adoption.Receipt, supersededBy ...string) error {
	receipt := adoption.Normalize(raw)
	if err := adoption.ValidateValues(receipt); err != nil {
		return err
	}

	emitOptLit(e, subj, rdf.PropStatus, receipt.Status)
	emitOptLit(e, subj, rdf.PropPromotionStatus, receipt.PromotionStatus)
	emitOptLit(e, subj, rdf.PropAssertionOrigin, receipt.AssertionOrigin)
	emitOptLit(e, subj, rdf.PropEpistemicStatus, receipt.EpistemicStatus)
	emitOptLit(e, subj, rdf.PropDecisionActor, receipt.DecisionActor)
	emitOptLit(e, subj, rdf.PropDecisionContext, receipt.DecisionContext)
	emitOptLit(e, subj, rdf.PropDecisionPolicy, receipt.DecisionPolicy)
	emitOptLit(e, subj, rdf.PropDecisionTimestamp, receipt.DecisionTimestamp)
	emitOptLit(e, subj, rdf.PropValidForCommit, receipt.ValidForRevision)
	emitOptLit(e, subj, rdf.PropValidForGraphDigest, receipt.ValidForGraphDigest)
	emitOptLit(e, subj, rdf.PropReviewStatus, receipt.ReviewStatus)
	for _, value := range receipt.AdoptionBasis {
		emitOptLit(e, subj, rdf.PropAdoptionBasis, value)
	}
	for _, value := range receipt.SourceReceipts {
		emitOptLit(e, subj, rdf.PropSourcePath, value)
	}
	for _, value := range receipt.CorroborationKinds {
		emitOptLit(e, subj, rdf.PropCorroborationKind, value)
	}
	for _, value := range receipt.RevocationConditions {
		emitOptLit(e, subj, rdf.PropRevocationCondition, value)
	}
	emitAuthorityExclusions(e, subj, id, receipt)

	if receipt.ArchitecturalPlane == "" {
		return nil
	}
	if receipt.Status == adoption.PromotionMachineAdopted || receipt.PromotionStatus == adoption.PromotionMachineAdopted {
		emitOptLit(e, subj, rdf.PropArchitecturalPlane, receipt.ArchitecturalPlane)
		return nil
	}
	return emitGovernedArchitecturalPlane(e, subj, class, id, receipt.Status, receipt.ArchitecturalPlane, supersededBy)
}

// emitAuthorityExclusions compiles a human authority ruling's typed exclusions
// (globulario/sensei#385). aw:exclusionsDeclared is emitted only when the set
// was declared -- an empty declared set yields the marker and no exclusion
// nodes, an unknown set yields neither -- so the graph keeps "excludes nothing"
// and "nobody said" apart. Each exclusion is a typed node whose identity is the
// node id plus a digest of the canonical exclusion, so it is stable across
// rebuilds and independent of authoring order.
func emitAuthorityExclusions(e *rdf.Emitter, subj, id string, receipt adoption.Receipt) {
	emitOptLit(e, subj, rdf.PropAuthorityRuling, receipt.AuthorityRuling)
	if receipt.Exclusions == nil {
		return
	}
	e.Triple(subj, rdf.IRI(rdf.PropExclusionsDeclared), rdf.Lit("true"))
	for _, ex := range *receipt.Exclusions {
		sum := sha256.Sum256([]byte(closureprotocol.ExclusionKey(ex)))
		node := rdf.MintIRI(rdf.ClassAuthorityExclusion, id+".exclusion."+hex.EncodeToString(sum[:6]))
		e.Typed(node, rdf.ClassAuthorityExclusion)
		e.Triple(subj, rdf.IRI(rdf.PropHasExclusion), node)
		emitOptLit(e, node, rdf.PropExcludedOperation, string(ex.Operation))
		emitOptLit(e, node, rdf.PropExcludedMechanism, string(ex.Mechanism))
		for _, effect := range ex.Effects {
			emitOptLit(e, node, rdf.PropExcludedEffect, string(effect))
		}
		for _, target := range ex.Targets {
			emitOptLit(e, node, rdf.PropExcludedTarget, target)
		}
	}
}
