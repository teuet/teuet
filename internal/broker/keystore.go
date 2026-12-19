package broker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var (
	// ErrNoIdentity means the keystore has no ID generator, or the generator returned an empty ID.
	ErrNoIdentity = errors.New("broker id generator is required")
	// ErrUnknownPool means Mint was asked for a pool with no registered material.
	ErrUnknownPool = errors.New("unknown credential pool")
	// ErrUnknownHandle means the handle is unknown or was already revoked.
	ErrUnknownHandle = errors.New("unknown credential handle")
	// ErrHandleExists means the generator reused an ID that still names a live handle.
	ErrHandleExists = errors.New("credential handle already exists")
	// ErrHandleExpired means the handle lifetime has elapsed.
	ErrHandleExpired = errors.New("credential handle expired")
	// ErrScopeRejected means the repository, action, or branch glob is outside the worker or merge rule.
	ErrScopeRejected = errors.New("credential scope rejected")
	// ErrEmptySecret means a pool was registered without material.
	ErrEmptySecret = errors.New("pool secret is empty")
	// ErrInvalidEnvVar means the child-process variable name is empty, unsafe, or not a POSIX name.
	ErrInvalidEnvVar = errors.New("pool env var name is invalid")
	// ErrExternalKeystore means the value is not the in-process keystore from NewLocalKeystore.
	ErrExternalKeystore = errors.New("keystore is not node-local")
)

// InstallPool registers long-lived material for poolID inside a local keystore (SPEC §9.1, §1.3 K5).
// The secret is copied and is not returned by Mint. Replace wipes the previous bytes.
func InstallPool(store Keystore, poolID domain.ID, envVar, secret string) error {
	local, err := asLocal(store)
	if err != nil {
		return err
	}
	return local.install(poolID, envVar, secret)
}

// SetKeystoreClock injects the clock used to expire handles. The Mint now argument still
// anchors ExpiresAt; this clock decides whether EnvForHandle is past that instant (SPEC §1.3 K2).
func SetKeystoreClock(store Keystore, clock domain.Clock) error {
	if clock == nil {
		return errors.New("keystore clock is required")
	}
	local, err := asLocal(store)
	if err != nil {
		return err
	}
	local.mu.Lock()
	local.now = clock.Now
	local.mu.Unlock()
	return nil
}

type poolMaterial struct {
	envVar string
	secret []byte
}

type issuedHandle struct {
	handle Handle
	envVar string
	secret []byte
	scope  Scope
}

type localKeystore struct {
	mu      sync.Mutex
	ids     domain.IDGenerator
	now     func() time.Time
	pools   map[domain.ID]poolMaterial
	handles map[domain.ID]*issuedHandle
}

func newLocalKeystore(ids domain.IDGenerator) *localKeystore {
	return &localKeystore{
		ids:     ids,
		now:     time.Now,
		pools:   map[domain.ID]poolMaterial{},
		handles: map[domain.ID]*issuedHandle{},
	}
}

func asLocal(store Keystore) (*localKeystore, error) {
	local, ok := store.(*localKeystore)
	if !ok || local == nil {
		return nil, ErrExternalKeystore
	}
	return local, nil
}

func (k *localKeystore) install(poolID domain.ID, envVar, secret string) error {
	if poolID == "" {
		return ErrUnknownPool
	}
	envVar = strings.TrimSpace(envVar)
	if !validEnvVar(envVar) {
		return ErrInvalidEnvVar
	}
	if secret == "" {
		return ErrEmptySecret
	}
	fresh := []byte(secret)
	k.mu.Lock()
	defer k.mu.Unlock()
	if prev, ok := k.pools[poolID]; ok {
		wipe(prev.secret)
	}
	k.pools[poolID] = poolMaterial{envVar: envVar, secret: fresh}
	return nil
}

func (k *localKeystore) Mint(ctx context.Context, poolID domain.ID, scope Scope, now time.Time) (Handle, error) {
	if err := ctxErr(ctx); err != nil {
		return Handle{}, err
	}
	if err := validateScope(&scope); err != nil {
		return Handle{}, err
	}
	if k.ids == nil {
		return Handle{}, ErrNoIdentity
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	material, ok := k.pools[poolID]
	if !ok {
		return Handle{}, ErrUnknownPool
	}
	id := k.ids.NewID()
	if id == "" {
		return Handle{}, ErrNoIdentity
	}
	if _, exists := k.handles[id]; exists {
		return Handle{}, ErrHandleExists
	}
	expires := domain.UTC(now).Add(HandleTTL)
	issued := &issuedHandle{
		handle: Handle{ID: id, PoolID: poolID, EnvVar: material.envVar, ExpiresAt: expires},
		envVar: material.envVar,
		secret: cloneBytes(material.secret),
		scope:  scope,
	}
	k.handles[id] = issued
	return issued.handle, nil
}

func (k *localKeystore) EnvForHandle(ctx context.Context, handleID domain.ID) (map[string]string, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	issued, ok := k.handles[handleID]
	if !ok {
		return nil, ErrUnknownHandle
	}
	if !k.now().Before(issued.handle.ExpiresAt) {
		return nil, ErrHandleExpired
	}
	return map[string]string{issued.envVar: string(issued.secret)}, nil
}

func (k *localKeystore) Revoke(ctx context.Context, handleID domain.ID) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	issued, ok := k.handles[handleID]
	if !ok {
		return ErrUnknownHandle
	}
	wipe(issued.secret)
	delete(k.handles, handleID)
	return nil
}

func validateScope(scope *Scope) error {
	if scope.RepoID == "" || strings.TrimSpace(scope.Action) == "" {
		return scopeErr("repository and action are required")
	}
	scope.Action = strings.TrimSpace(scope.Action)
	glob := strings.TrimSpace(scope.BranchGlob)
	if strings.Contains(glob, "..") || strings.ContainsAny(glob, " \t\r\n") {
		return scopeErr("branch glob is invalid")
	}
	if scope.Action == ActionMerge {
		if glob == "" || fleetScoped(glob) {
			return scopeErr("merge handle requires a protected ref glob")
		}
		scope.BranchGlob = glob
		return nil
	}
	if glob == "" {
		scope.BranchGlob = FleetBranchGlob
		return nil
	}
	if !fleetScoped(glob) {
		return scopeErr("worker handle is limited to fleet/*")
	}
	scope.BranchGlob = glob
	return nil
}

func scopeErr(msg string) error {
	return fmt.Errorf("%w: %s", ErrScopeRejected, msg)
}

func fleetScoped(glob string) bool {
	glob = strings.TrimPrefix(glob, "refs/heads/")
	return strings.HasPrefix(glob, "fleet/")
}

func validEnvVar(name string) bool {
	if name == "" {
		return false
	}
	switch name {
	case "PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "GIT_TERMINAL_PROMPT":
		return false
	}
	for i, r := range name {
		switch {
		case r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	return ctx.Err()
}

func cloneBytes(in []byte) []byte {
	out := make([]byte, len(in))
	copy(out, in)
	return out
}

func wipe(secret []byte) {
	for i := range secret {
		secret[i] = 0
	}
}
