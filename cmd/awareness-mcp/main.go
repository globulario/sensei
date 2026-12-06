// SPDX-License-Identifier: AGPL-3.0-only

// @awareness namespace=globular.awareness_graph
// @awareness component=mcp.bridge
// @awareness file_role=mcp_stdio_bridge
// @awareness implements=globular.awareness_graph:intent.awareness.mcp_bridge_exposes_safe_tools_only
// @awareness relates_to=globular.awareness_graph:intent.awareness.mcp_tools_use_gateway_client_pool
// @awareness risk=high

// Command awareness-mcp is a minimal MCP bridge for awareness-graph.
//
// Transport: JSON-RPC 2.0 messages over stdio. Strict MCP clients use
// Content-Length framing; a legacy one-JSON-object-per-line mode remains for
// older local scripts.
// Scope: exposes only safe tools (briefing/impact/resolve/query/metadata/
// preflight/edit_check/propose/task control). Query is the constrained typed API —
// mode/id/class enums only; the proto reserves the old sparql field, so raw
// SPARQL cannot transit this bridge. propose is the sole write, and a SAFE one:
// it only queues a validated review-queue candidate (never mutates the live
// graph). advance_task is the only task-state write: it is task-locked,
// static-read-only, bounded, and atomically receipted.
//
// sensei_workspace_status/sensei_workspace_admit_change/
// sensei_workspace_verify_admission (workspace_tools.go) are canonical
// producers of the closed, versioned sensei.workspace.identity.v1 and
// sensei.workspace.admission.v1 external contracts
// (docs/design/workspace-identity-admission-contracts.md). They compose or
// project the exact same owners the tools above already call (Metadata,
// admit_change/verify_admission's admission.Evaluate/admission.Verify, the
// local task-session owner, and this checkout's configured
// .sensei/config.yaml repository.domain) — they add no new admission
// semantics and never mutate admit_change/verify_admission's own output.
//
// Responses carry BOTH a compact human `text` block (one-line authority) and a
// machine-parseable `structuredContent` object, so any agent parses JSON
// instead of regexing prose.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/globulario/sensei/golang/reachability"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/globulario/sensei/golang/architecture/admission"
	"github.com/globulario/sensei/golang/architecture/completion"
	"github.com/globulario/sensei/golang/architecture/diffaudit"
	"github.com/globulario/sensei/golang/architecture/probeexec"
	"github.com/globulario/sensei/golang/architecture/taskcontrol"
	"github.com/globulario/sensei/golang/architecture/tasksession"
	awarenessclient "github.com/globulario/sensei/golang/client"
	"github.com/globulario/sensei/golang/netcfg"
	awarenesspb "github.com/globulario/sensei/golang/pb"
)

type awarenessClient interface {
	Briefing(ctx context.Context, in *awarenesspb.BriefingRequest, opts ...grpc.CallOption) (*awarenesspb.BriefingResponse, error)
	Impact(ctx context.Context, in *awarenesspb.ImpactRequest, opts ...grpc.CallOption) (*awarenesspb.ImpactResponse, error)
	Resolve(ctx context.Context, in *awarenesspb.ResolveRequest, opts ...grpc.CallOption) (*awarenesspb.ResolveResponse, error)
	Query(ctx context.Context, in *awarenesspb.QueryRequest, opts ...grpc.CallOption) (*awarenesspb.QueryResponse, error)
	Metadata(ctx context.Context, in *awarenesspb.MetadataRequest, opts ...grpc.CallOption) (*awarenesspb.MetadataResponse, error)
	Preflight(ctx context.Context, in *awarenesspb.PreflightRequest, opts ...grpc.CallOption) (*awarenesspb.PreflightResponse, error)
	EditCheck(ctx context.Context, in *awarenesspb.EditCheckRequest, opts ...grpc.CallOption) (*awarenesspb.EditCheckResponse, error)
	Propose(ctx context.Context, in *awarenesspb.ProposeRequest, opts ...grpc.CallOption) (*awarenesspb.ProposeResponse, error)
}

type bridge struct {
	// client already carries the per-request budget: newBridge wraps it in a
	// perRequestClient. Handlers therefore cannot reach a backend through an
	// unbounded path, which is why none of them applies a deadline itself.
	client awarenessClient
	// timeout is the budget for ONE gRPC request.
	timeout time.Duration
	// callTimeout is the ceiling for one whole tools/call, which may issue many
	// requests. Keeping these separate is what stops a multi-file tool from
	// being starved by a single-request number (#260).
	callTimeout time.Duration
}

// newBridge is the only way to build a bridge whose budgets are both real. It
// wraps the client so --timeout bounds every individual request, and records
// the whole-call ceiling that callTool applies.
//
// The wrapping lives here rather than at each call site because the first fix
// for #260 put it at one call site and silently unbounded the eight others:
// awareness_briefing, awareness_impact and the rest went from a 5s request to
// the 2m whole-call ceiling. A budget a handler never has to remember is a
// budget a handler cannot forget.
func newBridge(client awarenessClient, timeout, callTimeout time.Duration) *bridge {
	return &bridge{
		client:      &perRequestClient{inner: client, timeout: timeout},
		timeout:     timeout,
		callTimeout: callTimeout,
	}
}

// perRequestClient applies the per-request budget to every RPC the bridge
// makes. It is a decorator over the whole awarenessClient surface so that a
// method added to that interface later is bounded the moment it is routed
// through here, without anyone remembering to bound it.
type perRequestClient struct {
	inner   awarenessClient
	timeout time.Duration
}

// rpcContext derives the per-request budget from a call's context, so each
// gRPC request gets the timeout the --timeout flag actually documents and
// cancelling the whole call still cancels the request in flight.
func (p *perRequestClient) rpcContext(parent context.Context) (context.Context, context.CancelFunc) {
	if p.timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, p.timeout)
}

func (p *perRequestClient) Briefing(ctx context.Context, in *awarenesspb.BriefingRequest, opts ...grpc.CallOption) (*awarenesspb.BriefingResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Briefing(ctx, in, opts...)
}

func (p *perRequestClient) Impact(ctx context.Context, in *awarenesspb.ImpactRequest, opts ...grpc.CallOption) (*awarenesspb.ImpactResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Impact(ctx, in, opts...)
}

func (p *perRequestClient) Resolve(ctx context.Context, in *awarenesspb.ResolveRequest, opts ...grpc.CallOption) (*awarenesspb.ResolveResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Resolve(ctx, in, opts...)
}

func (p *perRequestClient) Query(ctx context.Context, in *awarenesspb.QueryRequest, opts ...grpc.CallOption) (*awarenesspb.QueryResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Query(ctx, in, opts...)
}

func (p *perRequestClient) Metadata(ctx context.Context, in *awarenesspb.MetadataRequest, opts ...grpc.CallOption) (*awarenesspb.MetadataResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Metadata(ctx, in, opts...)
}

func (p *perRequestClient) Preflight(ctx context.Context, in *awarenesspb.PreflightRequest, opts ...grpc.CallOption) (*awarenesspb.PreflightResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Preflight(ctx, in, opts...)
}

func (p *perRequestClient) EditCheck(ctx context.Context, in *awarenesspb.EditCheckRequest, opts ...grpc.CallOption) (*awarenesspb.EditCheckResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.EditCheck(ctx, in, opts...)
}

func (p *perRequestClient) Propose(ctx context.Context, in *awarenesspb.ProposeRequest, opts ...grpc.CallOption) (*awarenesspb.ProposeResponse, error) {
	ctx, cancel := p.rpcContext(ctx)
	defer cancel()
	return p.inner.Propose(ctx, in, opts...)
}

// callCeiling is the whole-call budget, falling back to a generous default so
// a bridge constructed without one (tests, embedders) is not silently given a
// zero deadline.
func (b *bridge) callCeiling() time.Duration {
	if b.callTimeout > 0 {
		return b.callTimeout
	}
	if b.timeout > 0 {
		return 24 * b.timeout
	}
	return 2 * time.Minute
}

type clientEntry struct {
	addr   string
	client awarenessClient
	close  func() error
}

type failoverClient struct {
	entries []clientEntry
}

type tool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

var mcpQueryClasses = []string{
	"invariant",
	"failure_mode",
	"incident_pattern",
	"intent",
	"symbol",
	"source_file",
	"code_symbol",
	"forbidden_fix",
	"test",
	"meta_principle",
	"component",
	"boundary",
	"contract",
	"decision",
	"evidence",
	"design_pattern",
	"implementation_pattern",
	"pattern_misuse",
	"architecture_claim",
	"open_question",
	"architect_answer",
	"evidence_probe",
}

