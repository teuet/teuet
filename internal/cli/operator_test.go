package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

var testTime = time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
var testActor = domain.Principal{ID: "test-owner", Kind: domain.PrincipalHuman}

func ptr[T any](value T) *T { return &value }

type fixedClock struct{}

func (fixedClock) Now() time.Time { return testTime }

type testIDs struct{ remaining []domain.ID }

func (g *testIDs) NewID() domain.ID {
	id := g.remaining[0]
	g.remaining = g.remaining[1:]
	return id
}

type routes struct {
	kernel.Service
	invoked     []any
	steerResult steer.Result
	released    map[domain.ID]string
	registerErr error
	dossiers    map[domain.ID]domain.Dossier
	repos       []domain.Repository
	auditRows   []domain.AuditRow
}

func (r *routes) record(args ...any) { r.invoked = args }

func (r *routes) CreateObjective(_ context.Context, p domain.Principal, title string, rank int, fields ...domain.GoalFields) (domain.Objective, error) {
	r.record("objective add", p, title, rank)
	return domain.Objective{ID: "objective-1", Title: title, Priority: rank}, nil
}

func (r *routes) SetObjectivePriority(_ context.Context, p domain.Principal, id domain.ID, rank int, _ ...domain.MessageRelay) error {
	r.record("objective priority", p, id, rank)
	return nil
}

func (r *routes) SetDependencies(_ context.Context, p domain.Principal, id domain.ID, base domain.Revision, order domain.Order) (domain.OrderResult, error) {
	r.record("order", p, id, base, order)
	return domain.OrderResult{Dossier: domain.Dossier{ID: id}, Released: r.released}, nil
}

func (r *routes) SetFirst(_ context.Context, p domain.Principal, id domain.ID, set domain.Setting) (domain.Dossier, error) {
	r.record("first", p, id, set)
	return domain.Dossier{ID: id}, nil
}

func (r *routes) SetRunLimit(_ context.Context, p domain.Principal, scope domain.ID, most *int, set domain.Setting) error {
	r.record("limit", p, scope, most, set)
	return nil
}

func (r *routes) SwitchL2(_ context.Context, p domain.Principal, scope domain.ID, on bool, set domain.Setting) error {
	r.record("l2", p, scope, on, set)
	return nil
}

func (r *routes) CreateKeyResult(_ context.Context, p domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error) {
	r.record("kr add", p, id, title)
	return domain.KeyResult{ID: "kr-1", ObjectiveID: id, Title: title}, nil
}

func (r *routes) CreateDossier(_ context.Context, p domain.Principal, draft domain.DossierDraft) (domain.Dossier, error) {
	r.record("dossier add", p, draft)
	return domain.Dossier{ID: "d-new", Rev: 1, State: domain.DossierOpen, Intent: domain.Intent{IntentDraft: draft.Intent, Rev: 1}}, nil
}

func (r *routes) RetitleDossier(_ context.Context, p domain.Principal, id domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error) {
	r.record("dossier retitle", p, id, title)
	return domain.Dossier{ID: id, Rev: 2, Intent: domain.Intent{IntentDraft: domain.IntentDraft{Title: title}}}, nil
}

func (r *routes) Dossier(_ context.Context, id domain.ID) (domain.Dossier, error) {
	r.record("dossier show", id)
	if d, ok := r.dossiers[id]; ok {
		return d, nil
	}
	return domain.Dossier{ID: id}, nil
}

func (r *routes) DossierView(_ context.Context, id domain.ID) (domain.DossierView, error) {
	r.record("dossier show", id)
	d := domain.Dossier{ID: id}
	if existing, ok := r.dossiers[id]; ok {
		d = existing
	}
	return domain.DossierView{
		ContractVersion: domain.ReadContractVersion,
		AsOf:            testTime,
		Dossier:         d,
		Attempts:        d.Attempts,
	}, nil
}

func (r *routes) SetRollingCap(_ context.Context, p domain.Principal, req kernel.SetRollingCapRequest) (domain.BudgetPolicy, error) {
	r.record("budget set", p, req)
	return domain.BudgetPolicy{
		Scope:             req.Scope,
		DailyCapUSD:       req.DailyCapUSD,
		DefaultRunCap:     req.DefaultRunCap,
		DefaultDossierCap: req.DefaultDossierCap,
		UpdatedBy:         p,
		UpdatedAt:         testTime,
	}, nil
}

func (r *routes) RegisterNode(_ context.Context, p domain.Principal, req kernel.RegisterNodeRequest) (domain.Node, error) {
	r.record("node register", p, req)
	id := req.ID
	if id == "" {
		id = "node-1"
	}
	return domain.Node{
		ID:           id,
		Rev:          1,
		Owner:        req.Owner,
		TokenHash:    req.TokenHash,
		AcceptFrom:   req.AcceptFrom,
		Repos:        req.Repos,
		Runtimes:     req.Runtimes,
		Capabilities: req.Capabilities,
		QuotaSharing: req.QuotaSharing,
		RegisteredAt: testTime,
	}, nil
}

func (r *routes) RegisterRepository(_ context.Context, p domain.Principal, root string) (domain.Repository, error) {
	r.record("repo add", p, root)
	return domain.Repository{ID: "repo-1", Rev: 7, Root: root}, r.registerErr
}

func (r *routes) RegisterRepositoryWithOptions(_ context.Context, p domain.Principal, req work.RegisterRequest) (domain.Repository, error) {
	r.record("repo add opts", p, req)
	return domain.Repository{ID: "repo-1", Rev: 7, Root: req.Root, RetroSince: req.Since}, r.registerErr
}

func (r *routes) Repositories(context.Context) ([]domain.Repository, error) {
	if r.repos != nil {
		return r.repos, nil
	}
	return []domain.Repository{{ID: "repo-1", Rev: 7, Root: "/fixture/canonical"}}, nil
}

func (r *routes) BindRef(_ context.Context, p domain.Principal, req work.BindRequest) (domain.Repository, error) {
	r.record("repo bind", p, req)
	return domain.Repository{ID: req.RepoID, Rev: req.RepoRev + 1}, nil
}

func (r *routes) ApplySteer(_ context.Context, p domain.Principal, req steer.Request) (steer.Result, error) {
	r.record("steer", p, req)
	return r.steerResult, nil
}

func (r *routes) RecordVerdict(_ context.Context, p domain.Principal, req kernel.VerdictRequest) (domain.Verdict, error) {
	r.record("verdict", p, req)
	return domain.Verdict{
		ID: "v-1", DossierID: req.DossierID, IntentRev: req.IntentRev,
		ArtifactSHA256: req.ArtifactSHA256, Decision: req.Decision, Reason: req.Reason,
	}, nil
}

func (r *routes) OpenAsk(_ context.Context, p domain.Principal, req kernel.AskRequest) (domain.Ask, error) {
	r.record("ask open", p, req)
	return domain.Ask{ID: "ask-1", Kind: req.Kind, Tier: req.Tier, Question: req.Question, Deadline: testTime.Add(time.Hour)}, nil
}

func (r *routes) AnswerAlert(_ context.Context, p domain.Principal, req kernel.AlertAnswerRequest) (domain.Alert, error) {
	r.record("answer alert", p, req)
	return domain.Alert{ID: req.AlertID, Answer: &domain.AlertAnswer{Option: req.Option, Reason: req.Reason, By: p}}, nil
}

func (r *routes) AnswerAsk(_ context.Context, p domain.Principal, req kernel.AskAnswer) (domain.Ask, error) {
	r.record("ask answer", p, req)
	return domain.Ask{ID: req.AskID, State: domain.AskAnswered}, nil
}

func (r *routes) WithdrawAsk(_ context.Context, p domain.Principal, id domain.ID) (domain.Ask, error) {
	r.record("ask withdraw", p, id)
	return domain.Ask{ID: id, State: domain.AskWithdrawn}, nil
}

func (r *routes) ReportDefect(_ context.Context, p domain.Principal, req kernel.DefectReport) error {
	r.record("defect report", p, req)
	return nil
}

func (r *routes) ReopenDossier(_ context.Context, p domain.Principal, req kernel.ReopenRequest) (domain.Dossier, error) {
	r.record("reopen", p, req)
	return domain.Dossier{ID: req.DossierID, Rev: 2, Intent: domain.Intent{Rev: 2}}, nil
}

func (r *routes) CloseAsRight(_ context.Context, p domain.Principal, req kernel.CloseAsRightRequest) (domain.Dossier, error) {
	r.record("close as right", p, req)
	return domain.Dossier{ID: req.DossierID, Rev: 3, State: domain.DossierConfirmed}, nil
}

