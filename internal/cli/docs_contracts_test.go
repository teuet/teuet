package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/mcp"
	"github.com/teuet/teuet/internal/plugin"
)

type contractExample struct {
	Authority        string          `json:"authority"`
	Route            string          `json:"route"`
	Handshake        json.RawMessage `json:"handshake"`
	InvalidHandshake json.RawMessage `json:"invalid_handshake"`
	Request          json.RawMessage `json:"request"`
	InvalidRequest   json.RawMessage `json:"invalid_request"`
	Reply            json.RawMessage `json:"reply"`
	Failure          json.RawMessage `json:"failure"`
	Probe            json.RawMessage `json:"probe"`
	Artifact         json.RawMessage `json:"artifact"`
}

func readContractExamples(t *testing.T) map[string]contractExample {
	t.Helper()
	docs := readRepoFile(t, "docs/EXTENSIONS.md")
	block := regexp.MustCompile("(?m)^### ([^\n]+)\n[^#]*?^```json\n([\\s\\S]*?)^```$")
	examples := make(map[string]contractExample)
	for _, match := range block.FindAllStringSubmatch(docs, -1) {
		if _, exists := examples[match[1]]; exists {
			t.Fatalf("duplicate example for %s", match[1])
		}
		examples[match[1]] = contractJSON[contractExample](t, []byte(match[2]))
	}
	return examples
}

// DecodeJSON matches struct tags case-sensitively and rejects unknown members.
func contractJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var value T
	if err := domain.DecodeJSON(data, &value, domain.RejectUnknownFields); err != nil {
		t.Fatalf("decode %T from %s: %v", value, data, err)
	}
	return value
}

func TestContractExamplesPresentPerContract(t *testing.T) {
	examples := readContractExamples(t)
	_, section, found := strings.Cut(readRepoFile(t, "docs/SPEC.md"), "### 12.3 Extension contracts\n")
	if !found {
		t.Fatal("missing SPEC extension contracts section")
	}
	section, _, _ = strings.Cut(section, "\n###")
	table := regexp.MustCompile(`(?m)^\| ([^|]+?) \| (.+) \|$`)
	rows := table.FindAllStringSubmatch(section, -1)
	if len(rows) < 2 || rows[0][1] != "Contract" {
		t.Fatal("missing SPEC contract table")
	}
	for _, row := range rows[1:] {
		name := row[1]
		example, ok := examples[name]
		if !ok || strings.TrimSpace(example.Authority) == "" || len(example.Failure) == 0 ||
			bytes.Equal(example.Failure, []byte("null")) ||
			len(example.Handshake)+len(example.Request)+len(example.Reply) == 0 {
			t.Errorf("%s needs an exchange with authority and failure", name)
		}
	}
	if len(examples) != len(rows)-1 {
		t.Errorf("found %d examples for %d SPEC contracts", len(examples), len(rows)-1)
	}
}

