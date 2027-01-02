package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/testutil/testcmd"
	"github.com/teuet/teuet/internal/work"
)

func TestItemOwnershipAndAuthority(t *testing.T) {
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceSup := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	bobSup := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	unregisteredSup := domain.Principal{ID: "stranger-l3", Kind: domain.PrincipalL3}

	setup := func(t *testing.T) (*fixture, domain.Dossier, domain.KeyResult, domain.PrincipalToken) {
		t.Helper()
		f := newFixture(t)
		s := f.svc.(*service)
		s.steering = steer.New(s.ids)
		s.intake = work.New(s.ids)
		for _, m := range []domain.ID{alice.ID, bob.ID} {
			unwrap(f.svc.UpsertMember(ctx, domain.Principal{ID: m, Kind: domain.PrincipalHuman}, UpsertMemberRequest{MemberID: m, Timezone: "UTC"}))(t)
		}
		aliceTok := unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
			Owner: alice.ID, Principal: aliceSup, TokenHash: domain.SHA256Hex([]byte("alice-l3-tok")),
		}))(t)
		unwrap(f.svc.IssueToken(ctx, bob, IssueTokenRequest{
			Owner: bob.ID, Principal: bobSup, TokenHash: domain.SHA256Hex([]byte("bob-l3-tok")),
		}))(t)
		kr2 := unwrap(f.svc.CreateKeyResult(ctx, alice, f.kr.ObjectiveID, "Second KR"))(t)
		draft := f.draft()
		draft.Owner = alice.ID
		d := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
		return f, d, kr2, aliceTok
	}

	t.Run("every item-changing command by a stranger is refused with nothing written", func(t *testing.T) {
		f, d, kr2, _ := setup(t)
		draft2 := f.draft()
		draft2.Owner = alice.ID
		upstream := unwrap(f.svc.CreateDossier(ctx, alice, draft2))(t)
		draftFold := f.draft()
		draftFold.Owner = alice.ID
		cancelled := unwrap(f.svc.CreateDossier(ctx, alice, draftFold))(t)
		unwrap(f.svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: cancelled.ID, BaseRev: &cancelled.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
		}))(t)
		cancelled = f.dossier(cancelled.ID)

		// Seed a parked item so reactivate is also exercised.
		draftPark := f.draft()
		draftPark.Owner = alice.ID
		parked := unwrap(f.svc.CreateDossier(ctx, alice, draftPark))(t)
		unwrap(f.svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: parked.ID, BaseRev: &parked.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
			Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "hold"}},
		}))(t)
		parked = f.dossier(parked.ID)

		strangers := []struct {
			name  string
			actor domain.Principal
		}{
			{"other human", bob},
			{"other supervisor", bobSup},
			{"unregistered supervisor", unregisteredSup},
		}

		for _, st := range strangers {
			t.Run(st.name, func(t *testing.T) {
				beforeEvents := len(f.db.tx.events)
				beforeRev := f.dossier(d.ID).Rev
				cases := []struct {
					name string
					call func() error
				}{
					{"steer goal_acceptance", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, BaseRev: &beforeRev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
							Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "hijack"}},
						})
						return err
					}},
					{"steer approach", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, BaseRev: &beforeRev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
							Payload: domain.SteerPayload{Approach: ptr("hijack")},
						})
						return err
					}},
					{"steer priority", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, BaseRev: &beforeRev, Kind: domain.SteerStateMutating, Scope: domain.SteerPriority,
							Payload: domain.SteerPayload{Priority: ptr(1)},
						})
						return err
					}},
					{"steer park", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, BaseRev: &beforeRev, Kind: domain.SteerStateMutating, Scope: domain.SteerPark,
							Payload: domain.SteerPayload{Park: &domain.ParkReason{Text: "hijack"}},
						})
						return err
					}},
					{"steer cancel", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, BaseRev: &beforeRev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
						})
						return err
					}},
					{"steer reactivate", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: parked.ID, BaseRev: &parked.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerReactivate,
						})
						return err
					}},
					{"steer decision", func() error {
						_, err := f.svc.ApplySteer(ctx, st.actor, steer.Request{
							DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
							Payload: domain.SteerPayload{Note: ptr("unauthorized decision"), Decision: true},
						})
						return err
					}},
					{"order", func() error {
						_, err := f.svc.SetDependencies(ctx, st.actor, d.ID, beforeRev, domain.Order{After: []domain.ID{upstream.ID}})
						return err
					}},
					{"limit on key result", func() error {
						return f.svc.SetRunLimit(ctx, st.actor, f.kr.ID, ptr(1), domain.Setting{})
					}},
					{"first", func() error {
						_, err := f.svc.SetFirst(ctx, st.actor, d.ID, domain.Setting{})
						return err
					}},
					{"title", func() error {
						_, err := f.svc.RetitleDossier(ctx, st.actor, d.ID, "New title")
						return err
					}},
					{"due date", func() error {
						due := "2030-01-10"
						_, err := f.svc.RetitleDossier(ctx, st.actor, d.ID, "", domain.GoalFields{DueOn: &due, Reason: "date"})
						return err
					}},
					{"move", func() error {
						_, err := f.svc.MoveDossier(ctx, st.actor, d.ID, beforeRev, kr2.ID)
						return err
					}},
					{"fold", func() error {
						_, err := f.svc.FoldDossier(ctx, st.actor, cancelled.ID, cancelled.Rev, d.ID)
						return err
					}},
				}
				for _, tc := range cases {
					err := tc.call()
					if !errors.Is(err, ErrForbidden) {
						t.Errorf("%s by %s: err = %v, want ErrForbidden", tc.name, st.name, err)
						continue
					}
					if !strings.Contains(err.Error(), string(alice.ID)) || !strings.Contains(err.Error(), "teuet ask request") {
						t.Errorf("%s by %s: err %q must name owner %q and `teuet ask request`", tc.name, st.name, err, alice.ID)
					}
				}
				equal(t, "nothing written", len(f.db.tx.events), beforeEvents)
				equal(t, "revision unchanged", f.dossier(d.ID).Rev, beforeRev)
			})
		}
	})

	t.Run("owner supervisor may change item until token is revoked", func(t *testing.T) {
		f, d, kr2, aliceTok := setup(t)
		res := unwrap(f.svc.ApplySteer(ctx, aliceSup, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: ptr("supervisor approach")},
		}))(t)
		equal(t, "supervisor steer applied", res.Outcome, steer.Applied)
		unwrap(f.svc.RetitleDossier(ctx, aliceSup, d.ID, "Supervisor title"))(t)
		due := "2030-02-15"
		dated := unwrap(f.svc.RetitleDossier(ctx, aliceSup, d.ID, "", domain.GoalFields{DueOn: &due, Reason: "supervisor schedule"}))(t)
		equal(t, "supervisor set due date", dated.DueOn, due)
		unwrap(f.svc.SetFirst(ctx, aliceSup, d.ID, domain.Setting{Reason: "urgent"}))(t)
		check(t, f.svc.SetRunLimit(ctx, aliceSup, f.kr.ID, ptr(2), domain.Setting{Reason: "cap"}))
		unwrap(f.svc.MoveDossier(ctx, aliceSup, d.ID, f.dossier(d.ID).Rev, kr2.ID))(t)

		check(t, f.svc.RevokeToken(ctx, alice, aliceTok.ID))
		beforeEvents := len(f.db.tx.events)
		_, err := f.svc.AuthenticateToken(ctx, aliceTok.TokenHash)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("revoked supervisor err = %v, want ErrForbidden", err)
		}
		equal(t, "nothing written after revoke", len(f.db.tx.events), beforeEvents)
	})

	t.Run("owner human may edit due date while hosted L3 is on duty", func(t *testing.T) {
		f, d, _, _ := setup(t)
		unwrap(f.svc.SwitchL3(ctx, alice, L3SwitchRequest{
			Mode: domain.L3Hosted, Runtime: "alpha", ExpectedEpoch: ptr(int64(0)),
		}))(t)

		due := "2030-03-20"
		dated := unwrap(f.svc.RetitleDossier(ctx, alice, d.ID, "", domain.GoalFields{DueOn: &due, Reason: "human schedule"}))(t)
		equal(t, "human owner edited due date while hosted L3 on duty", dated.DueOn, due)

		// Title-only edit by human without session proof still respects hosted L3 on duty.
		if _, err := f.svc.RetitleDossier(ctx, alice, d.ID, "Human title"); !errors.Is(err, ErrStaleEpoch) {
			t.Fatalf("human title-only edit while hosted L3 on duty err = %v, want ErrStaleEpoch", err)
		}
		// L3 due-date edit still requires planning proof.
		due2 := "2030-03-25"
		if _, err := f.svc.RetitleDossier(ctx, aliceSup, d.ID, "", domain.GoalFields{DueOn: &due2, Reason: "unproven L3"}); !errors.Is(err, ErrStaleEpoch) {
			t.Fatalf("L3 due-date edit without proof err = %v, want ErrStaleEpoch", err)
		}
		// Stranger human due-date edit is still refused by the ownership gate.
		if _, err := f.svc.RetitleDossier(ctx, bob, d.ID, "", domain.GoalFields{DueOn: &due2, Reason: "stranger date"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("stranger human due-date edit err = %v, want ErrForbidden", err)
		}
	})

	t.Run("cross-owner dependency works", func(t *testing.T) {
		f, d, _, _ := setup(t)
		bobDraft := f.draft()
		bobDraft.Owner = bob.ID
		bobItem := unwrap(f.svc.CreateDossier(ctx, bob, bobDraft))(t)
		ordered := unwrap(f.svc.SetDependencies(ctx, bob, bobItem.ID, bobItem.Rev, domain.Order{After: []domain.ID{d.ID}}))(t)
		equal(t, "bob item depends on alice item", ordered.DependsOn[0], d.ID)
	})

	insert := func(t *testing.T, f *fixture, fn func(command) error) {
		t.Helper()
		check(t, fn(command{s: f.svc.(*service), ctx: ctx, tx: &f.db.tx, actor: l0, at: f.clock.at}))
	}
	// Each gate returns the call of one actor on fresh state of alice's.
	humans := []domain.Principal{bob}
	everyone := []domain.Principal{bob, bobSup, unregisteredSup}
	mine := []domain.Principal{alice, aliceSup}
	machine := func(t *testing.T, f *fixture, id, member domain.ID) domain.Principal {
		t.Helper()
		unwrap(f.svc.RegisterNode(ctx, domain.Principal{ID: member, Kind: domain.PrincipalHuman}, RegisterNodeRequest{
			ID: id, Owner: member, TokenHash: domain.SHA256Hex([]byte(id)), Runtimes: []string{"fake"},
		}))(t)
		return domain.Principal{ID: id, Kind: domain.PrincipalNode}
	}
	limit := func(scope domain.ID) func(*testing.T, *fixture, domain.Dossier) func(domain.Principal) error {
		return func(t *testing.T, f *fixture, _ domain.Dossier) func(domain.Principal) error {
			node := machine(t, f, "alice-node", alice.ID)
			unwrap(f.svc.ReportProbe(ctx, node, ReportProbeRequest{PoolID: "pool-a", NodeID: node.ID, Runtime: "fake", OK: true}))(t)
			return func(actor domain.Principal) error {
				return f.svc.SetRunLimit(ctx, actor, scope, ptr(1), domain.Setting{Reason: "busy"})
			}
		}
	}
	for _, gate := range []struct {
		name              string
		strangers, allows []domain.Principal
		prepare           func(*testing.T, *fixture, domain.Dossier) func(domain.Principal) error
	}{
		{"filing for a member", humans, mine, func(t *testing.T, f *fixture, _ domain.Dossier) func(domain.Principal) error {
			draft := f.draft()
			draft.Owner = alice.ID
			return func(actor domain.Principal) error {
				_, err := f.svc.CreateDossier(ctx, actor, draft)
				return err
			}
		}},
		{"a verdict, in person or relayed", everyone, mine, func(t *testing.T, f *fixture, d domain.Dossier) func(domain.Principal) error {
			f.svc.(*service).cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
			d = f.deliver(d)
			return func(actor domain.Principal) error {
				req := verdict(d, "reject-"+string(actor.ID), domain.DecisionReject)
				if actor.Kind == domain.PrincipalL3 {
					req.Provenance, req.OnBehalfOf = domain.VerdictHumanRelayed, &actor.ID
					req.SourceMsgID, req.Quote = "message", "Send it back"
				}
				_, err := f.svc.RecordVerdict(ctx, actor, req)
				if errors.Is(err, ErrForbidden) {
					equal(t, "work stays delivered", f.dossier(d.ID).State, domain.DossierDelivered)
				}
				return err
			}
		}},
		{"a decision on an audit finding", everyone, mine, func(t *testing.T, f *fixture, d domain.Dossier) func(domain.Principal) error {
			run := f.start(d, domain.RunAuditor)
			finding := domain.AuditFinding{
				ID: "finding", DossierID: d.ID, AuditorRunID: run.ID, Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
				EvidenceRefs: []string{"x"}, EvidenceHash: domain.SHA256Hex([]byte("x")), DedupeKey: "k", RecommendedAction: "Trim scope",
				Scope: "s", ShardKey: "s", PolicyPackVer: "p", State: domain.FindingOpen, Addressee: alice.ID, CreatedAt: f.clock.at,
			}
			insert(t, f, func(c command) error {
				return c.tx.InsertAuditFinding(ctx, finding, c.event(domain.EventFindingOpened, domain.EntityFinding, finding.ID, &d.ID))
			})
			return func(actor domain.Principal) error {
				_, err := f.svc.DecideFinding(ctx, actor, DecideFindingRequest{FindingID: finding.ID, Action: domain.FindingActed, ScheduleRework: true})
				return err
			}
		}},
		{"an ask that parks on timeout", []domain.Principal{bob, bobSup}, mine, func(_ *testing.T, f *fixture, d domain.Dossier) func(domain.Principal) error {
			return func(actor domain.Principal) error {
				_, err := f.svc.OpenAsk(ctx, actor, AskRequest{
					Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{d.ID}, Question: "Stop?",
					Options: []string{"yes", "no"}, TimeoutDefault: domain.TimeoutPark,
				})
				return err
			}
		}},
		{"l2 off", everyone, mine, func(_ *testing.T, f *fixture, d domain.Dossier) func(domain.Principal) error {
			return func(actor domain.Principal) error {
				return f.svc.SwitchL2(ctx, actor, d.ID, false, domain.Setting{Reason: "mine"})
			}
		}},
		{"limit on a machine", everyone, mine, limit("node/alice-node")},
		{"limit on a runtime", everyone, mine, limit("fake")},
	} {
		t.Run(gate.name, func(t *testing.T) {
			for _, allowed := range gate.allows {
				f, d, _, _ := setup(t)
				call := gate.prepare(t, f, d)
				before := len(f.db.tx.events)
				for _, stranger := range gate.strangers {
					err := call(stranger)
					if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "owned by alice; ask them with `teuet ") {
						t.Fatalf("%s %s: err = %v, want a refusal naming alice", stranger.Kind, stranger.ID, err)
					}
				}
				// A refused relayed verdict keeps the audit row of the refusal.
				for _, ev := range f.db.tx.events[before:] {
					equal(t, "written by a refusal", ev.Kind, domain.EventVerdictRejectedProvenance)
				}
				if err := call(allowed); err != nil {
					t.Fatalf("%s %s: %v", allowed.Kind, allowed.ID, err)
				}
			}
		})
	}

	t.Run("a grant or a transfer lets another member through", func(t *testing.T) {
		f, d, _, _ := setup(t)
		delivered := f.deliver(d)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{GranteeID: bob.ID, Scope: "verdict:reject"}))(t)
		req := verdict(delivered, "granted", domain.DecisionReject)
		req.Provenance, req.GrantRef = domain.VerdictL3Delegated, string(grant.ID)
		unwrap(f.svc.RecordVerdict(ctx, bobSup, req))(t)

		unwrap(f.svc.TransferDossier(ctx, alice, d.ID, bob.ID, "bob continues"))(t)
		unwrap(f.svc.SetFirst(ctx, bob, d.ID, domain.Setting{Reason: "mine now"}))(t)
	})

	t.Run("the space owner passes in person while no other member's machine runs the item", func(t *testing.T) {
		f, d, _, _ := setup(t)
		if _, err := f.svc.SetFirst(ctx, domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}, d.ID, domain.Setting{Reason: "x"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("space owner's supervisor: err = %v, want forbidden", err)
		}
		unwrap(f.svc.SetFirst(ctx, owner, d.ID, domain.Setting{Reason: "urgent"}))(t)
		machine(t, f, "alice-node", alice.ID)
		testutil.SeedRun(t, f.backingStore(), f.dossier(d.ID), domain.RunWorker, "alice-node", f.clock.at)
		if _, err := f.svc.SetFirst(ctx, owner, d.ID, domain.Setting{Reason: "urgent"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("space owner over a run on alice's machine: err = %v, want forbidden", err)
		}
	})

	t.Run("person and their supervisor from the same base revision", func(t *testing.T) {
		f, d, _, _ := setup(t)
		baseRev := d.Rev
		first := unwrap(f.svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: d.ID, BaseRev: &baseRev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: ptr("alice approach")},
		}))(t)
		equal(t, "owner applies", first.Outcome, steer.Applied)

		stale := unwrap(f.svc.ApplySteer(ctx, aliceSup, steer.Request{
			DossierID: d.ID, BaseRev: &baseRev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: ptr("supervisor stale")},
		}))(t)
		equal(t, "supervisor stale from same base", stale.Outcome, steer.Stale)
		equal(t, "stale reports current rev", stale.CurrentRev, first.CurrentRev)
		if len(stale.Delta) == 0 {
			t.Fatal("stale response omitted intervening delta")
		}

		// Rebased to current rev, supervisor's steer applies and notifies the person.
		next := unwrap(f.svc.ApplySteer(ctx, aliceSup, steer.Request{
			DossierID: d.ID, BaseRev: &stale.CurrentRev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
			Payload: domain.SteerPayload{Approach: ptr("supervisor rebased")},
		}))(t)
		equal(t, "rebased supervisor steer applied", next.Outcome, steer.Applied)
		notified := false
		for _, ev := range f.db.tx.events {
			if ev.Kind == domain.EventSteerOverrideNotified && ev.EntityID == next.Steer.ID {
				notified = true
			}
		}
		equal(t, "owner notified of supervisor change", notified, true)
	})

	t.Run("token issuance and invite join enforce member ownership", func(t *testing.T) {
		f, d, _, _ := setup(t)
		beforeEvents := len(f.db.tx.events)
		beforeTokens := len(f.db.tx.tokens)

		// bob cannot issue an L3 token or a human token for alice.
		if _, err := f.svc.IssueToken(ctx, bob, IssueTokenRequest{
			Owner: alice.ID, Principal: aliceSup,
			TokenHash: domain.SHA256Hex([]byte("forged-l3-tok")),
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("bob issuing L3 token for alice: err = %v, want ErrForbidden", err)
		}
		if _, err := f.svc.IssueToken(ctx, bob, IssueTokenRequest{
			Owner: alice.ID, Principal: alice,
			TokenHash: domain.SHA256Hex([]byte("forged-human-tok")),
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("bob issuing human token for alice: err = %v, want ErrForbidden", err)
		}
		// bob cannot call Join directly as himself for alice.
		if _, err := f.svc.Join(ctx, bob, JoinRequest{
			MemberID: alice.ID, Timezone: "UTC", HumanTokenHash: domain.SHA256Hex([]byte("direct-join-alice")),
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("bob calling Join for alice: err = %v, want ErrForbidden", err)
		}
		equal(t, "nothing written on refused token/join", len(f.db.tx.events), beforeEvents)
		equal(t, "no tokens written", len(f.db.tx.tokens), beforeTokens)

		// bob cannot invite an existing member (alice) to take her over.
		if _, err := f.svc.IssueToken(ctx, bob, IssueTokenRequest{
			Owner: alice.ID, Principal: bob, TokenHash: domain.SHA256Hex([]byte("bad-invite-alice")),
			Scope: domain.TokenScope{InviteOnly: true},
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("bob inviting existing member alice: err = %v, want ErrConflict", err)
		}
		equal(t, "nothing written on refused invitation", len(f.db.tx.events), beforeEvents)

		// alice issuing her own L3 token works and that L3 may change her item.
		newSup := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
		unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
			Owner: alice.ID, Principal: newSup, TokenHash: domain.SHA256Hex([]byte("alice-l3-own-tok")),
		}))(t)
		unwrap(f.svc.RetitleDossier(ctx, newSup, d.ID, "Own L3 title"))(t)

		// Inviting and joining a brand-new member still works.
		invite := unwrap(f.svc.IssueToken(ctx, bob, IssueTokenRequest{
			Owner: "carol", Principal: bob, TokenHash: domain.SHA256Hex([]byte("carol-invite")),
			Scope: domain.TokenScope{InviteOnly: true},
		}))(t)
		inviteAuth := unwrap(f.svc.AuthenticateToken(ctx, invite.TokenHash))(t)
		joined := unwrap(f.svc.Join(ctx, inviteAuth.Principal, JoinRequest{
			MemberID: "carol", Timezone: "UTC", HumanTokenHash: domain.SHA256Hex([]byte("carol-human")),
		}))(t)
		equal(t, "new member joined", joined.Member.ID, domain.ID("carol"))
	})

	t.Run("okr prune --apply enforces ownership across all items", func(t *testing.T) {
		db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
		t.Cleanup(func() { check(t, db.Close()) })
		clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
		ids := &sequentialIDs{}
		svc := New(db, clock, ids, Config{}, steer.New(ids), nil)
		unwrap(svc.IssueToken(ctx, alice, IssueTokenRequest{Owner: alice.ID, Principal: aliceSup, TokenHash: domain.SHA256Hex([]byte("alice-l3-prune"))}))(t)
		unwrap(svc.IssueToken(ctx, bob, IssueTokenRequest{Owner: bob.ID, Principal: bobSup, TokenHash: domain.SHA256Hex([]byte("bob-l3-prune"))}))(t)

		obj := unwrap(svc.CreateObjective(ctx, alice, "Prune ownership", 1))(t)
		krAlice := unwrap(svc.CreateKeyResult(ctx, alice, obj.ID, "Alice closed KR"))(t)
		dAlice := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: krAlice.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Alice cancelled item"},
		}))(t)
		runAlice := testutil.SeedRun(t, db, dAlice, domain.RunWorker, "node", clock.at)
		unwrap(svc.RecordReceipt(ctx, actorFor(runAlice), bundleReceipt(t, runAlice, string(runAlice.ID))))(t)
		dAlice = unwrap(svc.Dossier(ctx, dAlice.ID))(t)
		unwrap(svc.ApplySteer(ctx, alice, steer.Request{
			DossierID: dAlice.ID, BaseRev: &dAlice.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
		}))(t)
		check(t, svc.SetKeyResultClosed(ctx, alice, krAlice.ID, true, ""))

		// Preview stays readable to a stranger.
		preview := unwrap(svc.OKRPrune(ctx, bob, false))(t)
		equal(t, "preview shows closed KR", len(preview.Removed), 1)

		// Apply by stranger or stranger's supervisor is refused; item, run, and evidence stay present.
		for _, actor := range []domain.Principal{bob, bobSup} {
			_, err := svc.OKRPrune(ctx, actor, true)
			if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), string(alice.ID)) || !strings.Contains(err.Error(), "teuet ask request") {
				t.Fatalf("prune by %s: err = %v, want ErrForbidden naming alice and teuet ask request", actor.ID, err)
			}
		}
		view := unwrap(svc.DossierView(ctx, dAlice.ID))(t)
		equal(t, "run preserved", len(view.Runs), 1)
		equal(t, "evidence preserved", len(view.Artifacts) > 0, true)

		// Prune with items of two owners deletes nothing for either owner.
		krBob := unwrap(svc.CreateKeyResult(ctx, bob, obj.ID, "Bob closed KR"))(t)
		dBob := unwrap(svc.CreateDossier(ctx, bob, domain.DossierDraft{
			KRID: krBob.ID, Owner: bob.ID, Intent: domain.IntentDraft{Goal: "Bob cancelled item"},
		}))(t)
		unwrap(svc.ApplySteer(ctx, bob, steer.Request{
			DossierID: dBob.ID, BaseRev: &dBob.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
		}))(t)
		check(t, svc.SetKeyResultClosed(ctx, bob, krBob.ID, true, ""))

		for _, tc := range []struct {
			actor domain.Principal
			want  domain.ID
		}{{bob, alice.ID}} {
			_, err := svc.OKRPrune(ctx, tc.actor, true)
			if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), string(tc.want)) || !strings.Contains(err.Error(), "teuet ask request") {
				t.Fatalf("mixed-owner prune by %s: err = %v, want ErrForbidden naming %s", tc.actor.ID, err, tc.want)
			}
			// Neither item was deleted.
			unwrap(svc.Dossier(ctx, dAlice.ID))(t)
			unwrap(svc.Dossier(ctx, dBob.ID))(t)
		}

		// Reopen bob's KR so only alice's KR is prunable; alice's supervisor may prune it.
		check(t, svc.SetKeyResultClosed(ctx, bob, krBob.ID, false, ""))
		applied := unwrap(svc.OKRPrune(ctx, aliceSup, true))(t)
		equal(t, "supervisor pruned alice KR", applied.Applied && len(applied.Removed) == 1, true)
		if _, err := svc.Dossier(ctx, dAlice.ID); err == nil {
			t.Fatal("alice cancelled item should be deleted after prune")
		}

		// Close bob's KR again; bob (owner) may prune his own KR.
		check(t, svc.SetKeyResultClosed(ctx, bob, krBob.ID, true, ""))
		appliedBob := unwrap(svc.OKRPrune(ctx, bob, true))(t)
		equal(t, "owner pruned bob KR", appliedBob.Applied && len(appliedBob.Removed) == 1, true)
	})
}

