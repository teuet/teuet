package api

import (
	"fmt"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

// Errors found after closing go back into the item: the live supervisor of its owner may report a
// defect and reopen it, the supervisor of somebody else may do neither (SPEC §3.2).
func TestOwnersSupervisorReportsDefectOnClosedItem(t *testing.T) {
	f := newBaselineFixture(t)
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	if _, err := f.svc.UpsertMember(ctx, f.owner, kernel.UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	const own, other = "alice-l3-token", "bob-l3-token"
	issue := func(owner domain.Principal, raw string) domain.PrincipalToken {
		token, err := f.svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{
			Owner: owner.ID, Principal: domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}, TokenHash: TokenHash(raw),
		})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	ownToken := issue(f.owner, own)
	issue(bob, other)

	id := f.deliverRun("")
	d, err := f.svc.Dossier(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	f.approveDelivery(d)
	if _, err := f.svc.RecordVerdict(ctx, f.owner, kernel.VerdictRequest{
		DossierID: id, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "approve",
	}); err != nil {
		t.Fatal(err)
	}

	h := newTestServer(t, Config{Service: f.svc}).Handler(TransportHTTP)
	defect := fmt.Sprintf(`{"dossier_id":%q}`, id)
	reopen := fmt.Sprintf(`{"dossier_id":%q,"reason":"wrong result","evidence":["file.go:1"]}`, id)
	post := func(who, path, token, body string, want int) {
		t.Helper()
		if res := hit(h, "POST", path, token, body); res.Code != want {
			t.Fatalf("%s: POST %s = %d %s, want %d", who, path, res.Code, res.Body, want)
		}
	}
	reopenPath := "/api/v1/dossiers/" + string(id) + "/reopen"
	post("other supervisor", "/api/v1/defects", other, defect, 403)
	post("other supervisor", reopenPath, other, reopen, 403)
	post("owner's supervisor", "/api/v1/defects", own, defect, 200)
	rows, err := f.svc.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventDefectReported}})
	if err != nil || len(rows) != 1 || rows[0].Actor != ownToken.Principal {
		t.Fatalf("defect events = %+v, err = %v; want one by the owner's supervisor", rows, err)
	}
	post("owner's supervisor", reopenPath, own, reopen, 200)

	if err := f.svc.RevokeToken(ctx, f.owner, ownToken.ID); err != nil {
		t.Fatal(err)
	}
	post("revoked supervisor", "/api/v1/defects", own, defect, 401)
}

func (f *baselineFixture) approveDelivery(d domain.Dossier) {
	f.t.Helper()
	run := testutil.SeedRun(f.t, f.db, d, domain.RunReviewer, "baseline-node", testTime)
	log := domain.Artifact{SHA256: domain.SHA256Hex([]byte("review")), Type: domain.ArtifactLog, SchemaVer: 1, Size: 6, RetentionClass: "evidence", SecretScan: domain.ScanClean}
	log.CASRef = "cas:sha256:" + string(log.SHA256)
	if _, err := f.svc.RecordReceipt(f.t.Context(), domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}, kernel.RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{log},
		Review: &kernel.ReviewDisposition{ArtifactSHA256: d.Delivery.ArtifactSHA256, Decision: domain.DecisionApprove},
	}); err != nil {
		f.t.Fatal(err)
	}
}