func (r *routes) DossierStatus(_ context.Context, _, id domain.ID) (*domain.StatusLine, error) {
	r.record("dossier status", id)
	return nil, nil
}

func (r *routes) Now(context.Context, domain.ID) (domain.NowView, error) {
	r.record("now")
	return domain.NowView{ContractVersion: 1, AsOf: testTime, Status: []domain.StatusLine{}}, nil
}

func (r *routes) Audit(_ context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	var out []domain.AuditRow
	for _, row := range r.auditRows {
		if len(filter.Kinds) > 0 {
			matched := false
			for _, k := range filter.Kinds {
				if row.Kind == k {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (r *routes) Outbox(_ context.Context, after int64, limit int) ([]domain.OutboxRow, error) {
	r.record("events", after, limit)
	return []domain.OutboxRow{{Cursor: after + 1, Event: domain.AuditRow{EventID: "event-1", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: "d-1", Actor: testActor, At: testTime.Add(-5 * time.Minute)}}}, nil
}

type gitRoutes struct {
	observer.Observer
	discovered  string
	discoverOut string
	discoverErr error
	resolved    [2]string
}

func (g *gitRoutes) Discover(_ context.Context, path string) (string, error) {
	g.discovered = path
	if g.discoverErr != nil {
		return "", g.discoverErr
	}
	if g.discoverOut != "" {
		return g.discoverOut, nil
	}
	return "/fixture/canonical", nil
}

func (g *gitRoutes) ResolveRef(_ context.Context, root, ref string) (string, error) {
	g.resolved = [2]string{root, ref}
	if ref == "refs/heads/unborn" {
		return "", nil
	}
	return "git-oid", nil
}

type fakeReporter func(context.Context, domain.TimeRange) (metrics.Report, error)

func (f fakeReporter) Report(ctx context.Context, window domain.TimeRange) (metrics.Report, error) {
	return f(ctx, window)
}

func (f fakeReporter) Efficiency(context.Context, domain.TimeRange) (domain.EfficiencyView, error) {
	return domain.EfficiencyView{ContractVersion: domain.ReadContractVersion, MetricDefVer: metrics.DefinitionVersion}, nil
}

func TestOperatorRouting(t *testing.T) {
	tests := []struct {
		args string
		more []string
		want []any
	}{
		{args: "objective add --title Ship --priority 2", want: []any{"objective add", testActor, "Ship", 2}},
		{args: "objective priority --objective o-1 --priority 0", want: []any{"objective priority", testActor, domain.ID("o-1"), 0}},
		{args: "order d-1 --after d-2 --after d-3 --at merge --reason files --pin", want: []any{"order", testActor, domain.ID("d-1"), domain.Revision(0),
			domain.Order{After: []domain.ID{"d-2", "d-3"}, AtMerge: true, Setting: domain.Setting{Reason: "files", Pin: true}}}},
		{args: "order d-1 --after none", want: []any{"order", testActor, domain.ID("d-1"), domain.Revision(0), domain.Order{}}},
		{args: "first d-1 --reason demo", want: []any{"first", testActor, domain.ID("d-1"), domain.Setting{Reason: "demo"}}},
		{args: "limit node/alice 2", want: []any{"limit", testActor, domain.ID("node/alice"), new(2), domain.Setting{}}},
		{args: "limit node/bob none", want: []any{"limit", testActor, domain.ID("node/bob"), (*int)(nil), domain.Setting{}}},
		{args: "limit claude 0", want: []any{"limit", testActor, domain.ID("claude"), new(0), domain.Setting{}}},
		{args: "l2 off d-1 --reason alice", want: []any{"l2", testActor, domain.ID("d-1"), false, domain.Setting{Reason: "alice"}}},
		{args: "l2 on kr-1", want: []any{"l2", testActor, domain.ID("kr-1"), true, domain.Setting{}}},
		{args: "limit kr-1 none", want: []any{"limit", testActor, domain.ID("kr-1"), (*int)(nil), domain.Setting{}}},
		{args: "kr add --objective o-1 --title Ship", want: []any{"kr add", testActor, domain.ID("o-1"), "Ship"}},
		{args: "dossier show --dossier d-1", want: []any{"dossier show", domain.ID("d-1")}},
		{args: "dossier show d-1", want: []any{"dossier show", domain.ID("d-1")}},
		{args: `dossier retitle --dossier d-1 --title Portal`, want: []any{"dossier retitle", testActor, domain.ID("d-1"), "Portal"}},
		{args: "repo add --path ../checkout", want: []any{"repo add", testActor, "/fixture/canonical"}},
		{args: "repo bind --repo repo-1 --ref refs/heads/main --dossier d-1 --base-rev 4", want: []any{"repo bind", testActor,
			work.BindRequest{RepoID: "repo-1", RepoRev: 7, Ref: "refs/heads/main", BaseOID: "git-oid", DossierID: "d-1", BaseRev: 4}}},
		{args: "repo bind --repo repo-1 --repo-rev 6 --ref refs/heads/unborn --dossier d-1 --base-rev 4", want: []any{"repo bind", testActor,
			work.BindRequest{RepoID: "repo-1", RepoRev: 6, Ref: "refs/heads/unborn", DossierID: "d-1", BaseRev: 4}}},
		{args: "steer --dossier d-1 --scope goal_acceptance --base-rev 3 --goal revised --design-first", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, BaseRev: ptr(domain.Revision(3)), Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "revised", DesignFirst: true}}}}},
		{args: "steer --dossier d-1 --scope info --note Update", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("Update")}}}},
		{args: "steer d-1 --scope info --note Update", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("Update")}}}},
		{args: "steer --scope info d-1 --note Update", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("Update")}}}},
		{args: "steer --dossier d-1 --scope goal_acceptance --base-rev 3 --goal revised --ask a-1", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, BaseRev: ptr(domain.Revision(3)), AskID: ptr(domain.ID("a-1")), Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "revised"}}}}},
		{args: "steer --dossier d-1 --scope goal_acceptance --base-rev 3 --goal revised --title Portal", more: []string{
			"--repo-target", `{"repo_id":"repo-1","paths_hint":["src"]}`,
		}, want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, BaseRev: ptr(domain.Revision(3)),
				Payload: domain.SteerPayload{
					Intent:      &domain.IntentDraft{Goal: "revised", Title: "Portal"},
					RepoTargets: &[]domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"src"}}},
				}}}},
		{args: "steer --dossier d-1 --scope park --base-rev 4 --reason Paused --reactivate-at 2026-01-02T11:04:05+08:00", want: []any{"steer", testActor,
			steer.Request{DossierID: "d-1", Kind: domain.SteerStateMutating, Scope: domain.SteerPark, BaseRev: ptr(domain.Revision(4)), Payload: domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Paused", ReactivateWhen: ptr(testTime)}}}}},
		{args: "verdict --dossier d-1 --intent-rev 2 --artifact hash --decision reject --reason Failure --severity P1 --production-scenario Regression --idempotency-key v-1 --ask a-1", want: []any{"verdict", testActor,
			kernel.VerdictRequest{DossierID: "d-1", IntentRev: 2, ArtifactSHA256: "hash", Decision: domain.DecisionReject, Reason: "Failure", Severity: ptr(domain.SeverityP1), ProductionScenario: "Regression", Provenance: domain.VerdictHuman, IdempotencyKey: "v-1", AskID: ptr(domain.ID("a-1"))}}},
		{args: "ask open --kind authorization --question Proceed? --dossier d-1 --dossier d-2 --option yes --option no --deadline 2026-01-02T03:04:05Z --root-cause fixture --timeout park --tier P0", want: []any{"ask open", testActor,
			kernel.AskRequest{Kind: "authorization", Addressee: testActor.ID, DossierIDs: []domain.ID{"d-1", "d-2"}, RootCauseKey: "fixture", Question: "Proceed?", Options: []string{"yes", "no"}, Deadline: ptr(testTime), TimeoutDefault: "park", Tier: "P0"}}},
		{args: "ask answer --alert alert-1 --option changed --reason Shortened", want: []any{"answer alert", testActor, kernel.AlertAnswerRequest{AlertID: "alert-1", Option: "changed", Reason: "Shortened"}}},
		{args: "ask answer --alert alert-1 --option changed --reason Shortened --item d-1", want: []any{"answer alert", testActor, kernel.AlertAnswerRequest{AlertID: "alert-1", Option: "changed", Reason: "Shortened", ChangeItem: "d-1"}}},
		{args: "ask answer --ask a-1 --option yes --verdict v-1", want: []any{"ask answer", testActor, kernel.AskAnswer{AskID: "a-1", Option: "yes", VerdictID: ptr(domain.ID("v-1"))}}},
		{args: "ask answer --ask a-1 --verdict v-1", want: []any{"ask answer", testActor, kernel.AskAnswer{AskID: "a-1", VerdictID: ptr(domain.ID("v-1"))}}},
		{args: "ask answer --ask a-1 --to-owner --reason reviewed", want: []any{"ask answer", testActor, kernel.AskAnswer{AskID: "a-1", ToOwner: true, Reason: "reviewed"}}},
		{args: "ask withdraw --ask a-1", want: []any{"ask withdraw", testActor, domain.ID("a-1")}},
		{args: "defect report --dossier d-1 --evidence hash", want: []any{"defect report", testActor, kernel.DefectReport{DossierID: "d-1", EvidenceSHA256: ptr(domain.Hash("hash"))}}},
		{args: "reopen d-1 --reason broken --evidence file.go:10", want: []any{"reopen", testActor, kernel.ReopenRequest{DossierID: "d-1", Reason: "broken", Evidence: []string{"file.go:10"}}}},
		{args: "reopen d-1 --close --reason verified --evidence run:r-1", want: []any{"close as right", testActor, kernel.CloseAsRightRequest{DossierID: "d-1", Reason: "verified", Evidence: []string{"run:r-1"}}}},
		{args: "status", want: []any{"now"}},
		{args: "status --since 2h", want: []any{"now"}},
		{args: "show d-1", want: []any{"dossier status", domain.ID("d-1")}},
		{args: "events --after 120 --limit 5", want: []any{"events", int64(120), 5}},
	}
	for _, test := range tests {
		t.Run(test.args, func(t *testing.T) {
			l0, git, wake := new(routes), new(gitRoutes), 0
			s := &operator{l0: l0, git: git, actor: testActor, clock: fixedClock{}, scanSoon: func() { wake++ }}
			parsed, err := parseOperator(append(strings.Fields(test.args), test.more...))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parsed.run(t.Context(), s, "/fixture/current"); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(test.want, l0.invoked) {
				t.Fatalf("routed args = %#v, want %#v", l0.invoked, test.want)
			}
			switch test.want[0] {
			case "repo add":
				if wake != 1 || git.discovered != filepath.Join("/fixture", "checkout") {
					t.Fatalf("registration triggers=%d, discovered=%q", wake, git.discovered)
				}
			case "repo bind":
				want := [2]string{"/fixture/canonical", test.want[2].(work.BindRequest).Ref}
				if git.resolved != want {
					t.Fatalf("resolve ref = %q, want %q", git.resolved, want)
				}
			}
		})
	}
}

func TestVerdictDefaultsAndShortcuts(t *testing.T) {
	const (
		fullID       domain.ID   = "id-dossier000012345678"
		shortDossier             = "12345678"
		deliveryHash domain.Hash = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	)
	delivered := domain.Dossier{
		ID: fullID, Rev: 4, State: domain.DossierDelivered,
		Intent:   domain.Intent{Rev: 3, IntentDraft: domain.IntentDraft{Goal: "Ship"}},
		Delivery: &domain.Delivery{ArtifactSHA256: deliveryHash, IntentRev: 3, DeliveredAt: testTime},
	}
	undelivered := domain.Dossier{
		ID: "d-open", Rev: 1, State: domain.DossierOpen,
		Intent: domain.Intent{Rev: 1, IntentDraft: domain.IntentDraft{Goal: "Pending"}},
	}
	audit := []domain.AuditRow{
		{EventID: "ev-1", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: fullID},
	}
	tests := []struct {
		name    string
		args    []string
		actor   domain.Principal // testActor when empty
		want    kernel.VerdictRequest
		wantErr string
	}{
		{
			name:  "approve by a supervisor leaves the grant to L0",
			args:  []string{"approve", shortDossier},
			actor: domain.Principal{ID: "alice", Kind: domain.PrincipalL3},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionApprove, Provenance: domain.VerdictL3Delegated,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "", "", "", "l3-delegated", "", "", ""),
			},
		},
		{
			name: "verdict defaults all fields with positional short ID",
			args: []string{"verdict", shortDossier, "--decision", "approve"},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "", "", ""),
			},
		},
		{
			name: "verdict explicit overrides defaults",
			args: []string{"verdict", shortDossier, "--decision", "modify", "--artifact", "explicit-sha", "--intent-rev", "7", "--idempotency-key", "custom-key", "--reason", "Tweak"},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 7, ArtifactSHA256: "explicit-sha",
				Decision: domain.DecisionModify, Reason: "Tweak", Provenance: domain.VerdictHuman,
				IdempotencyKey: "custom-key",
			},
		},
		{
			name: "approve shortcut",
			args: []string{"approve", shortDossier},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "", "", ""),
			},
		},
		{
			name: "approve shortcut with reason and json flag after positional",
			args: []string{"approve", shortDossier, "--reason", "LGTM", "--json"},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionApprove, Reason: "LGTM", Provenance: domain.VerdictHuman,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "LGTM", "", ""),
			},
		},
		{
			name: "reject shortcut positional before reason",
			args: []string{"reject", shortDossier, "--reason", "Missing tests"},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionReject, Reason: "Missing tests", Provenance: domain.VerdictHuman,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionReject, "Missing tests", "", ""),
			},
		},
		{
			name: "reject shortcut flag before positional",
			args: []string{"reject", "--reason", "Missing tests", shortDossier},
			want: kernel.VerdictRequest{
				DossierID: fullID, IntentRev: 3, ArtifactSHA256: deliveryHash,
				Decision: domain.DecisionReject, Reason: "Missing tests", Provenance: domain.VerdictHuman,
				IdempotencyKey: autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionReject, "Missing tests", "", ""),
			},
		},
		{
			name:    "undelivered dossier without artifact errors",
			args:    []string{"approve", "d-open"},
			wantErr: "no current delivery artifact",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l0 := &routes{
				dossiers:  map[domain.ID]domain.Dossier{fullID: delivered, "d-open": undelivered},
				auditRows: audit,
			}
			s := &operator{l0: l0, actor: cmp.Or(tc.actor, testActor), clock: fixedClock{}}
			parsed, err := parseOperator(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			res, err := parsed.run(t.Context(), s, "/fixture")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := l0.invoked[2].(kernel.VerdictRequest)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("verdict request = %+v, want %+v", got, tc.want)
			}
			if !strings.Contains(res.text, string(tc.want.Decision)) {
				t.Fatalf("verdict text = %q", res.text)
			}
		})
	}
	// Auto idempotency key is deterministic and varies with decision, artifact, and reason.
	k1 := autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "", "", "")
	k2 := autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "", "", "")
	k3 := autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionReject, "", "", "")
	k4 := autoVerdictKey(fullID, 3, "other-hash", domain.DecisionApprove, "", "", "")
	k5 := autoVerdictKey(fullID, 3, deliveryHash, domain.DecisionApprove, "different wording", "", "")
	if k1 != k2 || k1 == k3 || k1 == k4 || k1 == k5 || k1 == "" {
		t.Fatalf("auto keys: k1=%q k2=%q k3=%q k4=%q k5=%q", k1, k2, k3, k4, k5)
	}
}