func TestStrangerRemarkIsolatedFromWorkerAndBrief(t *testing.T) {
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceSup := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}

	svc, _, kr, node, nodeActor := newSteerReachFixture(t, time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC))
	s := svc.(*service)
	var pushed []string
	s.cfg.Notifier = func(_ context.Context, _ domain.InboxTier, message string) (bool, string, error) {
		pushed = append(pushed, message)
		return true, "", nil
	}
	unwrap(svc.UpsertMember(ctx, alice, UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}))(t)
	unwrap(svc.UpsertMember(ctx, bob, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}))(t)
	aliceTok := unwrap(svc.IssueToken(ctx, alice, IssueTokenRequest{
		Owner: alice.ID, Principal: aliceSup, TokenHash: domain.SHA256Hex([]byte("alice-l3-remark")),
	}))(t)
	bobSup := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	unwrap(svc.IssueToken(ctx, bob, IssueTokenRequest{
		Owner: bob.ID, Principal: bobSup, TokenHash: domain.SHA256Hex([]byte("bob-l3-remark")),
	}))(t)

	// 1. With a running worker and a supervisor: remark never reaches worker or next brief,
	// wakes supervisor's WaitInbox once, and does not push directly to alice.
	d := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Build parser"},
	}))(t)
	check(t, svc.Sweep(ctx))
	pull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "worker leased", pull.Leased, true)

	var cursor int64
	if rows := unwrap(svc.Outbox(ctx, 0, 500))(t); len(rows) > 0 {
		cursor = rows[len(rows)-1].Cursor
	}

	const secretRemark = "bob-stranger-remark-never-in-brief"
	const secondLiveRemark = "bob-second-remark-same-item"
	pushed = nil
	res := unwrap(svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(secretRemark)},
	}))(t)
	equal(t, "remark recorded", res.Outcome, steer.Applied)
	equal(t, "remark author", res.Steer.Author, bob)
	equal(t, "remark marked", res.Steer.Payload.Remark, true)
	equal(t, "remark never live", res.Steer.Live, false)
	equal(t, "remark has no target run", res.Steer.TargetRunID == nil, true)
	unwrap(svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(secondLiveRemark)},
	}))(t)

	// Running worker gets no live message.
	live := unwrap(svc.LiveMessages(ctx, nodeActor, LiveMessagesRequest{NodeID: node.ID, RunIDs: []domain.ID{pull.Run.ID}}))(t)
	equal(t, "running worker gets no remark", len(live.Messages[pull.Run.ID]), 0)

	// Supervisor gets one WaitNotice per remark with text, author, handle, and time; owner is not pushed.
	waitCtx, cancel := context.WithTimeout(ctx, testcmd.WaitTimeout)
	defer cancel()
	if _, err := svc.WaitInbox(waitCtx, bobSup, WaitInboxRequest{Owner: alice.ID, Cursor: cursor}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stranger supervisor wait for alice err = %v, want ErrForbidden", err)
	}
	bobWaitCtx, bobWaitCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer bobWaitCancel()
	bobWoke := unwrap(svc.WaitInbox(bobWaitCtx, bobSup, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "stranger supervisor gets no remark notices", bobWoke.TimedOut && len(bobWoke.Notices) == 0, true)

	woke := unwrap(svc.WaitInbox(waitCtx, aliceSup, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "two remarks count as two", woke.Count, 2)
	equal(t, "two remark notices", len(woke.Notices), 2)
	equal(t, "first notice kind", woke.Notices[0].Kind, "remark")
	equal(t, "first notice dossier", woke.Notices[0].DossierID, d.ID)
	equal(t, "first notice handle", woke.Notices[0].Handle, d.Handle.Handle)
	equal(t, "first notice author", woke.Notices[0].Author, bob)
	equal(t, "first notice text", woke.Notices[0].Text, secretRemark)
	equal(t, "second notice text", woke.Notices[1].Text, secondLiveRemark)
	equal(t, "second notice author", woke.Notices[1].Author, bob)
	equal(t, "owner not pushed while supervisor exists", len(pushed), 0)

	// Second wait from the returned cursor does not repeat the remarks.
	repeatCtx, repeatCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer repeatCancel()
	repeat := unwrap(svc.WaitInbox(repeatCtx, aliceSup, WaitInboxRequest{Cursor: woke.Cursor}))(t)
	equal(t, "second wait timed out with no repeat", repeat.TimedOut && repeat.Count == 0, true)

	// A remark on a finished item is returned with its text even though it has no active status line.
	dDone := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Finished item"},
	}))(t)
	unwrap(svc.ApplySteer(ctx, alice, steer.Request{
		DossierID: dDone.ID, BaseRev: &dDone.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
	}))(t)
	var doneCursor int64
	if rows := unwrap(svc.Outbox(ctx, 0, 500))(t); len(rows) > 0 {
		doneCursor = rows[len(rows)-1].Cursor
	}
	const finishedRemark = "bob-remark-on-finished-item"
	unwrap(svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: dDone.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: ptr(finishedRemark)},
	}))(t)
	doneWoke := unwrap(svc.WaitInbox(waitCtx, aliceSup, WaitInboxRequest{Cursor: doneCursor}))(t)
	equal(t, "finished item remark count", doneWoke.Count, 1)
	equal(t, "finished item notice len", len(doneWoke.Notices), 1)
	equal(t, "finished item notice text", doneWoke.Notices[0].Text, finishedRemark)
	equal(t, "finished item notice author", doneWoke.Notices[0].Author, bob)
	equal(t, "finished item notice handle", doneWoke.Notices[0].Handle, dDone.Handle.Handle)

	// Next brief must not include the stranger's remark, even after a rework.
	cur := unwrap(svc.Dossier(ctx, d.ID))(t)
	unwrap(svc.ApplySteer(ctx, alice, steer.Request{
		DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerApproach,
		Payload: domain.SteerPayload{Approach: ptr("New approach")},
	}))(t)
	check(t, svc.Sweep(ctx))
	nextPull := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "next worker leased", nextPull.Leased, true)
	if strings.Contains(nextPull.Brief, secretRemark) {
		t.Fatalf("stranger remark leaked into next brief: %s", nextPull.Brief)
	}

	// 2. Without a running worker and without a supervisor: owner is told directly,
	// and the remark still never enters the next brief.
	check(t, svc.RevokeToken(ctx, alice, aliceTok.ID))
	d2 := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Build formatter"},
	}))(t)
	const secondRemark = "bob-second-remark-no-supervisor"
	pushed = nil
	res2 := unwrap(svc.ApplySteer(ctx, bob, steer.Request{
		DossierID: d2.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
		Payload: domain.SteerPayload{Note: ptr(secondRemark)},
	}))(t)
	equal(t, "second remark recorded", res2.Steer.Payload.Remark, true)
	equal(t, "owner pushed once without supervisor", len(pushed), 1)
	if !strings.Contains(pushed[0], secondRemark) {
		t.Fatalf("owner push %q missing remark", pushed[0])
	}
	check(t, svc.Sweep(ctx))
	pull2 := unwrap(svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	equal(t, "second item leased", pull2.Leased, true)
	if strings.Contains(pull2.Brief, secondRemark) {
		t.Fatalf("stranger remark leaked into brief of idle item: %s", pull2.Brief)
	}
}

