package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

func declarationFixture(t *testing.T) (Service, *manualClock, domain.Principal, domain.Principal, ReportProbeRequest) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := unwrap(svc.RegisterNode(ctx, alice, RegisterNodeRequest{
		ID: "node", TokenHash: domain.SHA256Hex([]byte("fixture-token")), Runtimes: []string{"test"},
	}))(t)
	report := ReportProbeRequest{NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "model", Cost: ptr(1.0)}}}
	return svc, clock, alice, domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, report
}

func TestStaleDeclarationRemindsOnce(t *testing.T) {
	ctx := t.Context()
	svc, clock, alice, node, report := declarationFixture(t)
	reminders := func() []string { return unwrap(svc.AttentionView(ctx, alice, alice.ID))(t).Reminders }
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	clock.at = clock.at.Add(30 * 24 * time.Hour)
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	equal(t, "reminders at 30 days", len(reminders()), 0)
	clock.at = clock.at.Add(time.Second)
	unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"test"}}))(t)
	unwrap(svc.ReportProbe(ctx, node, report))(t)

	uncosted := report
	uncosted.PoolID, uncosted.ModelCapabilities, uncosted.Models = "uncosted", nil, []string{"model"}
	unwrap(svc.ReportProbe(ctx, node, uncosted))(t)
	want := reminders()
	equal(t, "one reminder per affected pool", len(want), 2)
	equal(t, "repeated reminders are stable", slices.Equal(reminders(), want), true)

	clock.at = clock.at.Add(31 * 24 * time.Hour)
	equal(t, "one reminder when both conditions hold", len(reminders()), 2)
	report.ModelCapabilities[0].Tags = []string{"review"}
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	equal(t, "a declaration edit refreshes only its pool", len(reminders()), 1)
}

func TestProfileProposalNeedsOwnerAcceptance(t *testing.T) {
	ctx := t.Context()
	svc, clock, alice, node, report := declarationFixture(t)
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	l3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	// Decode the proposal payload so this test also runs against older schemas.
	draft := evolution.ProposalDraft{Track: domain.TrackPolicyPack, Layer: domain.LayerRouting,
		Title: "Update model pricing", LadderRung: domain.LadderProbe}
	payload := fmt.Sprintf(`{"declaration_changes":[{"pool_id":%q,"model":"model","tier":%q,"cost":2,"tags":["review"]}]}`,
		report.PoolID, domain.TierHigh)
	check(t, json.Unmarshal([]byte(payload), &draft.Diff))
	submit := func() (domain.Proposal, error) {
		return svc.SubmitProposal(ctx, l3, SubmitProposalRequest{Draft: draft})
	}
	draft.SourceDate = &clock.at
	if _, err := submit(); err == nil {
		t.Fatal("proposal accepted without a source")
	}
	draft.SourceCitation, draft.SourceDate = "https://example.invalid/pricing", nil
	if _, err := submit(); err == nil {
		t.Fatal("proposal accepted without a source date")
	}
	draft.SourceDate = &clock.at
	p := unwrap(submit())(t)
	equal(t, "recorded citation", p.SourceCitation, draft.SourceCitation)
	equal(t, "recorded date", p.SourceDate.Equal(*draft.SourceDate), true)

	approve := ApproveProposalRequest{ProposalID: p.ID}
	for _, actor := range []domain.Principal{l3, bob} {
		_, _, err := svc.ApproveProposal(ctx, actor, approve)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s approval error = %v", actor.Kind, err)
		}
	}
	for _, actor := range []domain.Principal{l3, bob} {
		change := report
		change.ModelCapabilities = []domain.ModelCapability{{Name: "model", Cost: ptr(2.0)}}
		if _, err := svc.ReportProbe(ctx, actor, change); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s probe error = %v", actor.Kind, err)
		}
	}
	snapshot := func() domain.PoolSnapshot { return unwrap(svc.ReportProbe(ctx, node, report))(t) }
	equal(t, "cost before acceptance", *snapshot().ModelCapabilities[0].Cost, 1.0)
	accepted, _, err := svc.ApproveProposal(ctx, alice, approve)
	check(t, err)
	equal(t, "accepted proposal", accepted.State, domain.ProposalPromoted)
	equal(t, "stored citation", accepted.SourceCitation, draft.SourceCitation)
	equal(t, "stored date", accepted.SourceDate.Equal(*draft.SourceDate), true)
	model := snapshot().ModelCapabilities[0]
	equal(t, "approved cost survives an old probe", *model.Cost, 2.0)
	equal(t, "approved tier", model.Tier, domain.TierHigh)
	equal(t, "approved tags", slices.Equal(model.Tags, []string{"review"}), true)

	report.ModelCapabilities = []domain.ModelCapability{model}
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	report.ModelCapabilities[0].Cost = ptr(3.0)
	equal(t, "a later owner declaration can replace an acknowledged edit", *snapshot().ModelCapabilities[0].Cost, 3.0)
}