func (b *bridge) tools() []tool {
	tools := []tool{
		{
			Name:        "awareness_briefing",
			Description: "Get deterministic awareness briefing for a file before edits",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"file":   map[string]interface{}{"type": "string"},
					"task":   map[string]interface{}{"type": "string"},
					"depth":  map[string]interface{}{"type": "string", "enum": []string{"agent_compact", "compact", "standard", "deep"}},
					"domain": map[string]interface{}{"type": "string", "description": "repo/domain scope, e.g. github.com/caddyserver/caddy; required when the graph hosts >1 domain"},
				},
				"required": []string{"file"},
			},
		},
		{
			Name:        "awareness_impact",
			Description: "Get direct awareness impact for a file",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"file":   map[string]interface{}{"type": "string"},
					"domain": map[string]interface{}{"type": "string", "description": "repo/domain scope; required when the graph hosts >1 domain"},
				},
				"required": []string{"file"},
			},
		},
		{
			Name:        "awareness_resolve",
			Description: "Resolve one awareness node by class and id",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"class":  map[string]interface{}{"type": "string"},
					"id":     map[string]interface{}{"type": "string"},
					"domain": map[string]interface{}{"type": "string", "description": "optional repo/domain scope; a node outside this scope resolves to not-found"},
				},
				"required": []string{"class", "id"},
			},
		},
		{
			Name:        "awareness_query",
			Description: "Typed graph query: by_file, by_id, by_class, or related (no free-form queries)",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"mode": map[string]interface{}{
						"type": "string",
						"enum": []string{"by_file", "by_id", "by_class", "related"},
					},
					"file": map[string]interface{}{"type": "string", "description": "required for mode=by_file"},
					"id":   map[string]interface{}{"type": "string", "description": "class-qualified id; required for mode=by_id and mode=related"},
					"class": map[string]interface{}{
						"type":        "string",
						"enum":        mcpQueryClasses,
						"description": "required for mode=by_class; architecture_claim is a non-authoritative derived proposition, open_question is a non-authoritative closure gap, architect_answer is a typed architect statement, and evidence_probe is a non-executable evidence plan; all four are explicit-query-only",
					},
					"limit": map[string]interface{}{"type": "integer"},
					"domain": map[string]interface{}{
						"type":        "string",
						"description": "optional repo/domain scope for by_class results; empty follows server scope rules",
					},
				},
				"required": []string{"mode"},
			},
		},
		{
			Name:        "awareness_metadata",
			Description: "Graph coverage and freshness: build provenance, triple/node counts, staleness signal",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"domain": map[string]interface{}{"type": "string", "description": "optional repo/domain scope for per-class counts; empty returns graph-wide totals"},
				},
			},
		},
		{
			Name:        "awareness_preflight",
			Description: "Pre-edit decision support: risk class, required actions, forbidden fixes, tests to run for a task",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"task":               map[string]interface{}{"type": "string"},
					"files":              map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"domain":             map[string]interface{}{"type": "string", "description": "repo/domain scope passed through to per-file impact queries"},
					"publication_domain": map[string]interface{}{"type": "string", "description": "domain whose CURRENT PUBLICATION receipt to resolve -- a start gate's KnowledgeContract domain. Distinct from `domain`: scoping a query and asking which governed revision produced the served knowledge are different questions. When omitted no publication is resolved and the projection says UNSPECIFIED."},
					"mode": map[string]interface{}{
						"type": "string",
						"enum": []string{"compact", "standard"},
					},
				},
				"required": []string{"task"},
			},
		},
		{
			Name:        "awareness_edit_check",
			Description: "Warning-only: evaluate a proposed edit's content against active repo-scoped advisory rules for the file. Never blocks, never edits code.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"file":             map[string]interface{}{"type": "string"},
					"proposed_content": map[string]interface{}{"type": "string", "description": "the proposed new content (full file or edited region); patterns are matched against this"},
					"domain":           map[string]interface{}{"type": "string", "description": "repo/domain scope; required when the graph hosts >1 domain"},
				},
				"required": []string{"file", "proposed_content"},
			},
		},
		{
			Name:        "awareness_propose",
			Description: "Propose a typed awareness entry (failure_mode | invariant | required_test | forbidden_fix | applied_repair | contract_unknown) learned while working. `applied_repair` is the positive counterpart to `forbidden_fix` — a repair that worked; it additionally requires related_failures, required_tests, source_files, description and survival_evidence (what shows it HELD, not merely that it was applied). SAFE write: validated with the same contract-first rules as `sensei propose` and written to the review queue (candidates/), NOT the live graph — a human/CI step promotes it. Requires the server to be started with propose enabled; otherwise returns unavailable.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"kind":               map[string]interface{}{"type": "string", "enum": []string{"failure_mode", "invariant", "required_test", "forbidden_fix", "applied_repair", "contract_unknown"}},
					"title":              map[string]interface{}{"type": "string"},
					"id":                 map[string]interface{}{"type": "string", "description": "optional explicit id; required for required_test as path/to/file_test.go:TestName"},
					"description":        map[string]interface{}{"type": "string"},
					"severity":           map[string]interface{}{"type": "string", "enum": []string{"critical", "high", "warning"}},
					"source_files":       map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"related_invariants": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"related_failures":   map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"required_tests":     map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"forbidden_fixes":    map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"evidence":           map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"survival_evidence":  map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "description": "applied_repair only: what shows the repair HELD across subsequent runs — distinct from evidence, which only shows it was applied"},
					"contract":           map[string]interface{}{"type": "string"},
					"proposed_contract":  map[string]interface{}{"type": "string"},
					"revision_request":   map[string]interface{}{"type": "string"},
					"repo":               map[string]interface{}{"type": "string"},
					"domain":             map[string]interface{}{"type": "string"},
					"authority_ruling":   map[string]interface{}{"type": "string", "description": "reference to the human authority ruling this entry carries; when set, the entry stays unpromotable until `exclusions` is declared"},
					"exclusions": map[string]interface{}{
						"type":        "array",
						"description": "typed exclusions of the authority ruling (\"all X except these\"). OMIT = unknown (never read as none; unpromotable); [] = the ruling excludes nothing. Never encode exclusions as prose.",
						"items": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"operation": map[string]interface{}{"type": "string", "enum": []string{"read", "create", "modify", "delete", "rename", "execute", "migrate", "rebuild", "observe", "dispose", "promote", "complete"}},
								"mechanism": map[string]interface{}{"type": "string", "enum": []string{"repository_edit", "owner_rpc", "governed_workflow", "migration_runner", "generated_artifact_rebuild", "test_runner", "runtime_adapter", "manual_authorized"}},
								"effects":   map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string", "enum": []string{"push", "remote_publication", "deploy", "message", "outward"}}},
								"targets":   map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
							},
							"required": []string{"operation"},
						},
					},
				},
				"required": []string{"kind"},
			},
		},
		{
			Name:        "awareness_audit_diff",
			Description: "Deterministic read-only audit of a unified Git diff across touched files against active invariants, forbidden fixes, and contracts. Returns awareness.diff_audit/v1.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"diff":          map[string]interface{}{"type": "string", "description": "the raw unified Git diff payload"},
					"task":          map[string]interface{}{"type": "string", "description": "optional human task description"},
					"expected_head": map[string]interface{}{"type": "string", "description": "optional exact commit SHA"},
					"domain":        map[string]interface{}{"type": "string", "description": "optional repo/domain scope"},
				},
				"required":             []string{"diff"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "task_status",
			Description: "Return the compact deterministic control state for one active or explicit task.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo":   map[string]interface{}{"type": "string"},
					"task":   map[string]interface{}{"type": "string"},
					"detail": map[string]interface{}{"type": "string", "enum": []string{"compact", "full"}},
				},
				"required": []string{"repo"},
			},
		},
		{
			Name:        "advance_task",
			Description: "Execute only eligible bounded static_read probes and advance exactly one task convergence iteration. Never executes commands, tests, network, runtime reads, or mutation.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo":        map[string]interface{}{"type": "string"},
					"task":        map[string]interface{}{"type": "string"},
					"observed_at": map[string]interface{}{"type": "string"},
					"max_probes":  map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 128},
				},
				"required": []string{"repo"},
			},
		},
		{
			Name:        "task_briefing",
			Description: "Return bounded file architecture, permission, primary blocker, primary question, and one next action for a task.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo": map[string]interface{}{"type": "string"},
					"task": map[string]interface{}{"type": "string"},
					"file": map[string]interface{}{"type": "string"},
				},
				"required": []string{"repo", "file"},
			},
		},
		{
			Name:        "admit_change",
			Description: "Evaluate whether one exact bounded action is permitted by a verified convergence session. Admission is permission to attempt, not proof of correctness.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"bundle_dir":   map[string]interface{}{"type": "string"},
					"request_path": map[string]interface{}{"type": "string"},
					"graph_nt":     map[string]interface{}{"type": "string"},
					"repo":         map[string]interface{}{"type": "string"},
					"policy":       map[string]interface{}{"type": "string"},
					"detail":       map[string]interface{}{"type": "string", "enum": []string{"compact", "full"}},
				},
				"required": []string{"bundle_dir", "request_path", "graph_nt", "repo"},
			},
		},
		{
			Name:        "verify_admission",
			Description: "Verify that a working-tree diff stayed inside an existing admission envelope. Scope compliance is not correctness certification.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"decision_path": map[string]interface{}{"type": "string"},
					"bundle_dir":    map[string]interface{}{"type": "string"},
					"repo":          map[string]interface{}{"type": "string"},
					"detail":        map[string]interface{}{"type": "string", "enum": []string{"compact", "full"}},
				},
				"required": []string{"decision_path", "bundle_dir", "repo"},
			},
		},
		{
			Name:        "sensei_workspace_status",
			Description: "Canonical sensei.workspace.identity.v1 receipt: configured checkout identity, revision/tree binding, graph authority, coverage, and optional task identity. Evidence, not permission — never mutation admission or a merge recommendation. repository domain comes only from this checkout's configured .sensei/config.yaml; no domain override is accepted.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo": map[string]interface{}{"type": "string"},
					"task": map[string]interface{}{"type": "string", "description": "optional; resolves task_identity through the existing task-session owner (\"\" means the active task, matching task_status/task_briefing). Omit entirely for task_identity.state=not_requested."},
				},
				"required":             []string{"repo"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "sensei_workspace_admit_change",
			Description: "Canonical sensei.workspace.admission.v1 decision record: delegates exactly once to the existing admit_change admission owner and projects the result into the closed external contract. Does not redefine admission; does not change admit_change's own output.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"bundle_dir":   map[string]interface{}{"type": "string"},
					"request_path": map[string]interface{}{"type": "string"},
					"graph_nt":     map[string]interface{}{"type": "string"},
					"repo":         map[string]interface{}{"type": "string"},
					"policy":       map[string]interface{}{"type": "string"},
				},
				"required":             []string{"bundle_dir", "request_path", "graph_nt", "repo"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "sensei_workspace_verify_admission",
			Description: "Canonical sensei.workspace.admission.v1 verification record: loads the exact referenced decision artifact, delegates exactly once to the existing verify_admission verification owner, and projects both together. Scope compliance is not correctness certification.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"decision_path": map[string]interface{}{"type": "string"},
					"bundle_dir":    map[string]interface{}{"type": "string"},
					"repo":          map[string]interface{}{"type": "string"},
				},
				"required":             []string{"decision_path", "bundle_dir", "repo"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "complete_task",
			Description: "Delegate terminal completion to the Phase-8 completion owner (completion.CompleteTask) and report its closed outcome (committed/exact_replay/not_ready/...). Thin invocation surface: it accepts no caller-supplied status, adds no authority or mutation path, is idempotent on replay, and cannot manufacture completion \u2014 a refusal is reported and writes nothing.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo":          map[string]interface{}{"type": "string"},
					"task":          map[string]interface{}{"type": "string"},
					"identity_root": map[string]interface{}{"type": "string"},
					"expected_head": map[string]interface{}{"type": "string"},
				},
				"additionalProperties": false,
				"required":             []string{"repo", "expected_head"},
			},
		},
		{
			Name:        "inspect_terminal",
			Description: "Reconstruct a task's honest terminal state via the Phase-8 owner (completion.InspectTerminalState). Read-only: it establishes no completion, blesses no residue, and normalizes no contradiction; it reports the reconstructed state verbatim.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo": map[string]interface{}{"type": "string"},
					"task": map[string]interface{}{"type": "string"},
				},
				"additionalProperties": false,
				"required":             []string{"repo"},
			},
		},
		{
			Name:        "recover_projections",
			Description: "Rebuild stale/missing derived projections from a valid durable conjunction via the Phase-8 owner (completion.RecoverProjections). Derived-state maintenance only: appends no ledger event, rewrites no receipt, never normalizes contradiction, never blesses residue. Reports the closed recovery outcome.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"repo": map[string]interface{}{"type": "string"},
					"task": map[string]interface{}{"type": "string"},
				},
				"additionalProperties": false,
				"required":             []string{"repo"},
			},
		},
	}
	return append(tools, phase10Tools()...)
}

// callTool dispatches one MCP tool call. Only the typed tools are handled —
// briefing/impact/resolve/query/metadata/preflight. Query accepts enum modes
// and classes only; there is no path for free-form query text to reach the
// store (QueryRequest reserved the sparql field at the proto layer). Unknown
// names return an error. This is the enforcement point for the
// safe-tools-only contract.
//
// @awareness namespace=globular.awareness_graph
// @awareness component=mcp.bridge
// @awareness implements=globular.awareness_graph:intent.awareness.mcp_bridge_exposes_safe_tools_only
// @awareness enforces=globular.awareness_graph:invariant.awareness.query.no_arbitrary_sparql
// @awareness protects=globular.awareness_graph:failure_mode.awareness.raw_sparql_exposed_to_agent
// @awareness risk=high
// completeTaskDelegate is the terminal-completion owner. It is a package var so tests
// can inject any closed outcome (and an infrastructure error) to prove the surface's
// typed-result vs error mapping without reconstructing the readiness world.
var completeTaskDelegate = completion.CompleteTask

// inspectTerminalDelegate and recoverProjectionsDelegate are the read/recovery owners,
// package vars so tests can inject any closed state/outcome without a durable world.
var inspectTerminalDelegate = completion.InspectTerminalState

var recoverProjectionsDelegate = completion.RecoverProjections

// stringArg returns the string value for key. Only an ABSENT key yields "" so the caller
// can apply its default (e.g. the active task). A PRESENT value that is not a string —
// including JSON null, which decodes to a present nil — is a hard error: a malformed
// identity must never coerce to "" and silently select the active task, since schema
// enforcement is advisory. "Omitted" and "supplied malformed" are different worlds.
func stringArg(args map[string]interface{}, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("property %q must be a string", key)
	}
	return s, nil
}