func TestTransferKeepsUntransferredItemsQuestionWithItsOwner(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	bob := domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}))(t)
	first, second := f.create(), f.create()
	ask := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{first.ID, second.ID},
		RootCauseKey: "rollout:format", Question: "Which format should we use?", Options: []string{"compact", "expanded"},
	}))(t)
	unwrap(f.svc.TransferDossier(ctx, owner, first.ID, bob.ID, "Bob owns the first rollout"))(t)

	kept := unwrap(f.svc.Ask(ctx, ask.ID))(t)
	equal(t, "retained addressee", kept.Addressee, owner.ID)
	equal(t, "retained links", slices.Equal(kept.DossierIDs, []domain.ID{second.ID}), true)
	asks := unwrap(f.db.tx.Asks(ctx, &first.ID))(t)
	equal(t, "one question for the transferred item", len(asks), 1)
	split := asks[0]
	equal(t, "separate question", split.ID != ask.ID, true)
	equal(t, "new addressee", split.Addressee, bob.ID)
	equal(t, "transferred link", slices.Equal(split.DossierIDs, []domain.ID{first.ID}), true)
	equal(t, "question", split.Question, ask.Question)
	equal(t, "deadline", split.Deadline, ask.Deadline)
	rows := unwrap(f.svc.Audit(ctx, store.AuditFilter{EntityID: &split.ID, Kinds: []domain.EventKind{domain.EventAskOpened}}))(t)
	equal(t, "one opening event", len(rows), 1)
	equal(t, "history names the original question", slices.Contains(rows[0].Detail.RelatedIDs, ask.ID), true)

	answered := unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "compact"}))(t)
	equal(t, "retained answer", *answered.AnswerOption, "compact")
	equal(t, "separate question still open", unwrap(f.svc.Ask(ctx, split.ID))(t).State, domain.AskOpen)
	answered = unwrap(f.svc.AnswerAsk(ctx, bob, AskAnswer{AskID: split.ID, Option: "expanded"}))(t)
	equal(t, "transferred answer", *answered.AnswerOption, "expanded")
}

