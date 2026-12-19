package broker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const testSecret = "vendor-token-do-not-leak"

type stubClock struct{ at time.Time }

func (c *stubClock) Now() time.Time { return c.at }

type fakeKeystore struct{}

func (fakeKeystore) Mint(context.Context, domain.ID, Scope, time.Time) (Handle, error) {
	return Handle{}, nil
}
func (fakeKeystore) EnvForHandle(context.Context, domain.ID) (map[string]string, error) {
	return nil, nil
}
func (fakeKeystore) Revoke(context.Context, domain.ID) error { return nil }

func TestKeystoreHandleIsSecretFree(t *testing.T) {
	ks := NewLocalKeystore(&seqIDs{})
	if err := InstallPool(ks, "pool-a", "VENDOR_TOKEN", testSecret); err != nil {
		t.Fatal(err)
	}
	clock := &stubClock{at: testNow}
	if err := SetKeystoreClock(ks, clock); err != nil {
		t.Fatal(err)
	}
	handle, err := ks.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if handle.ID == "" || handle.PoolID != "pool-a" || handle.EnvVar != "VENDOR_TOKEN" || !handle.ExpiresAt.Equal(testNow.Add(HandleTTL)) {
		t.Fatalf("handle = %+v", handle)
	}
	blob, err := json.Marshal(handle)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), testSecret) || strings.Contains(string(handle.ID), testSecret) {
		t.Fatalf("handle disclosed the secret: %s", blob)
	}
	local := ks.(*localKeystore)
	if local.handles[handle.ID].scope.BranchGlob != FleetBranchGlob {
		t.Fatalf("default glob = %q", local.handles[handle.ID].scope.BranchGlob)
	}

	env, err := ks.EnvForHandle(t.Context(), handle.ID)
	if err != nil {
		t.Fatal(err)
	}
	if env["VENDOR_TOKEN"] != testSecret || len(env) != 1 {
		t.Fatalf("env = %#v", redact(env))
	}
	env["VENDOR_TOKEN"] = "tampered"
	again, err := ks.EnvForHandle(t.Context(), handle.ID)
	if err != nil || again["VENDOR_TOKEN"] != testSecret {
		t.Fatalf("env map aliased the store: %#v", redact(again))
	}

	clock.at = handle.ExpiresAt.Add(-time.Microsecond)
	if _, err := ks.EnvForHandle(t.Context(), handle.ID); err != nil {
		t.Fatal(err)
	}
	clock.at = handle.ExpiresAt
	if _, err := ks.EnvForHandle(t.Context(), handle.ID); !errors.Is(err, ErrHandleExpired) {
		t.Fatalf("expiry = %v", err)
	}
	if err := ks.Revoke(t.Context(), handle.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ks.EnvForHandle(t.Context(), handle.ID); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("revoked env = %v", err)
	}
	if err := ks.Revoke(t.Context(), handle.ID); !errors.Is(err, ErrUnknownHandle) {
		t.Fatalf("second revoke = %v", err)
	}
}