func TestRepoBindDefaults(t *testing.T) {
	const (
		repoFull    domain.ID = "id-repo000011223344"
		subRepoFull domain.ID = "id-repo000055667788"
		dossierFull domain.ID = "id-doss0000aabbccdd"
	)
	root := t.TempDir()
	app := filepath.Join(root, "work", "app")
	sub := filepath.Join(app, "sub")
	repos := []domain.Repository{
		{ID: repoFull, Rev: 5, Root: app},
		{ID: subRepoFull, Rev: 2, Root: sub},
	}
	dossiers := map[domain.ID]domain.Dossier{
		dossierFull: {ID: dossierFull, Rev: 6, State: domain.DossierOpen},
	}
	audit := []domain.AuditRow{
		{EventID: "ev-d", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: dossierFull},
	}
	tests := []struct {
		name        string
		args        []string
		cwd         string
		branch      string
		branchErr   error
		discoverOut string
		discoverErr error
		wantReq     work.BindRequest
		wantText    []string
		wantNoText  string
		wantErr     string
	}{
		{
			name:   "all defaults inferred from cwd subdirectory and dossier",
			args:   []string{"repo", "bind", "--dossier", "aabbccdd"},
			cwd:    filepath.Join(app, "pkg", "foo"),
			branch: "refs/heads/feat-ux",
			wantReq: work.BindRequest{
				RepoID: repoFull, RepoRev: 5, Ref: "refs/heads/feat-ux",
				BaseOID: "git-oid", DossierID: dossierFull, BaseRev: 6,
			},
			wantText: []string{"bound refs/heads/feat-ux on repo 11223344 to dossier aabbccdd (base-rev defaulted to 6)"},
		},
		{
			name:   "deepest nested registered repo wins",
			args:   []string{"repo", "bind", "--dossier", "aabbccdd"},
			cwd:    filepath.Join(sub, "deep"),
			branch: "refs/heads/main",
			wantReq: work.BindRequest{
				RepoID: subRepoFull, RepoRev: 2, Ref: "refs/heads/main",
				BaseOID: "git-oid", DossierID: dossierFull, BaseRev: 6,
			},
			wantText: []string{"55667788", "base-rev defaulted to 6"},
		},
		{
			name:        "linked worktree inferred via git.Discover",
			args:        []string{"repo", "bind", "--dossier", "aabbccdd"},
			cwd:         filepath.Join(root, "wt-feature"),
			branch:      "refs/heads/wt-branch",
			discoverOut: app,
			wantReq: work.BindRequest{
				RepoID: repoFull, RepoRev: 5, Ref: "refs/heads/wt-branch",
				BaseOID: "git-oid", DossierID: dossierFull, BaseRev: 6,
			},
			wantText: []string{"refs/heads/wt-branch", "11223344", "base-rev defaulted to 6"},
		},
		{
			name:   "explicit base-rev does not state defaulted",
			args:   []string{"repo", "bind", "--repo", "11223344", "--ref", "refs/heads/main", "--dossier", "aabbccdd", "--base-rev", "4"},
			cwd:    filepath.Join(root, "elsewhere"),
			branch: "refs/heads/ignored",
			wantReq: work.BindRequest{
				RepoID: repoFull, RepoRev: 5, Ref: "refs/heads/main",
				BaseOID: "git-oid", DossierID: dossierFull, BaseRev: 4,
			},
			wantText:   []string{"bound refs/heads/main", "base-rev 4"},
			wantNoText: "defaulted",
		},
		{
			name:        "cwd outside registered repos errors",
			args:        []string{"repo", "bind", "--dossier", "aabbccdd"},
			cwd:         filepath.Join(root, "unregistered"),
			discoverErr: errors.New("not a git repository"),
			wantErr:     "no registered repository contains the current directory",
		},
		{
			name:      "detached HEAD errors when ref omitted",
			args:      []string{"repo", "bind", "--dossier", "aabbccdd"},
			cwd:       app,
			branchErr: errors.New("HEAD is detached; pass --ref explicitly"),
			wantErr:   "HEAD is detached",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l0 := &routes{repos: repos, dossiers: dossiers, auditRows: audit}
			git := &gitRoutes{discoverOut: tc.discoverOut, discoverErr: tc.discoverErr}
			s := &operator{
				l0: l0, git: git, actor: testActor, clock: fixedClock{},
				currentBranch: func(_ context.Context, _ string) (string, error) {
					if tc.branchErr != nil {
						return "", tc.branchErr
					}
					return tc.branch, nil
				},
			}
			parsed, err := parseOperator(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			res, err := parsed.run(t.Context(), s, tc.cwd)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := l0.invoked[2].(work.BindRequest)
			if !reflect.DeepEqual(got, tc.wantReq) {
				t.Fatalf("bind request = %+v, want %+v", got, tc.wantReq)
			}
			for _, sub := range tc.wantText {
				if !strings.Contains(res.text, sub) {
					t.Fatalf("bind text = %q, missing %q", res.text, sub)
				}
			}
			if tc.wantNoText != "" && strings.Contains(res.text, tc.wantNoText) {
				t.Fatalf("bind text = %q, should not contain %q", res.text, tc.wantNoText)
			}
		})
	}
}