func TestTransferMovesTimedOutQuestions(t *testing.T) {
	ctx := t.Context()
	bob := domain.Principal{Kind: domain.PrincipalHuman, ID: "bob"}
	for _, shared := range []bool{false, true} {
		f := newFixture(t)
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}))(t)
		items := []domain.ID{f.create().ID}
		if shared {
			items = append(items, f.create().ID)
		}
		ask := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
			Kind: domain.AskProductTradeoff, DossierIDs: items, Question: "Which format?", Options: []string{"compact", "expanded"},
		}))(t)
		f.clock.at = ask.Deadline
		check(t, f.svc.Sweep(ctx))
		equal(t, "timed out", unwrap(f.svc.Ask(ctx, ask.ID))(t).State, domain.AskTimedOut)
		unwrap(f.svc.TransferDossier(ctx, owner, items[0], bob.ID, "bob continues"))(t)

		moved := unwrap(f.db.tx.Asks(ctx, &items[0]))(t)
		equal(t, "one question on the transferred item", len(moved), 1)
		equal(t, "new addressee", moved[0].Addressee, bob.ID)
		if _, err := f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: moved[0].ID, Option: "compact"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("shared=%v: former owner answers: err = %v, want forbidden", shared, err)
		}
		unwrap(f.svc.AnswerAsk(ctx, bob, AskAnswer{AskID: moved[0].ID, Option: "expanded"}))(t)
	}
}

