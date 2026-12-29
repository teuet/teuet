package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
)

// OperatorClient is the subset of Client the operator tools need: one method per tool, each
// already exactly one HTTP call on an existing read or write route (SPEC goal O8.KR2
// requirement 1).
type OperatorClient interface {
	Now(context.Context) (domain.NowView, error)
	GoalsView(context.Context) (domain.GoalsView, error)
	AttentionView(context.Context) (domain.AttentionView, error)
	CreateDossier(context.Context, domain.DossierDraft) (domain.Dossier, error)
	ApplySteer(context.Context, steer.Request) (steer.Result, error)
	AnswerAsk(context.Context, kernel.AskAnswer) (domain.Ask, error)
	DecideFinding(context.Context, kernel.DecideFindingRequest) (domain.AuditFinding, error)
}

// progressRequest selects which summary "progress" reports: the Now projection (default) or
// the Goals & Dependencies projection.
type progressRequest struct {
	View string `json:"view,omitempty"`
}

// findingsRequest lists open findings when FindingID is empty, and otherwise decides the named
// one exactly like `teuet finding act|ack|dismiss` (DecideFindingRequest's own fields).
type findingsRequest struct {
	kernel.DecideFindingRequest
}

// rootUsageUnavailable is why node_health's root-usage/stray-process/load-average readings
// report unavailable today (K7): the node heartbeat does not carry them yet. `teuet node
// doctor` already computes the same root report (nodeagent.InspectRoots) locally, on demand,
// for the node it runs on; the orphan-reaper work item is what wires that report onto the
// heartbeat so L0 can serve it fleet-wide here.
const rootUsageUnavailable = "node heartbeat does not yet report root bytes, stray processes, or load average; run `teuet node doctor` on the node for a live local report"

// NodeHealth is one node's reported health (SPEC goal O8.KR2 requirement 2): version skew
// against the fleet's target version, plus the root-usage and load facts `teuet node doctor`
// already computes locally. Strays, Bytes, and LoadAverage report unavailable with a reason
// (K7) until the orphan-reaper item adds them to the node heartbeat L0 already reads this from.
type NodeHealth struct {
	NodeID         domain.ID               `json:"node_id"`
	Version        string                  `json:"version,omitempty"`
	TargetVersion  string                  `json:"target_version,omitempty"`
	Healthy        bool                    `json:"healthy"`
	SupervisorOnly bool                    `json:"supervisor_only,omitempty"`
	Strays         domain.Reading[int]     `json:"strays"`
	Bytes          domain.Reading[int64]   `json:"bytes"`
	LoadAverage    domain.Reading[float64] `json:"load_average"`
}

// OperatorTools defines the tools backed by the operator API. L0 decides which ones are available.
func OperatorTools(client OperatorClient) []Tool {
	return []Tool{
		{
			Name:        "progress",
			Description: `Read the Now summary (default, "view":"now") or the Goals & Dependencies summary ("view":"goals").`,
			InputSchema: objectSchema(progressRequest{}),
			Call: func(ctx context.Context, arguments json.RawMessage) (any, error) {
				req, err := decodeArguments[progressRequest](arguments)
				if err != nil {
					return nil, fmt.Errorf("decode progress arguments: %w", err)
				}
				if req.View == "goals" {
					return client.GoalsView(ctx)
				}
				return client.Now(ctx)
			},
		},
		{
			Name:        "attention",
			Description: "Read the owner and L3 attention summary, including open asks, holds, and alerts.",
			InputSchema: objectSchema(struct{}{}),
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return client.AttentionView(ctx)
			},
		},
		jsonTool("dispatch", "Create a dossier with acceptance checks under a Key Result.", client.CreateDossier),
		jsonTool("steer", "Submit a dossier steer.", client.ApplySteer),
		jsonTool("answer", "Answer an open Ask.", client.AnswerAsk),
		{
			Name:        "findings",
			Description: "List open audit findings (no arguments), or decide one (FindingID and Action, exactly like `teuet finding act|ack|dismiss`).",
			InputSchema: objectSchema(kernel.DecideFindingRequest{}),
			Call: func(ctx context.Context, arguments json.RawMessage) (any, error) {
				req, err := decodeArguments[findingsRequest](arguments)
				if err != nil {
					return nil, fmt.Errorf("decode findings arguments: %w", err)
				}
				if req.FindingID == "" {
					return openFindings(ctx, client)
				}
				return client.DecideFinding(ctx, req.DecideFindingRequest)
			},
		},
		{
			Name:        "node_health",
			Description: "Report each node's stray processes, root bytes, load average vs CPUs, and running/target version.",
			InputSchema: objectSchema(struct{}{}),
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				now, err := client.Now(ctx)
				if err != nil {
					return nil, err
				}
				return nodeHealthReport(now), nil
			},
		},
	}
}

// decodeArguments decodes MCP's JSON call arguments as Req, treating absent arguments as the
// zero value exactly like jsonTool does.
func decodeArguments[Req any](arguments json.RawMessage) (Req, error) {
	var req Req
	if len(arguments) == 0 {
		return req, nil
	}
	err := json.Unmarshal(arguments, &req)
	return req, err
}

// openFindings flattens the open findings already grouped into Now's inbox (SPEC §5.1-§5.4,
// §14.1) into one list, deduplicated by ID since the same finding can be addressed to more than
// one inbox group's root cause.
func openFindings(ctx context.Context, client OperatorClient) ([]domain.AuditFinding, error) {
	now, err := client.Now(ctx)
	if err != nil {
		return nil, err
	}
	if now.Inbox.Value == nil {
		return nil, nil
	}
	seen := map[domain.ID]bool{}
	var findings []domain.AuditFinding
	for _, group := range *now.Inbox.Value {
		for _, finding := range group.Findings {
			if seen[finding.ID] {
				continue
			}
			seen[finding.ID] = true
			findings = append(findings, finding)
		}
	}
	return findings, nil
}

// nodeHealthReport builds one NodeHealth per node Now already reports (SPEC goal O8.KR2
// requirement 2). now.Nodes being unavailable (K7) reports no nodes rather than guessing.
func nodeHealthReport(now domain.NowView) []NodeHealth {
	if now.Nodes.Value == nil {
		return nil
	}
	reports := make([]NodeHealth, len(*now.Nodes.Value))
	for i, node := range *now.Nodes.Value {
		reports[i] = NodeHealth{
			NodeID:         node.ID,
			Version:        node.Version,
			TargetVersion:  now.TargetVersion,
			Healthy:        node.Online(),
			SupervisorOnly: node.SupervisorOnly,
			Strays:         domain.Reading[int]{Unavailable: rootUsageUnavailable},
			Bytes:          domain.Reading[int64]{Unavailable: rootUsageUnavailable},
			LoadAverage:    domain.Reading[float64]{Unavailable: rootUsageUnavailable},
		}
	}
	return reports
}
