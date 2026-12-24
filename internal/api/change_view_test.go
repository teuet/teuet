package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// TestDetailChangeFieldAndViewerWithholdsPatch verifies Requirement 3:
// DossierView exposes the single "change" field with closeout, areas, tests, docs, totals,
// and patch_ref/patch_url fetchable through the existing signed CAS URL path for humans;
// for viewer principals, patch_ref/patch_url and patch/doc contents are withheld while
// areas, counts, and closeout remain readable.
func TestDetailChangeFieldAndViewerWithholdsPatch(t *testing.T) {
	testDetailChangeFieldAndViewerWithholdsPatch(t, false)
}

func TestS3PatchReadsThroughArtifactAPI(t *testing.T) {
	testDetailChangeFieldAndViewerWithholdsPatch(t, true)
}

func testDetailChangeFieldAndViewerWithholdsPatch(t *testing.T, useS3 bool) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(dir, "ledger.sqlite"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	signingSecret := []byte("test-signing-secret-for-change-view")
	clock := testClock(func() time.Time { return testTime })

	var blob cas.Store
	if useS3 {
		var objects sync.Map
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPut:
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read object", http.StatusBadRequest)
					return
				}
				objects.Store(r.URL.Path, body)
			case http.MethodGet:
				body, ok := objects.Load(r.URL.Path)
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(body.([]byte))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		t.Cleanup(endpoint.Close)
		blob, err = cas.NewS3(cas.S3Config{
			Endpoint: endpoint.URL, Bucket: "artifacts", UsePathStyle: true,
			AccessKeyID: "fixture-access", SecretAccessKey: "fixture-signing-key", Clock: clock,
		})
	} else {
		blob, err = cas.NewLocal(cas.LocalConfig{
			Root:          filepath.Join(dir, "cas"),
			BaseURL:       "http://127.0.0.1",
			SigningSecret: signingSecret,
			Clock:         clock,
		})
	}
	if err != nil {
		t.Fatalf("new CAS: %v", err)
	}

	seq := 0
	ids := testIDs(func() domain.ID { seq++; return domain.ID(fmt.Sprintf("chg-%04d", seq)) })
	cfg := kernel.Config{}
	cfg.CAS = blob
	svc := kernel.New(db, clock, ids, cfg, steer.New(ids), work.New(ids))

	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	ownerRaw, ownerHash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{Principal: owner, Owner: owner.ID, TokenHash: ownerHash}); err != nil {
		t.Fatal(err)
	}
	viewer := domain.Principal{ID: "viewer-1", Kind: domain.PrincipalViewer}
	viewerRaw, viewerHash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, owner, kernel.IssueTokenRequest{Principal: viewer, Owner: viewer.ID, TokenHash: viewerHash}); err != nil {
		t.Fatal(err)
	}

	obj, err := svc.CreateObjective(ctx, owner, "Objective", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, owner, obj.ID, "Result")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := svc.RegisterRepository(ctx, owner, filepath.Join(dir, "checkout"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
		Intent: domain.IntentDraft{Goal: "Expose delivery change summary"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Store commit, patch, and design doc artifacts in CAS.
	commitArt, err := blob.Put(ctx, domain.ArtifactCommit, 1, "evidence", []byte("0123456789abcdef0123456789abcdef01234567\n"))
	if err != nil {
		t.Fatal(err)
	}
	patchContent := "diff --git a/internal/dispatch/scheduler.go b/internal/dispatch/scheduler.go\n--- a/internal/dispatch/scheduler.go\n+++ b/internal/dispatch/scheduler.go\n@@ -1,1 +1,2 @@\n+added line\n"
	patchArt, err := blob.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte(patchContent))
	if err != nil {
		t.Fatal(err)
	}
	designDocContent := "# Private Design Note\nInternal architecture details.\n"
	designArt, err := blob.Put(ctx, domain.ArtifactDesign, 1, "evidence", []byte(designDocContent))
	if err != nil {
		t.Fatal(err)
	}

	run := testutil.SeedRun(t, db, d, domain.RunWorker, "chg-node", clock.Now())
	runActor := domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}
	if _, err := svc.RecordReceipt(ctx, runActor, kernel.RunReceipt{
		RunID:          run.ID,
		LeaseEpoch:     run.LeaseEpoch,
		Outcome:        domain.RunSucceeded,
		Artifacts:      []domain.Artifact{commitArt, patchArt, designArt},
		DeliverySHA256: &commitArt.SHA256,
		Approach:       "Changed: Exposed delivery change summary on dossier detail.\nDecision: Reused signed CAS download URLs.\nEvidence: TestDetailChangeFieldAndViewerWithholdsPatch.\nRisk: none",
		FileStats: []domain.FileStat{
			{Path: "internal/dispatch/scheduler.go", Added: 81, Deleted: 12},
			{Path: "internal/dispatch/brief_approach_test.go", Added: 10, Deleted: 2, Tests: []string{"TestWorkerBriefAsksForApproachSection"}},
			{Path: "docs/design.md", Added: 25, Deleted: 0},
		},
		Cost:      ptr(0.0),
		CostBasis: ptr(domain.BasisMeasured),
	}); err != nil {
		t.Fatalf("RecordReceipt: %v", err)
	}

	// Construct HTTP server backed by the same CAS and signing secret.
	srv := newTestServer(t, Config{
		Service:       svc,
		CAS:           blob,
		SigningSecret: signingSecret,
		Clock:         clock,
	})
	handler := srv.Handler(TransportHTTP)

	// 1. Human reads GET /api/v1/views/dossiers/{id}: gets full change summary + patch_ref + signed patch_url.
	humanRes := hit(handler, "GET", "/api/v1/views/dossiers/"+string(d.ID), ownerRaw, "")
	if humanRes.Code != http.StatusOK {
		t.Fatalf("human GET dossier = %d: %s", humanRes.Code, humanRes.Body)
	}
	var humanView domain.DossierView
	if err := json.Unmarshal(humanRes.Body.Bytes(), &humanView); err != nil {
		t.Fatalf("decode human DossierView: %v", err)
	}
	if humanView.Change == nil {
		t.Fatal("human DossierView.Change is nil")
	}
	if humanView.Change.Closeout == nil || humanView.Change.Closeout.Changed != "Exposed delivery change summary on dossier detail." {
		t.Fatalf("human Change.Closeout = %+v", humanView.Change.Closeout)
	}
	if humanView.Change.Totals == nil || humanView.Change.Totals.Files != 3 || humanView.Change.Totals.Added != 116 || humanView.Change.Totals.Deleted != 14 {
		t.Fatalf("human Change.Totals = %+v", humanView.Change.Totals)
	}
	if len(humanView.Change.Areas) != 2 || humanView.Change.Areas[0].Component != "internal/dispatch" {
		t.Fatalf("human Change.Areas = %+v", humanView.Change.Areas)
	}
	if !slices.Equal(humanView.Change.TestsAdded, []string{"TestWorkerBriefAsksForApproachSection"}) {
		t.Fatalf("human Change.TestsAdded = %v", humanView.Change.TestsAdded)
	}
	if !slices.Equal(humanView.Change.DocsChanged, []string{"docs/design.md"}) {
		t.Fatalf("human Change.DocsChanged = %v", humanView.Change.DocsChanged)
	}
	if humanView.Change.PatchRef != patchArt.SHA256 {
		t.Fatalf("human Change.PatchRef = %q, want %q", humanView.Change.PatchRef, patchArt.SHA256)
	}
	if useS3 {
		// An empty URL makes the UI fetch the patch by digest through the authenticated API.
		if humanView.Change.PatchURL != "" {
			t.Fatalf("S3 Change.PatchURL = %q, want empty", humanView.Change.PatchURL)
		}
	} else {
		if !strings.Contains(humanView.Change.PatchURL, "/api/v1/cas/objects/"+string(patchArt.SHA256)+"?") {
			t.Fatalf("human Change.PatchURL = %q, want signed /api/v1/cas/objects URL", humanView.Change.PatchURL)
		}
		signedPath := strings.TrimPrefix(humanView.Change.PatchURL, "http://127.0.0.1")
		casRes := hit(handler, "GET", signedPath, "", "")
		if casRes.Code != http.StatusOK {
			t.Fatalf("signed CAS GET %s = %d: %s", signedPath, casRes.Code, casRes.Body)
		}
		if !bytes.Contains(casRes.Body.Bytes(), []byte(patchContent)) {
			t.Fatalf("signed CAS GET body did not contain patch content: %q", casRes.Body.String())
		}
	}

	// Human can also fetch patch and design doc via /api/v1/artifacts/{sha256}.
	artPatchRes := hit(handler, "GET", "/api/v1/artifacts/"+string(patchArt.SHA256), ownerRaw, "")
	if artPatchRes.Code != http.StatusOK || !strings.Contains(artPatchRes.Body.String(), "+added line") {
		t.Fatalf("human GET patch artifact = %d: %s", artPatchRes.Code, artPatchRes.Body)
	}
	artDocRes := hit(handler, "GET", "/api/v1/artifacts/"+string(designArt.SHA256), ownerRaw, "")
	if artDocRes.Code != http.StatusOK || !strings.Contains(artDocRes.Body.String(), "Private Design Note") {
		t.Fatalf("human GET design artifact = %d: %s", artDocRes.Code, artDocRes.Body)
	}

	// 2. Viewer reads GET /api/v1/views/dossiers/{id}: areas/counts/closeout remain, patch_ref/patch_url withheld.
	viewerRes := hit(handler, "GET", "/api/v1/views/dossiers/"+string(d.ID), viewerRaw, "")
	if viewerRes.Code != http.StatusOK {
		t.Fatalf("viewer GET dossier = %d: %s", viewerRes.Code, viewerRes.Body)
	}
	viewerJSON := viewerRes.Body.String()
	if strings.Contains(viewerJSON, `"patch_ref"`) || strings.Contains(viewerJSON, `"patch_url"`) {
		t.Fatalf("viewer dossier JSON leaked patch_ref or patch_url: %s", viewerJSON)
	}
	var viewerView domain.DossierView
	if err := json.Unmarshal(viewerRes.Body.Bytes(), &viewerView); err != nil {
		t.Fatalf("decode viewer DossierView: %v", err)
	}
	if viewerView.Change == nil {
		t.Fatal("viewer DossierView.Change is nil")
	}
	if viewerView.Change.PatchRef != "" || viewerView.Change.PatchURL != "" {
		t.Fatalf("viewer Change leaked patch fields: ref=%q url=%q", viewerView.Change.PatchRef, viewerView.Change.PatchURL)
	}
	if viewerView.Change.Closeout == nil || viewerView.Change.Closeout.Changed != "Exposed delivery change summary on dossier detail." {
		t.Fatalf("viewer Change.Closeout lost closeout: %+v", viewerView.Change.Closeout)
	}
	if viewerView.Change.Totals == nil || viewerView.Change.Totals.Files != 3 || viewerView.Change.Totals.Added != 116 {
		t.Fatalf("viewer Change.Totals lost counts: %+v", viewerView.Change.Totals)
	}
	if len(viewerView.Change.Areas) != 2 || viewerView.Change.Areas[0].Component != "internal/dispatch" {
		t.Fatalf("viewer Change.Areas lost areas: %+v", viewerView.Change.Areas)
	}

	// Viewer cannot fetch patch or doc contents from /api/v1/artifacts/{sha256} or unsigned /api/v1/cas/objects/{sha256}.
	for _, path := range []string{
		"/api/v1/artifacts/" + string(patchArt.SHA256),
		"/api/v1/artifacts/" + string(designArt.SHA256),
		"/api/v1/cas/objects/" + string(patchArt.SHA256),
	} {
		res := hit(handler, "GET", path, viewerRaw, "")
		if res.Code != http.StatusForbidden {
			t.Fatalf("viewer GET %s = %d, want 403 Forbidden", path, res.Code)
		}
	}
}
