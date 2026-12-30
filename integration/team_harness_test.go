package integration

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func teamServer(t *testing.T, cfg api.Config) *httptest.Server {
	t.Helper()
	apiServer, err := api.NewServer(cfg)
	check(t, err)
	server := httptest.NewServer(apiServer.Handler(api.TransportHTTP))
	t.Cleanup(server.Close)
	return server
}

// artifactServer keeps artifacts in a directory of the server. Nodes reach them only over its HTTP address.
type artifactServer struct {
	*httptest.Server
	objects cas.Store
	key     []byte
}

func newArtifactServer(t *testing.T) *artifactServer {
	t.Helper()
	s := &artifactServer{Server: httptest.NewUnstartedServer(nil), key: []byte("fixture-signing-key")}
	t.Cleanup(s.Close)
	var err error
	s.objects, err = cas.NewLocal(cas.LocalConfig{
		Root: t.TempDir(), BaseURL: "http://" + s.Listener.Addr().String(),
		SigningSecret: s.key, Clock: &clock{at: fleetStart},
	})
	check(t, err)
	return s
}

// serve starts the server once the ledger that uses its artifacts exists.
func (s *artifactServer) serve(t *testing.T, svc kernel.Service, at domain.Clock) {
	t.Helper()
	server, err := api.NewServer(api.Config{Service: svc, Clock: at, CAS: s.objects, SigningSecret: s.key})
	check(t, err)
	s.Config.Handler = server.Handler(api.TransportHTTP)
	s.Start()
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
		BaseURL: server.URL, Token: raw, HTTPClient: &http.Client{Transport: wire, Timeout: testcmd.WaitTimeout},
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
