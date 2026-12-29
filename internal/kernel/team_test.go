package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

var teamL3 = domain.Principal{ID: "l3-session", Kind: domain.PrincipalL3}

func wantTeamError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func TestKernelJoinConsumesOnlyTheAuthenticatedInvite(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	invite := func(key string) domain.PrincipalToken {
		return unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
			Principal: owner, Owner: "teammate", TokenHash: domain.SHA256Hex([]byte(key)), Scope: domain.TokenScope{InviteOnly: true},
		}))(t)
	}
	first, other := invite("first"), invite("other")
	auth := unwrap(f.svc.AuthenticateToken(ctx, first.TokenHash))(t)
	equal(t, "invite credential ID", auth.TokenID, first.ID)
	_, err := f.svc.CreateObjective(ctx, auth.Principal, "Forbidden", 1)
	wantTeamError(t, err, ErrForbidden)
	l3Hash := domain.SHA256Hex([]byte("joined L3"))
	nodeHash := domain.SHA256Hex([]byte("joined node"))
	req := JoinRequest{
		MemberID: "teammate", Timezone: "Asia/Tokyo", HumanTokenHash: domain.SHA256Hex([]byte("joined human")),
		L3TokenHash: &l3Hash,
		Node:        &RegisterNodeRequest{ID: "team-node", TokenHash: nodeHash, Runtimes: []string{"runtime"}},
	}
	f.db.tx.genomes = map[domain.GenomeTrack]domain.GenomeVersion{
		domain.TrackRouterState: {Track: domain.TrackRouterState, Version: 1, Label: "router-v1"},
		domain.TrackPolicyPack:  {Track: domain.TrackPolicyPack, Version: 2, Label: "policy-v2"},
	}
	f.db.failOn = domain.EventNodeRegistered
	_, err = f.svc.Join(ctx, auth.Principal, req)
	if err == nil {
		t.Fatal("failed node write committed onboarding")
	}
	equal(t, "rolled back member", len(f.db.tx.members), 0)
	equal(t, "rolled back issued tokens", len(f.db.tx.tokens), 2)
	equal(t, "rolled back invite revocation", f.db.tx.tokens[first.ID].RevokedAt, nil)

	f.db.failOn = ""
	result := unwrap(f.svc.Join(ctx, auth.Principal, req))(t)
	equal(t, "inherited policy", result.ActivePolicy.Label, "policy-v2")
	equal(t, "node quota sharing", result.Node.QuotaSharing, domain.QuotaOwnOnly)
	equal(t, "member timezone", result.Member.Timezone, "Asia/Tokyo")
	nodeAuth := unwrap(f.svc.AuthenticateToken(ctx, nodeHash))(t)
	equal(t, "legacy node principal", nodeAuth.Principal, domain.Principal{ID: result.Node.ID, Kind: domain.PrincipalNode})
	equal(t, "supervisor principal", unwrap(f.svc.AuthenticateToken(ctx, l3Hash))(t).Principal, domain.Principal{ID: "teammate", Kind: domain.PrincipalL3})
	_, err = f.svc.Join(ctx, auth.Principal, req)
	wantTeamError(t, err, ErrInvitationUsed)
	_, err = f.svc.AuthenticateToken(ctx, first.TokenHash)
	wantTeamError(t, err, ErrInvitationUsed)
	unwrap(f.svc.AuthenticateToken(ctx, other.TokenHash))(t)
	check(t, f.svc.RevokeToken(ctx, owner, other.ID))
	_, err = f.svc.AuthenticateToken(ctx, other.TokenHash)
	wantTeamError(t, err, ErrForbidden)
	if errors.Is(err, ErrInvitationUsed) {
		t.Fatal("a revoked invitation was reported as used")
	}
	expiry := utc(f.clock.at).Add(time.Minute)
	expiring := unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: owner, Owner: "new-member", TokenHash: domain.SHA256Hex([]byte("expiring")),
		Scope: domain.TokenScope{InviteOnly: true}, ExpiresAt: &expiry,
	}))(t)
	f.clock.at = expiry
	_, err = f.svc.AuthenticateToken(ctx, expiring.TokenHash)
	wantTeamError(t, err, ErrInvitationExpired)

	serialized := unwrap(json.Marshal(result))(t)
	for _, hash := range []domain.Hash{req.HumanTokenHash, l3Hash, nodeHash} {
		if strings.Contains(string(serialized), string(hash)) {
			t.Fatal("onboarding response exposed a token hash")
		}
	}
}

