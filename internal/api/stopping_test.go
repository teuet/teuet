package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type stoppingKernel struct {
	*testKernel
	stop context.CancelFunc
}

func (k stoppingKernel) CheckSideEffect(ctx context.Context, _ domain.Principal, _ kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	k.stop()
	<-ctx.Done()
	return kernel.CheckSideEffectResult{}, ctx.Err()
}

func TestStoppingServerRejectsNoCall(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	server := httptest.NewUnstartedServer(newTestServer(t, Config{Service: stoppingKernel{newTestKernel(), stop}}).Handler(TransportHTTP))
	server.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	server.Start()
	defer server.Close()
	_, err := newTestClient(t, server.URL, "node-secret").CheckSideEffect(t.Context(), kernel.CheckSideEffectRequest{RunID: runID})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want a lost connection, which the node retries", err)
	}
}