func (b *bridge) callTool(ctx context.Context, name string, args map[string]interface{}) (*toolResult, error) {
	// The whole-call ceiling is applied HERE, not only in the JSON-RPC loop, so
	// it is a property of the call rather than of one transport. It also means
	// a test exercising callTool directly exercises the real budget: while this
	// lived only in the message loop, a direct caller silently got no deadline
	// at all, and a test could not tell the two budgets apart.
	//
	// What it does NOT do, stated exactly rather than implied: it cannot
	// interrupt a handler that does not read this context. The local lane —
	// task_status, advance_task, admit_change, the Phase 10 tools — calls
	// synchronous APIs, so the ceiling expires while the handler runs on. That
	// lane is bounded by its own resource budgets instead (probeexec caps
	// probes, files and bytes; the task lock has its own wait), and it neither
	// opens a socket nor spawns a process, so it has no stall to be rescued
	// from. The deadline is real where the stall is real.
	//
	// Enforcing it by returning while the handler keeps running was considered
	// and refused: advance_task and admit_change MUTATE governed task state, so
	// abandoning one to a goroutine would report a deadline on work that is
	// still going to commit. A caller told "timed out" about a change that then
	// lands is worse off than one that waited.
	ctx, cancel := context.WithTimeout(ctx, b.callCeiling())
	defer cancel()

	switch name {
	case "awareness_briefing":
		file, _ := args["file"].(string)
		if strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("file is required")
		}
		task, _ := args["task"].(string)
		depth, _ := args["depth"].(string)
		domain, _ := args["domain"].(string)
		if strings.TrimSpace(depth) == "" {
			depth = "agent_compact"
		}
		req := &awarenesspb.BriefingRequest{File: strings.TrimSpace(file), Task: strings.TrimSpace(task), Depth: strings.TrimSpace(depth), Domain: strings.TrimSpace(domain)}
		resp, err := b.client.Briefing(ctx, req)
		if err != nil {
			return nil, toolRPCError("briefing", err)
		}
		var text string
		if resp.GetStatus() == awarenesspb.BriefingStatus_BRIEFING_STATUS_EMPTY {
			text = fmt.Sprintf("%sstatus: EMPTY\nreferenced_ids: []\nno direct awareness anchors found for %s",
				formatGraphAuthority(ctx, resp.GetAuthority()), file)
		} else {
			text = fmt.Sprintf("%sstatus: %s\ngenerated_in_ms: %d\nreferenced_ids: %v\n\n%s",
				formatGraphAuthority(ctx, resp.GetAuthority()), resp.GetStatus().String(), resp.GetGeneratedInMs(), resp.GetReferencedIds(), resp.GetProse())
		}
		return &toolResult{Text: text, Structured: structBriefing(ctx, resp)}, nil

	case "awareness_impact":
		file, _ := args["file"].(string)
		if strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("file is required")
		}
		domain, _ := args["domain"].(string)
		resp, err := b.client.Impact(ctx, &awarenesspb.ImpactRequest{File: strings.TrimSpace(file), Domain: strings.TrimSpace(domain)})
		if err != nil {
			return nil, toolRPCError("impact", err)
		}
		return &toolResult{Text: formatImpact(ctx, resp), Structured: structImpact(ctx, resp)}, nil

	case "awareness_resolve":
		class, _ := args["class"].(string)
		id, _ := args["id"].(string)
		if strings.TrimSpace(class) == "" || strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("class and id are required")
		}
		domain, _ := args["domain"].(string)
		resp, err := b.client.Resolve(ctx, &awarenesspb.ResolveRequest{
			Class:  strings.TrimSpace(class),
			Id:     strings.TrimSpace(id),
			Domain: strings.TrimSpace(domain),
		})
		if err != nil {
			return nil, toolRPCError("resolve", err)
		}
		var text string
		if !resp.GetFound() {
			text = fmt.Sprintf("%snot found: %s:%s", formatGraphAuthority(ctx, resp.GetAuthority()), class, id)
		} else {
			n := resp.GetNode()
			text = fmt.Sprintf("%sfound: true\nid: %s:%s\nlabel: %s\nseverity: %s\nstatus: %s\nrelated_ids: %v",
				formatGraphAuthority(ctx, resp.GetAuthority()), n.GetClass(), n.GetId(), n.GetLabel(), n.GetSeverity(), n.GetStatus(), n.GetRelatedIds())
		}
		return &toolResult{Text: text, Structured: structResolve(ctx, resp)}, nil

	case "awareness_query":
		modeStr, _ := args["mode"].(string)
		mode, err := queryModeFromString(modeStr)
		if err != nil {
			return nil, err
		}
		req := &awarenesspb.QueryRequest{Mode: mode}
		if limit, ok := args["limit"].(float64); ok {
			req.Limit = int32(limit)
		}
		domain, _ := args["domain"].(string)
		req.Domain = strings.TrimSpace(domain)
		switch mode {
		case awarenesspb.QueryMode_QUERY_MODE_BY_FILE:
			file, _ := args["file"].(string)
			if strings.TrimSpace(file) == "" {
				return nil, fmt.Errorf("file is required for mode=by_file")
			}
			req.File = strings.TrimSpace(file)
		case awarenesspb.QueryMode_QUERY_MODE_BY_ID, awarenesspb.QueryMode_QUERY_MODE_RELATED:
			id, _ := args["id"].(string)
			if strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("id is required for mode=%s", modeStr)
			}
			req.Id = strings.TrimSpace(id)
		case awarenesspb.QueryMode_QUERY_MODE_BY_CLASS:
			classStr, _ := args["class"].(string)
			class, err := queryClassFromString(classStr)
			if err != nil {
				return nil, err
			}
			req.Class = class
		}
		resp, err := b.client.Query(ctx, req)
		if err != nil {
			return nil, toolRPCError("query", err)
		}
		return &toolResult{Text: formatQuery(ctx, resp), Structured: structQuery(ctx, resp)}, nil

	case "awareness_metadata":
		domain, _ := args["domain"].(string)
		resp, err := b.client.Metadata(ctx, &awarenesspb.MetadataRequest{Domain: strings.TrimSpace(domain)})
		if err != nil {
			return nil, toolRPCError("metadata", err)
		}
		return &toolResult{Text: formatMetadata(ctx, resp), Structured: structMetadata(ctx, resp)}, nil

	case "awareness_preflight":
		task, _ := args["task"].(string)
		if strings.TrimSpace(task) == "" {
			return nil, fmt.Errorf("task is required")
		}
		domain, _ := args["domain"].(string)
		publicationDomain, _ := args["publication_domain"].(string)
		req := &awarenesspb.PreflightRequest{
			Task:              strings.TrimSpace(task),
			Domain:            strings.TrimSpace(domain),
			PublicationDomain: strings.TrimSpace(publicationDomain),
		}
		if raw, ok := args["files"].([]interface{}); ok {
			for _, f := range raw {
				if s, ok := f.(string); ok && strings.TrimSpace(s) != "" {
					req.Files = append(req.Files, strings.TrimSpace(s))
				}
			}
		}
		if modeStr, ok := args["mode"].(string); ok && modeStr != "" {
			mode, err := preflightModeFromString(modeStr)
			if err != nil {
				return nil, err
			}
			req.Mode = mode
		}
		resp, err := b.client.Preflight(ctx, req)
		if err != nil {
			return nil, toolRPCError("preflight", err)
		}
		return &toolResult{Text: formatPreflight(ctx, resp), Structured: structPreflight(ctx, resp)}, nil

	case "awareness_edit_check":
		file, _ := args["file"].(string)
		if strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("file is required")
		}
		content, _ := args["proposed_content"].(string)
		domain, _ := args["domain"].(string)
		resp, err := b.client.EditCheck(ctx, &awarenesspb.EditCheckRequest{
			File:            strings.TrimSpace(file),
			ProposedContent: content,
			Domain:          strings.TrimSpace(domain),
		})
		if err != nil {
			return nil, toolRPCError("edit_check", err)
		}
		return &toolResult{Text: formatEditCheck(resp), Structured: structEditCheck(resp)}, nil

	case "awareness_propose":
		return b.callPropose(ctx, args)

	case "awareness_audit_diff":
		return b.callAuditDiff(ctx, args)

	case "awareness_investigate", "awareness_evidence_coverage", "awareness_candidates", "awareness_challenge":
		return callPhase10Tool(name, args)

	case "task_status":
		repo, _ := args["repo"].(string)
		task, _ := args["task"].(string)
		if strings.TrimSpace(repo) == "" {
			return nil, fmt.Errorf("repo is required")
		}
		state, _, err := tasksession.ControlStatus(strings.TrimSpace(repo), strings.TrimSpace(task), strings.TrimSpace(task) == "")
		if err != nil {
			// A repository with no task session is answered, not errored. An
			// agent that receives a tool error here carries the raw failure into
			// its architectural claims as an unavailable governed surface; the
			// accurate answer is that no task sessions exist. Absence of data is
			// not failure to answer.
			if errors.Is(err, tasksession.ErrNoTaskSession) {
				return &toolResult{
					Text: "task_identity: none\nno task session exists in this repository",
					Structured: map[string]interface{}{
						"task_identity": map[string]interface{}{
							"state":  "none",
							"reason": err.Error(),
						},
					},
				}, nil
			}
			return nil, err
		}
		return &toolResult{Text: formatTaskControl(state), Structured: structFrom(state)}, nil

	case "advance_task":
		repo, _ := args["repo"].(string)
		task, _ := args["task"].(string)
		observedAt, _ := args["observed_at"].(string)
		if strings.TrimSpace(repo) == "" {
			return nil, fmt.Errorf("repo is required")
		}
		budget := probeexec.DefaultBudget()
		if value, ok := args["max_probes"].(float64); ok && value > 0 && value <= 128 {
			budget.MaxProbes = int(value)
		}
		res, err := tasksession.AdvanceTask(tasksession.AdvanceTaskOptions{RepoRoot: strings.TrimSpace(repo), TaskDir: strings.TrimSpace(task), Active: strings.TrimSpace(task) == "", ObservedAt: strings.TrimSpace(observedAt), Budget: budget, LockWait: 2 * time.Second})
		if err != nil {
			return nil, err
		}
		structured := structFrom(res)
		return &toolResult{Text: "disposition: " + res.Disposition + "\n" + formatTaskControl(res.Control), Structured: structured}, nil

	case "task_briefing":
		repo, _ := args["repo"].(string)
		task, _ := args["task"].(string)
		file, _ := args["file"].(string)
		if strings.TrimSpace(repo) == "" || strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("repo and file are required")
		}
		brief, err := tasksession.BuildTaskBriefing(strings.TrimSpace(repo), strings.TrimSpace(task), strings.TrimSpace(file), strings.TrimSpace(task) == "")
		if err != nil {
			return nil, err
		}
		return &toolResult{Text: formatTaskBriefing(brief), Structured: structFrom(brief)}, nil

	case "admit_change":
		bundleDir, _ := args["bundle_dir"].(string)
		requestPath, _ := args["request_path"].(string)
		graphNT, _ := args["graph_nt"].(string)
		repo, _ := args["repo"].(string)
		policy, _ := args["policy"].(string)
		detail, _ := args["detail"].(string)
		if strings.TrimSpace(detail) == "" {
			detail = "compact"
		}
		if strings.TrimSpace(bundleDir) == "" || strings.TrimSpace(requestPath) == "" || strings.TrimSpace(graphNT) == "" || strings.TrimSpace(repo) == "" {
			return nil, fmt.Errorf("bundle_dir, request_path, graph_nt, and repo are required")
		}
		decision, err := admission.Evaluate(admission.EvaluateOptions{BundleDir: strings.TrimSpace(bundleDir), RequestPath: strings.TrimSpace(requestPath), GraphNT: strings.TrimSpace(graphNT), Repo: strings.TrimSpace(repo), PolicyID: strings.TrimSpace(policy)})
		if err != nil {
			return nil, err
		}
		return &toolResult{Text: admission.RenderText(decision, detail), Structured: structAdmissionDecision(decision, detail)}, nil

	case "verify_admission":
		decisionPath, _ := args["decision_path"].(string)
		bundleDir, _ := args["bundle_dir"].(string)
		repo, _ := args["repo"].(string)
		detail, _ := args["detail"].(string)
		_ = detail
		if strings.TrimSpace(decisionPath) == "" || strings.TrimSpace(bundleDir) == "" || strings.TrimSpace(repo) == "" {
			return nil, fmt.Errorf("decision_path, bundle_dir, and repo are required")
		}
		verification, err := admission.Verify(admission.VerifyOptions{DecisionPath: strings.TrimSpace(decisionPath), BundleDir: strings.TrimSpace(bundleDir), Repo: strings.TrimSpace(repo)})
		if err != nil {
			return nil, err
		}
		return &toolResult{Text: admission.RenderVerificationText(verification), Structured: structAdmissionVerification(verification)}, nil

	case "sensei_workspace_status":
		return b.callWorkspaceStatus(ctx, args)

	case "sensei_workspace_admit_change":
		return b.callWorkspaceAdmitChange(args)

	case "sensei_workspace_verify_admission":
		return b.callWorkspaceVerifyAdmission(args)

	case "complete_task":
		// Reject unknown properties at runtime, not by schema alone: a schema declaration
		// is advisory, and this surface must accept no completion status or extra field.
		for k := range args {
			switch k {
			case "repo", "task", "identity_root", "expected_head":
			default:
				return nil, fmt.Errorf("unknown property %q; complete_task accepts no completion status or extra fields", k)
			}
		}
		repo, err := stringArg(args, "repo")
		if err != nil {
			return nil, err
		}
		task, err := stringArg(args, "task")
		if err != nil {
			return nil, err
		}
		identityRoot, err := stringArg(args, "identity_root")
		if err != nil {
			return nil, err
		}
		expectedHead, err := stringArg(args, "expected_head")
		if err != nil {
			return nil, err
		}
		repo = strings.TrimSpace(repo)
		if repo == "" || strings.TrimSpace(expectedHead) == "" {
			return nil, fmt.Errorf("repo and expected_head are required")
		}
		absRepo, err := filepath.Abs(repo)
		if err != nil {
			return nil, err
		}
		// Resolve the task directory (active pointer when task is omitted), then delegate
		// once to the sole terminal-completion owner. This surface adds no completion
		// logic and accepts no caller-supplied status; the owner decides the outcome.
		taskDir := strings.TrimSpace(task)
		if taskDir == "" {
			ptr, perr := tasksession.LoadActivePointer(absRepo)
			if perr != nil {
				return nil, perr
			}
			taskDir = filepath.Join(absRepo, filepath.Dir(filepath.FromSlash(ptr.SessionPath)))
		} else {
			taskDir, err = filepath.Abs(taskDir)
			if err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(identityRoot) == "" {
			identityRoot = filepath.Join(absRepo, ".sensei", "identity")
		}
		res, err := completeTaskDelegate(ctx, completion.CompleteRequest{
			RepositoryRoot:                 absRepo,
			TaskDirectory:                  taskDir,
			IdentityRoot:                   strings.TrimSpace(identityRoot),
			ExpectedLedgerHeadDigestSHA256: strings.TrimSpace(expectedHead),
		})
		if err != nil {
			return nil, err
		}
		text := "outcome: " + string(res.Outcome)
		if strings.TrimSpace(res.Detail) != "" {
			text += "\ndetail: " + res.Detail
		}
		if res.ReceiptPath != "" {
			text += "\nreceipt: " + res.ReceiptPath
		}
		return &toolResult{Text: text, Structured: structFrom(res)}, nil

	case "inspect_terminal":
		for k := range args {
			switch k {
			case "repo", "task":
			default:
				return nil, fmt.Errorf("unknown property %q; inspect_terminal accepts no extra fields", k)
			}
		}
		repo, err := stringArg(args, "repo")
		if err != nil {
			return nil, err
		}
		task, err := stringArg(args, "task")
		if err != nil {
			return nil, err
		}
		repo = strings.TrimSpace(repo)
		if repo == "" {
			return nil, fmt.Errorf("repo is required")
		}
		absRepo, err := filepath.Abs(repo)
		if err != nil {
			return nil, err
		}
		taskDir := strings.TrimSpace(task)
		if taskDir == "" {
			ptr, perr := tasksession.LoadActivePointer(absRepo)
			if perr != nil {
				return nil, perr
			}
			taskDir = filepath.Join(absRepo, filepath.Dir(filepath.FromSlash(ptr.SessionPath)))
		} else {
			taskDir, err = filepath.Abs(taskDir)
			if err != nil {
				return nil, err
			}
		}
		res, err := inspectTerminalDelegate(ctx, completion.Request{RepositoryRoot: absRepo, TaskDirectory: taskDir})
		if err != nil {
			return nil, err
		}
		return &toolResult{Text: "terminal state: " + string(res.State), Structured: structFrom(res)}, nil

	case "recover_projections":
		for k := range args {
			switch k {
			case "repo", "task":
			default:
				return nil, fmt.Errorf("unknown property %q; recover_projections accepts no extra fields", k)
			}
		}
		repo, err := stringArg(args, "repo")
		if err != nil {
			return nil, err
		}
		task, err := stringArg(args, "task")
		if err != nil {
			return nil, err
		}
		repo = strings.TrimSpace(repo)
		if repo == "" {
			return nil, fmt.Errorf("repo is required")
		}
		absRepo, err := filepath.Abs(repo)
		if err != nil {
			return nil, err
		}
		taskDir := strings.TrimSpace(task)
		if taskDir == "" {
			ptr, perr := tasksession.LoadActivePointer(absRepo)
			if perr != nil {
				return nil, perr
			}
			taskDir = filepath.Join(absRepo, filepath.Dir(filepath.FromSlash(ptr.SessionPath)))
		} else {
			taskDir, err = filepath.Abs(taskDir)
			if err != nil {
				return nil, err
			}
		}
		res, err := recoverProjectionsDelegate(ctx, completion.Request{RepositoryRoot: absRepo, TaskDirectory: taskDir})
		if err != nil {
			return nil, err
		}
		return &toolResult{Text: "recovery outcome: " + string(res.Outcome), Structured: structFrom(res)}, nil

	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

// toolRPCError names what actually happened.
//
// It used to test for Unavailable OR DeadlineExceeded and then emit one
// sentence asserting the backend is unreachable -- distinguishing the two codes
// and discarding the distinction. Only `unreachable` may claim unreachability
// now; a deadline says the call did not finish in the budget and says nothing
// about the backend being up (#319).
func toolRPCError(surface string, err error) error {
	var te *transportError
	if errors.As(err, &te) {
		out := *te
		out.Surface = surface
		return &out
	}
	// EVERY gRPC status becomes typed data, including `unclassified`.
	//
	// Two gates were tried here and both dropped members of the closed set.
	// isTransportFailure is a retry policy and made server_refusal unreachable
	// for a permission failure; classifiable() then made `unclassified` itself
	// unreachable, so an Internal or NotFound returned a bare error with no
	// structured data at all. "We could not classify this" is an ANSWER and the
	// caller is entitled to receive it in the same shape as every other
	// answer -- that is the whole point of having it as a member (#319 review).
	if st, ok := status.FromError(err); ok {
		outcome := classifyTransportError(err)
		return &transportError{
			Surface:   surface,
			Aggregate: outcome,
			Addresses: []addressOutcome{{Outcome: string(outcome), Detail: st.Message()}},
			Code:      codeFor(outcome),
		}
	}
	return fmt.Errorf("%s rpc: %w", surface, err)
}

// callPropose is the agent write path: submit a typed awareness entry to the
// review queue. It is a SAFE write — the server validates it (contract-first)
// and stores it under candidates/, never touching the live graph — so exposing
// it over MCP is consistent with the safe-tools-only bridge contract. A server
// without propose enabled returns Unavailable, surfaced honestly as a tool
// error rather than a silent success.
// argExclusions keeps the #385 tri-state across the bridge: a missing key is
// UNKNOWN (nil set), an explicit [] is a declared-empty set. Items are copied
// field by field; validation against the vocabularies is the server's (one
// validator, shared with the CLI).
func argExclusions(args map[string]interface{}, key string) (*awarenesspb.AuthorityExclusionSet, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%s must be an array of {operation, mechanism, effects, targets}", key)
	}
	set := &awarenesspb.AuthorityExclusionSet{Items: []*awarenesspb.AuthorityExclusion{}}
	for i, item := range list {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be an object", key, i)
		}
		set.Items = append(set.Items, &awarenesspb.AuthorityExclusion{
			Operation: argString(m, "operation"),
			Mechanism: argString(m, "mechanism"),
			Effects:   argStrings(m, "effects"),
			Targets:   argStrings(m, "targets"),
		})
	}
	return set, nil
}