func runGit(t *testing.T, repo string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(cmd.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestGitCurrentBranch(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	// Unborn branch still reports refs/heads/main.
	ref, err := gitCurrentBranch(t.Context(), repo)
	if err != nil || ref != "refs/heads/main" {
		t.Fatalf("unborn branch = %q, %v", ref, err)
	}
	runGit(t, repo, "commit", "--allow-empty", "-m", "initial")
	runGit(t, repo, "checkout", "-b", "topic/ux")
	ref, err = gitCurrentBranch(t.Context(), repo)
	if err != nil || ref != "refs/heads/topic/ux" {
		t.Fatalf("feature branch = %q, %v", ref, err)
	}
	runGit(t, repo, "checkout", "--detach", "HEAD")
	if _, err := gitCurrentBranch(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("detached HEAD error = %v", err)
	}
}

func TestShortIDResolutionAndAmbiguity(t *testing.T) {
	const (
		objFull      domain.ID = "id-obj-00001111aaaa"
		krFull       domain.ID = "id-kr--00002222bbbb"
		d1Full       domain.ID = "id-dos-00003333cccc"
		d2Full       domain.ID = "id-dos-00004444dddd"
		repoFull     domain.ID = "id-rep-00005555eeee"
		askFull      domain.ID = "id-ask-00007777aaaa"
		steerFull    domain.ID = "id-str-00008888bbbb"
		conflictFull domain.ID = "id-cnf-00009999cccc"
		verdictFull  domain.ID = "id-vrd-0000aaaadddd"

		ambigA domain.ID = "id-dos-AAAAsame1234"
		ambigB domain.ID = "id-dos-BBBBsame1234"
		repoA  domain.ID = "id-rep-AAAArepo1234"
		repoB  domain.ID = "id-rep-BBBBrepo1234"

		exactEight domain.ID = "exact888"
		longEight  domain.ID = "id-dos-0000exact888"
	)
	audit := []domain.AuditRow{
		{EventID: "e1", Kind: domain.EventOKREntered, EntityKind: domain.EntityObjective, EntityID: objFull},
		{EventID: "e2", Kind: domain.EventOKREntered, EntityKind: domain.EntityKeyResult, EntityID: krFull},
		{EventID: "e3", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: d1Full},
		{EventID: "e4", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: d2Full},
		{EventID: "e5", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: ambigA},
		{EventID: "e6", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: ambigB},
		{EventID: "e7", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: exactEight},
		{EventID: "e8", Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: longEight},
		{EventID: "e12", Kind: domain.EventAskOpened, EntityKind: domain.EntityAsk, EntityID: askFull},
		{EventID: "e13", Kind: domain.EventSteerApplied, EntityKind: domain.EntitySteer, EntityID: steerFull},
		{EventID: "e15", Kind: domain.EventVerdictRecorded, EntityKind: domain.EntityVerdict, EntityID: verdictFull},
	}
	repos := []domain.Repository{
		{ID: repoFull, Rev: 3, Root: "/work/one"},
		{ID: repoA, Rev: 1, Root: "/work/a"},
		{ID: repoB, Rev: 1, Root: "/work/b"},
	}
	dossiers := map[domain.ID]domain.Dossier{
		d1Full: {
			ID: d1Full, Rev: 4, State: domain.DossierDelivered,
			Intent:   domain.Intent{Rev: 2, IntentDraft: domain.IntentDraft{Goal: "Ship"}},
			Delivery: &domain.Delivery{ArtifactSHA256: "sha-delivery", IntentRev: 2, DeliveredAt: testTime},
		},
		exactEight: {ID: exactEight, Rev: 1, State: domain.DossierOpen},
	}

	tests := []struct {
		name    string
		args    []string
		check   func(t *testing.T, invoked []any)
		wantErr string
	}{
		{
			name: "objective priority short ID",
			args: []string{"objective", "priority", "--objective", "1111aaaa", "--priority", "1"},
			check: func(t *testing.T, invoked []any) {
				if invoked[2] != objFull {
					t.Fatalf("got %v, want %v", invoked[2], objFull)
				}
			},
		},
		{
			name: "kr add short objective ID",
			args: []string{"kr", "add", "--objective", "1111aaaa", "--title", "KR"},
			check: func(t *testing.T, invoked []any) {
				if invoked[2] != objFull {
					t.Fatalf("got %v, want %v", invoked[2], objFull)
				}
			},
		},
		{
			name: "dossier show short positional ID",
			args: []string{"dossier", "show", "3333cccc"},
			check: func(t *testing.T, invoked []any) {
				if invoked[1] != d1Full {
					t.Fatalf("got %v, want %v", invoked[1], d1Full)
				}
			},
		},
		{
			name: "exact 8-char ID wins over suffix",
			args: []string{"dossier", "show", "exact888"},
			check: func(t *testing.T, invoked []any) {
				if invoked[1] != exactEight {
					t.Fatalf("got %v, want %v", invoked[1], exactEight)
				}
			},
		},
		{
			name: "steer short dossier and ask",
			args: []string{"steer", "3333cccc", "--scope", "priority", "--base-rev", "4", "--priority", "1", "--ask", "7777aaaa"},
			check: func(t *testing.T, invoked []any) {
				req := invoked[2].(steer.Request)
				if req.DossierID != d1Full || *req.AskID != askFull {
					t.Fatalf("steer req = %+v", req)
				}
			},
		},
		{
			name: "approve short dossier and ask",
			args: []string{"approve", "3333cccc", "--ask", "7777aaaa"},
			check: func(t *testing.T, invoked []any) {
				req := invoked[2].(kernel.VerdictRequest)
				if req.DossierID != d1Full || *req.AskID != askFull {
					t.Fatalf("verdict req = %+v", req)
				}
			},
		},
		{
			name: "ask answer short ask and verdict",
			args: []string{"ask", "answer", "--ask", "7777aaaa", "--option", "yes", "--verdict", "aaaadddd"},
			check: func(t *testing.T, invoked []any) {
				req := invoked[2].(kernel.AskAnswer)
				if req.AskID != askFull || *req.VerdictID != verdictFull {
					t.Fatalf("ask answer = %+v", req)
				}
			},
		},
		{
			name: "ask withdraw short ask",
			args: []string{"ask", "withdraw", "--ask", "7777aaaa"},
			check: func(t *testing.T, invoked []any) {
				if invoked[2] != askFull {
					t.Fatalf("ask withdraw = %v", invoked[2])
				}
			},
		},
		{
			name: "defect report short dossier",
			args: []string{"defect", "report", "--dossier", "3333cccc", "--repaired-by", "3333cccc"},
			check: func(t *testing.T, invoked []any) {
				req := invoked[2].(kernel.DefectReport)
				if req.DossierID != d1Full || req.RepairedBy == nil || *req.RepairedBy != d1Full {
					t.Fatalf("defect req = %+v", req)
				}
			},
		},
		{
			name:    "ambiguous dossier short ID errors",
			args:    []string{"dossier", "show", "same1234"},
			wantErr: "ambiguous dossier ID",
		},
		{
			name:    "ambiguous repo short ID errors",
			args:    []string{"repo", "bind", "--repo", "repo1234", "--ref", "HEAD", "--dossier", "3333cccc", "--base-rev", "4"},
			wantErr: "ambiguous repository ID",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l0 := &routes{repos: repos, dossiers: dossiers, auditRows: audit}
			s := &operator{l0: l0, git: &gitRoutes{}, actor: testActor, clock: fixedClock{}}
			parsed, err := parseOperator(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			_, err = parsed.run(t.Context(), s, "/work/one")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, l0.invoked)
		})
	}
	s := &operator{l0: &routes{repos: repos, dossiers: dossiers, auditRows: audit}, actor: testActor, clock: fixedClock{}}
	d, err := resolveDraftIDs(t.Context(), s, domain.DossierDraft{KRID: "2222bbbb", DependsOn: []domain.ID{"4444dddd"}, RepoTargets: []domain.RepoTarget{{RepoID: "5555eeee"}}})
	if err != nil || d.KRID != krFull || !slices.Equal(d.DependsOn, []domain.ID{d2Full}) || d.RepoTargets[0].RepoID != repoFull {
		t.Fatalf("draft of a new item = %+v, %v", d, err)
	}
}

func TestHelpDoesNotSuggestReleaseBranch(t *testing.T) {
	for _, args := range [][]string{{"do", "--help"}, {"repo", "add", "--help"}} {
		var out bytes.Buffer
		if status := Run(t.Context(), args, nil, &out, io.Discard); status != 0 {
			t.Fatalf("%v status = %d", args, status)
		}
		help := out.String()
		if strings.Contains(help, "release/") {
			t.Errorf("%v help suggests a release branch: %s", args, help)
		}
		if args[0] == "repo" && !strings.Contains(help, "only working branches") {
			t.Errorf("%v help must state that only working branches are registered: %s", args, help)
		}
	}
}

func TestParseAndUsage(t *testing.T) {
	for _, args := range []string{"", "--help", "repo --help", "repo add --help", "watch --help", "init --help", "approve --help", "reject --help"} {
		t.Run("help "+args, func(t *testing.T) {
			var out bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, &out, io.Discard); status != 0 || !strings.Contains(out.String(), "Usage:") {
				t.Fatalf("status = %d, output = %q", status, &out)
			}
		})
	}
	for _, args := range []string{
		"watch --interval=0", "init --owner l0", "objective priority --objective o-1", "dossier add --kr k-1",
		"repo add --since 7d --all",
		"repo add --external notes --path .",
		"repo add --target main",
		"repo add --target none --target refs/heads/main:local",
		"repo add --since -2h",
		"repo add --since not-a-date",
		"steer --dossier d-1 --scope park --base-rev 1",
		"steer --dossier d-1 --scope info --base-rev 1 --note note", "steer --dossier d-1 --scope priority --base-rev 1 --priority 0 --note wrong",
		"steer d-1 --dossier d-2 --scope info --note both",
		"dossier show d-1 --dossier d-2", "dossier show d-1 d-2",
		"verdict d-1 --dossier d-2 --decision approve",
		"verdict --provenance agent", "steer --on-behalf-of another", "repo bind --base-oid bypass", "objective add --actor another",
		"approve", "reject d-1",
		"start-run", "receipt", "ingest", "sweep", "metrics --from 2026-01-02T03:04:05Z --to 2026-01-02T03:04:05Z",
		"events --after -1", "events --limit 0", "now", "status extra", "status --since yesterday", "show",
		"status --json --text", "--json status --text", "--json init --owner alice", "--text watch",
	} {
		t.Run(args, func(t *testing.T) {
			if args == "init --owner l0" {
				requireTestServer(t)
			}
			var stderr bytes.Buffer
			if status := Run(t.Context(), strings.Fields(args), nil, io.Discard, &stderr); status != 2 || stderr.Len() == 0 {
				t.Fatalf("status = %d, error = %q", status, &stderr)
			}
		})
	}
}