func TestKernelAuthenticateTokenFencesRunAndRevokedNodeCredentials(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	run := f.start(d, domain.RunWorker)
	req := IssueTokenRequest{Principal: actorFor(run), Owner: d.Owner, TokenHash: domain.SHA256Hex([]byte("run credential")),
		Scope: domain.TokenScope{DossierID: &d.ID, RunID: &run.ID, LeaseEpoch: &run.LeaseEpoch}}
	unwrap(f.svc.IssueToken(ctx, owner, req))(t)
	equal(t, "scoped run", unwrap(f.svc.AuthenticateToken(ctx, req.TokenHash))(t).Principal, actorFor(run))
	f.steer(f.dossier(d.ID), domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Kind: domain.ParkSteer, Text: "Pause the run"}})
	_, err := f.svc.AuthenticateToken(ctx, req.TokenHash)
	wantTeamError(t, err, ErrForbidden)

	node := unwrap(f.svc.RegisterNode(ctx, owner, RegisterNodeRequest{TokenHash: domain.SHA256Hex([]byte("node credential"))}))(t)
	token := unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, Owner: node.Owner, TokenHash: node.TokenHash,
	}))(t)
	check(t, f.svc.RevokeToken(ctx, owner, token.ID))
	_, err = f.svc.AuthenticateToken(ctx, node.TokenHash)
	wantTeamError(t, err, ErrForbidden)

	expires := utc(f.clock.at.Add(time.Hour))
	minted := unwrap(f.svc.IssueToken(ctx, owner, IssueTokenRequest{
		Principal: owner, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("expiring credential")), ExpiresAt: &expires,
	}))(t)
	f.clock.at = expires
	_, err = f.svc.AuthenticateToken(ctx, minted.TokenHash)
	wantTeamError(t, err, ErrForbidden)
}

func TestRelayedVerdictVerificationRefusalGuidesSupervisor(t *testing.T) {
	f := newFixture(t)
	s := f.svc.(*service)
	req := verdict(f.deliver(f.create()), "relay-reject", domain.DecisionReject)
	req.Provenance, req.OnBehalfOf = domain.VerdictHumanRelayed, &owner.ID
	req.SourceMsgID, req.Quote = "message-1", "Please reject this delivery"

	for _, tc := range []struct {
		name    string
		failure error
		reason  string
	}{
		{"no verifier", nil, "no message check is set up on this server"},
		{"unsupported message", errors.New("message verification refused: unsupported"), "message verification refused: unsupported"},
		{"verifier failed", ErrForbidden, "the message check failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failure != nil {
				s.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
					return false, tc.failure
				}
				t.Cleanup(func() { s.cfg.VerifyMessage = nil })
			}
			_, err := s.RecordVerdict(t.Context(), teamL3, req)
			wantTeamError(t, err, ErrForbidden)
			if !strings.Contains(err.Error(), tc.reason) ||
				!strings.Contains(err.Error(), "ask the person to record the verdict directly") {
				t.Errorf("refusal = %q, want reason %q and guidance to record the verdict directly", err, tc.reason)
			}
		})
	}
}