func (b *bridge) callPropose(ctx context.Context, args map[string]interface{}) (*toolResult, error) {
	kind := argString(args, "kind")
	if kind == "" {
		return nil, fmt.Errorf("kind is required (failure_mode | invariant | required_test | forbidden_fix | applied_repair | contract_unknown)")
	}
	req := &awarenesspb.ProposeRequest{
		Kind:              kind,
		Id:                argString(args, "id"),
		Title:             argString(args, "title"),
		Description:       argString(args, "description"),
		Severity:          argString(args, "severity"),
		SourceFiles:       argStrings(args, "source_files"),
		RelatedInvariants: argStrings(args, "related_invariants"),
		RelatedFailures:   argStrings(args, "related_failures"),
		RequiredTests:     argStrings(args, "required_tests"),
		ForbiddenFixes:    argStrings(args, "forbidden_fixes"),
		Evidence:          argStrings(args, "evidence"),
		SurvivalEvidence:  argStrings(args, "survival_evidence"),
		Repo:              argString(args, "repo"),
		Domain:            argString(args, "domain"),
		Contract:          argString(args, "contract"),
		ProposedContract:  argString(args, "proposed_contract"),
		RevisionRequest:   argString(args, "revision_request"),
		AuthorityRuling:   argString(args, "authority_ruling"),
	}
	exclusions, err := argExclusions(args, "exclusions")
	if err != nil {
		return nil, err
	}
	req.Exclusions = exclusions
	resp, err := b.client.Propose(ctx, req)
	if err != nil {
		return nil, toolRPCError("propose", err)
	}
	return &toolResult{Text: formatPropose(resp), Structured: structProposeResp(resp)}, nil
}

// formatPropose renders the compact human view of a propose result.
func formatPropose(resp *awarenesspb.ProposeResponse) string {
	status := strings.TrimPrefix(resp.GetStatus().String(), "PROPOSE_STATUS_")
	var b strings.Builder
	fmt.Fprintf(&b, "status: %s\n", status)
	if p := resp.GetCandidatePath(); p != "" {
		fmt.Fprintf(&b, "candidate_path: %s\n", p)
	}
	if ids := resp.GetNodeIds(); len(ids) > 0 {
		fmt.Fprintf(&b, "node_ids: %v\n", ids)
	}
	for _, e := range resp.GetValidationErrors() {
		fmt.Fprintf(&b, "validation_error: %s\n", e)
	}
	if n := resp.GetNote(); n != "" {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	return strings.TrimRight(b.String(), "\n")
}

// structProposeResp is the machine-parseable propose result.
func structProposeResp(resp *awarenesspb.ProposeResponse) map[string]interface{} {
	obj := map[string]interface{}{
		"status":          strings.TrimPrefix(resp.GetStatus().String(), "PROPOSE_STATUS_"),
		"accepted":        resp.GetStatus() == awarenesspb.ProposeStatus_PROPOSE_STATUS_ACCEPTED,
		"generated_in_ms": resp.GetGeneratedInMs(),
	}
	if p := resp.GetCandidatePath(); p != "" {
		obj["candidate_path"] = p
	}
	if ids := resp.GetNodeIds(); len(ids) > 0 {
		obj["node_ids"] = ids
	}
	if e := resp.GetValidationErrors(); len(e) > 0 {
		obj["validation_errors"] = e
	}
	if n := resp.GetNote(); n != "" {
		obj["note"] = n
	}
	return obj
}

// argString reads a trimmed string arg (empty when absent or not a string).
func argString(args map[string]interface{}, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

// argStringExact reads a string arg WITHOUT trimming, for payloads where
// surrounding whitespace is data rather than formatting.
//
// A unified diff is the motivating case. Its final line may legitimately be a
// single space -- the context line for a blank source line -- and a context
// line counts toward BOTH the old and new side of its hunk. Trimming it makes a
// valid diff miscount by exactly one in both directions, which ParseDiff then
// reports, correctly, as a line count mismatch. Measured 2026-09-26: a 49 KB
// candidate was refused as malformed_diff and its caller reported the refusal
// as a structural failure of the candidate, which was intact. The parser was
// never at fault; the payload was damaged before it arrived.
func argStringExact(args map[string]interface{}, key string) string {
	s, _ := args[key].(string)
	return s
}

// argStrings reads a []string arg from a JSON array (skips empty/non-string
// entries); nil when absent.
func argStrings(args map[string]interface{}, key string) []string {
	raw, ok := args[key].([]interface{})
	if !ok {
		return nil
	}
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// isTransportFailure is the FAILOVER RETRY POLICY: for which failures is trying
// the next configured address worth doing.
//
// It is deliberately NOT derived from classifyTransportError, and the attempt
// to derive it was wrong. The two answer different questions, and no predicate
// over outcomes can express this one: server_refusal covers Unauthenticated,
// which retries, and PermissionDenied, which must not. Retrying a permission
// failure against another address just asks a second server to refuse.
func isTransportFailure(err error) bool {
	if err == nil {
		return false
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Unauthenticated:
			return true
		}
	}
	return false
}

func callWithFailover[T any](entries []clientEntry, invoke func(awarenessClient) (T, error)) (T, error) {
	var zero T
	if len(entries) == 0 {
		return zero, status.Error(codes.Unavailable, "no awareness-graph backends configured")
	}
	// Each address is classified where its error is still intact. The previous
	// loop kept only a prose fragment and then returned a MANUFACTURED
	// codes.Unavailable, so a set of addresses that all timed out reached the
	// caller relabelled as an unreachable backend and nothing downstream could
	// recover the difference (#319).
	failures := make([]addressOutcome, 0, len(entries))
	for _, entry := range entries {
		out, err := invoke(entry.client)
		if err == nil {
			return out, nil
		}
		msg := err.Error()
		if st, ok := status.FromError(err); ok {
			msg = st.Message()
		}
		// Record the attempt BEFORE deciding whether to stop. The terminal
		// return used to happen first, so an Unavailable at one address
		// followed by a PermissionDenied at the next discarded the first
		// entirely and reported a blank-address server_refusal -- a MIXED
		// result presented as a unanimous classification, which is the same
		// collapse this file exists to prevent (#319 review).
		failures = append(failures, addressOutcome{
			Address: entry.addr,
			Outcome: string(classifyTransportError(err)),
			Detail:  msg,
		})
		if !isTransportFailure(err) {
			// A non-retryable failure ends the loop. With no earlier attempt
			// there is nothing to combine, so the raw error is returned exactly
			// as before -- callers that inspect its status code keep working.
			// With earlier attempts, they are part of the truth and travel too,
			// and a disagreeing set aggregates to `unclassified` rather than
			// letting the last address speak for all of them.
			if len(failures) == 1 {
				return zero, err
			}
			agg := aggregateOutcome(failures)
			return zero, &transportError{Aggregate: agg, Addresses: failures, Code: codeFor(agg)}
		}
	}
	agg := aggregateOutcome(failures)
	return zero, &transportError{Aggregate: agg, Addresses: failures, Code: codeFor(agg)}
}

func (f *failoverClient) Briefing(ctx context.Context, in *awarenesspb.BriefingRequest, opts ...grpc.CallOption) (*awarenesspb.BriefingResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.BriefingResponse, error) {
		return c.Briefing(ctx, in, opts...)
	})
}

func (f *failoverClient) Impact(ctx context.Context, in *awarenesspb.ImpactRequest, opts ...grpc.CallOption) (*awarenesspb.ImpactResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.ImpactResponse, error) {
		return c.Impact(ctx, in, opts...)
	})
}

func (f *failoverClient) Resolve(ctx context.Context, in *awarenesspb.ResolveRequest, opts ...grpc.CallOption) (*awarenesspb.ResolveResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.ResolveResponse, error) {
		return c.Resolve(ctx, in, opts...)
	})
}

func (f *failoverClient) Query(ctx context.Context, in *awarenesspb.QueryRequest, opts ...grpc.CallOption) (*awarenesspb.QueryResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.QueryResponse, error) {
		return c.Query(ctx, in, opts...)
	})
}

func (f *failoverClient) Metadata(ctx context.Context, in *awarenesspb.MetadataRequest, opts ...grpc.CallOption) (*awarenesspb.MetadataResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.MetadataResponse, error) {
		return c.Metadata(ctx, in, opts...)
	})
}

func (f *failoverClient) Preflight(ctx context.Context, in *awarenesspb.PreflightRequest, opts ...grpc.CallOption) (*awarenesspb.PreflightResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.PreflightResponse, error) {
		return c.Preflight(ctx, in, opts...)
	})
}

func (f *failoverClient) EditCheck(ctx context.Context, in *awarenesspb.EditCheckRequest, opts ...grpc.CallOption) (*awarenesspb.EditCheckResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.EditCheckResponse, error) {
		return c.EditCheck(ctx, in, opts...)
	})
}

func (f *failoverClient) Propose(ctx context.Context, in *awarenesspb.ProposeRequest, opts ...grpc.CallOption) (*awarenesspb.ProposeResponse, error) {
	return callWithFailover(f.entries, func(c awarenessClient) (*awarenesspb.ProposeResponse, error) {
		return c.Propose(ctx, in, opts...)
	})
}

func awarenessAddrs(raw string) []string {
	seen := make(map[string]struct{})
	addrs := make([]string, 0, 3)
	appendAddr := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		if _, ok := seen[addr]; ok {
			return
		}
		seen[addr] = struct{}{}
		addrs = append(addrs, addr)
	}
	for _, addr := range strings.Split(raw, ",") {
		appendAddr(addr)
	}
	if len(addrs) == 0 {
		appendAddr(netcfg.ServiceAddr())
	}
	if len(addrs) == 1 {
		host := addrs[0]
		if parsedHost, _, err := net.SplitHostPort(addrs[0]); err == nil {
			host = parsedHost
		}
		switch strings.Trim(host, "[]") {
		case "localhost", "127.0.0.1", "::1":
			appendAddr(netcfg.DefaultServiceHostPort)
			appendAddr("localhost:9090")
		}
	}
	return addrs
}

// queryModeFromString maps the MCP-facing mode strings onto the proto enum.
// Anything outside the enum is rejected here — this mapping is the reason
// free-form query text can never reach the store through this bridge.
func queryModeFromString(s string) (awarenesspb.QueryMode, error) {
	switch strings.TrimSpace(s) {
	case "by_file":
		return awarenesspb.QueryMode_QUERY_MODE_BY_FILE, nil
	case "by_id":
		return awarenesspb.QueryMode_QUERY_MODE_BY_ID, nil
	case "by_class":
		return awarenesspb.QueryMode_QUERY_MODE_BY_CLASS, nil
	case "related":
		return awarenesspb.QueryMode_QUERY_MODE_RELATED, nil
	default:
		return awarenesspb.QueryMode_QUERY_MODE_UNSPECIFIED, fmt.Errorf("mode must be one of by_file|by_id|by_class|related, got %q", s)
	}
}

func queryClassFromString(s string) (awarenesspb.QueryClass, error) {
	switch strings.TrimSpace(s) {
	case "invariant":
		return awarenesspb.QueryClass_QUERY_CLASS_INVARIANT, nil
	case "failure_mode":
		return awarenesspb.QueryClass_QUERY_CLASS_FAILURE_MODE, nil
	case "incident_pattern":
		return awarenesspb.QueryClass_QUERY_CLASS_INCIDENT_PATTERN, nil
	case "intent":
		return awarenesspb.QueryClass_QUERY_CLASS_INTENT, nil
	case "symbol":
		return awarenesspb.QueryClass_QUERY_CLASS_SYMBOL, nil
	case "source_file":
		return awarenesspb.QueryClass_QUERY_CLASS_SOURCE_FILE, nil
	case "code_symbol":
		return awarenesspb.QueryClass_QUERY_CLASS_CODE_SYMBOL, nil
	case "forbidden_fix":
		return awarenesspb.QueryClass_QUERY_CLASS_FORBIDDEN_FIX, nil
	case "test":
		return awarenesspb.QueryClass_QUERY_CLASS_TEST, nil
	case "meta_principle":
		return awarenesspb.QueryClass_QUERY_CLASS_META_PRINCIPLE, nil
	case "component":
		return awarenesspb.QueryClass_QUERY_CLASS_COMPONENT, nil
	case "boundary":
		return awarenesspb.QueryClass_QUERY_CLASS_BOUNDARY, nil
	case "contract":
		return awarenesspb.QueryClass_QUERY_CLASS_CONTRACT, nil
	case "decision":
		return awarenesspb.QueryClass_QUERY_CLASS_DECISION, nil
	case "evidence":
		return awarenesspb.QueryClass_QUERY_CLASS_EVIDENCE, nil
	case "design_pattern":
		return awarenesspb.QueryClass_QUERY_CLASS_DESIGN_PATTERN, nil
	case "implementation_pattern":
		return awarenesspb.QueryClass_QUERY_CLASS_IMPLEMENTATION_PATTERN, nil
	case "pattern_misuse":
		return awarenesspb.QueryClass_QUERY_CLASS_PATTERN_MISUSE, nil
	case "architecture_claim":
		return awarenesspb.QueryClass_QUERY_CLASS_ARCHITECTURE_CLAIM, nil
	case "open_question":
		return awarenesspb.QueryClass_QUERY_CLASS_OPEN_QUESTION, nil
	case "architect_answer":
		return awarenesspb.QueryClass_QUERY_CLASS_ARCHITECT_ANSWER, nil
	case "evidence_probe":
		return awarenesspb.QueryClass_QUERY_CLASS_EVIDENCE_PROBE, nil
	default:
		return awarenesspb.QueryClass_QUERY_CLASS_UNSPECIFIED, fmt.Errorf("class is required for mode=by_class: one of %s, got %q", strings.Join(mcpQueryClasses, "|"), s)
	}
}

func preflightModeFromString(s string) (awarenesspb.PreflightMode, error) {
	switch strings.TrimSpace(s) {
	case "compact":
		return awarenesspb.PreflightMode_PREFLIGHT_COMPACT, nil
	case "standard":
		return awarenesspb.PreflightMode_PREFLIGHT_STANDARD, nil
	default:
		return awarenesspb.PreflightMode_PREFLIGHT_MODE_UNSPECIFIED, fmt.Errorf("mode must be compact or standard, got %q", s)
	}
}

func formatQuery(ctx context.Context, resp *awarenesspb.QueryResponse) string {
	var b strings.Builder
	b.WriteString(formatGraphAuthority(ctx, resp.GetAuthority()))
	fmt.Fprintf(&b, "rows: %d\ngenerated_in_ms: %d\n", len(resp.GetRows()), resp.GetGeneratedInMs())
	for _, r := range resp.GetRows() {
		fmt.Fprintf(&b, "\n- id: %s\n  class: %s\n  label: %s", r.GetId(), r.GetClass(), r.GetLabel())
		if r.GetSeverity() != "" {
			fmt.Fprintf(&b, "\n  severity: %s", r.GetSeverity())
		}
		if r.GetStatus() != "" {
			fmt.Fprintf(&b, "\n  status: %s", r.GetStatus())
		}
		if r.GetRelation() != "" {
			fmt.Fprintf(&b, "\n  relation: %s", r.GetRelation())
		}
		if r.GetSourceFile() != "" {
			fmt.Fprintf(&b, "\n  source_file: %s", r.GetSourceFile())
		}
		b.WriteString("\n")
	}
	return b.String()
}