func TestContractExamplesMatchCode(t *testing.T) {
	examples := readContractExamples(t)
	for _, name := range []string{
		"Runtime adapter", "Notifier", "Message verifier and verifier scripts", "Policy pack",
		"HTTP API", "Events watch", "Operator and node MCP", "Action tokens", "Artifact CAS",
	} {
		t.Run(name, func(t *testing.T) {
			e, ok := examples[name]
			if !ok {
				t.Fatal("missing checked example")
			}
			switch name {
			case "Runtime adapter":
				checkDocsHandshake(t, e.Handshake, plugin.KindRuntime)
				bad := contractJSON[plugin.Handshake](t, e.InvalidHandshake)
				if err := plugin.ValidateHandshake(bad, plugin.KindRuntime); !errors.Is(err, plugin.ErrUnsupportedVersion) ||
					contractJSON[string](t, e.Failure) != plugin.ErrUnsupportedVersion.Error() {
					t.Fatalf("unsupported runtime version returned %v", err)
				}
			case "Notifier":
				checkDocsHandshake(t, e.Handshake, plugin.KindNotifier)
				req := contractJSON[plugin.NotifyRequest](t, e.Request)
				want := contractJSON[plugin.NotifyResult](t, e.Failure)
				var request bytes.Buffer
				if err := json.Compact(&request, e.Request); err != nil {
					t.Fatal(err)
				}
				notifier := plugin.NewCommandNotifier(testExecutable(t), "test-wire-command", request.String(), string(e.Handshake), string(e.Failure))
				got, err := notifier.Notify(t.Context(), req)
				if err != nil || got != want || got.Accepted || got.Reason == "" || req.Recipient != "alice" {
					t.Fatalf("notifier decline = %+v, %v", got, err)
				}
			case "Message verifier and verifier scripts":
				t.Run("message", func(t *testing.T) { checkDocsMessageVerifier(t, e) })
				t.Run("probe", func(t *testing.T) { checkDocsProbe(t, e) })
			case "Policy pack":
				archive := contractJSON[genome.PolicyPackArchive](t, e.Reply)
				if _, err := genome.DecodePolicyPackArchive(e.Reply); err != nil {
					t.Fatal(err)
				}
				archive.SHA256 = domain.SHA256Hex([]byte("different content"))
				bad, err := json.Marshal(archive)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := genome.DecodePolicyPackArchive(bad); err == nil || err.Error() != contractJSON[string](t, e.Failure) {
					t.Fatalf("bad archive returned %v", err)
				}
			case "HTTP API":
				view := contractJSON[domain.AttentionView](t, e.Reply)
				if view.ContractVersion != domain.ReadContractVersion {
					t.Fatalf("view contract version = %d, want %d", view.ContractVersion, domain.ReadContractVersion)
				}
				checkDocsHTTPFailure(t, e, "")
			case "Events watch":
				rows := contractJSON[[]domain.OutboxRow](t, e.Reply)
				if len(rows) != 1 || rows[0].Cursor <= 0 || rows[0].Event.EventID == "" ||
					rows[0].Event.Kind != domain.EventDossierCreated {
					t.Fatalf("invalid event page: %+v", rows)
				}
				checkDocsHTTPFailure(t, e, "")
			case "Operator and node MCP":
				var output bytes.Buffer
				input := strings.Join([]string{string(e.Request), string(e.InvalidRequest)}, "\n")
				if err := new(mcp.Server).Serve(t.Context(), strings.NewReader(input), &output); err != nil {
					t.Fatal(err)
				}
				got := strings.Split(strings.TrimSpace(output.String()), "\n")
				want := []json.RawMessage{e.Reply, e.Failure}
				if len(got) != len(want) {
					t.Fatalf("MCP replies: %s", output.String())
				}
				for i, reply := range got {
					if !reflect.DeepEqual(contractJSON[any](t, []byte(reply)), contractJSON[any](t, want[i])) {
						t.Errorf("MCP reply = %s, want %s", reply, want[i])
					}
				}
			case "Action tokens":
				checkDocsAskAnswer(t)
				result := contractJSON[kernel.ActionResult](t, e.Reply)
				if result.Found || !bytes.Contains(e.Reply, []byte(`"found"`)) {
					t.Fatal("example action lookup should be empty")
				}
				checkDocsHTTPFailure(t, e, domain.PrincipalRun)
			case "Artifact CAS":
				req := contractJSON[api.PresignCASRequest](t, e.Request)
				artifact := contractJSON[domain.Artifact](t, e.Artifact)
				frame, digest := cas.Envelope(artifact.Type, artifact.SchemaVer, []byte("hello"))
				if artifact.Type != domain.ArtifactLog || artifact.SchemaVer != 1 ||
					req.SHA256 != digest || req.Size != int64(len(frame)) {
					t.Fatalf("presign request %+v does not describe the example frame", req)
				}
				checkDocsHTTPFailure(t, e, domain.PrincipalHuman)
			}
		})
	}
}

