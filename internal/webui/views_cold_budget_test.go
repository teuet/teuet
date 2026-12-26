package webui_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/webui"
	"github.com/teuet/teuet/internal/work"
)

func TestColdViewsCodeInTwoRoundTrips(t *testing.T) {
	mock := newGovMockState()
	for _, tc := range []struct{ view, ready string }{
		{"work", ".w-row a.w-title"},
		{"activity", ".feed-entry"},
		{"fleet", `.fleet:has(.fleet-cost[data-mode="value"]) .fleet-band-name`},
		{"insights", `.insights-body [data-view=efficiency] [data-objective-id="obj-1"]`},
	} {
		t.Run(tc.view, func(t *testing.T) {
			page, cancel := workBrowser(t)
			defer cancel()
			setViewport(t, page, 390, 844, true)
			page.Call(t, "Network.setCacheDisabled", map[string]any{"cacheDisabled": true}, nil)
			perf := os.Getenv("TEUET_PERF") == "1"
			if perf {
				page.Call(t, "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
				page.Call(t, "Network.emulateNetworkConditions", map[string]any{
					"offline": false, "latency": 150,
					"downloadThroughput": 10_000_000 / 8, "uploadThroughput": 10_000_000 / 8,
				}, nil)
			}
			board := throttleBoard()
			team := liveTeamView(board.AsOf)
			team.CostPerConfirmedItem = domain.Measured(3.40, board.AsOf)
			goals := domain.GoalsView{
				AsOf:       board.AsOf,
				Objectives: []domain.ObjectiveProgress{{Objective: domain.Objective{ID: "obj-1", Title: "Finish work"}}},
				DAG:        []domain.DAGNode{{DossierID: mock.efficiency.DossierCosts[0].DossierID, ObjectiveID: "obj-1"}},
			}
			views := map[string]any{
				"board": board, "team": team, "now": liveNowView(board.AsOf),
				"efficiency": mock.efficiency, "goals": goals,
				"attention": map[string]any{},
			}
			mux := http.NewServeMux()
			mux.Handle("/", webui.Handler())
			mux.HandleFunc("/api/v1/views/{view}", func(w http.ResponseWriter, r *http.Request) {
				gzipIfAccepted(w, r, views[r.PathValue("view")])
			})
			mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{
					"principal": domain.Principal{ID: "alice", Kind: domain.PrincipalViewer},
				}})
			})
			mux.HandleFunc("/api/v1/auth/demo/config", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"demo": false})
			})
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, http.StatusOK, map[string]any{"ok": true})
			})
			page.Call(t, "Security.enable", nil, nil)
			page.Call(t, "Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}, nil)
			srv := httptest.NewUnstartedServer(mux)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()

			start := time.Now()
			page.Navigate(t, srv.URL+"/#/"+tc.view)
			page.WaitSelector(t, tc.ready)
			if perf {
				elapsed := time.Since(start)
				t.Logf("first screen painted in %v", elapsed)
				if elapsed > 2*time.Second {
					t.Errorf("first screen took %v, want at most 2s", elapsed)
				}
			}
			// The navigation and its single script request are two dependent fetches.
			// Count actual requests instead of grouping timestamps into latency bands.
			documents := 0
			for _, request := range page.NetworkRequests(t) {
				if request.URL == srv.URL+"/" {
					documents++
				}
			}
			scripts := page.NetworkRequests(t, ".js", ".mjs")
			if documents != 1 || len(scripts) != 1 || scripts[0].URL != srv.URL+"/startup.js?v="+webui.AssetsVersion() {
				t.Fatalf("first screen fetched %d documents and scripts %v, want one document and the startup bundle", documents, scripts)
			}
			t.Logf("document and %s loaded in two fetches", scripts[0].URL[len(srv.URL):])
		})
	}
}