func TestKernelRelayedVerdictDenialAndDailyDigest(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)
	d := f.deliver(f.create())
	req := verdict(d, "relay-reject", domain.DecisionReject)
	req.Provenance, req.OnBehalfOf, req.SourceMsgID, req.Quote = domain.VerdictHumanRelayed, &owner.ID,
		"unknown-message", "Please reject this delivery from /home/example/work"
	_, err := f.svc.RecordVerdict(ctx, teamL3, req)
	wantTeamError(t, err, ErrForbidden)
	if !strings.Contains(err.Error(), "no message check is set up on this server") {
		t.Fatalf("no-verifier relayed verdict error = %v, want missing-check reason", err)
	}
	var verified int
	s.cfg.VerifyMessage = func(_ context.Context, human domain.ID, msg, quote string, at time.Time) (bool, error) {
		verified++
		equal(t, "claimed human", human, owner.ID)
		equal(t, "verification time", at, utc(f.clock.at))
		return msg == "verified-message" && quote == "Please reject this delivery from /home/example/work", nil
	}
	_, err = f.svc.RecordVerdict(ctx, teamL3, req)
	wantTeamError(t, err, ErrForbidden)
	if !strings.Contains(err.Error(), "the check did not confirm that this person wrote the quoted message") {
		t.Fatalf("unconfirmed relayed verdict error = %v, want unconfirmed reason", err)
	}
	rejected := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventVerdictRejectedProvenance}}))(t)
	equal(t, "durable provenance rejection", len(rejected), 2)
	req.SourceMsgID = "verified-message"
	v := unwrap(f.svc.RecordVerdict(ctx, teamL3, req))(t)
	equal(t, "relayed rejection state", f.dossier(d.ID).State, domain.DossierRunning)
	equal(t, "retry verdict ID", unwrap(f.svc.RecordVerdict(ctx, teamL3, req))(t).ID, v.ID)
	equal(t, "verifier calls", verified, 2)
	changed := req
	changed.Quote = "edited"
	_, err = f.svc.RecordVerdict(ctx, teamL3, changed)
	wantTeamError(t, err, store.ErrConflict)

	f.svc.(*service).cfg.Notifier = func(context.Context, domain.InboxTier, string) (bool, string, error) {
		return true, "", nil
	}
	check(t, f.svc.Sweep(ctx))
	check(t, f.svc.Sweep(ctx))
	digests := unwrap(f.svc.Digests(ctx, domain.DigestRelayedDaily))(t)
	equal(t, "one digest per day", len(digests), 1)
	equal(t, "digest owner", digests[0].Addressee, owner.ID)
	equal(t, "digest includes verdict", digests[0].ItemCount, 1)
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{MemberID: &owner.ID, DossierID: &d.ID}))(t)
	equal(t, "one relayed verdict", len(team.RelayedVerdicts.Items), 1)
	equal(t, "redacted quote", team.RelayedVerdicts.Items[0].Quote, "Please reject this delivery from [REDACTED_PATH]")
	equal(t, "denial eligible", team.RelayedVerdicts.Items[0].DenyEligible, true)
	_, err = f.svc.DenyVerdict(ctx, domain.Principal{ID: "other", Kind: domain.PrincipalHuman}, DenyVerdictRequest{VerdictID: v.ID})
	wantTeamError(t, err, ErrForbidden)
	unwrap(f.svc.DenyVerdict(ctx, owner, DenyVerdictRequest{VerdictID: v.ID}))(t)
	equal(t, "denial restores delivery", f.dossier(d.ID).State, domain.DossierDelivered)
	unwrap(f.svc.DenyVerdict(ctx, owner, DenyVerdictRequest{VerdictID: v.ID}))(t)
	denials := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventVerdictDenied}}))(t)
	equal(t, "denial replay has one event", len(denials), 1)
}