func formatMetadata(ctx context.Context, resp *awarenesspb.MetadataResponse) string {
	var b strings.Builder
	mv := awarenessclient.InterpretMetadataAuthority(resp)
	verdict, state, warning := mv.Verdict, mv.State, mv.Warning
	effectiveState := awarenessclient.EffectiveMetadataFreshness(resp)
	fmt.Fprintf(&b, "graph_authority.verdict: %s\n", verdict)
	fmt.Fprintf(&b, "graph_authority.state: %s\n", state)
	if warning != "" {
		fmt.Fprintf(&b, "graph_authority.warning: %s\n", warning)
	}
	fmt.Fprintf(&b, "graph_build_commit: %s\n", resp.GetGraphBuildCommit())
	m := reachabilityMap(ctx, resp.GetGraphBuildCommit())
	fmt.Fprintf(&b, "reachability: %v (%v)\n", m["state"], m["detail"])
	fmt.Fprintf(&b, "graph_build_time_unix: %d\n", resp.GetGraphBuildTimeUnix())
	fmt.Fprintf(&b, "source_repo_commit: %s\n", resp.GetSourceRepoCommit())
	fmt.Fprintf(&b, "embedded_seed_digest_sha256: %s\n", resp.GetEmbeddedSeedDigestSha256())
	fmt.Fprintf(&b, "embedded_seed_marker_iri: %s\n", resp.GetEmbeddedSeedMarkerIri())
	fmt.Fprintf(&b, "live_store_contains_embedded_seed_marker: %t\n", resp.GetLiveStoreContainsEmbeddedSeedMarker())
	fmt.Fprintf(&b, "build_provenance_state: %s\n", resp.GetBuildProvenanceState().String())
	fmt.Fprintf(&b, "coverage_state: %s\n", resp.GetCoverageState().String())
	fmt.Fprintf(&b, "seed_state: %s\n", resp.GetSeedState().String())
	fmt.Fprintf(&b, "graph_freshness_state: %s\n", effectiveState.String())
	if raw := resp.GetGraphFreshnessState(); raw != awarenesspb.GraphFreshnessState_GRAPH_FRESHNESS_STATE_UNSPECIFIED && raw != effectiveState {
		fmt.Fprintf(&b, "graph_freshness_state_raw: %s\n", raw.String())
	}
	fmt.Fprintf(&b, "graph_freshness_detail: %s\n", resp.GetGraphFreshnessDetail())
	fmt.Fprintf(&b, "candidate_queue_state: %s\n", resp.GetCandidateQueueState().String())
	fmt.Fprintf(&b, "local_candidate_file_count: %d\n", resp.GetLocalCandidateFileCount())
	fmt.Fprintf(&b, "local_candidate_entry_count: %d\n", resp.GetLocalCandidateEntryCount())
	fmt.Fprintf(&b, "benchmark_state: %s\n", resp.GetBenchmarkState().String())
	fmt.Fprintf(&b, "benchmark_contract_count: %d\n", resp.GetBenchmarkContractCount())
	fmt.Fprintf(&b, "benchmark_learning_event_count: %d\n", resp.GetBenchmarkLearningEventCount())
	fmt.Fprintf(&b, "benchmark_latest_learning_event_unix: %d\n", resp.GetBenchmarkLatestLearningEventUnix())
	fmt.Fprintf(&b, "benchmark_latest_task_id: %s\n", resp.GetBenchmarkLatestTaskId())
	fmt.Fprintf(&b, "benchmark_latest_score: %d\n", resp.GetBenchmarkLatestScore())
	fmt.Fprintf(&b, "benchmark_latest_certification_status: %s\n", resp.GetBenchmarkLatestCertificationStatus())
	fmt.Fprintf(&b, "server_version: %s\n", resp.GetServerVersion())
	fmt.Fprintf(&b, "server_started_unix: %d\n", resp.GetServerStartedUnix())
	fmt.Fprintf(&b, "triple_count: %d\n", resp.GetTripleCount())
	fmt.Fprintf(&b, "invariant_count: %d\n", resp.GetInvariantCount())
	fmt.Fprintf(&b, "failure_mode_count: %d\n", resp.GetFailureModeCount())
	fmt.Fprintf(&b, "incident_pattern_count: %d\n", resp.GetIncidentPatternCount())
	fmt.Fprintf(&b, "intent_count: %d\n", resp.GetIntentCount())
	fmt.Fprintf(&b, "forbidden_fix_count: %d\n", resp.GetForbiddenFixCount())
	fmt.Fprintf(&b, "required_test_count: %d\n", resp.GetRequiredTestCount())
	fmt.Fprintf(&b, "source_file_count: %d\n", resp.GetSourceFileCount())
	fmt.Fprintf(&b, "code_symbol_count: %d\n", resp.GetCodeSymbolCount())
	fmt.Fprintf(&b, "architecture_claim_count: %d\n", resp.GetArchitectureClaimCount())
	fmt.Fprintf(&b, "open_question_count: %d\n", resp.GetOpenQuestionCount())
	fmt.Fprintf(&b, "architect_answer_count: %d\n", resp.GetArchitectAnswerCount())
	fmt.Fprintf(&b, "evidence_probe_count: %d\n", resp.GetEvidenceProbeCount())
	fmt.Fprintf(&b, "briefing_call_count: %d\n", resp.GetBriefingCallCount())
	fmt.Fprintf(&b, "briefing_agent_compact_count: %d\n", resp.GetBriefingAgentCompactCount())
	fmt.Fprintf(&b, "resolve_call_count: %d\n", resp.GetResolveCallCount())
	fmt.Fprintf(&b, "resolve_found_count: %d\n", resp.GetResolveFoundCount())
	fmt.Fprintf(&b, "resolve_miss_count: %d\n", resp.GetResolveMissCount())
	fmt.Fprintf(&b, "generated_in_ms: %d", resp.GetGeneratedInMs())
	return b.String()
}

// formatGraphAuthority renders the authority stamp as ONE line for the text
// block (Pillar 3.1 — the ~19-line prose dump moved into structuredContent via
// authorityStruct). Trailing newline so callers can prepend it to a body.
// formatGraphAuthority renders the authority line for clients that read only
// content[].text and ignore structuredContent.
//
// Reachability was added to the structured map alone, so those clients kept
// seeing "authority: authoritative (current)" with no staleness warning -- the
// false-green path closed for structured readers and left open for the older
// ones the text block exists to support.
func formatGraphAuthority(ctx context.Context, authority *awarenesspb.GraphAuthority) string {
	out := authorityOneLine(authority) + "\n"
	m := reachabilityMap(ctx, authority.GetGraphBuildCommit())
	out += fmt.Sprintf("reachability: %v (%v)\n", m["state"], m["detail"])
	return out
}

// Authority interpretation (verdict / freshness / warning) is centralized in
// package client — see golang/client/authority.go — so the honesty signal
// stays identical across the CLI, this bridge, and editor clients.

func formatEditCheck(resp *awarenesspb.EditCheckResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "rules_evaluated: %d\n", resp.GetRulesEvaluated())
	ws := resp.GetWarnings()
	fmt.Fprintf(&b, "warnings: %d\n", len(ws))
	if len(ws) == 0 {
		b.WriteString("\nno advisory rule tripped for this edit.\n")
		return b.String()
	}
	for _, w := range ws {
		fmt.Fprintf(&b, "\n[%s] %s (%s)\n  %s\n  %s\n", w.GetSeverity(), w.GetRuleId(), w.GetClass(), w.GetMessage(), w.GetDetail())
		if p := w.GetProvenance(); p != "" {
			fmt.Fprintf(&b, "  provenance: %s\n", p)
		}
	}
	return b.String()
}

func formatPreflight(ctx context.Context, resp *awarenesspb.PreflightResponse) string {
	var b strings.Builder
	b.WriteString(formatGraphAuthority(ctx, resp.GetAuthority()))
	fmt.Fprintf(&b, "status: %s\n", resp.GetStatus().String())
	fmt.Fprintf(&b, "risk_class: %s\n", resp.GetRiskClass().String())
	fmt.Fprintf(&b, "confidence: %s\n", resp.GetConfidence().String())
	writeNodes := func(title string, nodes []*awarenesspb.KnowledgeNode) {
		if len(nodes) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, n := range nodes {
			fmt.Fprintf(&b, "- [%s] %s — %s\n", n.GetSeverity(), n.GetId(), n.GetLabel())
		}
	}
	writeNodes("direct_invariants", resp.GetDirectInvariants())
	writeNodes("direct_failure_modes", resp.GetDirectFailureModes())
	writeNodes("direct_intents", resp.GetDirectIntents())
	writeNodes("direct_forbidden_fixes", resp.GetDirectForbiddenFixes())
	writeNodes("direct_required_tests", resp.GetDirectRequiredTests())
	if pats := resp.GetImplementationPatterns(); len(pats) > 0 {
		b.WriteString("\nimplementation_patterns:\n")
		for _, p := range pats {
			fmt.Fprintf(&b, "- [%s] %s — %s\n", p.GetMatchStrength(), p.GetId(), p.GetLabel())
			for _, m := range p.GetMustFollow() {
				fmt.Fprintf(&b, "  must_follow: %s\n", m)
			}
		}
	}
	writeList := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, s := range items {
			fmt.Fprintf(&b, "- %s\n", s)
		}
	}
	writeList("required_actions", resp.GetRequiredActions())
	writeList("forbidden_fixes", resp.GetForbiddenFixes())
	writeList("tests_to_run", resp.GetTestsToRun())
	writeList("files_to_read", resp.GetFilesToRead())
	writeList("blind_spots", resp.GetBlindSpots())
	if cov := resp.GetCoverage(); cov != nil {
		fmt.Fprintf(&b, "\ncoverage: anchors=%d files=%d indexed=%d sufficient=%v",
			cov.GetDirectAnchorCount(), cov.GetFileCount(), cov.GetIndexedFileCount(), cov.GetSufficient())
		if cov.GetNote() != "" {
			fmt.Fprintf(&b, " — %s", cov.GetNote())
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\ngenerated_in_ms: %d", resp.GetGeneratedInMs())
	return b.String()
}

func formatImpact(ctx context.Context, resp *awarenesspb.ImpactResponse) string {
	var b strings.Builder
	b.WriteString(formatGraphAuthority(ctx, resp.GetAuthority()))
	// Text now lists the REAL nodes (id + label), not just counts — the full
	// structured payload rides in structuredContent (structImpact).
	writeNodeLines := func(title string, nodes []*awarenesspb.KnowledgeNode) {
		fmt.Fprintf(&b, "%s: %d\n", title, len(nodes))
		for _, n := range nodes {
			sev := n.GetSeverity()
			if sev == "" {
				sev = "-"
			}
			fmt.Fprintf(&b, "  - [%s] %s:%s — %s\n", sev, n.GetClass(), n.GetId(), n.GetLabel())
		}
	}
	writeNodeLines("direct_invariants", resp.GetDirectInvariants())
	writeNodeLines("direct_failure_modes", resp.GetDirectFailureModes())
	writeNodeLines("direct_incident_patterns", resp.GetDirectIncidentPatterns())
	writeNodeLines("direct_intents", resp.GetDirectIntents())
	writeNodeLines("required_tests", resp.GetRequiredTests())
	writeNodeLines("forbidden_fixes", resp.GetForbiddenFixes())
	if syms := resp.GetSymbols(); len(syms) > 0 {
		fmt.Fprintf(&b, "symbols: %d\n", len(syms))
	}
	return strings.TrimRight(b.String(), "\n")
}

// toolResult is one tool call's output: a compact human-facing Text block AND a
// machine-parseable Structured object. Text keeps a one-line authority + the
// essentials; Structured carries the full nodes/provenance so an agent parses
// JSON instead of regexing prose (Pillar 3.1). Structured is emitted as the MCP
// result's `structuredContent`; clients that don't read it still get Text.
type toolResult struct {
	Text       string
	Structured interface{}
}

// authorityOneLine collapses the graph-authority stamp to a single line, e.g.
// "authority: authoritative (current)" or
// "authority: non_authoritative (stale) — <warning>". The full provenance moves
// into the structured object (authorityStruct), so text stays terse.
func authorityOneLine(a *awarenesspb.GraphAuthority) string {
	av := awarenessclient.InterpretAuthority(a)
	line := fmt.Sprintf("authority: %s (%s)", av.Verdict, av.State)
	if av.Warning != "" {
		line += " — " + av.Warning
	}
	return line
}

// authorityStruct is the full, machine-parseable authority object: the
// interpreted verdict PLUS the raw provenance fields (build commits, digests,
// certification). Nothing the old ~19-line text block carried is lost — it just
// moves from prose into JSON.
func authorityStruct(ctx context.Context, a *awarenesspb.GraphAuthority) map[string]interface{} {
	av := awarenessclient.InterpretAuthority(a)
	obj := map[string]interface{}{
		"verdict":       av.Verdict,
		"state":         av.State,
		"authoritative": av.Authoritative,
	}
	if av.Warning != "" {
		obj["warning"] = av.Warning
	}
	if a == nil {
		return obj
	}
	obj["graph_freshness_state"] = a.GetGraphFreshnessState().String()
	obj["build_provenance_state"] = a.GetBuildProvenanceState().String()
	obj["seed_state"] = a.GetSeedState().String()
	obj["graph_build_commit"] = a.GetGraphBuildCommit()
	// REACHABILITY, for the callers that are not people.
	//
	// The CLI computes this while rendering a human authority block, and the
	// MCP tools never call that renderer: they build their own payloads here.
	// So every AGENT using awareness_briefing/preflight/query/impact/resolve
	// saw "authoritative" with no indication that the corpus had moved past the
	// serving graph -- the false-green path this check exists to close, left
	// open for the callers most likely to act on it unsupervised.
	//
	// PRESENT ON EVERY RESPONSE, INCLUDING ONE WHOSE AUTHORITY STATES NO BUILD
	// COMMIT -- that case is Unknown, and an absent key is how Unknown became
	// indistinguishable from a graph nobody had a question about.
	obj["reachability"] = reachabilityMap(ctx, a.GetGraphBuildCommit())
	obj["graph_build_time_unix"] = a.GetGraphBuildTimeUnix()
	obj["source_repo_commit"] = a.GetSourceRepoCommit()
	obj["live_store_graph_triple_count"] = a.GetLiveStoreGraphTripleCount()
	obj["embedded_transaction_matches_seed"] = a.GetEmbeddedTransactionMatchesSeed()
	obj["certified_awareness_graph_commit"] = a.GetCertifiedAwarenessGraphCommit()
	obj["certified_services_repo_commit"] = a.GetCertifiedServicesRepoCommit()
	if d := strings.TrimSpace(a.GetGraphFreshnessDetail()); d != "" {
		obj["graph_freshness_detail"] = d
	}
	if d := strings.TrimSpace(a.GetEmbeddedTransactionDetail()); d != "" {
		obj["embedded_transaction_detail"] = d
	}
	// The per-domain publication receipt the served generation selects.
	//
	// Always stated, including when it could not be resolved: a consumer
	// deciding whether to start governed work must be able to tell ABSENT from
	// UNREADABLE from VERIFIED, and an omitted key would make all three look
	// like "the bridge is old".
	pub := a.GetCurrentPublication()
	p := map[string]interface{}{
		"resolution":       pub.GetResolution().String(),
		"requested_domain": pub.GetRequestedDomain(),
	}
	if d := strings.TrimSpace(pub.GetDetail()); d != "" {
		p["detail"] = d
	}
	if pub.GetResolution() == awarenesspb.PublicationResolution_PUBLICATION_RESOLUTION_VERIFIED {
		p["receipt_iri"] = pub.GetReceiptIri()
		p["receipt_version"] = pub.GetReceiptVersion()
		p["domain"] = pub.GetDomain()
		p["source_revision"] = pub.GetSourceRevision()
		p["source_tree"] = pub.GetSourceTree()
		p["source_state"] = pub.GetSourceState()
		p["source_path"] = pub.GetSourcePath()
		p["source_digest_sha256"] = pub.GetSourceDigestSha256()
	}
	obj["current_publication"] = p
	return obj
}

// nodeObj serializes one KnowledgeNode to a compact JSON object. Empty optional
// fields are omitted so the structured payload stays lean.
func nodeObj(n *awarenesspb.KnowledgeNode) map[string]interface{} {
	obj := map[string]interface{}{
		"id":    n.GetClass() + ":" + n.GetId(),
		"class": n.GetClass(),
		"label": n.GetLabel(),
	}
	if s := n.GetSeverity(); s != "" {
		obj["severity"] = s
	}
	if s := n.GetStatus(); s != "" {
		obj["status"] = s
	}
	if r := n.GetRelatedIds(); len(r) > 0 {
		obj["related_ids"] = r
	}
	return obj
}

// nodeObjs serializes a slice of KnowledgeNodes; returns nil for an empty slice
// so the key can be omitted upstream.
func nodeObjs(nodes []*awarenesspb.KnowledgeNode) []map[string]interface{} {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeObj(n))
	}
	return out
}