func TestTransferDossier(t *testing.T) {
	ctx := t.Context()
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	aliceSup := domain.Principal{ID: "alice", Kind: domain.PrincipalL3}
	bobSup := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}

	f := newFixture(t)
	s := f.svc.(*service)
	var pushed []string
	s.cfg.Notifier = func(_ context.Context, _ domain.InboxTier, message string) (bool, string, error) {
		pushed = append(pushed, message)
		return true, "", nil
	}
	for _, m := range []domain.ID{alice.ID, bob.ID} {
		unwrap(f.svc.UpsertMember(ctx, domain.Principal{ID: m, Kind: domain.PrincipalHuman}, UpsertMemberRequest{MemberID: m, Timezone: "UTC"}))(t)
	}
	unwrap(f.svc.IssueToken(ctx, alice, IssueTokenRequest{
		Owner: alice.ID, Principal: aliceSup, TokenHash: domain.SHA256Hex([]byte("alice-l3-tr")),
	}))(t)
	unwrap(f.svc.IssueToken(ctx, bob, IssueTokenRequest{
		Owner: bob.ID, Principal: bobSup, TokenHash: domain.SHA256Hex([]byte("bob-l3-tr")),
	}))(t)

	// Seed a running item owned by alice with an active worker run, run token, and an open Ask.
	draft := f.draft()
	draft.Owner = alice.ID
	d := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
	run := f.start(d, domain.RunWorker)
	runHash := domain.SHA256Hex([]byte("active-worker-run-tok"))
	issueRunToken(t, f.svc, IssueTokenRequest{
		Owner:     alice.ID,
		Principal: domain.Principal{ID: run.ID, Kind: domain.PrincipalRun},
		TokenHash: runHash,
		Scope:     domain.TokenScope{RunID: &run.ID, DossierID: &d.ID, LeaseEpoch: &run.LeaseEpoch},
	})
	ask := unwrap(f.svc.OpenAsk(ctx, alice, AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: alice.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Keep streaming?", Options: []string{"yes", "no"},
	}))(t)

	// 1. Supervisor transfer is refused; another human while owner is in team is refused.
	for _, actor := range []domain.Principal{aliceSup, bobSup, bob} {
		_, err := f.svc.TransferDossier(ctx, actor, d.ID, bob.ID, "take over")
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("transfer by %s err = %v, want ErrForbidden", actor.ID, err)
		}
	}

	// 2. Owner transfers running item to bob.
	cursor := waitCursor(t, f)
	moved := unwrap(f.svc.TransferDossier(ctx, alice, d.ID, bob.ID, "moving to bob"))(t)
	equal(t, "new owner", moved.Owner, bob.ID)
	equal(t, "state stays running", moved.State, domain.DossierRunning)

	// The active run stays; a run token of the former owner stops working.
	stillRunning := unwrap(f.db.tx.Run(ctx, run.ID))(t)
	equal(t, "run stays active", stillRunning.EndedAt == nil && stillRunning.LeaseEpoch == run.LeaseEpoch, true)
	_, err := f.svc.AuthenticateToken(ctx, runHash)
	wantTeamError(t, err, ErrForbidden)

	// Open question moved to bob.
	movedAsk := unwrap(f.svc.Ask(ctx, ask.ID))(t)
	equal(t, "open ask addressee", movedAsk.Addressee, bob.ID)

	// New owner pushed and their supervisor woken via WaitInbox.
	equal(t, "new owner notified", len(pushed), 1)
	if !strings.Contains(pushed[0], "moving to bob") {
		t.Fatalf("transfer push %q missing reason", pushed[0])
	}
	if _, err := f.svc.WaitInbox(ctx, aliceSup, WaitInboxRequest{Owner: bob.ID, Cursor: cursor}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stranger supervisor wait for bob transfer err = %v, want ErrForbidden", err)
	}
	aliceWaitCtx, aliceWaitCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer aliceWaitCancel()
	aliceWoke := unwrap(f.svc.WaitInbox(aliceWaitCtx, aliceSup, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "former owner supervisor gets no transfer notices", aliceWoke.TimedOut && len(aliceWoke.Notices) == 0, true)

	woke := unwrap(f.svc.WaitInbox(ctx, bobSup, WaitInboxRequest{Cursor: cursor}))(t)
	equal(t, "new owner supervisor woken with transfer notice", len(woke.Notices), 1)
	equal(t, "transfer notice kind", woke.Notices[0].Kind, "transfer")
	equal(t, "transfer notice dossier", woke.Notices[0].DossierID, d.ID)
	equal(t, "transfer notice handle", woke.Notices[0].Handle, moved.Handle.Handle)
	equal(t, "transfer notice author", woke.Notices[0].Author, alice)
	equal(t, "transfer notice reason", woke.Notices[0].Text, "moving to bob")
	repeatCtx, repeatCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer repeatCancel()
	repeat := unwrap(f.svc.WaitInbox(repeatCtx, bobSup, WaitInboxRequest{Cursor: woke.Cursor}))(t)
	equal(t, "second wait does not repeat transfer", repeat.TimedOut && repeat.Count == 0, true)

	// 3. Owner who left the team (not in team_members): any human member can transfer their item.
	leftDraft := f.draft()
	leftDraft.Owner = "charlie" // never registered / no longer in team_members
	leftItem := unwrap(f.svc.CreateDossier(ctx, domain.Principal{ID: "charlie", Kind: domain.PrincipalHuman}, leftDraft))(t)
	// Supervisor still refused even when owner left.
	if _, err := f.svc.TransferDossier(ctx, bobSup, leftItem.ID, bob.ID, "take over"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("supervisor transfer of departed owner err = %v, want ErrForbidden", err)
	}
	taken := unwrap(f.svc.TransferDossier(ctx, bob, leftItem.ID, alice.ID, "charlie left the team"))(t)
	equal(t, "departed owner item transferred", taken.Owner, alice.ID)
}