func TestKernelDelegatedVerdictChecksGrantDecisionAndRevocation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.deliver(f.create())
	grant := unwrap(f.svc.CreateGrant(ctx, owner, CreateGrantRequest{GranteeID: teamL3.ID, Scope: "verdict:reject"}))(t)
	req := verdict(d, "delegated", domain.DecisionApprove)
	req.Provenance, req.GrantRef = domain.VerdictL3Delegated, string(grant.ID)
	_, err := f.svc.RecordVerdict(ctx, teamL3, req)
	wantTeamError(t, err, ErrForbidden)
	req.Decision = domain.DecisionReject
	v := unwrap(f.svc.RecordVerdict(ctx, teamL3, req))(t)
	equal(t, "delegated human", *v.OnBehalfOf, owner.ID)
	check(t, f.svc.RevokeGrant(ctx, owner, grant.ID))
	req.IdempotencyKey = "new-delegated"
	_, err = f.svc.RecordVerdict(ctx, teamL3, req)
	wantTeamError(t, err, ErrForbidden)
	f.clock.at = f.clock.at.Add(domain.RelayedDenyWindow)
	_, err = f.svc.DenyVerdict(ctx, owner, DenyVerdictRequest{VerdictID: v.ID})
	wantTeamError(t, err, ErrForbidden)
}

func TestKernelRelayedApprovalSpotCheckAndConfirmedDenial(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)
	s.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil }
	d := f.deliver(f.create())
	ids := s.ids.(*sequentialIDs)
	// Put the next verdict on a sampled ID without changing the injected ID generator.
	for !sampleRelayedVerdict((&sequentialIDs{seq: ids.seq}).NewID()) {
		ids.NewID()
	}
	req := verdict(d, "relay-approve", domain.DecisionApprove)
	req.Provenance, req.OnBehalfOf, req.SourceMsgID, req.Quote = domain.VerdictHumanRelayed, &owner.ID, "verified", "Approved"
	v := unwrap(f.svc.RecordVerdict(ctx, teamL3, req))(t)
	equal(t, "relayed approval confirms", f.dossier(d.ID).State, domain.DossierConfirmed)
	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	equal(t, "sampled Ask and the landed Key Result", len(brief.Waiting), 2)
	i := slices.IndexFunc(brief.Waiting, func(l domain.StatusLine) bool { return l.Ask != nil })
	equal(t, "sampling awaits confirmation", v.SpotChecked, false)
	unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: brief.Waiting[i].Ref, Option: "confirm"}))(t)
	refreshed := unwrap(f.svc.RecordVerdict(ctx, teamL3, req))(t)
	equal(t, "human confirmed spot-check", refreshed.SpotChecked, true)
	unwrap(f.svc.DenyVerdict(ctx, owner, DenyVerdictRequest{VerdictID: v.ID}))(t)
	equal(t, "terminal dossier stays confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
	defects := unwrap(f.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported}}))(t)
	equal(t, "defect linked to denied verdict", slices.Contains(defects[0].Detail.RelatedIDs, v.ID), true)
}

func TestKernelAskTimeoutRoutesToDeputyOrKeepsWaiting(t *testing.T) {
	for _, deputy := range []*domain.ID{ptr(domain.ID("backup")), nil} {
		name := "no deputy"
		if deputy != nil {
			name = "configured deputy"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, DeputyID: deputy}))(t)
			d := f.create()
			deadline := f.clock.at.Add(time.Minute)
			ask := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
				Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, Question: "Authorize the change?",
				Options: []string{"approve", "reject"}, TimeoutDefault: domain.TimeoutRouteToDeputy, Deadline: &deadline,
			}))(t)
			f.clock.at = deadline
			check(t, f.svc.Sweep(ctx))
			expired := unwrap(f.svc.Ask(ctx, ask.ID))(t)
			equal(t, "expired original", expired.State, domain.AskTimedOut)
			equal(t, "no implicit authorization", expired.AnswerOption, nil)
			equal(t, "waiting on Ask", f.dossier(d.ID).WaitingOn, domain.WaitHuman)
			if deputy == nil {
				equal(t, "keep waiting", expired.TimeoutDefault, domain.TimeoutKeepWaiting)
				equal(t, "no successor Ask", len(f.db.tx.asks), 1)
				return
			}
			brief := unwrap(f.svc.L3Brief(ctx, owner, *deputy))(t)
			equal(t, "one successor Ask", len(brief.Waiting), 1)
			next := *brief.Waiting[0].Ask
			equal(t, "new deadline", next.Deadline, utc(deadline).Add(24*time.Hour))
			equal(t, "successor fallback", next.TimeoutDefault, domain.TimeoutKeepWaiting)
			unwrap(f.svc.AnswerAsk(ctx, domain.Principal{ID: *deputy, Kind: domain.PrincipalHuman},
				AskAnswer{AskID: next.ID, Option: "reject"}))(t)
			if got := f.dossier(d.ID).WaitingOn; got == domain.WaitHuman {
				t.Fatalf("answered deputy Ask still blocks the dossier: %s", got)
			}
		})
	}
}