func TestKeystoreScopesAndIsolation(t *testing.T) {
	ks := newTestStore(t)
	if err := InstallPool(ks, "pool-worker", "WORKER_TOKEN", "worker-secret"); err != nil {
		t.Fatal(err)
	}
	if err := InstallPool(ks, "pool-merge", "MERGE_TOKEN", "merge-secret"); err != nil {
		t.Fatal(err)
	}
	worker, err := ks.Mint(t.Context(), "pool-worker", Scope{
		RepoID: "repo-1", Action: "push", BranchGlob: "refs/heads/fleet/dossier-1",
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	merge, err := ks.Mint(t.Context(), "pool-merge", Scope{
		RepoID: "repo-1", Action: ActionMerge, BranchGlob: "refs/heads/main",
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if worker.ID == merge.ID {
		t.Fatal("worker and merge handles share an id")
	}
	workerEnv, err := ks.EnvForHandle(t.Context(), worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	mergeEnv, err := ks.EnvForHandle(t.Context(), merge.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workerEnv["WORKER_TOKEN"] != "worker-secret" || mergeEnv["MERGE_TOKEN"] != "merge-secret" {
		t.Fatalf("env leaked across handles: %#v %#v", redact(workerEnv), redact(mergeEnv))
	}
	if _, ok := workerEnv["MERGE_TOKEN"]; ok {
		t.Fatal("worker env contains the merge token")
	}
	if err := ks.Revoke(t.Context(), worker.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ks.EnvForHandle(t.Context(), merge.ID); err != nil {
		t.Fatal(err)
	}

	rejected := []Scope{
		{Action: "push"},
		{RepoID: "repo-1"},
		{RepoID: "repo-1", Action: "push", BranchGlob: "refs/heads/main"},
		{RepoID: "repo-1", Action: "push", BranchGlob: "*"},
		{RepoID: "repo-1", Action: "push", BranchGlob: "fleet/../main"},
		{RepoID: "repo-1", Action: ActionMerge},
		{RepoID: "repo-1", Action: ActionMerge, BranchGlob: FleetBranchGlob},
		{RepoID: "repo-1", Action: ActionMerge, BranchGlob: "refs/heads/fleet/*"},
	}
	for _, scope := range rejected {
		_, err := ks.Mint(t.Context(), "pool-worker", scope, testNow)
		if !errors.Is(err, ErrScopeRejected) {
			t.Fatalf("scope %+v error = %v", scope, err)
		}
		if err != nil && strings.Contains(err.Error(), "worker-secret") {
			t.Fatal("scope error included secret material")
		}
	}
}

func TestKeystoreRegistrationGuards(t *testing.T) {
	ks := NewLocalKeystore(&seqIDs{})
	if _, err := ks.Mint(t.Context(), "missing", Scope{RepoID: "repo-1", Action: "push"}, testNow); !errors.Is(err, ErrUnknownPool) {
		t.Fatalf("missing pool = %v", err)
	}
	cases := []struct {
		name   string
		pool   domain.ID
		env    string
		secret string
		want   error
	}{
		{name: "blank pool", env: "VENDOR_TOKEN", secret: testSecret, want: ErrUnknownPool},
		{name: "blank env", pool: "pool-a", secret: testSecret, want: ErrInvalidEnvVar},
		{name: "path", pool: "pool-a", env: "PATH", secret: testSecret, want: ErrInvalidEnvVar},
		{name: "preload", pool: "pool-a", env: "LD_PRELOAD", secret: testSecret, want: ErrInvalidEnvVar},
		{name: "digit", pool: "pool-a", env: "1TOKEN", secret: testSecret, want: ErrInvalidEnvVar},
		{name: "dash", pool: "pool-a", env: "VENDOR-TOKEN", secret: testSecret, want: ErrInvalidEnvVar},
		{name: "empty secret", pool: "pool-a", env: "VENDOR_TOKEN", want: ErrEmptySecret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := InstallPool(ks, tc.pool, tc.env, tc.secret)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}

	var missing Keystore
	if err := InstallPool(missing, "pool-a", "VENDOR_TOKEN", testSecret); !errors.Is(err, ErrExternalKeystore) {
		t.Fatalf("nil store = %v", err)
	}
	var typed *localKeystore
	if err := InstallPool(typed, "pool-a", "VENDOR_TOKEN", testSecret); !errors.Is(err, ErrExternalKeystore) {
		t.Fatalf("nil local = %v", err)
	}
	if err := InstallPool(fakeKeystore{}, "pool-a", "VENDOR_TOKEN", testSecret); !errors.Is(err, ErrExternalKeystore) {
		t.Fatalf("foreign store = %v", err)
	}
	if err := SetKeystoreClock(ks, nil); err == nil {
		t.Fatal("nil clock was accepted")
	}
	if _, err := NewLocalKeystore(nil).Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("nil ids = %v", err)
	}
}

func TestKeystoreWipesAndRepeats(t *testing.T) {
	ks := newTestStore(t)
	if err := InstallPool(ks, "pool-a", "VENDOR_TOKEN", "first-secret"); err != nil {
		t.Fatal(err)
	}
	local := ks.(*localKeystore)
	first := local.pools["pool-a"].secret
	if err := InstallPool(ks, "pool-a", "VENDOR_TOKEN", "second-secret"); err != nil {
		t.Fatal(err)
	}
	for _, b := range first {
		if b != 0 {
			t.Fatal("replaced pool secret was not wiped")
		}
	}
	handle, err := ks.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	held := local.handles[handle.ID].secret
	if err := ks.Revoke(t.Context(), handle.ID); err != nil {
		t.Fatal(err)
	}
	for _, b := range held {
		if b != 0 {
			t.Fatal("revoked handle secret was not wiped")
		}
	}
	env, err := func() (map[string]string, error) {
		next, err := ks.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow)
		if err != nil {
			return nil, err
		}
		return ks.EnvForHandle(t.Context(), next.ID)
	}()
	if err != nil {
		t.Fatal(err)
	}
	if env["VENDOR_TOKEN"] != "second-secret" {
		t.Fatalf("rotated secret = %#v", redact(env))
	}

	reused := newTestStore(t)
	reused.(*localKeystore).ids = fixedIDs{id: "handle-1"}
	if err := InstallPool(reused, "pool-a", "VENDOR_TOKEN", testSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := reused.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := reused.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); !errors.Is(err, ErrHandleExists) {
		t.Fatalf("repeat id = %v", err)
	}
	blank := newTestStore(t)
	blank.(*localKeystore).ids = fixedIDs{}
	if err := InstallPool(blank, "pool-a", "VENDOR_TOKEN", testSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := blank.Mint(t.Context(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("blank id = %v", err)
	}
}

func TestKeystoreWallClockExpiryAndCancellation(t *testing.T) {
	ks := NewLocalKeystore(&seqIDs{})
	if err := InstallPool(ks, "pool-a", "VENDOR_TOKEN", testSecret); err != nil {
		t.Fatal(err)
	}
	handle, err := ks.Mint(context.Background(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, time.Now().Add(-2*HandleTTL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.EnvForHandle(context.Background(), handle.ID); !errors.Is(err, ErrHandleExpired) {
		t.Fatalf("wall expiry = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ks.Mint(ctx, "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); !errors.Is(err, context.Canceled) {
		t.Fatalf("mint cancel = %v", err)
	}
	if _, err := ks.EnvForHandle(ctx, handle.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("env cancel = %v", err)
	}
	if err := ks.Revoke(ctx, handle.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("revoke cancel = %v", err)
	}
	if _, err := ks.Mint(nil, "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow); err == nil {
		t.Fatal("nil context was accepted")
	}
}

func TestKeystoreConcurrentMint(t *testing.T) {
	ks := newTestStore(t)
	if err := InstallPool(ks, "pool-a", "VENDOR_TOKEN", testSecret); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handle, err := ks.Mint(context.Background(), "pool-a", Scope{RepoID: "repo-1", Action: "push"}, testNow)
			if err != nil {
				errCh <- err
				return
			}
			env, err := ks.EnvForHandle(context.Background(), handle.ID)
			if err != nil {
				errCh <- err
				return
			}
			if env["VENDOR_TOKEN"] != testSecret {
				errCh <- errors.New("concurrent env mismatch")
				return
			}
			if err := ks.Revoke(context.Background(), handle.ID); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func newTestStore(t *testing.T) Keystore {
	t.Helper()
	ks := NewLocalKeystore(&seqIDs{})
	if err := SetKeystoreClock(ks, &stubClock{at: testNow}); err != nil {
		t.Fatal(err)
	}
	return ks
}

func redact(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for key := range env {
		out[key] = "redacted"
	}
	return out
}