func TestSteerCancelRejectsParkOnlyFlags(t *testing.T) {
	for _, flagArgs := range []string{"--reason why", "--reactivate-at 2026-01-02T11:04:05+08:00"} {
		var stderr bytes.Buffer
		args := strings.Fields("steer d-1 --scope cancel --base-rev 1 " + flagArgs)
		if status := Run(t.Context(), args, nil, io.Discard, &stderr); status != 2 ||
			!strings.Contains(stderr.String(), "--scope info --note") || strings.Contains(stderr.String(), "different scope") {
			t.Fatalf("%s: status = %d, error = %q", flagArgs, status, &stderr)
		}
	}
}

func TestRegistrationFailureDoesNotRequestScan(t *testing.T) {
	errRegister := errors.New("registration failed")
	s := &operator{l0: &routes{registerErr: errRegister}, git: &gitRoutes{}, actor: testActor}
	parsed, err := parseOperator([]string{"repo", "add"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parsed.run(t.Context(), s, "/fixture"); !errors.Is(err, errRegister) {
		t.Fatalf("registration error = %v", err)
	}
}

func TestRepoAddRetroFlags(t *testing.T) {
	d7 := 7 * 24 * time.Hour
	h48 := 48 * time.Hour
	dateDay := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		args []string
		want work.RegisterRequest
	}{
		{name: "since days", args: []string{"repo", "add", "--since", "7d"}, want: work.RegisterRequest{Root: "/fixture/canonical", SinceDuration: &d7}},
		{name: "since go duration", args: []string{"repo", "add", "--since", "48h"}, want: work.RegisterRequest{Root: "/fixture/canonical", SinceDuration: &h48}},
		{name: "since date", args: []string{"repo", "add", "--since", "2026-01-01"}, want: work.RegisterRequest{Root: "/fixture/canonical", Since: &dateDay}},
		{name: "since rfc3339", args: []string{"repo", "add", "--since", "2026-01-02T03:04:05Z"}, want: work.RegisterRequest{Root: "/fixture/canonical", Since: ptr(testTime)}},
		{name: "all history", args: []string{"repo", "add", "--all"}, want: work.RegisterRequest{Root: "/fixture/canonical", All: true}},
		{name: "targets", args: []string{"repo", "add", "--target", "refs/heads/main:fake=example.invalid/alice/project:main", "--target", "refs/heads/release/1:local"},
			want: work.RegisterRequest{Root: "/fixture/canonical", Targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "fake=example.invalid/alice/project:main"}, {Branch: "refs/heads/release/1"}}}},
		{name: "shared git and short branch targets", args: []string{"repo", "add", "--target", "main:git=ssh://git@example.invalid/alice/project.git#main", "--target", "release/1:local"},
			want: work.RegisterRequest{Root: "/fixture/canonical", Targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main", PublishTo: "git=ssh://git@example.invalid/alice/project.git#main"}, {Branch: "refs/heads/release/1"}}}},
		{name: "clear targets", args: []string{"repo", "add", "--target", "none"}, want: work.RegisterRequest{Root: "/fixture/canonical", Targets: []domain.PublicationTarget{}}},
		{name: "external place", args: []string{"repo", "add", "--external", "notes", "--target", "fake=example.invalid/alice:notes"},
			want: work.RegisterRequest{Root: "external:notes", Targets: []domain.PublicationTarget{{PublishTo: "fake=example.invalid/alice:notes"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l0, git, wake := new(routes), new(gitRoutes), 0
			s := &operator{l0: l0, git: git, actor: testActor, clock: fixedClock{}, scanSoon: func() { wake++ }}
			parsed, err := parseOperator(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parsed.run(t.Context(), s, "/fixture/current"); err != nil {
				t.Fatal(err)
			}
			want := []any{"repo add opts", testActor, tc.want}
			if !reflect.DeepEqual(l0.invoked, want) || wake != 1 {
				t.Fatalf("invoked = %#v (wake=%d), want %#v", l0.invoked, wake, want)
			}
		})
	}
}

func TestTeamQuickstartRepoAddRegistersSharedGit(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, quickstart, _ := strings.Cut(string(readme), "## Team mode quickstart")
	quickstart, _, _ = strings.Cut(quickstart, "\n## ")
	_, command, _ := strings.Cut(quickstart, "\nteuet repo add ")
	command, _, _ = strings.Cut(command, "\n")
	args := strings.Fields("repo add " + strings.ReplaceAll(command, `"`, ""))
	parsed, err := parseOperator(args)
	if err != nil {
		t.Fatal(err)
	}
	l0 := new(routes)
	s := &operator{l0: l0, git: &gitRoutes{}, actor: testActor, clock: fixedClock{}}
	if _, err := parsed.run(t.Context(), s, "/fixture"); err != nil {
		t.Fatal(err)
	}
	req, ok := l0.invoked[2].(work.RegisterRequest)
	if !ok || len(req.Targets) != 1 {
		t.Fatal("quickstart repo add did not register a shared target")
	}
	if _, _, ok := req.Targets[0].SharedGit(); !ok {
		t.Fatal("quickstart target has no shared Git address")
	}
}

func (r *routes) GoalsView(context.Context) (domain.GoalsView, error) { return domain.GoalsView{}, nil }

type goalsRoutes struct {
	*routes
	view domain.GoalsView
}

func (g goalsRoutes) GoalsView(context.Context) (domain.GoalsView, error) { return g.view, nil }

func TestResolveHandle(t *testing.T) {
	kr := domain.KeyResult{ID: "id-kr-aaaa1111", Handle: domain.Handle{Handle: "O1.KR2"}}
	view := domain.GoalsView{
		Objectives: []domain.ObjectiveProgress{{
			Objective:  domain.Objective{ID: "id-obj-bbbb2222", Handle: domain.Handle{Handle: "O1"}},
			KeyResults: []domain.KRProgress{{KeyResult: kr}},
		}},
		DAG: []domain.DAGNode{{DossierID: "id-dos-cccc3333", Handle: "O1.KR2.W3"}},
	}
	s := &operator{l0: goalsRoutes{&routes{}, view}}
	for _, tc := range []struct {
		kind domain.EntityKind
		raw  string
		want domain.ID
	}{
		{domain.EntityDossier, "O1.KR2.W3", "id-dos-cccc3333"},
		{domain.EntityDossier, "o1.kr2.w3", "id-dos-cccc3333"},
		{domain.EntityKeyResult, "O1.KR2", "id-kr-aaaa1111"},
		{domain.EntityObjective, "O1", "id-obj-bbbb2222"},
		{domain.EntityDossier, "id-dos-cccc3333", "id-dos-cccc3333"},
		{domain.EntityDossier, "unknown-name", "unknown-name"},
	} {
		got, err := resolveID(t.Context(), s, tc.kind, domain.ID(tc.raw))
		if err != nil || got != tc.want {
			t.Errorf("resolve %s %q = %q, %v; want %q", tc.kind, tc.raw, got, err, tc.want)
		}
	}
}

func TestSteerCapabilityWithoutGoal(t *testing.T) {
	op, err := parseOperator(strings.Fields("steer --dossier d-1 --scope goal_acceptance --base-rev 3 --capability not:agy --capability codex/gpt-6.2-sol --min-model-tier high"))
	if err != nil {
		t.Fatal(err)
	}
	l0 := new(routes)
	if _, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "/fixture/current"); err != nil {
		t.Fatal(err)
	}
	payload := l0.invoked[len(l0.invoked)-1].(steer.Request).Payload
	if payload.Intent != nil || !reflect.DeepEqual(payload.RequiredCapabilities, ptr([]string{"not:agy", "codex/gpt-6.2-sol"})) ||
		payload.MinModelTier == nil || *payload.MinModelTier != domain.TierHigh {
		t.Fatalf("payload = %+v, want routing fields without an intent", payload)
	}
}

func TestSteerMinModelTierNeedsGoalScope(t *testing.T) {
	for _, tc := range []struct {
		args string
		err  string
		want *domain.ModelTier
	}{
		{"--scope info --note revised --min-model-tier low", "different scope", nil},
		{"--scope priority --base-rev 3 --priority 2 --min-model-tier none", "different scope", nil},
		{"--scope goal_acceptance --base-rev 3 --goal revised --min-model-tier ultra", "must be low", nil},
		{"--scope goal_acceptance --base-rev 3 --min-model-tier low", "", ptr(domain.TierLow)},
		{"--scope goal_acceptance --base-rev 3 --goal revised --min-model-tier low", "", ptr(domain.TierLow)},
		{"--scope goal_acceptance --base-rev 3 --goal revised --min-model-tier none", "", ptr(domain.SteerClearModelTier)},
		{"--scope goal_acceptance --base-rev 3 --goal revised", "", nil},
	} {
		t.Run(tc.args, func(t *testing.T) {
			op, err := parseOperator(strings.Fields("steer --dossier d-1 " + tc.args))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("parse error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l0 := new(routes)
			if _, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "/fixture/current"); err != nil {
				t.Fatal(err)
			}
			request := l0.invoked[2].(steer.Request)
			if !reflect.DeepEqual(request.Payload.MinModelTier, tc.want) {
				t.Fatalf("minimum model tier = %v, want %v", request.Payload.MinModelTier, tc.want)
			}
		})
	}
}

func TestSteerDependsOnNeedsGoalScope(t *testing.T) {
	for _, tc := range []struct {
		args string
		err  string
		want *[]domain.ID
	}{
		{"--scope info --note revised --depends-on d-2", "different scope", nil},
		{"--scope priority --base-rev 3 --priority 2 --depends-on none", "different scope", nil},
		{"--scope goal_acceptance --base-rev 3 --depends-on none", "", ptr([]domain.ID{})},
		{"--scope goal_acceptance --base-rev 3 --goal revised --depends-on none --depends-on d-2", "must be used alone", nil},
		{"--scope goal_acceptance --base-rev 3 --goal revised --depends-on d-2 --depends-on d-3", "", ptr([]domain.ID{"d-2", "d-3"})},
		{"--scope goal_acceptance --base-rev 3 --goal revised --depends-on none", "", ptr([]domain.ID{})},
		{"--scope goal_acceptance --base-rev 3 --goal revised", "", nil},
	} {
		t.Run(tc.args, func(t *testing.T) {
			op, err := parseOperator(strings.Fields("steer --dossier d-1 " + tc.args))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("parse error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l0 := new(routes)
			if _, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "/fixture/current"); err != nil {
				t.Fatal(err)
			}
			request := l0.invoked[len(l0.invoked)-1].(steer.Request)
			if !reflect.DeepEqual(request.Payload.DependsOn, tc.want) {
				t.Fatalf("dependencies = %v, want %v", request.Payload.DependsOn, tc.want)
			}
		})
	}
}

func TestSteerCapabilityNeedsGoalScope(t *testing.T) {
	for _, tc := range []struct {
		args string
		err  string
		want *[]string
	}{
		{"--scope info --note revised --capability bob-rt", "different scope", nil},
		{"--scope priority --base-rev 3 --priority 2 --capability none", "different scope", nil},
		{"--scope goal_acceptance --base-rev 3 --capability none", "", ptr([]string{})},
		{"--scope goal_acceptance --base-rev 3 --goal revised --capability none --capability bob-rt", "must be used alone", nil},
		{"--scope goal_acceptance --base-rev 3 --goal revised --capability bob-rt --capability gpu", "", ptr([]string{"bob-rt", "gpu"})},
		{"--scope goal_acceptance --base-rev 3 --goal revised --capability none", "", ptr([]string{})},
		{"--scope goal_acceptance --base-rev 3 --goal revised", "", nil},
	} {
		t.Run(tc.args, func(t *testing.T) {
			op, err := parseOperator(strings.Fields("steer --dossier d-1 " + tc.args))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("parse error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l0 := new(routes)
			if _, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "/fixture/current"); err != nil {
				t.Fatal(err)
			}
			request := l0.invoked[len(l0.invoked)-1].(steer.Request)
			if !reflect.DeepEqual(request.Payload.RequiredCapabilities, tc.want) {
				t.Fatalf("required_capabilities = %v, want %v", request.Payload.RequiredCapabilities, tc.want)
			}
		})
	}
}

func TestRoutePreferenceAndWarningReply(t *testing.T) {
	var help bytes.Buffer
	status := Run(t.Context(), []string{"route", "--help"}, nil, &help, io.Discard)
	for _, want := range []string{"leave runtime choice to L0", "prefer:<runtime>", "only when no other", "--now", "running writer"} {
		if status != 0 || !strings.Contains(help.String(), want) {
			t.Fatalf("route help missing %q: status %d, output %q", want, status, help.String())
		}
	}
	const warning = "codex cannot take this item now. claude can. Use prefer:codex if another runtime may take it."
	for _, entry := range []string{"codex", "prefer:codex"} {
		l0 := &routes{steerResult: steer.Result{Outcome: steer.Applied}}
		if entry == "codex" {
			l0.steerResult.RoutingWarnings = []string{warning}
		}
		op, err := parseOperator([]string{"route", "d-1", entry})
		if err != nil {
			t.Fatal(err)
		}
		out, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "")
		if err != nil {
			t.Fatal(err)
		}
		req := l0.invoked[len(l0.invoked)-1].(steer.Request)
		if req.Payload.RequiredCapabilities == nil || !slices.Equal(*req.Payload.RequiredCapabilities, []string{entry}) {
			t.Fatalf("route %s sent %+v", entry, req.Payload)
		}
		if strings.Contains(out.text, warning) != (entry == "codex") {
			t.Fatalf("route %s reply = %q", entry, out.text)
		}
	}
}

func TestRouteChangesCaps(t *testing.T) {
	for _, tc := range []struct {
		args, err, text string
		tokens          *int64
		wall            *time.Duration
	}{
		{args: "--tokens-cap 2000 --wall-cap 3h", text: "Budget: tokens=2000, wall=3h0m0s", tokens: ptr(int64(2000)), wall: ptr(3 * time.Hour)},
		{args: "--wall-cap none", text: "Budget: no caps", wall: ptr(time.Duration(0))},
		{args: "--tokens-cap 0", err: "greater than 0"},
		{args: "--wall-cap -1h", err: "greater than 0"},
	} {
		op, err := parseOperator(strings.Fields("route d-1 " + tc.args))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, want %q", tc.args, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		l0 := &routes{steerResult: steer.Result{Outcome: steer.Applied}}
		out, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "")
		if err != nil {
			t.Fatal(err)
		}
		payload := l0.invoked[len(l0.invoked)-1].(steer.Request).Payload
		if !reflect.DeepEqual(payload, domain.SteerPayload{TokensCap: tc.tokens, WallCap: tc.wall}) || !strings.Contains(out.text, tc.text) {
			t.Errorf("%s: payload %+v, text %q", tc.args, payload, out.text)
		}
	}
}

func TestWeightFlagIsRefused(t *testing.T) {
	var out bytes.Buffer
	code := Run(t.Context(), strings.Fields("do --kr kr-1 --weight standard Ship"), nil, &out, &out)
	if code == 0 || !strings.Contains(out.String(), domain.WeightRemoved) {
		t.Fatalf("exit=%d output=%q, want %q", code, out.String(), domain.WeightRemoved)
	}
}

type routeRace struct {
	routes
	current        domain.Dossier
	routingChanged bool
	bases          []domain.Revision
}

func (r *routeRace) Dossier(context.Context, domain.ID) (domain.Dossier, error) {
	return r.current, nil
}

func (r *routeRace) ApplySteer(_ context.Context, _ domain.Principal, req steer.Request) (steer.Result, error) {
	r.bases = append(r.bases, *req.BaseRev)
	if len(r.bases) == 1 {
		r.current.Rev++
		r.current.WaitingOn = domain.WaitNode
		if r.routingChanged {
			r.current.RequiredCapabilities = []string{"bob"}
		}
		return steer.Result{Outcome: steer.Stale, CurrentRev: r.current.Rev}, store.ErrConflict
	}
	old := steer.RoutingOf(r.current)
	r.current.RequiredCapabilities = *req.Payload.RequiredCapabilities
	r.current.Rev++
	next := steer.RoutingOf(r.current)
	return steer.Result{Outcome: steer.Applied, CurrentRev: r.current.Rev, OldRouting: &old, NewRouting: &next}, nil
}

func TestRouteChecksRoutingBeforeRetry(t *testing.T) {
	for _, changed := range []bool{false, true} {
		op, err := parseOperator(strings.Fields("route d-1 -- git windows"))
		if err != nil {
			t.Fatal(err)
		}
		l0 := &routeRace{current: domain.Dossier{ID: "d-1", Rev: 2, RequiredCapabilities: []string{"git"}}, routingChanged: changed}
		out, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "")
		if err != nil {
			t.Fatal(err)
		}
		result := out.data.(steer.Result)
		if changed {
			if !reflect.DeepEqual(l0.bases, []domain.Revision{2}) || result.Outcome != steer.Stale || !strings.Contains(out.text, "bob") {
				t.Fatalf("routing changed: revisions %v, result %s", l0.bases, out.text)
			}
		} else if !reflect.DeepEqual(l0.bases, []domain.Revision{2, 3}) || result.Outcome != steer.Applied || !reflect.DeepEqual(l0.current.RequiredCapabilities, []string{"git", "windows"}) {
			t.Fatalf("routing stayed: revisions %v, result %s", l0.bases, out.text)
		}
	}
}

