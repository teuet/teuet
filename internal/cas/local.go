package cas

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type localStore struct {
	root          string
	baseURL       string
	signingSecret []byte
	clock         domain.Clock
}

// NewLocal constructs a filesystem-backed CAS store compatible with cas:sha256:<digest> refs (SPEC §11.1, §11.3).
func NewLocal(cfg LocalConfig) (Store, error) {
	root := strings.TrimSpace(cfg.Root)
	if root == "" {
		return nil, errors.New("local cas requires non-empty root directory")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("invalid local cas base URL %q", cfg.BaseURL)
		}
		if len(cfg.SigningSecret) == 0 {
			return nil, errors.New("local cas requires signing secret when base URL is configured")
		}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create local cas root: %w", err)
	}
	return &localStore{
		root:          root,
		baseURL:       baseURL,
		signingSecret: bytes.Clone(cfg.SigningSecret),
		clock:         cfg.Clock,
	}, nil
}

func (s *localStore) Put(ctx context.Context, artifactType domain.ArtifactType, schemaVer int, retentionClass string, body []byte) (domain.Artifact, error) {
	return putObject(ctx, s, artifactType, schemaVer, retentionClass, body)
}

func (s *localStore) PutRaw(ctx context.Context, expected domain.Hash, content []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkRawContent(expected, content); err != nil {
		return err
	}
	published, err := PublishLocalFile(filepath.Join(s.root, string(expected)), content)
	if errors.Is(err, ErrDigestMismatch) || errors.Is(err, ErrInvalidRef) {
		return ErrDigestMismatch
	}
	if err != nil || !published {
		return err
	}
	return SyncDir(s.root)
}

// PublishLocalFile publishes immutable bytes in an existing directory.
// The caller validates the address and content and syncs the directory.
func PublishLocalFile(path string, content []byte) (published bool, err error) {
	if err := verifyLocalFile(path, content); !errors.Is(err, ErrNotFound) {
		return false, err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".cas-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(temp.Name())

	_, err = temp.Write(content)
	if err == nil {
		err = temp.Sync()
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return false, err
	}
	if err := os.Link(temp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, verifyLocalFile(path, content)
		}
		return false, err
	}
	return true, nil
}

func (s *localStore) Get(ctx context.Context, digest domain.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !domain.ValidDigest(digest) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	data, err := readLocalFile(s.root, string(digest), -1)
	if err != nil {
		return nil, err
	}
	if domain.SHA256Hex(data) != digest {
		return nil, ErrDigestMismatch
	}
	return data, nil
}

func (s *localStore) Stat(ctx context.Context, digest domain.Hash) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !domain.ValidDigest(digest) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return 0, err
	}
	defer root.Close()

	info, err := root.Lstat(string(digest))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: non-regular cas object", ErrInvalidRef)
	}
	return info.Size(), nil
}

func (s *localStore) Verify(ctx context.Context, artifact domain.Artifact) error {
	return verifyObject(ctx, s, artifact)
}

func (s *localStore) Delete(ctx context.Context, digest domain.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !domain.ValidDigest(digest) {
		return ErrInvalidRef
	}
	err := os.Remove(filepath.Join(s.root, string(digest)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return SyncDir(s.root)
}

func (s *localStore) PresignUpload(ctx context.Context, digest domain.Hash, size int64, ttl time.Duration) (PresignedURL, error) {
	if size < 0 {
		return PresignedURL{}, fmt.Errorf("%w: negative upload size %d", ErrInvalidRef, size)
	}
	return s.presign(ctx, http.MethodPut, digest, ttl)
}

func (s *localStore) PresignDownload(ctx context.Context, digest domain.Hash, ttl time.Duration) (PresignedURL, error) {
	return s.presign(ctx, http.MethodGet, digest, ttl)
}

// IsLocal reports whether a store serves signed downloads through L0.
func IsLocal(store Store) bool {
	_, ok := store.(*localStore)
	return ok
}

func (s *localStore) presign(ctx context.Context, method string, digest domain.Hash, ttl time.Duration) (PresignedURL, error) {
	if err := ctx.Err(); err != nil {
		return PresignedURL{}, err
	}
	if !domain.ValidDigest(digest) {
		return PresignedURL{}, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	if s.baseURL == "" || len(s.signingSecret) == 0 {
		return PresignedURL{}, errors.New("local cas presign requires base URL and signing secret")
	}
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	expiresAt := nowUTC(s.clock).Add(ttl)
	expiresUnix := expiresAt.Unix()
	if expiresAt.Nanosecond() > 0 {
		expiresUnix++
	}
	expiresAt = time.Unix(expiresUnix, 0).UTC()
	sig := localSignature(s.signingSecret, method, digest, expiresUnix)
	return PresignedURL{
		Method:    method,
		URL:       fmt.Sprintf("%s/api/v1/cas/objects/%s?expires=%d&sig=%s", s.baseURL, digest, expiresUnix, sig),
		ExpiresAt: expiresAt,
	}, nil
}

// VerifyLocalSignature validates an HMAC-signed local CAS upload/download URL minted by NewLocal.
func VerifyLocalSignature(secret []byte, method string, digest domain.Hash, expiresUnix int64, signature string, now time.Time) bool {
	method = strings.ToUpper(strings.TrimSpace(method))
	if len(secret) == 0 || method == "" || !domain.ValidDigest(digest) || expiresUnix <= 0 || signature == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if now.UTC().After(time.Unix(expiresUnix, 0).UTC()) {
		return false
	}
	expected := localSignature(secret, method, digest, expiresUnix)
	return hmac.Equal([]byte(signature), []byte(expected))
}

func localSignature(secret []byte, method string, digest domain.Hash, expiresUnix int64) string {
	msg := fmt.Sprintf("%s\n%s\n%d", strings.ToUpper(method), digest, expiresUnix)
	return hex.EncodeToString(hmacSHA256(secret, []byte(msg)))
}

func readLocalFile(casRoot, name string, size int64) ([]byte, error) {
	root, err := os.OpenRoot(casRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	linfo, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: non-regular cas object", ErrInvalidRef)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: symlink not allowed in cas", ErrInvalidRef)
		}
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: non-regular cas object", ErrInvalidRef)
	}
	if size < 0 {
		return io.ReadAll(file)
	}
	if info.Size() != size {
		return nil, ErrInvalidRef
	}
	return io.ReadAll(io.LimitReader(file, size+1))
}

func verifyLocalFile(path string, content []byte) error {
	stored, err := readLocalFile(filepath.Dir(path), filepath.Base(path), int64(len(content)))
	if err != nil {
		return err
	}
	if !bytes.Equal(stored, content) {
		return ErrDigestMismatch
	}
	return nil
}

// SyncDir fsyncs a directory so renames and unlinks inside it are durable.
func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	if errors.Is(syncErr, syscall.EINVAL) {
		syncErr = nil
	}
	return errors.Join(syncErr, dir.Close())
}
