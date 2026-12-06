// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awarenesspb "github.com/globulario/sensei/golang/pb"
)

// The Propose RPC (what MCP awareness_propose calls) carries an authority
// ruling's typed exclusions over the wire and keeps the #385 tri-state: an
// unset set is unknown, an empty set is declared-empty, items are typed.
func TestPropose_AuthorityExclusionsCrossTheWire(t *testing.T) {
	dir := t.TempDir()
	s := newTestServer(nopStore{})
	s.awarenessDir = dir

	base := func() *awarenesspb.ProposeRequest {
		return &awarenesspb.ProposeRequest{
			Kind: "contract_unknown", Title: "Internal checkpoint publish authorized",
			Description:      "the human authority authorized an internal checkpoint publish",
			ProposedContract: "an internal checkpoint publish inside the governed worktree is authorized",
			Evidence:         []string{"ruling 156"},
			AuthorityRuling:  "sensei-code:ruling-156",
		}
	}
	candidate := func(req *awarenesspb.ProposeRequest) string {
		t.Helper()
		resp, err := s.Propose(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetStatus() != awarenesspb.ProposeStatus_PROPOSE_STATUS_ACCEPTED {
			t.Fatalf("rejected: %v", resp.GetValidationErrors())
		}
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(resp.GetCandidatePath())))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	typed := base()
	typed.Exclusions = &awarenesspb.AuthorityExclusionSet{Items: []*awarenesspb.AuthorityExclusion{{
		Operation: "execute", Effects: []string{"push", "remote_publication", "deploy", "message", "outward"},
	}}}
	body := candidate(typed)
	for _, want := range []string{"authority_ruling: sensei-code:ruling-156", "operation: execute", "- remote_publication", "- outward"} {
		if !strings.Contains(body, want) {
			t.Fatalf("candidate is missing %q:\n%s", want, body)
		}
	}

	empty := base()
	empty.Title += " (none excluded)"
	empty.Exclusions = &awarenesspb.AuthorityExclusionSet{}
	if body := candidate(empty); !strings.Contains(body, "exclusions: []") {
		t.Fatalf("a declared-empty set did not survive the wire:\n%s", body)
	}

	unknown := base()
	unknown.Title += " (unknown)"
	if body := candidate(unknown); strings.Contains(body, "exclusions") {
		t.Fatalf("an unset exclusion set was invented on the way through:\n%s", body)
	}

	bad := base()
	bad.Title += " (prose)"
	bad.Exclusions = &awarenesspb.AuthorityExclusionSet{Items: []*awarenesspb.AuthorityExclusion{{Operation: "no push or deploy"}}}
	resp, err := s.Propose(context.Background(), bad)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetStatus() != awarenesspb.ProposeStatus_PROPOSE_STATUS_REJECTED {
		t.Fatal("a prose exclusion was accepted; exclusions must be typed")
	}
}