type teamCAS struct {
	cas.Store
	body []byte
	err  error
}

func (c teamCAS) Get(context.Context, domain.Hash) ([]byte, error) { return c.body, c.err }
func (c teamCAS) Verify(context.Context, domain.Artifact) error    { return c.err }

func TestKernelCASVerificationAndRedactedContent(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)
	d := f.create()
	run := f.start(d, domain.RunWorker)
	body := "Receipt from builder.internal in /home/example/repo"
	art := artifact(domain.ArtifactLog, body)
	content, hash := cas.Envelope(art.Type, art.SchemaVer, []byte(body))
	art.Size = int64(len(content))
	req := receipt(run, art)
	req.DeliverySHA256 = nil
	equal(t, "canonical digest", hash, art.SHA256)
	s.cfg.CAS = teamCAS{err: cas.ErrDigestMismatch}
	_, err := f.svc.RecordReceipt(ctx, actorFor(run), req)
	wantTeamError(t, err, cas.ErrDigestMismatch)
	equal(t, "failed CAS verification leaves run open", f.db.tx.runs[run.ID].EndedAt, nil)

	s.cfg.CAS = teamCAS{body: content}
	unwrap(f.svc.RecordReceipt(ctx, actorFor(run), req))(t)
	got, raw, err := f.svc.ArtifactContent(ctx, art.SHA256)
	check(t, err)
	equal(t, "verified artifact metadata", got, art)
	equal(t, "redacted artifact body", string(raw), "Receipt from [REDACTED_HOST] in [REDACTED_PATH]")
	s.cfg.CAS = teamCAS{body: []byte("wrong")}
	_, _, err = f.svc.ArtifactContent(ctx, art.SHA256)
	wantTeamError(t, err, cas.ErrDigestMismatch)
}

func TestKernelSnapshotOmitsInternalEvidence(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	obj := unwrap(f.svc.CreateObjective(ctx, owner, "Release from /srv/project on build.internal", 5))(t)
	kr := unwrap(f.svc.CreateKeyResult(ctx, owner, obj.ID, "Check with admin@example.test"))(t)
	d := f.deliver(f.create())
	note := "internal transcript /home/example/work"
	f.db.tx.steers = []domain.Steer{{
		ID: "projected-steer", DossierID: d.ID, Author: teamL3, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &note},
		CreatedAt: utc(f.clock.at), Disposition: domain.SteerApplied,
	}}
	f.db.tx.genomes = map[domain.GenomeTrack]domain.GenomeVersion{
		domain.TrackPolicyPack: {Label: "policy-v4", PayloadJSON: `{"global_rules":[{"id":"sensitive-rule"}]}`},
	}
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{DossierID: &d.ID}))(t)
	equal(t, "team view steer", team.Steers.Items[0].Summary, "internal transcript [REDACTED_PATH]")
	goals := unwrap(f.svc.GoalsView(ctx))(t)
	hasKR := slices.ContainsFunc(goals.Objectives, func(o domain.ObjectiveProgress) bool {
		return o.Objective.ID == obj.ID && o.KeyResults[0].KeyResult.ID == kr.ID
	})
	equal(t, "goals view KR", hasKR, true)
}

