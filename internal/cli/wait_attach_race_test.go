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
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

type waitInboxFunc func(context.Context, kernel.WaitInboxRequest) (domain.WaitInboxResult, error)

func (f waitInboxFunc) WaitInbox(ctx context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
	return f(ctx, req)
}

func TestL3WaitCursorFileExclusive(t *testing.T) {
	cfg := waitConfig{Cursor: -1, CursorFile: filepath.Join(t.TempDir(), "cursor"), Timeout: time.Minute}
	entered, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runL3Wait(t.Context(), cfg, io.Discard, false, waitInboxFunc(func(_ context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
			if req.Cursor == 0 {
				return domain.WaitInboxResult{Cursor: 7, TimedOut: true}, nil
			}
			close(entered)
			<-resume
			return domain.WaitInboxResult{Cursor: 8}, nil
		}))
	}()
	<-entered
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	unexpected := errors.New("second wait reached the server")
	second := cfg
	second.Cursor = 7
	err := runL3Wait(t.Context(), second, io.Discard, false, waitInboxFunc(func(context.Context, kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
		return domain.WaitInboxResult{}, unexpected
	}))
	if err == nil || !strings.Contains(err.Error(), "already in use") || !strings.Contains(err.Error(), cfg.CursorFile) {
		t.Fatalf("second wait error = %v, want cursor file in-use error", err)
	}
}

func TestL3WaitBurstNoLostWake(t *testing.T) {
	const burst = 501
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	clock := fixedClock{}
	now := clock.Now()
	err = db.Update(ctx, func(tx store.Tx) error {
		for i := 0; i < burst; i++ {
			id := domain.ID(fmt.Sprintf("ask-%03d", i))
			ask := domain.Ask{ID: id, Kind: domain.AskFieldAcceptance, Addressee: owner.ID, Question: "Ready?",
				OpenedAt: now, Deadline: now.Add(time.Hour), State: domain.AskOpen, Tier: domain.InboxP1, TimeoutDefault: domain.TimeoutKeepWaiting}
			event := domain.AuditRow{EventID: id, Kind: domain.EventAskOpened, EntityKind: domain.EntityAsk, EntityID: id, Actor: owner, At: now}
			if err := tx.InsertAsk(ctx, ask, event); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := kernel.New(db, clock, localIDs{owner.ID}, kernel.Config{}, nil, nil)
	server, err := api.NewServer(api.Config{Service: svc, LocalOwner: &owner})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler(api.TransportUnix))
	defer httpServer.Close()
	client, err := api.NewClient(api.ClientConfig{BaseURL: httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}

	cfg := waitConfig{Cursor: -1, CursorFile: filepath.Join(t.TempDir(), "cursor"), Timeout: time.Minute}
	seen := make(map[domain.ID]bool)
	for page, wantCount := range []int{500, 1} {
		var stdout bytes.Buffer
		if err := runL3Wait(ctx, cfg, &stdout, true, client); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Asks    []domain.Ask `json:"asks"`
			HasMore bool         `json:"has_more"`
			Count   int          `json:"count"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.HasMore != (page == 0) || result.Count != wantCount || len(result.Asks) != wantCount {
			t.Fatalf("page %d: has_more=%t count=%d asks=%d, want has_more=%t and %d asks",
				page, result.HasMore, result.Count, len(result.Asks), page == 0, wantCount)
		}
		for _, ask := range result.Asks {
			if seen[ask.ID] {
				t.Fatalf("duplicate wake for %s", ask.ID)
			}
			seen[ask.ID] = true
		}
	}
}

func TestL3WaitResumesAfterClosingSummary(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(dir, "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	cfg := waitConfig{Cursor: -1, CursorFile: filepath.Join(dir, "cursor"), Timeout: time.Minute}
	for _, title := range []string{"First item", "Next item"} {
		svc := kernel.New(db, fixedClock{}, localIDs{owner.ID}, kernel.Config{}, nil, nil)
		d, err := svc.CreateDossier(ctx, owner, domain.DossierDraft{Owner: owner.ID, Intent: domain.IntentDraft{Goal: title}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.ApplySteer(ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
		})
		if err != nil {
			t.Fatal(err)
		}

		var stdout bytes.Buffer
		client := waitInboxFunc(func(ctx context.Context, req kernel.WaitInboxRequest) (domain.WaitInboxResult, error) {
			return svc.WaitInbox(ctx, owner, req)
		})
		if err := runL3Wait(ctx, cfg, &stdout, true, client); err != nil {
			t.Fatal(err)
		}
		var result domain.WaitInboxResult
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		closings := 0
		for _, line := range result.Summary {
			if !strings.Contains(line, title+" [") {
				t.Fatalf("summary repeated earlier news: %q", result.Summary)
			}
			if strings.HasPrefix(line, "closed: ") {
				closings++
			}
		}
		if closings != 1 {
			t.Fatalf("summary = %q, want one closing of %q", result.Summary, title)
		}
	}
}

type attachReaderFunc func([]byte) (int, error)

func (f attachReaderFunc) Read(p []byte) (int, error) { return f(p) }

func TestNodeAttachSingleInputHolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("interactive node attach is not yet supported on Windows")
	}
	home := t.TempDir()
	state := filepath.Join(home, stateName)
	if err := os.MkdirAll(filepath.Join(state, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		"active-runs.json":  `[{"run_id":"run-1","dossier_id":"dossier-1"}]`,
		"runs/run-1.stream": "run output\n",
	} {
		if err := os.WriteFile(filepath.Join(state, path), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := nodeAttachConfig{RunID: "run-1"}
	ctx, cancel := context.WithCancel(t.Context())
	entered, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runNodeAttach(ctx, home, clientTarget{}, nil, cfg, attachReaderFunc(func([]byte) (int, error) {
			close(entered)
			<-resume
			return 0, io.EOF
		}), io.Discard, io.Discard)
	}()
	<-entered
	defer func() {
		cancel()
		close(resume)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("first attach: %v", err)
		}
	}()

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	attempted := false
	input := attachReaderFunc(func([]byte) (int, error) {
		attempted = true
		return 0, io.EOF
	})
	var warnings bytes.Buffer
	err := runNodeAttach(ctx2, home, clientTarget{}, nil, cfg, input, attachOutputFunc(func(p []byte) (int, error) {
		if string(p) == "run output\n" {
			cancel2()
		}
		return len(p), nil
	}), &warnings)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second attach did not follow the stream: %v", err)
	}
	if !strings.Contains(warnings.String(), fmt.Sprintf("PID %d", os.Getpid())) || attempted {
		t.Fatalf("second attach read input=%t, warnings=%q, want read-only with holder PID", attempted, &warnings)
	}
}

type attachOutputFunc func([]byte) (int, error)

func (f attachOutputFunc) Write(p []byte) (int, error) { return f(p) }

// A wait whose time runs out while L0 reads the ledger ends as every other wait without news.
func TestL3WaitTimesOutDuringRead(t *testing.T) {
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := domain.Principal{Kind: domain.PrincipalHuman, ID: "alice"}
	svc := kernel.New(db, fixedClock{}, localIDs{owner.ID}, kernel.Config{}, nil, nil)
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	for _, who := range []domain.Principal{owner, {Kind: domain.PrincipalL3, ID: "alice"}} {
		result, err := svc.WaitInbox(ctx, who, kernel.WaitInboxRequest{Cursor: 7})
		if err != nil || !result.TimedOut || result.Cursor != 7 {
			t.Errorf("wait of %s = %+v, %v; want timed out at cursor 7", who.Kind, result, err)
		}
	}
}