// putNodes adds a node list to obj only when non-empty, keeping the structured
// impact payload free of empty arrays.
func putNodes(obj map[string]interface{}, key string, nodes []*awarenesspb.KnowledgeNode) {
	if s := nodeObjs(nodes); s != nil {
		obj[key] = s
	}
}

// structImpact is the machine-parseable Impact payload: the REAL nodes the file
// is anchored to (not just counts — that was the Pillar 3.1 blocker), split
// direct vs inferred, plus symbols and their references.
func structImpact(ctx context.Context, resp *awarenesspb.ImpactResponse) map[string]interface{} {
	obj := map[string]interface{}{"authority": authorityStruct(ctx, resp.GetAuthority())}
	putNodes(obj, "direct_invariants", resp.GetDirectInvariants())
	putNodes(obj, "direct_failure_modes", resp.GetDirectFailureModes())
	putNodes(obj, "direct_incident_patterns", resp.GetDirectIncidentPatterns())
	putNodes(obj, "direct_intents", resp.GetDirectIntents())
	putNodes(obj, "inferred_invariants", resp.GetInferredInvariants())
	putNodes(obj, "inferred_failure_modes", resp.GetInferredFailureModes())
	putNodes(obj, "inferred_incident_patterns", resp.GetInferredIncidentPatterns())
	putNodes(obj, "inferred_intents", resp.GetInferredIntents())
	putNodes(obj, "required_tests", resp.GetRequiredTests())
	putNodes(obj, "forbidden_fixes", resp.GetForbiddenFixes())
	putNodes(obj, "direct_architecture", resp.GetDirectArchitecture())
	if syms := resp.GetSymbols(); len(syms) > 0 {
		list := make([]map[string]interface{}, 0, len(syms))
		for _, s := range syms {
			so := map[string]interface{}{"id": s.GetId(), "label": s.GetLabel(), "file": s.GetFile()}
			if l := s.GetLanguage(); l != "" {
				so["language"] = l
			}
			if r := s.GetReferences(); len(r) > 0 {
				so["references"] = r
			}
			list = append(list, so)
		}
		obj["symbols"] = list
	}
	return obj
}

// structBriefing is the machine-parseable Briefing payload.
func structBriefing(ctx context.Context, resp *awarenesspb.BriefingResponse) map[string]interface{} {
	status := "EMPTY"
	if resp.GetStatus() != awarenesspb.BriefingStatus_BRIEFING_STATUS_EMPTY {
		status = resp.GetStatus().String()
	}
	ids := resp.GetReferencedIds()
	if ids == nil {
		ids = []string{}
	}
	return map[string]interface{}{
		"authority":       authorityStruct(ctx, resp.GetAuthority()),
		"status":          status,
		"generated_in_ms": resp.GetGeneratedInMs(),
		"referenced_ids":  ids,
		"prose":           resp.GetProse(),
	}
}

func formatTaskControl(state taskcontrol.TaskControlState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "task: %s\ninspect: %s\nmodify: %s\n", state.TaskID, state.Permission.Inspect, state.Permission.Modify)
	if state.PrimaryBlocker != nil {
		fmt.Fprintf(&b, "primary_blocker: %s [%s]\n", state.PrimaryBlocker.Statement, state.PrimaryBlocker.ID)
	} else {
		b.WriteString("primary_blocker: none\n")
	}
	fmt.Fprintf(&b, "automatic_evidence: completed=%d inconclusive=%d eligible=%d failed=%d rejected=%d\n", state.Evidence.Completed, state.Evidence.Inconclusive, state.Evidence.Eligible, state.Evidence.Failed, state.Evidence.Rejected)
	if state.PrimaryQuestion != nil {
		fmt.Fprintf(&b, "primary_question: %s [%s]\n", state.PrimaryQuestion.QuestionText, state.PrimaryQuestion.ID)
	}
	fmt.Fprintf(&b, "next_action: %s", state.NextAction.Kind)
	if state.NextAction.TargetID != "" {
		fmt.Fprintf(&b, " %s", state.NextAction.TargetID)
	}
	return b.String()
}

func formatTaskBriefing(brief tasksession.TaskBriefing) string {
	var b strings.Builder
	fmt.Fprintf(&b, "file: %s\ntask: %s\ninspect: %s\nmodify: %s\nrelevant_claims: %d\ntest_backed_claims: %d\n", brief.File, brief.TaskID, brief.Inspect, brief.Modify, brief.RelevantClaimCount, brief.TestBackedCount)
	if brief.PrimaryBlocker != nil {
		fmt.Fprintf(&b, "primary_blocker: %s [%s]\n", brief.PrimaryBlocker.Statement, brief.PrimaryBlocker.ID)
	}
	if brief.PrimaryQuestion != nil {
		fmt.Fprintf(&b, "primary_question: %s [%s]\n", brief.PrimaryQuestion.QuestionText, brief.PrimaryQuestion.ID)
	}
	fmt.Fprintf(&b, "next_action: %s", brief.PrimaryNextAction.Kind)
	if brief.PrimaryNextAction.TargetID != "" {
		fmt.Fprintf(&b, " %s", brief.PrimaryNextAction.TargetID)
	}
	return b.String()
}