func TestKernelRelaySteerUsesConfiguredVerifier(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	s := f.svc.(*service)
	svc := New(f.db, f.clock, s.ids, Config{
		VerifyMessage: func(_ context.Context, human domain.ID, msg, quote string, at time.Time) (bool, error) {
			return human == owner.ID && msg == "message" && quote == "" && at.Equal(utc(f.clock.at)), nil
		},
	}, nil, nil)
	d := f.create()
	req := steer.Request{
		DossierID: d.ID, OnBehalfOf: &owner.ID, SourceMsgID: "wrong", Kind: domain.SteerAppendOnly,
		Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: ptr("Relayed context")},
	}
	_, err := svc.ApplySteer(ctx, teamL3, req)
	wantTeamError(t, err, ErrForbidden)
	req.SourceMsgID = "message"
	applied := unwrap(svc.ApplySteer(ctx, teamL3, req))(t)
	equal(t, "relayed append-only steer", applied.Outcome, steer.Applied)
}

// TestL3BriefReportsTruncation covers SPEC §7.8, requirement 2: the brief's lists are capped
// at l3BriefTopLimit (count plus top 5), not the fuller briefLimit other reads share.
func TestL3BriefReportsTruncation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i := 0; i < briefLimit; i++ { // the fixture already holds one objective
		unwrap(f.svc.CreateObjective(ctx, owner, "More", 2))(t)
	}
	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	equal(t, "shown objectives", len(brief.Objectives), l3BriefTopLimit)
	equal(t, "objective total", brief.Totals.Objectives.Total, briefLimit+1)
	equal(t, "objectives truncated", brief.Totals.Objectives.HasMore, true)
	equal(t, "empty list total", brief.Totals.Waiting.Total, len(brief.Waiting))
	equal(t, "empty list complete", brief.Totals.Waiting.HasMore, false)
}

func TestRelayedVerdictSurvivesNotifierOutage(t *testing.T) {
	t.Run("without CAS", func(t *testing.T) {
		testRelayedVerdictSurvivesNotifierOutage(t, nil)
	})
	t.Run("with CAS", func(t *testing.T) {
		objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
		testRelayedVerdictSurvivesNotifierOutage(t, objects)
	})
}

func testRelayedVerdictSurvivesNotifierOutage(t *testing.T, objects cas.Store) {
	t.Helper()
	f := newFixture(t)
	f.clock.at = time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)
	s := f.svc.(*service)
	s.cfg.VerifyMessage = func(context.Context, domain.ID, string, string, time.Time) (bool, error) {
		return true, nil
	}
	d := f.deliver(f.create())
	req := verdict(d, "relay-reject", domain.DecisionReject)
	req.Provenance, req.OnBehalfOf = domain.VerdictHumanRelayed, &owner.ID
	req.SourceMsgID, req.Quote = "review-message", "Please reject this delivery"
	v := unwrap(f.svc.RecordVerdict(t.Context(), teamL3, req))(t)
	s.cfg.CAS = objects

	available, attempts, deliveries := false, 0, 0
	s.cfg.Notifier = func(_ context.Context, _ domain.InboxTier, message string) (bool, string, error) {
		if strings.Contains(message, "Verdict "+string(v.ID)+" on dossier ") {
			attempts++
			if available {
				deliveries++
			}
		}
		return available, "offline", nil
	}
	check(t, s.Sweep(t.Context()))
	if attempts != 1 || deliveries != 0 {
		t.Fatalf("first sweep: attempts=%d deliveries=%d", attempts, deliveries)
	}
	available = true
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, s.Sweep(t.Context()))
	if deliveries != 1 {
		t.Fatalf("next daily period: relayed verdict deliveries=%d, want 1 (total attempts=%d)", deliveries, attempts)
	}
	f.clock.at = f.clock.at.Add(24 * time.Hour)
	check(t, s.Sweep(t.Context()))
	equal(t, "delivered verdict is absent from later digests", attempts, 2)
}
