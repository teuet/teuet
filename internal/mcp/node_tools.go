package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// Tool is one MCP tool: a name, description, JSON input schema, and the call it forwards to.
// Call decodes MCP's JSON arguments and returns whatever JSON-encodable value to report back.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Call        func(ctx context.Context, arguments json.RawMessage) (any, error)
}

// ack is the result shape for a node tool whose API call reports success only (no response body).
type ack struct {
	OK bool `json:"ok"`
}

// NodeTools is the fixed tool set a node-scoped token gets (SPEC goal O8.KR1 requirement 1): each
// one calls exactly one existing node or Ask API endpoint on client, with no business logic of
// its own.
func NodeTools(client Client) []Tool {
	return []Tool{
		jsonTool("next_item",
			"Lease one work item for this agent's runtime. Returns the brief and a workspace path or clone instructions.",
			func(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
				return client.PullLease(ctx, req)
			}),
		jsonTool("heartbeat",
			"Renew the lease on the work item this agent is currently running.",
			func(ctx context.Context, req kernel.HeartbeatRequest) (ack, error) {
				_, err := client.Heartbeat(ctx, req)
				return ack{OK: true}, err
			}),
		jsonTool("submit",
			"Deliver a commit or branch for the leased work item. The verifier still runs every probe on L0's side.",
			func(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
				return client.RecordReceipt(ctx, req)
			}),
		jsonTool("ask",
			"Open an Ask addressed to a human or L3 about the work this agent is leasing.",
			func(ctx context.Context, req kernel.AskRequest) (domain.Ask, error) {
				return client.OpenAsk(ctx, req)
			}),
	}
}

// jsonTool wraps one typed API call as a Tool: arguments decode as Req (teuet's existing request
// struct for that endpoint), and the result encodes back as Res.
func jsonTool[Req, Res any](name, description string, call func(context.Context, Req) (Res, error)) Tool {
	var zero Req
	return Tool{
		Name:        name,
		Description: description,
		InputSchema: objectSchema(zero),
		Call: func(ctx context.Context, arguments json.RawMessage) (any, error) {
			var req Req
			if len(arguments) > 0 {
				if err := json.Unmarshal(arguments, &req); err != nil {
					return nil, fmt.Errorf("decode %s arguments: %w", name, err)
				}
			}
			return call(ctx, req)
		},
	}
}

// objectSchema reports v's exported fields as a permissive JSON Schema object (every field
// optional, no type constraints): enough for an MCP client to see the request shape without the
// translator making any judgment about which fields a particular call actually requires.
func objectSchema(v any) map[string]any {
	properties := map[string]any{}
	t := reflect.TypeOf(v)
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		properties[name] = map[string]any{}
	}
	return map[string]any{"type": "object", "properties": properties}
}