// TestMemberScopedViews checks what each member reads (SPEC §14.1): their own decisions, the unnamed
// ones only as the space owner, and their own item lines unless they ask for all.
func TestMemberScopedViews(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	items := map[domain.ID]domain.ID{}
	for _, m := range []domain.Principal{alice, bob} {
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: m.ID, Timezone: "UTC"}))(t)
		draft := f.draft()
		draft.Owner = m.ID
		items[m.ID] = unwrap(f.svc.CreateDossier(ctx, m, draft))(t).ID
	}
	ask := unwrap(f.svc.OpenAsk(ctx, alice, AskRequest{Kind: domain.AskProductTradeoff, Addressee: alice.ID,
		DossierIDs: []domain.ID{items[alice.ID]}, RootCauseKey: "k1", Question: "Ship?", Options: []string{"yes", "no"}}))(t)
	unnamed := domain.Ask{ID: "ask-unnamed", Kind: domain.AskProductTradeoff, Question: "Budget?", Options: []string{"raise", "hold"},
		Deadline: f.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: f.clock.at}
	put(&f.db.tx.asks, unnamed.ID, unnamed)

	decisions := func(member domain.ID) []domain.ID {
		view := unwrap(f.svc.AttentionView(ctx, domain.Principal{ID: member, Kind: domain.PrincipalL3}, member))(t)
		var refs []domain.ID
		for _, line := range append(view.Owner, view.L3...) {
			refs = append(refs, line.Ref)
		}
		return refs
	}
	equal(t, "a member's supervisor sees their decision", slices.Contains(decisions(alice.ID), ask.ID), true)
	equal(t, "another member's supervisor does not", slices.Contains(decisions(bob.ID), ask.ID), false)
	equal(t, "an unnamed decision is the space owner's", slices.Contains(decisions(owner.ID), unnamed.ID), true)
	equal(t, "and nobody else's", slices.Contains(decisions(bob.ID), unnamed.ID), false)

	listed := func(view domain.NowView) []domain.ID {
		var ids []domain.ID
		for _, line := range view.Status {
			if line.DossierID != "" {
				ids = append(ids, line.DossierID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	every := []domain.ID{items[alice.ID], items[bob.ID]}
	slices.Sort(every)
	equal(t, "own items by default", slices.Equal(listed(unwrap(f.svc.Now(ctx, bob.ID))(t)), []domain.ID{items[bob.ID]}), true)
	equal(t, "all shows everything", slices.Equal(listed(unwrap(f.svc.NowAll(ctx, bob.ID))(t)), every), true)
}

// TestNowInboxHidesAnotherMembersDecisions checks that the inbox of Now, with all or without,
// holds no question of another member and an unnamed one only for the space owner (SPEC §14.1).
func TestNowInboxHidesAnotherMembersDecisions(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: alice.ID, Timezone: "UTC"}))(t)
	draft := f.draft()
	draft.Owner = alice.ID
	item := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
	ask := unwrap(f.svc.OpenAsk(ctx, alice, AskRequest{Kind: domain.AskProductTradeoff, Addressee: alice.ID,
		DossierIDs: []domain.ID{item.ID}, RootCauseKey: "k1", Question: "Ship?", Options: []string{"yes", "no"}}))(t)
	unnamed := domain.Ask{ID: "ask-unnamed", Kind: domain.AskProductTradeoff, Question: "Budget?", Options: []string{"raise", "hold"},
		RootCauseKey: "k2", Deadline: f.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: f.clock.at}
	put(&f.db.tx.asks, unnamed.ID, unnamed)

	has := func(view domain.NowView, id domain.ID) bool {
		return slices.ContainsFunc(*view.Inbox.Value, func(g domain.InboxGroup) bool {
			return slices.ContainsFunc(g.Asks, func(a domain.Ask) bool { return a.ID == id })
		})
	}
	equal(t, "a member's own question", has(unwrap(f.svc.Now(ctx, alice.ID))(t), ask.ID), true)
	equal(t, "another's question", has(unwrap(f.svc.Now(ctx, owner.ID))(t), ask.ID), false)
	equal(t, "another's question with all", has(unwrap(f.svc.NowAll(ctx, owner.ID))(t), ask.ID), false)
	equal(t, "an unnamed question for the space owner", has(unwrap(f.svc.Now(ctx, owner.ID))(t), unnamed.ID), true)
	equal(t, "and for nobody else", has(unwrap(f.svc.NowAll(ctx, alice.ID))(t), unnamed.ID), false)
	equal(t, "not even as an empty group", slices.ContainsFunc(*unwrap(f.svc.NowAll(ctx, alice.ID))(t).Inbox.Value,
		func(g domain.InboxGroup) bool { return g.RootCauseKey == unnamed.RootCauseKey }), false)
}