func structFrom(value interface{}) map[string]interface{} {
	raw, _ := json.Marshal(value)
	out := map[string]interface{}{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// structResolve is the machine-parseable Resolve payload.
func structResolve(ctx context.Context, resp *awarenesspb.ResolveResponse) map[string]interface{} {
	obj := map[string]interface{}{
		"authority": authorityStruct(ctx, resp.GetAuthority()),
		"found":     resp.GetFound(),
	}
	if resp.GetFound() {
		obj["node"] = nodeObj(resp.GetNode())
	}
	return obj
}

// structQuery is the machine-parseable Query payload.
func structQuery(ctx context.Context, resp *awarenesspb.QueryResponse) map[string]interface{} {
	rows := make([]map[string]interface{}, 0, len(resp.GetRows()))
	for _, r := range resp.GetRows() {
		row := map[string]interface{}{"id": r.GetId(), "class": r.GetClass(), "label": r.GetLabel()}
		if v := r.GetSeverity(); v != "" {
			row["severity"] = v
		}
		if v := r.GetStatus(); v != "" {
			row["status"] = v
		}
		if v := r.GetRelation(); v != "" {
			row["relation"] = v
		}
		if v := r.GetSourceFile(); v != "" {
			row["source_file"] = v
		}
		rows = append(rows, row)
	}
	return map[string]interface{}{
		"authority":       authorityStruct(ctx, resp.GetAuthority()),
		"generated_in_ms": resp.GetGeneratedInMs(),
		"rows":            rows,
	}
}

// structMetadata is the machine-parseable Metadata payload: the counts and
// state signals the text block renders, as a JSON object.
func structMetadata(ctx context.Context, resp *awarenesspb.MetadataResponse) map[string]interface{} {
	mv := awarenessclient.InterpretMetadataAuthority(resp)
	auth := map[string]interface{}{"verdict": mv.Verdict, "state": mv.State, "authoritative": mv.Authoritative}
	if mv.Warning != "" {
		auth["warning"] = mv.Warning
	}
	// awareness_metadata is the PRIMARY GRAPH-HEALTH TOOL, and it builds its own
	// authority map rather than calling authorityStruct -- so repairing the five
	// read tools left the one an agent reaches for FIRST reporting
	// current/authoritative with no reachability warning. The sixth surface,
	// missed because it was the one that did not share the helper.
	auth["reachability"] = reachabilityMap(ctx, resp.GetGraphBuildCommit())
	return map[string]interface{}{
		"authority":                auth,
		"graph_freshness_state":    awarenessclient.EffectiveMetadataFreshness(resp).String(),
		"build_provenance_state":   resp.GetBuildProvenanceState().String(),
		"seed_state":               resp.GetSeedState().String(),
		"coverage_state":           resp.GetCoverageState().String(),
		"graph_build_commit":       resp.GetGraphBuildCommit(),
		"source_repo_commit":       resp.GetSourceRepoCommit(),
		"triple_count":             resp.GetTripleCount(),
		"invariant_count":          resp.GetInvariantCount(),
		"failure_mode_count":       resp.GetFailureModeCount(),
		"incident_pattern_count":   resp.GetIncidentPatternCount(),
		"intent_count":             resp.GetIntentCount(),
		"forbidden_fix_count":      resp.GetForbiddenFixCount(),
		"required_test_count":      resp.GetRequiredTestCount(),
		"source_file_count":        resp.GetSourceFileCount(),
		"code_symbol_count":        resp.GetCodeSymbolCount(),
		"architecture_claim_count": resp.GetArchitectureClaimCount(),
		"open_question_count":      resp.GetOpenQuestionCount(),
		"architect_answer_count":   resp.GetArchitectAnswerCount(),
		"evidence_probe_count":     resp.GetEvidenceProbeCount(),
		"server_version":           resp.GetServerVersion(),
		"generated_in_ms":          resp.GetGeneratedInMs(),
	}
}

// structPreflight is the machine-parseable Preflight payload.
func structPreflight(ctx context.Context, resp *awarenesspb.PreflightResponse) map[string]interface{} {
	obj := map[string]interface{}{
		"authority":  authorityStruct(ctx, resp.GetAuthority()),
		"status":     resp.GetStatus().String(),
		"risk_class": resp.GetRiskClass().String(),
		"confidence": resp.GetConfidence().String(),
	}
	putNodes(obj, "direct_invariants", resp.GetDirectInvariants())
	putNodes(obj, "direct_failure_modes", resp.GetDirectFailureModes())
	putNodes(obj, "direct_intents", resp.GetDirectIntents())
	putNodes(obj, "direct_forbidden_fixes", resp.GetDirectForbiddenFixes())
	putNodes(obj, "direct_required_tests", resp.GetDirectRequiredTests())
	putStrings(obj, "required_actions", resp.GetRequiredActions())
	putStrings(obj, "forbidden_fixes", resp.GetForbiddenFixes())
	putStrings(obj, "tests_to_run", resp.GetTestsToRun())
	putStrings(obj, "files_to_read", resp.GetFilesToRead())
	putStrings(obj, "blind_spots", resp.GetBlindSpots())
	obj["change_risk"] = changeRiskStruct(resp.GetChangeRisk())
	obj["coverage"] = coverageStruct(resp.GetCoverage())
	return obj
}

// changeRiskStruct is the machine-parseable change-risk verdict.
//
// The same verdict is also rendered into required_actions as "Change risk:
// blast=..., approval=...". That sentence is what a text consumer reads; a
// structured consumer must not have to recognise it. An agent that regexes a
// formatted line to learn whether a change needs approval is one wording change
// away from silently reading "no approval required", and it fails in the
// permissive direction — which is why the fields exist on the RPC at all.
//
// This is emitted unconditionally, unlike the lists above, and that is the
// point. Preflight leaves change_risk unset when the request named no files, so
// omitting the key would make "this server reached no verdict" byte-identical
// to "this server is too old to publish one". Those call for different consumer
// behaviour, and the proto is explicit that UNSPECIFIED is a real answer rather
// than an absence. Emitting the enum member names keeps that distinction
// visible on the wire.
func changeRiskStruct(cr *awarenesspb.ChangeRisk) map[string]interface{} {
	obj := map[string]interface{}{
		"blast_radius":  cr.GetBlastRadius().String(),
		"approval_gate": cr.GetApprovalGate().String(),
	}
	putStrings(obj, "reasons", cr.GetReasons())
	return obj
}

// coverageStruct is the machine-parseable coverage summary.
//
// It travels with change_risk for the same reason: formatPreflight renders it
// as "coverage: anchors=… sufficient=…", and a structured consumer must not
// have to read that sentence to learn that the server considers its own answer
// under-covered. `sufficient` is the load-bearing bit — a preflight response
// carrying "sufficient=false … response is not proof of safety" says the
// verdict above it is not trustworthy, and a consumer blind to it treats a
// disclaimed answer as a confident one, permissively.
//
// The nil case is JSON null rather than a zero-valued object, and the
// difference from change_risk is deliberate. ChangeRisk's enums declare
// UNSPECIFIED to be a real answer, so zero values state "no verdict". Coverage
// has no such sentinel: `sufficient` is a plain bool, so a zero-valued object
// would assert "coverage is insufficient" — a verdict the server never
// reached. Null says "no summary", which is what actually happened, while a
// missing key would still mean "this build publishes no summary at all".
// The return type is deliberately `any` rather than a map: a typed nil map
// stored in an interface is not a nil interface, so a consumer testing for
// absence would see an empty object instead of the null this intends.
func coverageStruct(cov *awarenesspb.CoverageSummary) any {
	if cov == nil {
		return nil
	}
	obj := map[string]interface{}{
		"direct_anchor_count": cov.GetDirectAnchorCount(),
		"file_count":          cov.GetFileCount(),
		"indexed_file_count":  cov.GetIndexedFileCount(),
		"sufficient":          cov.GetSufficient(),
	}
	if note := cov.GetNote(); note != "" {
		obj["note"] = note
	}
	return obj
}

// structEditCheck is the machine-parseable EditCheck payload — the warnings an
// agent self-governs on, each carrying rule id, message, enforcement, and
// provenance (this is the "gate result over MCP" an agent needs).
func structEditCheck(resp *awarenesspb.EditCheckResponse) map[string]interface{} {
	ws := resp.GetWarnings()
	list := make([]map[string]interface{}, 0, len(ws))
	for _, w := range ws {
		wo := map[string]interface{}{
			"rule_id":     w.GetRuleId(),
			"class":       w.GetClass(),
			"severity":    w.GetSeverity(),
			"message":     w.GetMessage(),
			"enforcement": w.GetEnforcement(),
		}
		if d := w.GetDetail(); d != "" {
			wo["detail"] = d
		}
		if p := w.GetProvenance(); p != "" {
			wo["provenance"] = p
		}
		list = append(list, wo)
	}
	return map[string]interface{}{
		"rules_evaluated": resp.GetRulesEvaluated(),
		"warnings":        list,
	}
}

func structAdmissionDecision(d admission.Decision, detail string) map[string]interface{} {
	out := map[string]interface{}{
		"admission_id":          d.AdmissionID,
		"decision":              d.Decision,
		"inspection_capability": d.InspectionCapability,
		"mutation_capability":   d.MutationCapability,
		"read_paths":            d.Envelope.ReadPaths,
		"modify_paths":          d.Envelope.ModifyPaths,
		"conditions":            d.Conditions,
		"next_actions":          d.NextActions,
		"reasons":               d.Reasons,
		"scope_only":            d.ScopeOnly,
		"correctness_certified": d.CorrectnessCertified,
	}
	if detail == "full" {
		out["authority"] = d.Authority
		out["must_preserve"] = d.MustPreserve
		out["forbidden_moves"] = d.ForbiddenMoves
		out["required_tests"] = d.RequiredTests
		out["proof_obligations"] = d.ProofObligations
		out["required_runtime_evidence"] = d.RequiredRuntimeEvidence
		out["files_to_read"] = d.FilesToRead
	}
	return out
}

func structAdmissionVerification(v admission.Verification) map[string]interface{} {
	return map[string]interface{}{
		"admission_id":          v.AdmissionID,
		"status":                v.Status,
		"changes":               v.Changes,
		"violations":            v.Violations,
		"pending_conditions":    v.PendingConditions,
		"pending_tests":         v.PendingTests,
		"pending_proof":         v.PendingProofObligations,
		"scope_only":            v.ScopeOnly,
		"correctness_certified": v.CorrectnessCertified,
	}
}

// putStrings adds a string list to obj only when non-empty.
func putStrings(obj map[string]interface{}, key string, items []string) {
	if len(items) > 0 {
		obj[key] = items
	}
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id,omitempty"`
	Result  interface{} `json:"result,omitempty"`
	Error   *rpcErr     `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Data carries the typed transport classification so an agent reads a
	// machine-readable outcome instead of regexing the message. Parsing the
	// prose downstream is the repair that must not be applied: the consuming
	// adapter is replaceable and the classification originates here (#319).
	Data interface{} `json:"data,omitempty"`
}

func responsePayload(id interface{}, result interface{}, err error) ([]byte, error) {
	out := rpcResp{JSONRPC: "2.0", ID: id}
	if err != nil {
		code := -32000
		msg := err.Error()
		var te *transportError
		if errors.As(err, &te) {
			out.Error = &rpcErr{Code: code, Message: te.Error(), Data: te.structured()}
			return json.Marshal(out)
		}
		if st, ok := status.FromError(err); ok {
			msg = st.Code().String() + ": " + st.Message()
		}
		out.Error = &rpcErr{Code: code, Message: msg}
	} else {
		out.Result = result
	}
	return json.Marshal(out)
}

type stdioSession struct {
	r       *bufio.Reader
	w       *bufio.Writer
	modeSet bool
	framed  bool
}

func newStdioSession(r io.Reader, w io.Writer) *stdioSession {
	return &stdioSession{
		r: bufio.NewReader(r),
		w: bufio.NewWriter(w),
	}
}

func (s *stdioSession) readMessage() ([]byte, error) {
	for {
		if s.modeSet {
			if s.framed {
				return s.readFramedMessage("")
			}
			line, err := s.r.ReadString('\n')
			if err != nil {
				if err == io.EOF && strings.TrimSpace(line) == "" {
					return nil, io.EOF
				}
				if strings.TrimSpace(line) != "" {
					return []byte(strings.TrimSpace(line)), nil
				}
				return nil, err
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			return []byte(line), nil
		}

		line, err := s.r.ReadString('\n')
		if err != nil {
			if err == io.EOF && strings.TrimSpace(line) == "" {
				return nil, io.EOF
			}
			if strings.TrimSpace(line) != "" {
				s.modeSet = true
				return []byte(strings.TrimSpace(line)), nil
			}
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			s.modeSet = true
			s.framed = true
			return s.readFramedMessage(line)
		}
		s.modeSet = true
		return []byte(trimmed), nil
	}
}

func (s *stdioSession) readFramedMessage(firstLine string) ([]byte, error) {
	contentLength := -1
	parseHeader := func(line string) error {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid header line %q", strings.TrimSpace(line))
		}
		if strings.EqualFold(strings.TrimSpace(parts[0]), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil {
				return fmt.Errorf("invalid Content-Length %q: %w", strings.TrimSpace(parts[1]), err)
			}
			contentLength = n
		}
		return nil
	}
	if strings.TrimSpace(firstLine) != "" {
		if err := parseHeader(firstLine); err != nil {
			return nil, err
		}
	}
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		if err := parseHeader(line); err != nil {
			return nil, err
		}
	}
	if contentLength < 0 {
		return nil, fmt.Errorf("missing Content-Length header")
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(s.r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func (s *stdioSession) writeResponse(id interface{}, result interface{}, err error) error {
	payload, marshalErr := responsePayload(id, result, err)
	if marshalErr != nil {
		return marshalErr
	}
	if s.modeSet && s.framed {
		if _, err := fmt.Fprintf(s.w, "Content-Length: %d\r\n\r\n", len(payload)); err != nil {
			return err
		}
		if _, err := s.w.Write(payload); err != nil {
			return err
		}
	} else {
		if _, err := s.w.Write(append(payload, '\n')); err != nil {
			return err
		}
	}
	return s.w.Flush()
}

func serveStdio(br *bridge, r io.Reader, w io.Writer) error {
	session := newStdioSession(r, w)
	for {
		msg, err := session.readMessage()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		var req rpcReq
		if err := json.Unmarshal(msg, &req); err != nil {
			if writeErr := session.writeResponse(nil, nil, fmt.Errorf("invalid json: %w", err)); writeErr != nil {
				return writeErr
			}
			continue
		}
		var id interface{}
		if len(req.ID) > 0 {
			_ = json.Unmarshal(req.ID, &id)
		}
		// JSON-RPC 2.0: a request without an "id" is a notification. The
		// server MUST NOT send a response to a notification — not even an
		// error. Replying to e.g. notifications/initialized produces a stray
		// frame that strict MCP clients (Claude Code's loader, `claude mcp
		// list`) treat as a fatal handshake violation → "Failed to connect".
		if len(req.ID) == 0 {
			continue
		}
		switch req.Method {
		case "initialize":
			// The initialize result MUST carry protocolVersion. Echo the
			// client's requested version when present (falling back to a
			// supported default); omitting it makes strict MCP clients reject
			// the handshake → "Failed to connect".
			protocolVersion := "2024-11-05"
			if len(req.Params) > 0 {
				var p struct {
					ProtocolVersion string `json:"protocolVersion"`
				}
				if json.Unmarshal(req.Params, &p) == nil && p.ProtocolVersion != "" {
					protocolVersion = p.ProtocolVersion
				}
			}
			if err := session.writeResponse(id, map[string]interface{}{
				"protocolVersion": protocolVersion,
				"serverInfo":      map[string]string{"name": "sensei", "version": "0.1.0"},
				"capabilities": map[string]interface{}{
					"tools": map[string]interface{}{},
				},
			}, nil); err != nil {
				return err
			}
		case "tools/list":
			if err := session.writeResponse(id, map[string]interface{}{"tools": br.tools()}, nil); err != nil {
				return err
			}
		case "tools/call":
			var params struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				if writeErr := session.writeResponse(id, nil, fmt.Errorf("bad tools/call params: %w", err)); writeErr != nil {
					return writeErr
				}
				continue
			}
			// callTool applies the whole-call ceiling itself; this loop only
			// supplies a cancellable parent.
			ctx, cancel := context.WithCancel(context.Background())
			res, err := br.callTool(ctx, params.Name, params.Arguments)
			cancel()
			if err != nil {
				if writeErr := session.writeResponse(id, nil, err); writeErr != nil {
					return writeErr
				}
				continue
			}
			result := map[string]interface{}{
				"content": []map[string]interface{}{{"type": "text", "text": res.Text}},
				"isError": false,
			}
			// structuredContent lets an agent parse the answer as JSON instead of
			// regexing the prose (Pillar 3.1). Older clients ignore the field and
			// still get the text block.
			if res.Structured != nil {
				result["structuredContent"] = res.Structured
			}
			if err := session.writeResponse(id, result, nil); err != nil {
				return err
			}
		case "ping":
			if err := session.writeResponse(id, map[string]string{"pong": "true"}, nil); err != nil {
				return err
			}
		default:
			if err := session.writeResponse(id, nil, fmt.Errorf("method not found: %s", req.Method)); err != nil {
				return err
			}
		}
	}
}

// main connects to awareness-graph over direct insecure gRPC.
// NOTE: this bridge uses custom service discovery (--awareness-addr flag) rather
// than the Globular gateway/client pool. Production traffic should go through
// the Globular MCP service which resolves endpoints from etcd and uses mTLS.
//
// @awareness namespace=globular.awareness_graph
// @awareness component=mcp.bridge
// @awareness relates_to=globular.awareness_graph:intent.awareness.mcp_tools_use_gateway_client_pool
func main() {
	awarenessAddr := flag.String("awareness-addr", netcfg.ServiceAddr(), "awareness-graph gRPC address (or comma-separated fallback list; honors $SENSEI_ADDR, then legacy $AWG_ADDR)")
	timeout := flag.Duration("timeout", 5*time.Second, "per-request gRPC timeout, applied to each individual call a tool makes")
	callTimeout := flag.Duration("call-timeout", 2*time.Minute, "ceiling for one whole tools/call, which may make many gRPC requests; it bounds the requests a call makes and cannot interrupt a local handler that reads no context (those are bounded by their own probe/file/byte budgets)")
	flag.Parse()

	addrs := awarenessAddrs(*awarenessAddr)
	entries := make([]clientEntry, 0, len(addrs))
	for _, addr := range addrs {
		conn, err := awarenessclient.DialConn(addr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "awareness-mcp: dial %s: %v\n", addr, err)
			continue
		}
		entries = append(entries, clientEntry{
			addr:   addr,
			client: awarenesspb.NewAwarenessGraphClient(conn),
			close:  conn.Close,
		})
	}
	if len(entries) == 0 {
		fmt.Fprintf(os.Stderr, "awareness-mcp: no valid awareness-graph addresses from %q\n", *awarenessAddr)
		os.Exit(1)
	}
	defer func() {
		for _, entry := range entries {
			if entry.close != nil {
				_ = entry.close()
			}
		}
	}()

	br := newBridge(&failoverClient{entries: entries}, *timeout, *callTimeout)
	if err := serveStdio(br, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "awareness-mcp: serve: %v\n", err)
		os.Exit(1)
	}
}

func isSubpath(root, target string) bool {
	if root == target {
		return true
	}
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	return strings.HasPrefix(target, root)
}

type mcpSingleFileChecker struct {
	bridge       *bridge
	ctx          context.Context
	root         string
	expectedHead string
	// domain is the audit's domain, kept so GraphGeneration asks the same
	// question the impact queries are scoped to. Asking metadata about a
	// different domain than the one being audited would compare two graphs.
	domain string
	// lastImpactGeneration is the generation carried by the most recent impact RESPONSE,
	// which is provenance rather than a sample taken beside the call.
	lastImpactGeneration string
	// lastCheckGeneration is the generation carried by the most recent EditCheck RESPONSE,
	// which is what closes the interval a separate sample could only narrow.
	lastCheckGeneration string
}

func (c *mcpSingleFileChecker) ReadBaseFile(ctx context.Context, path string) (string, bool, error) {
	if c.root == "" {
		return "", false, nil
	}

	cleanP := filepath.Clean(path)
	if strings.HasPrefix(cleanP, "..") || filepath.IsAbs(cleanP) {
		return "", false, fmt.Errorf("path escapes repository boundary: %s", path)
	}

	absRoot, err := filepath.Abs(c.root)
	if err != nil {
		return "", false, fmt.Errorf("failed to get absolute repository root: %w", err)
	}
	absTarget, err := filepath.Abs(filepath.Join(absRoot, cleanP))
	if err != nil {
		return "", false, fmt.Errorf("failed to get absolute target path: %w", err)
	}
	if !isSubpath(absRoot, absTarget) {
		return "", false, fmt.Errorf("path escapes repository boundary: resolved %s outside %s", absTarget, absRoot)
	}

	if resolvedTarget, err := filepath.EvalSymlinks(absTarget); err == nil {
		if !isSubpath(absRoot, resolvedTarget) {
			return "", false, fmt.Errorf("symlink target escapes repository boundary: resolved %s outside %s", resolvedTarget, absRoot)
		}
	}

	// Base content is read only from the caller-attested commit (expected_head).
	// Without an explicit pinned SHA the tool must NOT fall back to ambient
	// working-tree state (governing contract §2); it reports the base as
	// unavailable so modify hunks degrade to cannot_verify instead of being
	// reconstructed against whatever happens to be on disk.
	if c.expectedHead == "" || !diffaudit.IsHexSHA(c.expectedHead) {
		return "", false, nil
	}
	cmd := exec.CommandContext(ctx, "git", "show", fmt.Sprintf("%s:%s", c.expectedHead, cleanP))
	cmd.Dir = c.root
	data, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr := string(exitErr.Stderr)
			if strings.Contains(stderr, "exists on disk, but not in") || strings.Contains(stderr, "does not exist") || strings.Contains(stderr, "invalid object name") {
				return "", false, nil
			}
		}
		return "", false, fmt.Errorf("failed to read base file from commit %s: %w", c.expectedHead, err)
	}
	return string(data), true, nil
}

// LastCheckGeneration is the generation carried by the most recent rule-evaluation RESPONSE.
func (c *mcpSingleFileChecker) LastCheckGeneration() string { return c.lastCheckGeneration }

