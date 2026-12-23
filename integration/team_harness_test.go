package integration

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

func teamServer(t *testing.T, cfg api.Config) *httptest.Server {
	t.Helper()
	cfg.Mode = "team"
	apiServer, err := api.NewServer(cfg)
	check(t, err)
	server := httptest.NewServer(apiServer.Handler(api.TransportHTTP))
	t.Cleanup(server.Close)
	return server
}

func issueTeamToken(t *testing.T, svc kernel.Service, principal domain.Principal, member domain.ID, raw string, scope domain.TokenScope) domain.PrincipalToken {
	t.Helper()
	token, err := svc.IssueToken(t.Context(), owner, kernel.IssueTokenRequest{
		Principal: principal, Owner: member, TokenHash: api.TokenHash(raw), Scope: scope,
	})
	check(t, err)
	return token
}

func teamClient(t *testing.T, server *httptest.Server, raw string, observe ...func(int)) *api.Client {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	var wire http.RoundTripper = transport
	if len(observe) != 0 {
		wire = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			res, err := transport.RoundTrip(req)
			if err == nil {
				observe[0](res.StatusCode)
			}
			return res, err
		})
	}
	client, err := api.NewClient(api.ClientConfig{
		BaseURL: server.URL, Token: raw, HTTPClient: &http.Client{Transport: wire, Timeout: testutil.WaitTimeout},
	})
	check(t, err)
	return client
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTrip(req)
}

func awaitM3(t *testing.T, description string, ready func() bool) {
	t.Helper()
	(&cliFixture{t: t}).poll(description, ready)
}
