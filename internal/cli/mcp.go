package cli

import (
	"context"
	"io"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/mcp"
)

// runMCP serves the stdio MCP protocol over stdin/stdout (goal O8.KR1): a desktop or IDE agent
// speaks MCP to act as a node, with this member's node token, without running `teuet node run`.
// resolve picks the same node token a joined profile or --token-file already resolves for any
// other node command; dialing goes straight to api.NewClient because mcp.Server needs methods
// (PullLease, Heartbeat, RecordReceipt, OpenAsk) outside the operator-only commandClient interface.
func runMCP(ctx context.Context, home string, resolve func(string, domain.PrincipalKind) (clientTarget, error), stdin io.Reader, stdout io.Writer) error {
	target, err := resolve(home, domain.PrincipalNode)
	if err != nil {
		return err
	}
	client, err := api.NewClient(target.ClientConfig)
	if err != nil {
		return err
	}
	server, err := mcp.NewServer(ctx, client)
	if err != nil {
		return err
	}
	return server.Serve(ctx, stdin, stdout)
}