func TestFirstViewResponsesWithinBudget(t *testing.T) {
	t.Run("startup", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/startup.js?v="+webui.AssetsVersion(), nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		webui.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("startup response: status %d, encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
		}
		t.Logf("%d gzip bytes", rec.Body.Len())
		if rec.Body.Len() > budgetBytes {
			t.Errorf("startup gzip response has %d bytes, want at most %d", rec.Body.Len(), budgetBytes)
		}
	})
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	counted := &firstViewStore{Store: db}
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	seq := 0
	ids := coldIDs(func() domain.ID {
		seq++
		return domain.ID(fmt.Sprintf("entry-%08d", seq))
	})
	svc := kernel.New(counted, coldClock{now}, ids, kernel.Config{}, steer.New(ids), work.New(ids))
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	token, hash, err := api.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: alice, Owner: alice.ID, TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: alice, At: now}
	}
	targets := []domain.RepoTarget{{RepoID: "service"}, {RepoID: "client"}}
	evidence := domain.Artifact{SHA256: domain.Hash(strings.Repeat("e", 64)), Type: domain.ArtifactTestReceipt, SchemaVer: 1, SecretScan: domain.ScanClean}
	if err := db.Update(ctx, func(tx store.Tx) error {
		for _, target := range targets {
			repo := domain.Repository{ID: target.RepoID, Root: filepath.Join(t.TempDir(), string(target.RepoID)), Rev: 1, RegisteredAt: now}
			if err := tx.InsertRepository(ctx, repo, event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID)); err != nil {
				return err
			}
		}
		return tx.InsertArtifact(ctx, evidence, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(evidence.SHA256)))
	}); err != nil {
		t.Fatal(err)
	}
	verifyRuns := make(map[domain.ID]domain.ID, liveItems)
	for i := range liveObjectives {
		obj, err := svc.CreateObjective(ctx, alice, fmt.Sprintf("Objective %d", i+1), i+1)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, fmt.Sprintf("Result %d", i+1))
		if err != nil {
			t.Fatal(err)
		}
		for j := range liveItems / liveObjectives {
			repoCount := j % 4
			fastForward := repoCount == 3
			if fastForward {
				repoCount = 1
			}
			d, err := svc.CreateDossier(ctx, alice, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID,
				RepoTargets: targets[:repoCount],
				Intent: domain.IntentDraft{Goal: fmt.Sprintf("Finish work item %d", j+1),
					Acceptance: []domain.Check{{ID: "verify", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}}})
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(ctx, func(tx store.Tx) error {
				return seedConfirmedFirstView(ctx, tx, d, ids, event, evidence.SHA256, verifyRuns, fastForward)
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	server, err := api.NewServer(api.Config{Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler(api.TransportHTTP)
	for _, view := range append([]string{"/api/v1/views/attention"}, webui.FirstScreenViews...) {
		t.Run(filepath.Base(view), func(t *testing.T) {
			counted.perItem = 0
			target := view
			if filepath.Base(view) == "efficiency" {
				target += "?from=2029-12-05T12:00:00Z&to=2030-01-02T12:00:00Z"
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			start := time.Now()
			handler.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("GET %s: status %d, encoding %q", view, rec.Code, rec.Header().Get("Content-Encoding"))
			}
			t.Logf("%d gzip bytes, %d per-item ledger reads, %v server time", rec.Body.Len(), counted.perItem, elapsed)
			if rec.Body.Len() > budgetBytes {
				t.Errorf("gzip response has %d bytes, want at most %d", rec.Body.Len(), budgetBytes)
			}
			if counted.perItem != 0 {
				t.Errorf("%d per-item ledger reads, want zero for this ledger", counted.perItem)
			}
			if os.Getenv("TEUET_PERF") == "1" && elapsed > 300*time.Millisecond {
				t.Errorf("server time %v, want at most 300ms", elapsed)
			}
			if view == "/api/v1/views/board" {
				checkFirstViewVerification(t, rec, verifyRuns)
			}
		})
	}
}

func seedConfirmedFirstView(ctx context.Context, tx store.Tx, d domain.Dossier, ids coldIDs,
	event func(domain.EventKind, domain.EntityKind, domain.ID) domain.AuditRow, evidence domain.Hash,
	verifyRuns map[domain.ID]domain.ID, fastForward bool,
) error {
	now := d.CreatedAt
	deliveredOID := string(domain.SHA256Hex([]byte(d.ID)))[:40]
	_, digest := cas.CommitEnvelope(deliveredOID)
	artifact := domain.Artifact{SHA256: digest, Type: domain.ArtifactCommit, SchemaVer: 1, SecretScan: domain.ScanClean}
	if err := tx.InsertArtifact(ctx, artifact, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(artifact.SHA256))); err != nil {
		return err
	}
	d.Delivery = &domain.Delivery{ArtifactSHA256: artifact.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: now}
	dossierEvent := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		row := event(kind, entity, id)
		row.DossierID = &d.ID
		return row
	}
	outcome := domain.RunSucceeded
	recordRun := func(role domain.RunRole, changes ...domain.FieldChange) (domain.ID, error) {
		id := ids.NewID()
		row := dossierEvent(domain.EventRunLeased, domain.EntityRun, id)
		row.Detail.ArtifactHashes = []domain.Hash{artifact.SHA256}
		row.Detail.Changes = changes
		return id, tx.InsertRun(ctx, domain.Run{ID: id, DossierID: &d.ID, Role: role, Runtime: "fake", NodeID: "node",
			IntentRev: d.Intent.Rev, LeaseEpoch: 1, QueuedAt: now, EndedAt: &now, Outcome: &outcome}, row)
	}
	deliveries := make([]domain.RepositoryDelivery, 0, len(d.RepoTargets))
	for _, target := range d.RepoTargets {
		deliveries = append(deliveries, domain.RepositoryDelivery{RepoID: target.RepoID, CommitSHA256: artifact.SHA256})
	}
	raw, err := json.Marshal(deliveries)
	if err != nil {
		return err
	}
	completed := dossierEvent(domain.EventRunCompleted, domain.EntityRun, ids.NewID())
	completed.Detail.ArtifactHashes = []domain.Hash{artifact.SHA256}
	completed.Detail.Changes = []domain.FieldChange{{Field: "repo_deliveries", After: raw}}
	if err := tx.AppendEvent(ctx, completed); err != nil {
		return err
	}
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitNone
	d.Rev++
	delivered := dossierEvent(domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
	deliveryRev := d.Rev
	delivered.DossierRev = &deliveryRev
	delivered.Detail.ReasonCode = "run_receipt"
	delivered.Detail.ArtifactHashes = []domain.Hash{artifact.SHA256}
	if err := tx.UpdateDossier(ctx, d.Rev-1, d, delivered); err != nil {
		return err
	}
	recordProbe := func(run domain.ID, result domain.VerificationResult) error {
		id := ids.NewID()
		return tx.InsertProbeResult(ctx, domain.ProbeResult{ID: id, DossierID: d.ID, IntentRev: d.Intent.Rev,
			DeliverySHA256: artifact.SHA256, CheckID: d.Intent.Acceptance[0].ID, RunID: run,
			EvidenceSHA256: evidence, Result: result, RecordedAt: now}, dossierEvent(domain.EventProbeRecorded, domain.EntityProbe, id))
	}
	pre, err := recordRun(domain.RunVerifier)
	if err != nil {
		return err
	}
	if err := recordProbe(pre, domain.VerificationPass); err != nil {
		return err
	}
	verifyRuns[d.ID] = pre
	published := make(map[domain.ID]string)
	for _, target := range d.RepoTargets {
		run, err := recordRun(domain.RunMerge)
		if err != nil {
			return err
		}
		ref, oid := "refs/heads/main", deliveredOID
		if len(d.RepoTargets) > 1 {
			ref = merge.RepositoryTarget(target.RepoID, ref)
		} else if !fastForward {
			oid = strings.Repeat("a", 40)
		}
		op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)
		if err := tx.InsertSideEffect(ctx, domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run, LeaseEpoch: 1,
			IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: ref, State: domain.SideEffectCommitted,
			ResultRef: oid, RequestedAt: now, UpdatedAt: now}, dossierEvent(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(op))); err != nil {
			return err
		}
		published[target.RepoID] = oid
	}
	if len(published) > 0 && !fastForward {
		marker, err := json.Marshal(dispatch.PublishedMarker(d, published))
		if err != nil {
			return err
		}
		post, err := recordRun(domain.RunVerifier, domain.FieldChange{Field: "verifier_published_oid", After: marker})
		if err != nil {
			return err
		}
		verifyRuns[d.ID] = post
		if err := recordProbe(post, domain.VerificationPass); err != nil {
			return err
		}
	}
	basis := domain.ConfirmProbe
	d.State, d.ConfirmedAt, d.ConfirmBasis = domain.DossierConfirmed, &now, &basis
	d.Rev++
	confirmed := dossierEvent(domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
	confirmed.DossierRev = &d.Rev
	return tx.UpdateDossier(ctx, d.Rev-1, d, confirmed)
}

func checkFirstViewVerification(t *testing.T, rec *httptest.ResponseRecorder, want map[domain.ID]domain.ID) {
	t.Helper()
	body, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var board domain.BoardView
	if err := json.NewDecoder(body).Decode(&board); err != nil {
		t.Fatal(err)
	}
	verified := 0
	for _, lane := range board.Lanes {
		for _, kr := range lane.KeyResults {
			for _, row := range kr.Rows {
				for _, step := range row.Pipeline {
					if step.Stage != domain.StageVerify {
						continue
					}
					verified++
					if step.Status != domain.PipelinePassed || step.RunID != want[row.DossierID] {
						t.Errorf("dossier %s verify = %s via %s, want passed via %s", row.DossierID, step.Status, step.RunID, want[row.DossierID])
					}
				}
			}
		}
	}
	if verified != len(want) {
		t.Errorf("board has %d verification steps, want %d", verified, len(want))
	}
}

type coldClock struct{ at time.Time }

func (c coldClock) Now() time.Time { return c.at }

type coldIDs func() domain.ID

func (ids coldIDs) NewID() domain.ID { return ids() }

type firstViewStore struct {
	store.Store
	perItem int
}

func (s *firstViewStore) View(ctx context.Context, fn func(store.Reader) error) error {
	return s.Store.View(ctx, func(r store.Reader) error {
		return fn(firstViewReader{Reader: r, perItem: &s.perItem})
	})
}

type firstViewReader struct {
	store.Reader
	perItem *int
}

func (r firstViewReader) ArtifactLinks(ctx context.Context, id domain.ID) ([]domain.ArtifactLink, error) {
	(*r.perItem)++
	return r.Reader.ArtifactLinks(ctx, id)
}

func (r firstViewReader) ProbeResults(ctx context.Context, id domain.ID) ([]domain.ProbeResult, error) {
	(*r.perItem)++
	return r.Reader.ProbeResults(ctx, id)
}

func (r firstViewReader) Verdicts(ctx context.Context, id domain.ID) ([]domain.Verdict, error) {
	(*r.perItem)++
	return r.Reader.Verdicts(ctx, id)
}

func (r firstViewReader) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	if filter.DossierID != nil {
		(*r.perItem)++
	}
	return r.Reader.Audit(ctx, filter)
}

func (r firstViewReader) SideEffects(ctx context.Context, id *domain.ID) ([]domain.SideEffect, error) {
	if id != nil {
		(*r.perItem)++
	}
	return r.Reader.SideEffects(ctx, id)
}

func (r firstViewReader) SideEffect(ctx context.Context, id domain.Hash) (domain.SideEffect, error) {
	(*r.perItem)++
	return r.Reader.SideEffect(ctx, id)
}

func (r firstViewReader) Repository(ctx context.Context, id domain.ID) (domain.Repository, error) {
	(*r.perItem)++
	return r.Reader.Repository(ctx, id)
}

func (r firstViewReader) Runs(ctx context.Context, id *domain.ID) ([]domain.Run, error) {
	if id != nil {
		(*r.perItem)++
	}
	return r.Reader.Runs(ctx, id)
}