func TestSteerOptionsKeepWhatTheyDoNotName(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fatal(err)
	t.Cleanup(func() { _ = db.Close() })
	svc := kernel.New(db, fixedClock{}, localIDs{}, kernel.Config{}, steer.New(localIDs{}), work.New(localIDs{}))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	repo, err := svc.RegisterRepository(ctx, alice, t.TempDir())
	fatal(err)
	o, err := svc.CreateObjective(ctx, alice, "Publish", 1)
	fatal(err)
	kr, err := svc.CreateKeyResult(ctx, alice, o.ID, "Report")
	fatal(err)
	checks := []domain.Check{
		{ID: "c1", Kind: domain.CheckHuman, Spec: "review prose", Required: true},
		{ID: "c2", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
	}
	create := func(deps ...domain.ID) domain.Dossier {
		t.Helper()
		d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: kr.ID, Owner: alice.ID, DependsOn: deps,
			Intent:      domain.IntentDraft{Goal: "Write report", Title: "Report", Acceptance: checks},
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"a.go"}}},
		})
		fatal(err)
		return d
	}
	first, second := create(), create()
	for _, tc := range []struct {
		args []string
		text []string
		want func(*domain.Dossier)
	}{
		{[]string{"--goal", "Revise report"}, nil, func(d *domain.Dossier) { d.Intent.Goal = "Revise report" }},
		{[]string{"--title", "Annual"}, nil, func(d *domain.Dossier) { d.Intent.Title = "Annual" }},
		{[]string{"--depends-on", string(second.ID)}, nil, func(d *domain.Dossier) { d.DependsOn = []domain.ID{second.ID} }},
		{[]string{"--depends-on", "none"}, nil, func(d *domain.Dossier) { d.DependsOn = nil }},
		{[]string{"--repo-target", fmt.Sprintf(`{"repo_id":%q,"paths_hint":["b.go"]}`, repo.ID)}, nil,
			func(d *domain.Dossier) {
				d.RepoTargets = []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"b.go"}}}
			}},
		{[]string{"--check", `{"id":"c1","kind":"human","spec":"review prose","required":true}`, "--check", `{"id":"c3","kind":"human","spec":"sign off","required":true}`},
			[]string{"Check added: c3 (human: sign off)\n", "Check removed: c2 (probe: go test ./...)\n"},
			func(d *domain.Dossier) {
				d.Intent.Acceptance = []domain.Check{checks[0], {ID: "c3", Kind: domain.CheckHuman, Spec: "sign off", Required: true}}
			}},
		{[]string{"--check", "none"}, []string{"Check removed: c1 (human: review prose)\n", "Check removed: c2 (probe: go test ./...)\n"},
			func(d *domain.Dossier) { d.Intent.Acceptance = nil }},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			want := create(first.ID)
			op, err := parseOperator(append([]string{"steer", string(want.ID), "--scope", "goal_acceptance"}, tc.args...))
			if err != nil {
				t.Fatal(err)
			}
			out, err := op.run(ctx, &operator{l0: svc, actor: alice, clock: fixedClock{}}, "")
			if err != nil {
				t.Fatal(err)
			}
			got, err := svc.Dossier(ctx, want.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.want(&want)
			if got.Intent.Goal != want.Intent.Goal || got.Intent.Title != want.Intent.Title || !slices.Equal(got.Intent.Acceptance, want.Intent.Acceptance) ||
				!slices.Equal(got.DependsOn, want.DependsOn) || !domain.EqualRepoTargets(got.RepoTargets, want.RepoTargets) {
				t.Fatalf("item = %+v, want %+v", got, want)
			}
			if n := strings.Count(out.text, "Check "); n != len(tc.text) {
				t.Fatalf("output names %d checks, want %d: %s", n, len(tc.text), out.text)
			}
			for _, text := range tc.text {
				if !strings.Contains(out.text, text) {
					t.Fatalf("output lacks %q: %s", text, out.text)
				}
			}
		})
	}
	if _, err := parseOperator([]string{"steer", "d-1", "--scope", "goal_acceptance", "--check", "none", "--check", "go vet ./..."}); err == nil || !strings.Contains(err.Error(), "must be used alone") {
		t.Fatalf("none with a check: %v", err)
	}
}

