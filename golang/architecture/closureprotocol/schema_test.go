// SPDX-License-Identifier: AGPL-3.0-only

package closureprotocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSchemasParseAndAreClosed(t *testing.T) {
	root := filepath.Join("..", "..", "..", "docs", "schemas", "architectural-closure", "v1")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 16 {
		t.Fatalf("expected schema set, got %d entries", len(entries))
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: %v", entry.Name(), err)
		}
		if entry.Name() != "common.schema.json" {
			if v, ok := doc["additionalProperties"]; !ok || v != false {
				t.Fatalf("%s: additionalProperties must be false", entry.Name())
			}
		}
	}
}

// globulario/sensei#405: every enum in common.schema.json mirrors its Go
// vocabulary slice exactly. The schema had drifted (operation_kind lacked
// dispose/promote/complete and effect_kind did not exist), and nothing failed.
func TestCommonSchemaEnumsMatchVocabulary(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "schemas", "architectural-closure", "v1", "common.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]struct {
			Enum []string `json:"enum"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"actor_kind":            kindStrings(ActorKinds),
		"operation_kind":        kindStrings(OperationKinds),
		"mechanism_kind":        kindStrings(MechanismKinds),
		"effect_kind":           kindStrings(EffectKinds),
		"evidence_kind":         kindStrings(EvidenceKinds),
		"receipt_status":        kindStrings(ReceiptStatuses),
		"certification_verdict": kindStrings(CertificationVerdicts),
		"dimension":             kindStrings(Dimensions),
		"dimension_status":      kindStrings(DimensionStatuses),
		"task_phase":            kindStrings(TaskPhases),
		"ledger_event_type":     kindStrings(LedgerEventTypes),
	}
	for name, kinds := range want {
		def, ok := doc.Defs[name]
		if !ok {
			t.Errorf("common.schema.json $defs lacks %s; vocabulary.go has %v", name, kinds)
			continue
		}
		got, exp := strings.Join(def.Enum, ","), strings.Join(kinds, ",")
		if got != exp {
			t.Errorf("%s drifted:\n schema: %s\n go:     %s", name, got, exp)
		}
	}
}

func kindStrings[T ~string](kinds []T) []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = string(k)
	}
	return out
}