func runTestWireCommand(args []string) int {
	if len(args) < 2 {
		return 1
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil || string(input) != args[0]+"\n" {
		fmt.Fprintln(os.Stderr, "stdin does not match the documented request")
		return 1
	}
	for _, reply := range args[1:] {
		fmt.Println(reply)
	}
	return 0
}

func checkDocsHandshake(t *testing.T, data []byte, kind plugin.Kind) {
	t.Helper()
	h := contractJSON[plugin.Handshake](t, data)
	if err := plugin.ValidateHandshake(h, kind); err != nil {
		t.Fatal(err)
	}
	if h.ContractVersion != plugin.ContractVersion {
		t.Fatalf("handshake version = %q, want %q", h.ContractVersion, plugin.ContractVersion)
	}
}

func checkDocsMessageVerifier(t *testing.T, e contractExample) {
	t.Helper()
	member := domain.ID("alice")
	id := "msg-1"
	at := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	// Compact the documented request before comparing it with the command's actual stdin.
	var request bytes.Buffer
	if err := json.Compact(&request, e.Request); err != nil {
		t.Fatal(err)
	}
	verify := commandMessageVerifier(testExecutable(t), []string{"test-wire-command", request.String(), string(e.Failure)})
	if verified, err := verify(t.Context(), member, id, "", at); err == nil || !strings.HasSuffix(err.Error(), ": mismatch") || verified {
		t.Fatalf("message verifier decline = %t, %v", verified, err)
	}
}

func checkDocsProbe(t *testing.T, e contractExample) {
	t.Helper()
	probe := contractJSON[struct {
		Command string                    `json:"command"`
		Result  domain.VerificationResult `json:"result"`
	}](t, e.Probe)
	result, err := plugin.NewCommandVerifier(t.TempDir()).Verify(t.Context(), plugin.VerifyRequest{
		Worktree: t.TempDir(),
		Check:    domain.Check{Kind: domain.CheckProbe, Spec: probe.Command},
	})
	if err != nil || result.Result != probe.Result || result.Result != domain.VerificationFail {
		t.Fatalf("verifier script result = %q, %v", result.Result, err)
	}
}

type docsContractService struct {
	kernel.Service
	kind domain.PrincipalKind
}

func (s docsContractService) AnswerAsk(_ context.Context, actor domain.Principal, req kernel.AskAnswer) (domain.Ask, error) {
	if actor.Kind != domain.PrincipalHuman || req.AskID != "ask-1" || req.Option != "refuse" || req.Reason == "" || req.ActionToken == "" {
		return domain.Ask{}, kernel.ErrInvalid
	}
	return domain.Ask{ID: req.AskID}, nil
}

func checkDocsAskAnswer(t *testing.T) {
	t.Helper()
	docs := readRepoFile(t, "docs/EXTENSIONS.md")
	body := regexp.MustCompile("(?m)^answer='(.*)'$").FindStringSubmatch(docs)
	path := regexp.MustCompile(`-d "\$answer" "\$api(/[^"]+)"`).FindStringSubmatch(docs)
	if body == nil || path == nil {
		t.Fatal("missing Ask answer request")
	}
	e := contractExample{
		Route:   "POST /api/v1" + strings.ReplaceAll(path[1], "$ask", "ask-1"),
		Request: json.RawMessage(body[1]),
	}
	res := runDocsHTTP(t, e, domain.PrincipalHuman)
	if res.Code != 200 {
		t.Fatalf("Ask answer returned %d: %s", res.Code, res.Body.String())
	}
	var answer kernel.AskAnswer
	if err := domain.DecodeJSON(e.Request, &answer, domain.IgnoreFieldCase); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(docs, `call "$api/actions/`+answer.ActionToken+`"`) {
		t.Fatal("lookup must use the answer's action token")
	}
}

func (s docsContractService) AuthenticateToken(context.Context, domain.Hash) (domain.AuthenticatedPrincipal, error) {
	id, dossier, epoch := domain.ID("alice"), domain.ID("d1"), int64(1)
	auth := domain.AuthenticatedPrincipal{Principal: domain.Principal{ID: id, Kind: s.kind}}
	if s.kind == domain.PrincipalRun {
		auth.Scope.RunID, auth.Scope.DossierID, auth.Scope.LeaseEpoch = &id, &dossier, &epoch
	}
	return auth, nil
}

func checkDocsHTTPFailure(t *testing.T, e contractExample, kind domain.PrincipalKind) {
	t.Helper()
	want := contractJSON[struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}](t, e.Failure)
	res := runDocsHTTP(t, e, kind)
	got := contractJSON[struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}](t, res.Body.Bytes())
	if res.Code != want.Status || got.Code != want.Code || got.Error == "" {
		t.Fatalf("%s returned %d %s, want %d %s", e.Route, res.Code, got.Code, want.Status, want.Code)
	}
}

func runDocsHTTP(t *testing.T, e contractExample, kind domain.PrincipalKind) *httptest.ResponseRecorder {
	t.Helper()
	method, path, ok := strings.Cut(e.Route, " ")
	if !ok || !strings.HasPrefix(path, "/api/v1/") {
		t.Fatalf("expected a versioned HTTP route, got %q", e.Route)
	}
	server, err := api.NewServer(api.Config{Service: docsContractService{kind: kind}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(e.Request))
	if len(e.Request) != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if kind != "" {
		req.Header.Set("Authorization", "Bearer example")
	}
	res := httptest.NewRecorder()
	server.Handler(api.TransportHTTP).ServeHTTP(res, req)
	return res
}