func TestSteerNamesTheChecksARuleKeeps(t *testing.T) {
	text := formatSteerResult(steer.Result{Outcome: steer.Applied, Checks: &steer.CheckChanges{
		Removed: []domain.Check{{ID: "c1", Kind: domain.CheckHuman, Spec: "review prose"}},
		Kept:    []domain.Check{{ID: "rule-check-tests", Kind: domain.CheckProbe, Spec: "go test ./...", RuleID: "r1"}},
	}}, "d-1")
	want := "Check removed: c1 (human: review prose)\nCheck still required by a rule: rule-check-tests (probe: go test ./...)\n"
	if !strings.HasSuffix(text, want) {
		t.Fatalf("output = %q, want suffix %q", text, want)
	}
}

// The command and the API name the check of a rule when there is no other check to clear.
func TestSteerClearNamesTheOnlyCheckARuleKeeps(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, ":memory:")
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fatal(err)
	t.Cleanup(func() { _ = db.Close() })
	payload := `{"verifier_scripts":[{"id":"tests","name":"tests","spec":"go test ./...","rule_id":"r1"}]}`
	fatal(db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertGenomeVersion(ctx, domain.GenomeVersion{
			Track: domain.TrackPolicyPack, Version: 1, Label: "policy-v1", SHA256: domain.SHA256Hex([]byte(payload)),
			PayloadJSON: payload, DiffJSON: "{}", CreatedBy: testActor, CreatedAt: testTime, Active: true,
		}, domain.AuditRow{EventID: "pack", Kind: domain.EventPolicyPromoted, EntityKind: domain.EntityGenome, EntityID: "policy-v1", Actor: testActor, At: testTime})
	}))
	svc := kernel.New(db, fixedClock{}, localIDs{}, kernel.Config{PolicyPackVer: "policy-v1"}, steer.New(localIDs{}), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	o, err := svc.CreateObjective(ctx, alice, "Publish", 1)
	fatal(err)
	kr, err := svc.CreateKeyResult(ctx, alice, o.ID, "Report")
	fatal(err)
	d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Write"}})
	fatal(err)
	secret := strings.Repeat("a", 64)
	_, err = svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: alice, Owner: alice.ID, TokenHash: api.TokenHash(secret)})
	fatal(err)
	server, err := api.NewServer(api.Config{Service: svc, Clock: fixedClock{}})
	fatal(err)
	srv := httptest.NewServer(server.Handler(api.TransportHTTP))
	t.Cleanup(srv.Close)
	const kept = "check still required by a rule: rule-check-tests (probe: go test ./...)"

	tokenFile := filepath.Join(t.TempDir(), "alice")
	fatal(writePrivateLine(tokenFile, secret))
	var out, errOut bytes.Buffer
	code := Run(ctx, []string{"--server", srv.URL, "--token-file", tokenFile, "--text", "steer", string(d.ID), "--scope", "goal_acceptance", "--check", "none"}, nil, &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), kept) {
		t.Fatalf("command: code %d, output %s%s", code, &out, &errOut)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/dossiers/"+string(d.ID)+"/steer",
		strings.NewReader(fmt.Sprintf(`{"kind":"state_mutating","scope":"goal_acceptance","base_rev":%d,"payload":{"intent":{"acceptance":[]}}}`, d.Rev)))
	fatal(err)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	res, err := srv.Client().Do(req)
	fatal(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	fatal(err)
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), kept) {
		t.Fatalf("API: status %d, body %s", res.StatusCode, body)
	}
	got, err := svc.Dossier(ctx, d.ID)
	fatal(err)
	if got.Rev != d.Rev || !slices.Equal(got.Intent.Acceptance, d.Intent.Acceptance) || len(got.Intent.Acceptance) != 1 {
		t.Fatalf("item = %+v", got)
	}
}

