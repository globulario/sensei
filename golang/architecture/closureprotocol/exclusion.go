// SPDX-License-Identifier: AGPL-3.0-only

package closureprotocol

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Exclusion is one typed carve-out from a human authority ruling: "all X
// EXCEPT this". It is structured so it is never prose to be parsed later
// (globulario/sensei#385). Operation is required and reuses OperationKind;
// Mechanism optionally narrows it with MechanismKind; Effects name outward
// effects with EffectKind; Targets name repository paths or other concrete
// targets. An exclusion with no mechanism, effects or targets excludes the
// whole operation kind.
//
// The specimen from #385 -- "internal checkpoint publish only; no push, remote
// publication, deploy, messaging or any other outward action" -- is:
//
//	{operation: execute, effects: [push, remote_publication, deploy, message, outward]}
type Exclusion struct {
	Operation OperationKind `json:"operation" yaml:"operation"`
	Mechanism MechanismKind `json:"mechanism,omitempty" yaml:"mechanism,omitempty"`
	Effects   []EffectKind  `json:"effects,omitempty" yaml:"effects,omitempty"`
	Targets   []string      `json:"targets,omitempty" yaml:"targets,omitempty"`
}

// The tri-state of an exclusion set is carried by a POINTER to a slice:
//
//	nil             -> unknown. Nobody stated what the ruling excludes.
//	&[]Exclusion{}  -> declared: the ruling excludes nothing.
//	&[]Exclusion{…} -> declared: the ruling excludes exactly these.
//
// Absent is never read as "no exclusions". Every helper below preserves the
// nil / non-nil distinction.

// NormalizeExclusions trims every value, sorts and de-duplicates effects and
// targets within each exclusion, and sorts and de-duplicates the exclusions
// themselves, so two sets that say the same thing compare equal. nil stays nil
// and a declared-empty set stays declared-empty.
func NormalizeExclusions(in *[]Exclusion) *[]Exclusion {
	if in == nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]Exclusion, 0, len(*in))
	for _, e := range *in {
		n := Exclusion{
			Operation: OperationKind(strings.ToLower(strings.TrimSpace(string(e.Operation)))),
			Mechanism: MechanismKind(strings.ToLower(strings.TrimSpace(string(e.Mechanism)))),
			Targets:   NormalizeSet(e.Targets),
		}
		effects := make([]string, 0, len(e.Effects))
		for _, f := range e.Effects {
			effects = append(effects, strings.ToLower(string(f)))
		}
		for _, f := range NormalizeSet(effects) {
			n.Effects = append(n.Effects, EffectKind(f))
		}
		if len(n.Targets) == 0 {
			n.Targets = nil
		}
		k := ExclusionKey(n)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
	}
	sort.SliceStable(out, func(i, j int) bool { return ExclusionKey(out[i]) < ExclusionKey(out[j]) })
	return &out
}

// ExclusionKey is the canonical identity of one exclusion.
func ExclusionKey(e Exclusion) string {
	b, _ := json.Marshal(e)
	return string(b)
}

// ValidateExclusions checks every exclusion against the closed vocabularies.
// nil (unknown) and an empty declared set are both structurally valid; whether
// unknown is ACCEPTABLE is a decision for the consumer (promotion refuses it).
func ValidateExclusions(in *[]Exclusion) []string {
	if in == nil {
		return nil
	}
	var errs []string
	for i, e := range *NormalizeExclusions(in) {
		if e.Operation == "" {
			errs = append(errs, fmt.Sprintf("exclusions[%d]: operation is required (one of %s)", i, joinKinds(OperationKinds)))
		} else if !slices.Contains(OperationKinds, e.Operation) {
			errs = append(errs, fmt.Sprintf("exclusions[%d]: operation %q is not one of %s", i, e.Operation, joinKinds(OperationKinds)))
		}
		if e.Mechanism != "" && !slices.Contains(MechanismKinds, e.Mechanism) {
			errs = append(errs, fmt.Sprintf("exclusions[%d]: mechanism %q is not one of %s", i, e.Mechanism, joinKinds(MechanismKinds)))
		}
		for _, f := range e.Effects {
			if !slices.Contains(EffectKinds, f) {
				errs = append(errs, fmt.Sprintf("exclusions[%d]: effect %q is not one of %s", i, f, joinKinds(EffectKinds)))
			}
		}
	}
	return errs
}

// ExclusionsEqual reports whether two exclusion sets say exactly the same
// thing. Unknown equals only unknown: a declared set -- even an empty one --
// never equals an unknown one, so "all X except Y" can never silently become
// "all X", and "unknown" can never silently become "none".
func ExclusionsEqual(a, b *[]Exclusion) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	na, nb := *NormalizeExclusions(a), *NormalizeExclusions(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if ExclusionKey(na[i]) != ExclusionKey(nb[i]) {
			return false
		}
	}
	return true
}

func joinKinds[T ~string](kinds []T) string {
	parts := make([]string, len(kinds))
	for i, k := range kinds {
		parts[i] = string(k)
	}
	return strings.Join(parts, "|")
}