func (c *mcpSingleFileChecker) CheckFile(ctx context.Context, file string, content string, domain string) ([]diffaudit.AuditFinding, error) {
	c.lastCheckGeneration = ""
	resp, err := c.bridge.client.EditCheck(ctx, &awarenesspb.EditCheckRequest{
		File:            file,
		ProposedContent: content,
		Domain:          domain,
	})
	if err != nil {
		return nil, err
	}
	// The generation that produced THESE findings, from the response's own authority.
	c.lastCheckGeneration = strings.TrimSpace(resp.GetAuthority().GetLiveStoreGraphDigestSha256())
	var findings []diffaudit.AuditFinding
	for _, w := range resp.GetWarnings() {
		disp := "review"
		if w.GetEnforcement() == "block" || w.GetSeverity() == "block" {
			disp = "block"
		}
		findings = append(findings, diffaudit.AuditFinding{
			RecordID:    w.GetRuleId(),
			RecordClass: w.GetClass(),
			Disposition: disp,
			FilePath:    file,
			Explanation: w.GetMessage(),
			Provenance:  w.GetProvenance(),
		})
	}
	return findings, nil
}

// requiredTestPathFromID grounds a required_test's obligation file path from its
// canonical node identity ("<relative/test/file>:<TestName>"). It returns an
// empty string when the ID does not encode a file-shaped path, so the caller
// never raises an omitted-test finding against a guessed or IRI-shaped token.
func requiredTestPathFromID(id string) string {
	raw := strings.ReplaceAll(strings.TrimSpace(id), "%2F", "/")
	if raw == "" {
		return ""
	}
	path := raw
	if i := strings.LastIndex(raw, ":"); i > 0 {
		path = raw[:i]
	}
	// Require a file-shaped path (a base name carrying an extension). A bare
	// token or IRI-shaped identifier is not a usable obligation path.
	if !strings.Contains(filepath.Base(path), ".") {
		return ""
	}
	return path
}

// GraphGeneration reports which graph generation is answering this audit (law 5 of
// the graph-identity front).
//
// It is the LIVE store digest, deliberately not CertifiedAwarenessGraphCommit: the
// commit identifies the rule snapshot, and on this installation that snapshot
// belongs to the services repository, so two different Sensei generations built
// from it are indistinguishable by commit. The evaluator samples this before the
// first graph query and after the last, so an equal pair brackets every query the
// audit made.
//
// An unreachable or silent service returns "" with no error: that is the absence of
// an identity, which the evaluator already treats as unverifiable rather than as
// agreement. Returning an error here would report an outage the service may not be
// having.
func (c *mcpSingleFileChecker) GraphGeneration(ctx context.Context) (string, error) {
	resp, err := c.bridge.client.Metadata(ctx, &awarenesspb.MetadataRequest{Domain: strings.TrimSpace(c.domain)})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.GetLiveStoreGraphDigestSha256()), nil
}

// LastImpactGeneration is the generation carried by the most recent impact RESPONSE.
//
// Not a fresh Metadata call: the point is that this identity belongs to the response whose
// facts the audit is using, so it cannot describe a different moment. Cleared before each
// query so a stale value can never stand in for a missing one.
func (c *mcpSingleFileChecker) LastImpactGeneration() string { return c.lastImpactGeneration }

func (c *mcpSingleFileChecker) GetFileImpact(ctx context.Context, file string, domain string) ([]diffaudit.Requirement, []diffaudit.Requirement, []string, string, error) {
	c.lastImpactGeneration = ""
	resp, err := c.bridge.client.Impact(ctx, &awarenesspb.ImpactRequest{
		File:   file,
		Domain: domain,
	})
	if err != nil {
		return nil, nil, nil, "", err
	}

	// 1. Inspect graph authority stamp. A stale or unverified graph must fail closed!
	if resp.GetAuthority() == nil || !resp.GetAuthority().GetAuthoritative() {
		state := awarenesspb.GraphFreshnessState_GRAPH_FRESHNESS_STATE_UNKNOWN
		if resp.GetAuthority() != nil {
			state = resp.GetAuthority().GetGraphFreshnessState()
		}
		return nil, nil, nil, "", fmt.Errorf("graph is not authoritative: freshness state %v", state)
	}

	// 2. Bind the graph to an exact commit identity. Any authoritative graph MUST
	//    expose a source/build commit — without it a verdict cannot be tied to the
	//    rule snapshot that produced it — so fail closed regardless of whether
	//    expected_head was supplied. The commit is returned so it enters the
	//    result digest.
	//
	//    It is deliberately NOT compared against expectedHead. The two name
	//    different things: expectedHead is the commit in the repository being
	//    audited, used to reconstruct pre-change bytes for modify hunks, while
	//    this commit identifies the rule snapshot that supplied the
	//    invariants/tests/contracts. In a multi-domain deployment they are
	//    commits in different repositories, so requiring equality made every
	//    modified-file audit impossible: omitting expected_head prevents base
	//    reconstruction, and supplying it was rejected as a graph mismatch.
	//
	//    Both fail-closed rules that DO apply are kept and are independent:
	//    a modified file still requires a caller-pinned repository base, and an
	//    authoritative graph still requires an exact source/build commit.
	graphCommit := resp.GetAuthority().GetSourceRepoCommit()
	if graphCommit == "" {
		graphCommit = resp.GetAuthority().GetGraphBuildCommit()
	}
	if graphCommit == "" {
		return nil, nil, nil, "", fmt.Errorf(
			"graph claims authority but exposes no source/build commit identity to bind the audit to a rule snapshot",
		)
	}

	// 3. Map required tests. A required_test node's canonical ID is its own
	//    identity, "<relative/test/file>:<TestName>", so the obligation path is
	//    grounded by reading the ID — never inferred from the authoring anchor.
	//    anchor.source_yaml/anchor.file record where the record was written (e.g.
	//    docs/awareness/required_tests.yaml), not the test file that must change,
	//    so using them keyed omitted-test findings on the wrong path.
	var tests []diffaudit.Requirement
	for _, t := range resp.GetRequiredTests() {
		tests = append(tests, diffaudit.Requirement{
			ID:   t.GetId(),
			Path: requiredTestPathFromID(t.GetId()),
		})
	}

	// 4. Sourced contracts live in direct_architecture with class "contract". The
	//    contract's own governed file is grounded from its authoring YAML path.
	//    Companion implementation/test roles are deliberately NOT inferred:
	//    related_ids are IRI-shaped node references (see proto KnowledgeNode
	//    related_ids), never file paths, so string-matching them into companion
	//    paths fabricates obligations. Whole-change companion checks therefore
	//    stay dormant until the graph owner returns typed companion file roles
	//    (the Phase 2 Impact-contract extension); a read-only projection must not
	//    raise block findings on guessed paths.
	var contracts []diffaudit.Requirement
	for _, ct := range resp.GetDirectArchitecture() {
		if strings.ToLower(ct.GetClass()) != "contract" {
			continue
		}
		contractPath := ""
		if ct.GetAnchor() != nil && ct.GetAnchor().GetSourceYaml() != "" {
			contractPath = ct.GetAnchor().GetSourceYaml()
		} else if ct.GetAnchor() != nil && ct.GetAnchor().GetFile() != "" {
			contractPath = ct.GetAnchor().GetFile()
		}
		contracts = append(contracts, diffaudit.Requirement{
			ID:   ct.GetId(),
			Path: contractPath,
		})
	}

	var rules []string
	for _, ff := range resp.GetForbiddenFixes() {
		rules = append(rules, ff.GetId())
	}
	// THE GENERATION THIS RESPONSE WAS PRODUCED BY, recorded AFTER EVERY TRUST GATE and
	// immediately before the only success return.
	//
	// The claim is quantified over responses ADMITTED AS TRUSTWORTHY, not responses received.
	// It sat between the authoritative check and the commit-identity check, so a response
	// refused for exposing no commit identity still left a generation behind, and a later query
	// with no identity of its own would inherit one from a response the audit rejected.
	//
	// My earlier repair of THIS function moved the assignment past two of the three early
	// returns and the comment then claimed "once the response has passed the gates above" --
	// true of two gates, asserted of all. Three gates, two proven.
	//
	// Placed here rather than merely after the third gate on purpose: a gate added later is
	// then automatically before it, so correctness does not depend on the next author noticing
	// the ordering.
	c.lastImpactGeneration = strings.TrimSpace(resp.GetAuthority().GetLiveStoreGraphDigestSha256())
	return tests, contracts, rules, graphCommit, nil
}

func (b *bridge) callAuditDiff(ctx context.Context, args map[string]interface{}) (*toolResult, error) {
	allowed := map[string]bool{
		"diff":          true,
		"task":          true,
		"expected_head": true,
		"domain":        true,
	}
	for k := range args {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown property in awareness_audit_diff request: %s", k)
		}
	}

	// Whitespace in a diff payload is DATA: see argStringExact.
	diffText := argStringExact(args, "diff")
	if strings.TrimSpace(diffText) == "" {
		return nil, fmt.Errorf("diff is required and must be non-empty")
	}
	task := argString(args, "task")
	expectedHead := strings.TrimSpace(argString(args, "expected_head"))
	domain := strings.TrimSpace(argString(args, "domain"))

	// Discover canonical repository root via git, not the ambient working directory.
	var root string
	{
		cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to discover canonical repository root: %w", err)
		}
		root = strings.TrimSpace(string(out))
	}

	// expected_head is OPTIONAL (governing contract §3): the diff is caller-
	// supplied evidence. When supplied it is exact identity evidence only — never
	// guessed, shortened, or replaced by the current branch — so validate it
	// strictly. When omitted, base content cannot be bound to a canonical
	// snapshot and modify hunks degrade to cannot_verify rather than being
	// reconstructed against ambient working-tree state.
	if expectedHead != "" {
		if !diffaudit.IsHexSHA(expectedHead) {
			return nil, fmt.Errorf("expected_head %q is not a valid hex SHA", expectedHead)
		}
		cmd := exec.CommandContext(ctx, "git", "rev-parse", "--quiet", "--verify", fmt.Sprintf("%s^{commit}", expectedHead))
		cmd.Dir = root
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("expected_head %q is not a valid commit in this repository: %w", expectedHead, err)
		}
	}

	parsed, err := diffaudit.ParseDiff(diffText, diffaudit.DefaultParseOptions())
	if err != nil {
		res := &diffaudit.AuditResult{
			Schema:       diffaudit.SchemaV1,
			InputTrust:   diffaudit.TrustCaller,
			Availability: diffaudit.AvailabilityUnsupported,
			Decision:     diffaudit.DecisionCannotVerify,
			ExpectedHead: expectedHead,
			ReasonCodes:  []diffaudit.ReasonCode{diffaudit.ReasonMalformedDiff},
			Limitations:  []string{err.Error()},
		}
		digest, _ := res.ComputeDigest()
		res.Digest = digest
		return &toolResult{
			Text:       fmt.Sprintf("decision: cannot_verify\navailability: unsupported\nreason: malformed_diff (%v)", err),
			Structured: res,
		}, nil
	}

	checker := &mcpSingleFileChecker{
		bridge:       b,
		ctx:          ctx,
		root:         root,
		expectedHead: expectedHead,
		domain:       domain,
	}
	res, err := diffaudit.EvaluateDiff(ctx, parsed, checker, diffaudit.AuditOptions{
		Task:         task,
		ExpectedHead: expectedHead,
		Domain:       domain,
	})
	if err != nil {
		return nil, toolRPCError("audit_diff", err)
	}

	return &toolResult{
		Text:       formatAuditDiff(res),
		Structured: res,
	}, nil
}

func formatAuditDiff(res *diffaudit.AuditResult) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "schema: %s\n", res.Schema)
	fmt.Fprintf(&sb, "decision: %s\n", res.Decision)
	fmt.Fprintf(&sb, "availability: %s\n", res.Availability)
	fmt.Fprintf(&sb, "input_trust: %s\n", res.InputTrust)
	fmt.Fprintf(&sb, "digest: %s\n", res.Digest)
	fmt.Fprintf(&sb, "changed_files_count: %d\n", len(res.ChangedFiles))
	fmt.Fprintf(&sb, "findings_count: %d\n\n", len(res.Findings))

	if len(res.Findings) > 0 {
		sb.WriteString("Findings:\n")
		for _, f := range res.Findings {
			fmt.Fprintf(&sb, "- [%s] %s (%s): %s\n", f.Disposition, f.RecordID, f.FilePath, f.Explanation)
		}
	} else {
		sb.WriteString("No blocking findings found in supplied diff.")
	}
	return sb.String()
}

// mcpCorpusRoot is the checkout whose authored corpus the serving graph was
// built from. AWG_REPO_ROOT names it; a bridge running anywhere else resolves
// nothing and the assessment is Unknown, which is a member of the state set
// rather than a silent pass.
func mcpCorpusRoot() string {
	if r := strings.TrimSpace(os.Getenv("AWG_REPO_ROOT")); r != "" {
		return r
	}
	return "."
}

// reachabilityMap is the ONE place the assessment is built, so a renderer
// cannot be repaired while its sibling is forgotten -- which is exactly what
// happened when five MCP tools were fixed and awareness_metadata was not.
//
// It takes the TOOL'S context. The git subprocess was launched with
// context.Background(), so on a slow or stalled checkout it ignored the
// whole-call deadline: the gRPC request could finish inside its budget while
// response construction blocked the single stdio request loop indefinitely.
//
// IT NEVER RETURNS NIL, AND A GRAPH THAT STATES NO BUILD COMMIT IS THE REASON.
//
// This suppressed the whole report when the build commit was empty, on the
// stated grounds that "the question was never askable". The owner disagrees:
// PublishedCommit == "" is the FIRST case in reachability.Assess, and its
// answer is Unknown with the detail "the serving graph does not state which
// revision produced it". Unknown is a member of that closed set, not a
// fallback, so returning nil did not decline to answer -- it DELETED an answer
// the owner had already given, and turned unavailable into absent.
//
// That is not a hypothetical input. Measured 2026-09-01 against the live graph
// this tooling queries: graph_build_commit was EMPTY while the same response
// reported state=current, verdict=authoritative, freshness=CURRENT. The one
// mechanism built to prevent that false green was silent in precisely the state
// that produces it, and every surface below said nothing rather than Unknown.
func reachabilityMap(ctx context.Context, buildCommit string) map[string]interface{} {
	// The empty commit is passed THROUGH to the owner rather than branched on
	// here. A guard at this level, however careful, is this file deciding a
	// question reachability.Assess already answers -- the fourth reading of one
	// state that the single-owner rule exists to prevent.
	// buildCommit is graph_build_commit, which is the awareness-graph BINARY's
	// revision rather than the corpus the generation was built from. It is
	// accepted here only so every caller keeps its shape; the value compared is
	// the publication receipt's revision, bound to the marker beside it.
	_ = buildCommit
	root := mcpCorpusRoot()
	published, _ := reachability.PublishedCorpusRevisionFromRepo(root)
	r := reachability.ResolveFromGit(ctx, root, published)
	return map[string]interface{}{
		"state":           string(r.State),
		"reachable":       r.Reachable(),
		"commits_ahead":   r.CommitsAhead,
		"detail":          r.Detail,
		"asserts_absence": r.AssertsAbsence(),
	}
}