func TestSteerBaseRevision(t *testing.T) {
	for args, want := range map[string]domain.Revision{"": 2, " --base-rev 1": 1} {
		op, err := parseOperator(strings.Fields("steer d-1 --scope goal_acceptance --goal Moved" + args))
		if err != nil {
			t.Fatal(err)
		}
		// The item moves before the write: the steer is refused as stale and not sent again.
		l0 := &routeRace{current: domain.Dossier{ID: "d-1", Rev: 2}}
		out, err := op.run(t.Context(), &operator{l0: l0, actor: testActor}, "")
		if err != nil {
			t.Fatal(err)
		}
		if out.data.(steer.Result).Outcome != steer.Stale || !slices.Equal(l0.bases, []domain.Revision{want}) {
			t.Fatalf("%q: revisions %v, result %s", args, l0.bases, out.text)
		}
	}
}

type itemReads struct {
	*routes
	read []domain.ID
}

func (r *itemReads) RecordItemRead(_ context.Context, _ domain.Principal, id domain.ID) error {
	r.read = append(r.read, id)
	return nil
}

func TestShowRecordsWhatASupervisorRead(t *testing.T) {
	for kind, want := range map[domain.PrincipalKind]int{domain.PrincipalL3: 1, domain.PrincipalHuman: 0} {
		reads := &itemReads{routes: &routes{}}
		parsed, err := parseOperator([]string{"show", "id-example"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parsed.run(t.Context(), &operator{l0: reads, actor: domain.Principal{ID: "alice", Kind: kind}, clock: fixedClock{}}, ""); err != nil {
			t.Fatal(err)
		}
		if len(reads.read) != want {
			t.Fatalf("%s: recorded %v", kind, reads.read)
		}
	}
}

func TestOrderNamesReleasedDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, args, want string
		released         map[domain.ID]string
	}{
		{"all released", "order d-1 --at merge --after d-2 --after d-3 --after d-4",
			"d-1: the order holds nothing. No wait for d-2 (cancelled), d-3 (has nothing to merge), d-4 (current delivery already merged)\n",
			map[domain.ID]string{"d-2": "cancelled", "d-3": "has nothing to merge", "d-4": "current delivery already merged"}},
		{"one still waits", "order d-1 --at merge --after d-2 --after d-3",
			"d-1: its merge waits for d-3. No wait for d-2 (already confirmed)\n",
			map[domain.ID]string{"d-2": "already confirmed"}},
		{"start is met", "order d-1 --after d-2",
			"d-1: the order holds nothing. No wait for d-2 (already released)\n",
			map[domain.ID]string{"d-2": "already released"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := parseOperator(strings.Fields(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			s := &operator{l0: &routes{released: tc.released}, actor: testActor}
			result, err := parsed.run(t.Context(), s, "")
			if err != nil || result.text != tc.want {
				t.Fatalf("order output = %q, error = %v, want %q", result.text, err, tc.want)
			}
		})
	}
}
