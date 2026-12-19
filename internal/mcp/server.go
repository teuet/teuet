// Package mcp serves teuet's node surface as a stdio MCP (Model Context Protocol) server: a thin
// translator that turns MCP tool calls into the existing node HTTP API (SPEC §8.1-§8.3, §9.2,
// §11.3), so a desktop or IDE agent can act as a node with a node token without running `teuet
// node run`. It holds no business logic of its own: every tool maps to exactly one call on
// Client, which is satisfied by *api.Client against the real server (or a fake in tests).
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
)

// protocolVersion is the MCP protocol date this server speaks.
const protocolVersion = "2024-11-05"

// Client is the subset of api.Client this server needs: Me to tell a node-scoped token apart
// from every other kind (SPEC §9.2's viewer-reads allowlist denies GET /api/v1/auth/me to a node
// or run token, so a 403 there is how NewServer recognizes one without a dedicated endpoint), one
// method per node tool (PullLease/Heartbeat/RecordReceipt/OpenAsk), and one method per operator
// tool (Now/GoalsView/CreateDossier/ApplySteer/AnswerAsk/DecideFinding), each already exactly one
// HTTP call on an existing route.
type Client interface {
	Me(context.Context) (api.AuthMeResponse, error)
	PullLease(context.Context, kernel.PullLeaseRequest) (kernel.PullLeaseResult, error)
	Heartbeat(context.Context, kernel.HeartbeatRequest) (kernel.HeartbeatResult, error)
	RecordReceipt(context.Context, kernel.RunReceipt) (domain.Run, error)
	OpenAsk(context.Context, kernel.AskRequest) (domain.Ask, error)
	Now(context.Context) (domain.NowView, error)
	GoalsView(context.Context) (domain.GoalsView, error)
	CreateDossier(context.Context, domain.DossierDraft) (domain.Dossier, error)
	ApplySteer(context.Context, steer.Request) (steer.Result, error)
	AnswerAsk(context.Context, kernel.AskAnswer) (domain.Ask, error)
	DecideFinding(context.Context, kernel.DecideFindingRequest) (domain.AuditFinding, error)
}

// Server is a stdio MCP server scoped to whichever tools the authenticated credential permits
// (SPEC goal O8.KR1 requirement 2, O8.KR2 requirement 4): a node token gets the node tools; a
// human (or L3/headless) token gets the operator tools; neither ever gets the other's.
type Server struct {
	tools []Tool
}

// NewServer authenticates client (one GET /api/v1/auth/me call) and scopes the tool set to what
// that credential may use. A human, L3, or headless token can reach /api/v1/auth/me and gets the
// operator tools; a node (or run) token cannot reach that viewer-only route, and gets the node
// tools instead. Any other failure (no server, invalid token) is returned as-is.
func NewServer(ctx context.Context, client Client) (*Server, error) {
	_, err := client.Me(ctx)
	switch {
	case err == nil:
		return &Server{tools: OperatorTools(client)}, nil
	case errors.Is(err, kernel.ErrForbidden):
		return &Server{tools: NodeTools(client)}, nil
	default:
		return nil, fmt.Errorf("authenticate MCP credential: %w", err)
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w (the MCP
// stdio transport) until r is exhausted or ctx is done. It processes one request at a time, in
// the order received.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	reader := bufio.NewReaderSize(r, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if resp, ok := s.handleLine(ctx, line); ok {
				data, marshalErr := json.Marshal(resp)
				if marshalErr != nil {
					return fmt.Errorf("encode MCP response: %w", marshalErr)
				}
				if _, writeErr := w.Write(append(data, '\n')); writeErr != nil {
					return writeErr
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte) (rpcResponse, bool) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return rpcResponse{}, false
	}
	return s.handle(ctx, req)
}

// handle dispatches one JSON-RPC request. The second return is false for a notification (no id),
// which the MCP stdio transport never answers.
func (s *Server) handle(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	if len(req.ID) == 0 {
		return rpcResponse{}, false
	}
	switch req.Method {
	case "initialize":
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Result: initializeResult{
			ProtocolVersion: protocolVersion,
			Capabilities:    map[string]any{"tools": map[string]any{}},
			ServerInfo:      serverInfo{Name: "teuet", Version: "1"},
		}}, true
	case "tools/list":
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Result: toolsListResult{Tools: toolDescriptors(s.tools)}}, true
	case "tools/call":
		return s.callTool(ctx, req), true
	default:
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found: " + req.Method}}, true
	}
}

func (s *Server) callTool(ctx context.Context, req rpcRequest) rpcResponse {
	var params toolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	i := slices.IndexFunc(s.tools, func(t Tool) bool { return t.Name == params.Name })
	if i < 0 {
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Error: &rpcError{Code: -32602, Message: "unknown tool: " + params.Name}}
	}
	result, err := s.tools[i].Call(ctx, params.Arguments)
	if err != nil {
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Result: toolCallResult{IsError: true, Content: []toolContent{{Type: "text", Text: err.Error()}}}}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Result: toolCallResult{IsError: true, Content: []toolContent{{Type: "text", Text: err.Error()}}}}
	}
	return rpcResponse{JSONRPC: jsonrpcVersion, ID: req.ID, Result: toolCallResult{Content: []toolContent{{Type: "text", Text: string(data)}}}}
}

func toolDescriptors(tools []Tool) []toolDescriptor {
	out := make([]toolDescriptor, len(tools))
	for i, t := range tools {
		out[i] = toolDescriptor{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}
	}
	return out
}

const jsonrpcVersion = "2.0"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      serverInfo     `json:"serverInfo"`
}

type toolDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolsListResult struct {
	Tools []toolDescriptor `json:"tools"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}
