package cas

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestEnvelopeAndScanContent(t *testing.T) {
	t.Run("canonical envelope matches commit format", func(t *testing.T) {
		oid := strings.Repeat("a", 40)
		framed, digest := Envelope(domain.ArtifactCommit, 1, []byte(oid+"\n"))
		want := []byte("commit\x001\x00" + oid + "\n")
		if !bytes.Equal(framed, want) {
			t.Fatalf("framed = %q, want %q", framed, want)
		}
		sum := sha256.Sum256(want)
		if string(digest) != hex.EncodeToString(sum[:]) {
			t.Fatalf("digest = %q, want %x", digest, sum)
		}
	})

	t.Run("clean and binary bytes preserved", func(t *testing.T) {
		raw := []byte{0x00, 0x01, 0xff, 'o', 'k', '\n'}
		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanClean {
			t.Fatalf("scan = %q, want clean", scan)
		}
		if !bytes.Equal(out, raw) {
			t.Fatalf("output bytes changed: %x != %x", out, raw)
		}
	})

	t.Run("blocks PEM private keys", func(t *testing.T) {
		cases := []string{
			"-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
			"prefix\n-----BEGIN PRIVATE KEY-----\nsecret\n-----END PRIVATE KEY-----\nsuffix",
			"-----BEGIN EC PRIVATE KEY-----\ntruncated",
		}
		for _, tc := range cases {
			out, scan := ScanContent(domain.ArtifactLog, []byte(tc))
			if scan != domain.ScanBlocked || out != nil {
				t.Fatalf("ScanContent(%q) = (%q, %q), want (nil, blocked)", tc, out, scan)
			}
		}
	})

	t.Run("redacts tokens and credentials idempotently", func(t *testing.T) {
		cases := []struct {
			name   string
			in     string
			secret string
		}{
			{"bearer", "Authorization: Bearer tok_supersecret12345", "tok_supersecret12345"},
			{"openai", "key=sk-1234567890abcdef1234", "sk-1234567890abcdef1234"},
			{"anthropic", "sk-ant-api03-1234567890abcdef", "sk-ant-api03-1234567890abcdef"},
			{"github", "ghp_12345678901234567890123456", "ghp_12345678901234567890123456"},
			{"aws", "AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
			{"credential", "password=hunter2secret", "hunter2secret"},
		}
		for _, tc := range cases {
			out, scan := ScanContent(domain.ArtifactLog, []byte(tc.in))
			if scan != domain.ScanRedacted {
				t.Fatalf("%s: scan = %q, want redacted", tc.name, scan)
			}
			if bytes.Contains(out, []byte(tc.secret)) {
				t.Fatalf("%s: secret %q leaked in %q", tc.name, tc.secret, out)
			}
			if !bytes.Contains(out, []byte("[REDACTED")) {
				t.Fatalf("%s: expected [REDACTED marker in %q", tc.name, out)
			}
			out2, scan2 := ScanContent(domain.ArtifactLog, out)
			if scan2 != domain.ScanClean || !bytes.Equal(out2, out) {
				t.Fatalf("%s: ScanContent not idempotent: (%q, %q)", tc.name, out2, scan2)
			}
		}
	})
}

func TestLocalStoreLifecycleAndVerify(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	clk := &fixedClock{now: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)}

	if _, err := NewLocal(LocalConfig{}); err == nil {
		t.Fatal("expected error for empty root")
	}
	if _, err := NewLocal(LocalConfig{Root: root, BaseURL: "ftp://bad"}); err == nil {
		t.Fatal("expected error for invalid base URL")
	}
	if _, err := NewLocal(LocalConfig{Root: root, BaseURL: "http://127.0.0.1:8080"}); err == nil {
		t.Fatal("expected error for base URL without signing secret")
	}

	store, err := NewLocal(LocalConfig{Root: root, Clock: clk})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	// Clean Put + Get + Stat + Verify + flat layout compatibility.
	art, err := store.Put(ctx, domain.ArtifactLog, 0, "", []byte("build succeeded\n"))
	if err != nil {
		t.Fatalf("Put clean: %v", err)
	}
	if art.SchemaVer != 1 || art.RetentionClass != "log" || art.SecretScan != domain.ScanClean {
		t.Fatalf("unexpected artifact metadata: %+v", art)
	}
	if art.CASRef != "cas:sha256:"+string(art.SHA256) {
		t.Fatalf("CASRef = %q", art.CASRef)
	}
	if _, err := os.Stat(filepath.Join(root, string(art.SHA256))); err != nil {
		t.Fatalf("expected flat CAS file at <root>/<sha256>: %v", err)
	}
	size, err := store.Stat(ctx, art.SHA256)
	if err != nil || size != art.Size {
		t.Fatalf("Stat = (%d, %v), want (%d, nil)", size, err, art.Size)
	}
	got, err := store.Get(ctx, art.SHA256)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	wantFramed, _ := Envelope(domain.ArtifactLog, 1, []byte("build succeeded\n"))
	if !bytes.Equal(got, wantFramed) {
		t.Fatalf("Get = %q, want %q", got, wantFramed)
	}
	if err := store.Verify(ctx, art); err != nil {
		t.Fatalf("Verify clean: %v", err)
	}

	// Idempotent PutRaw retry succeeds.
	if err := store.PutRaw(ctx, art.SHA256, wantFramed); err != nil {
		t.Fatalf("idempotent PutRaw: %v", err)
	}

	// Redacted Put + Verify.
	secret := "sk-1234567890abcdef1234"
	redArt, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "", []byte("leaked="+secret))
	if err != nil {
		t.Fatalf("Put redacted: %v", err)
	}
	if redArt.SecretScan != domain.ScanRedacted || redArt.RetentionClass != "evidence" {
		t.Fatalf("unexpected redacted metadata: %+v", redArt)
	}
	redBytes, err := store.Get(ctx, redArt.SHA256)
	if err != nil || bytes.Contains(redBytes, []byte(secret)) {
		t.Fatalf("redacted object leaked secret or failed Get: err=%v bytes=%q", err, redBytes)
	}
	if err := store.Verify(ctx, redArt); err != nil {
		t.Fatalf("Verify redacted: %v", err)
	}

	// Blocked Put writes nothing to disk.
	beforeEntries, _ := os.ReadDir(root)
	if _, err := store.Put(ctx, domain.ArtifactLog, 1, "log", []byte("-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----")); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("Put private key err = %v, want ErrSecretBlocked", err)
	}
	afterEntries, _ := os.ReadDir(root)
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("blocked Put left files on disk: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}

	// PutRaw rejects invalid ref, digest mismatch, and unredacted secrets.
	if err := store.PutRaw(ctx, "not-a-digest", []byte("x")); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("PutRaw invalid ref = %v, want ErrInvalidRef", err)
	}
	if err := store.PutRaw(ctx, domain.Hash(strings.Repeat("b", 64)), []byte("wrong")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("PutRaw digest mismatch = %v, want ErrDigestMismatch", err)
	}
	rawSecret := []byte("log\x001\x00Bearer tok_unredacted123456")
	rawSecretHash := domain.SHA256Hex(rawSecret)
	if err := store.PutRaw(ctx, rawSecretHash, rawSecret); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("PutRaw unredacted secret = %v, want ErrSecretBlocked", err)
	}

	// Missing object returns ErrNotFound.
	missingHash := domain.Hash(strings.Repeat("c", 64))
	if _, err := store.Get(ctx, missingHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, missingHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing = %v, want ErrNotFound", err)
	}

	// Corrupted on-disk file returns ErrDigestMismatch and is left intact by PutRaw.
	corruptData := []byte("log\x001\x00valid content")
	corruptHash := domain.SHA256Hex(corruptData)
	corruptPath := filepath.Join(root, string(corruptHash))
	if err := os.WriteFile(corruptPath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, corruptHash); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Get corrupt = %v, want ErrDigestMismatch", err)
	}
	if err := store.PutRaw(ctx, corruptHash, corruptData); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("PutRaw over corrupt = %v, want ErrDigestMismatch", err)
	}
	if onDisk, _ := os.ReadFile(corruptPath); string(onDisk) != "tampered" {
		t.Fatalf("PutRaw overwrote corrupt file: %q", onDisk)
	}

	// Symlink in CAS root is rejected by Get and Stat.
	symHash := domain.Hash(strings.Repeat("d", 64))
	if err := os.Symlink(filepath.Join(root, string(art.SHA256)), filepath.Join(root, string(symHash))); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, symHash); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Get symlink = %v, want ErrInvalidRef", err)
	}
	if _, err := store.Stat(ctx, symHash); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Stat symlink = %v, want ErrInvalidRef", err)
	}

	// Verify rejects size mismatch, bad CASRef, blocked scan, missing redaction marker, and unredacted bytes on disk.
	badSize := art
	badSize.Size++
	if err := store.Verify(ctx, badSize); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Verify bad size = %v, want ErrDigestMismatch", err)
	}
	badRef := art
	badRef.CASRef = "s3://bucket/obj"
	if err := store.Verify(ctx, badRef); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Verify bad ref = %v, want ErrInvalidRef", err)
	}
	blockedArt := art
	blockedArt.SecretScan = domain.ScanBlocked
	if err := store.Verify(ctx, blockedArt); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("Verify blocked = %v, want ErrSecretBlocked", err)
	}
	fakeRedacted := art
	fakeRedacted.SecretScan = domain.ScanRedacted
	if err := store.Verify(ctx, fakeRedacted); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Verify redacted without marker = %v, want ErrInvalidRef", err)
	}
	// Legacy [REDACTED] marker (from Phase 1-2 verifier) verifies cleanly.
	legacyBytes := []byte("acceptance_receipt\x001\x00leaked=[REDACTED]\n")
	legacyHash := domain.SHA256Hex(legacyBytes)
	if err := store.PutRaw(ctx, legacyHash, legacyBytes); err != nil {
		t.Fatalf("PutRaw legacy redacted: %v", err)
	}
	if err := store.Verify(ctx, domain.Artifact{
		SHA256: legacyHash, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(legacyHash), Size: int64(len(legacyBytes)),
		RetentionClass: "evidence", SecretScan: domain.ScanRedacted,
	}); err != nil {
		t.Fatalf("Verify legacy redacted: %v", err)
	}
	// Bypassed file with unredacted secret on disk is caught by Verify.
	if err := os.WriteFile(filepath.Join(root, string(rawSecretHash)), rawSecret, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, domain.Artifact{
		SHA256: rawSecretHash, Type: domain.ArtifactLog, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(rawSecretHash), Size: int64(len(rawSecret)),
		RetentionClass: "log", SecretScan: domain.ScanClean,
	}); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("Verify unredacted on disk = %v, want ErrSecretBlocked", err)
	}

	// Presign without BaseURL returns error.
	if _, err := store.PresignUpload(ctx, art.SHA256, art.Size, time.Minute); err == nil {
		t.Fatal("expected error calling PresignUpload without BaseURL")
	}
}

func TestLocalPresignAndVerifySignature(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	secret := []byte("test-local-hmac-secret")
	clk := &fixedClock{now: time.Date(2026, 3, 4, 5, 6, 7, 500_000_000, time.UTC)}

	store, err := NewLocal(LocalConfig{
		Root:          root,
		BaseURL:       "http://127.0.0.1:8080/",
		SigningSecret: secret,
		Clock:         clk,
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	digest := domain.Hash(strings.Repeat("a", 64))

	if _, err := store.PresignUpload(ctx, digest, -1, time.Minute); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("negative upload size err = %v, want ErrInvalidRef", err)
	}

	up, err := store.PresignUpload(ctx, digest, 42, 0) // defaults to DefaultPresignTTL
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}
	if up.Method != http.MethodPut {
		t.Fatalf("Method = %q, want PUT", up.Method)
	}
	parsed, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("parse presigned URL: %v", err)
	}
	if parsed.Path != "/api/v1/cas/objects/"+string(digest) {
		t.Fatalf("Path = %q", parsed.Path)
	}
	expires, err := strconv.ParseInt(parsed.Query().Get("expires"), 10, 64)
	if err != nil {
		t.Fatalf("parse expires: %v", err)
	}
	sig := parsed.Query().Get("sig")
	if up.ExpiresAt.Unix() != expires {
		t.Fatalf("ExpiresAt = %v, query expires = %d", up.ExpiresAt, expires)
	}
	if !up.ExpiresAt.After(clk.Now().Add(DefaultPresignTTL - time.Second)) {
		t.Fatalf("ExpiresAt %v did not honor DefaultPresignTTL from %v", up.ExpiresAt, clk.Now())
	}

	if !VerifyLocalSignature(secret, http.MethodPut, digest, expires, sig, clk.Now()) {
		t.Fatal("expected valid PUT signature")
	}
	if !VerifyLocalSignature(secret, "put", digest, expires, sig, up.ExpiresAt) {
		t.Fatal("expected valid signature at exact expiry boundary")
	}
	if VerifyLocalSignature(secret, http.MethodPut, digest, expires, sig, up.ExpiresAt.Add(time.Second)) {
		t.Fatal("expected expired signature to fail")
	}
	if VerifyLocalSignature(secret, http.MethodGet, digest, expires, sig, clk.Now()) {
		t.Fatal("expected wrong method to fail")
	}
	if VerifyLocalSignature([]byte("wrong"), http.MethodPut, digest, expires, sig, clk.Now()) {
		t.Fatal("expected wrong secret to fail")
	}
	if VerifyLocalSignature(secret, http.MethodPut, domain.Hash(strings.Repeat("b", 64)), expires, sig, clk.Now()) {
		t.Fatal("expected wrong digest to fail")
	}
	if VerifyLocalSignature(secret, http.MethodPut, digest, expires+1, sig, clk.Now()) {
		t.Fatal("expected tampered expiry to fail")
	}
	if VerifyLocalSignature(secret, http.MethodPut, digest, expires, strings.ToUpper(sig), clk.Now()) {
		t.Fatal("expected uppercase signature to fail")
	}

	dl, err := store.PresignDownload(ctx, digest, 2*time.Minute)
	if err != nil {
		t.Fatalf("PresignDownload: %v", err)
	}
	if dl.Method != http.MethodGet {
		t.Fatalf("Method = %q, want GET", dl.Method)
	}
	dlParsed, _ := url.Parse(dl.URL)
	dlExp, _ := strconv.ParseInt(dlParsed.Query().Get("expires"), 10, 64)
	if !VerifyLocalSignature(secret, http.MethodGet, digest, dlExp, dlParsed.Query().Get("sig"), clk.Now()) {
		t.Fatal("expected valid GET signature")
	}
}

// TestAWSSigV4Vectors verifies the pure-Go SigV4 implementation against AWS S3 official test vectors:
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
// https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-query-string-auth.html
func TestAWSSigV4Vectors(t *testing.T) {
	const (
		accessKey = "AKIAIOSFODNN7EXAMPLE"
		secretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
		region    = "us-east-1"
		host      = "examplebucket.s3.amazonaws.com"
	)
	ts := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

	t.Run("GET Object authorization header", func(t *testing.T) {
		payloadHash := string(domain.SHA256Hex(nil))
		headers := http.Header{
			"Host":                 {host},
			"Range":                {"bytes=0-9"},
			"X-Amz-Content-Sha256": {payloadHash},
			"X-Amz-Date":           {"20130524T000000Z"},
		}
		auth, sig := sigV4Sign(http.MethodGet, "/test.txt", "", headers, payloadHash, accessKey, secretKey, region, s3Service, ts)
		const wantSig = "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
		if sig != wantSig {
			t.Fatalf("GET sig = %s, want %s", sig, wantSig)
		}
		const wantAuth = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=" + wantSig
		if auth != wantAuth {
			t.Fatalf("GET auth = %q, want %q", auth, wantAuth)
		}
	})

	t.Run("PUT Object authorization header with reserved URI character", func(t *testing.T) {
		payloadHash := string(domain.SHA256Hex([]byte("Welcome to Amazon S3.")))
		headers := http.Header{
			"Host":                 {host},
			"Date":                 {"Fri, 24 May 2013 00:00:00 GMT"},
			"X-Amz-Content-Sha256": {payloadHash},
			"X-Amz-Date":           {"20130524T000000Z"},
			"X-Amz-Storage-Class":  {"REDUCED_REDUNDANCY"},
		}
		uri := awsURIEncode("/test$file.text", false)
		if uri != "/test%24file.text" {
			t.Fatalf("encoded URI = %q", uri)
		}
		_, sig := sigV4Sign(http.MethodPut, uri, "", headers, payloadHash, accessKey, secretKey, region, s3Service, ts)
		const wantSig = "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"
		if sig != wantSig {
			t.Fatalf("PUT sig = %s, want %s", sig, wantSig)
		}
	})

	t.Run("GET Object presigned query string", func(t *testing.T) {
		signedURL := sigV4PresignURL(
			http.MethodGet,
			"https://"+host+"/test.txt",
			host,
			"/test.txt",
			accessKey,
			secretKey,
			region,
			s3Service,
			ts,
			86400,
		)
		const wantSig = "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
		parsed, err := url.Parse(signedURL)
		if err != nil {
			t.Fatalf("parse presigned URL: %v", err)
		}
		if got := parsed.Query().Get("X-Amz-Signature"); got != wantSig {
			t.Fatalf("presigned sig = %s, want %s\nfull URL: %s", got, wantSig, signedURL)
		}
	})
}

type mockS3Server struct {
	t         *testing.T
	accessKey string
	secretKey string
	region    string
	clock     *fixedClock

	mu      sync.Mutex
	objects map[string][]byte
	hosts   []string
	paths   []string
}

func newMockS3(t *testing.T, accessKey, secretKey, region string, clk *fixedClock) (*mockS3Server, *httptest.Server) {
	t.Helper()
	m := &mockS3Server{
		t:         t,
		accessKey: accessKey,
		secretKey: secretKey,
		region:    region,
		clock:     clk,
		objects:   map[string][]byte{},
	}
	srv := httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusInternalServerError)
		return
	}
	if err := m.verifySigV4(r, body); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	m.mu.Lock()
	m.hosts = append(m.hosts, r.Host)
	m.paths = append(m.paths, r.URL.Path)
	key := r.Host + "|" + r.URL.Path
	switch r.Method {
	case http.MethodPut:
		m.objects[key] = bytes.Clone(body)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, ok := m.objects[key]
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodHead:
		data, ok := m.objects[key]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(m.objects, key)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		m.mu.Unlock()
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (m *mockS3Server) verifySigV4(r *http.Request, body []byte) error {
	q := r.URL.Query()
	if q.Get("X-Amz-Signature") != "" {
		return m.verifyPresigned(r, q)
	}
	return m.verifyHeaderAuth(r, body)
}

func (m *mockS3Server) verifyHeaderAuth(r *http.Request, body []byte) error {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return errors.New("missing AWS4-HMAC-SHA256 authorization")
	}
	parts := map[string]string{}
	for _, field := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok {
			return errors.New("malformed auth header")
		}
		parts[k] = v
	}
	amzDate := r.Header.Get("X-Amz-Date")
	ts, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return errors.New("invalid X-Amz-Date")
	}
	wantPayloadHash := string(domain.SHA256Hex(body))
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != wantPayloadHash {
		return errors.New("payload sha256 mismatch")
	}
	signedNames := strings.Split(parts["SignedHeaders"], ";")
	signHeaders := http.Header{}
	for _, name := range signedNames {
		if name == "host" {
			signHeaders.Set("host", r.Host)
			continue
		}
		vals := r.Header.Values(name)
		for _, v := range vals {
			signHeaders.Add(name, v)
		}
	}
	wantAuth, wantSig := sigV4Sign(r.Method, r.URL.EscapedPath(), canonicalQueryString(r.URL.Query()), signHeaders, wantPayloadHash, m.accessKey, m.secretKey, m.region, s3Service, ts)
	if !hmac.Equal([]byte(parts["Signature"]), []byte(wantSig)) || auth != wantAuth {
		return errors.New("signature mismatch")
	}
	return nil
}

func (m *mockS3Server) verifyPresigned(r *http.Request, q url.Values) error {
	gotSig := q.Get("X-Amz-Signature")
	amzDate := q.Get("X-Amz-Date")
	ts, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return errors.New("invalid X-Amz-Date")
	}
	expiresSec, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64)
	if err != nil || expiresSec <= 0 {
		return errors.New("invalid X-Amz-Expires")
	}
	if m.clock.Now().UTC().After(ts.Add(time.Duration(expiresSec) * time.Second)) {
		return errors.New("presigned URL expired")
	}
	wantScope := ts.Format("20060102") + "/" + m.region + "/s3/aws4_request"
	if q.Get("X-Amz-Credential") != m.accessKey+"/"+wantScope {
		return errors.New("credential scope mismatch")
	}
	unsigned := url.Values{}
	for k, vals := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		unsigned[k] = vals
	}
	_, wantSig := sigV4Sign(r.Method, r.URL.EscapedPath(), canonicalQueryString(unsigned), http.Header{"Host": {r.Host}}, s3UnsignedPayload, m.accessKey, m.secretKey, m.region, s3Service, ts)
	if !hmac.Equal([]byte(gotSig), []byte(wantSig)) {
		return errors.New("presigned signature mismatch")
	}
	return nil
}

func TestS3StorePathStyleAndPresignedRoundTrip(t *testing.T) {
	ctx := context.Background()
	clk := &fixedClock{now: time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)}
	mock, srv := newMockS3(t, "AKIA_TEST_KEY", "secret-test-key", "us-west-2", clk)

	// Config validation checks.
	if _, err := NewS3(S3Config{}); err == nil {
		t.Fatal("expected error for empty S3Config")
	}
	if _, err := NewS3(S3Config{Endpoint: "ftp://bad", Bucket: "b", AccessKeyID: "a", SecretAccessKey: "s"}); err == nil {
		t.Fatal("expected error for invalid scheme")
	}
	if _, err := NewS3(S3Config{Endpoint: srv.URL, Bucket: "bad/bucket", AccessKeyID: "a", SecretAccessKey: "s"}); err == nil {
		t.Fatal("expected error for slash in bucket")
	}
	if _, err := NewS3(S3Config{Endpoint: srv.URL, Bucket: "b", AccessKeyID: "a"}); err == nil {
		t.Fatal("expected error for missing secret key")
	}

	store, err := NewS3(S3Config{
		Endpoint:        srv.URL,
		Bucket:          "teuet-cas",
		Prefix:          "/artifacts/v1/",
		Region:          "us-west-2",
		AccessKeyID:     "AKIA_TEST_KEY",
		SecretAccessKey: "secret-test-key",
		UsePathStyle:    true,
		HTTPClient:      srv.Client(),
		Clock:           clk,
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}

	// Put clean + Get + Stat + Verify.
	art, err := store.Put(ctx, domain.ArtifactPatch, 1, "evidence", []byte("diff --git a/x b/x\n"))
	if err != nil {
		t.Fatalf("S3 Put: %v", err)
	}
	size, err := store.Stat(ctx, art.SHA256)
	if err != nil || size != art.Size {
		t.Fatalf("S3 Stat = (%d, %v), want (%d, nil)", size, err, art.Size)
	}
	got, err := store.Get(ctx, art.SHA256)
	if err != nil {
		t.Fatalf("S3 Get: %v", err)
	}
	wantFramed, _ := Envelope(domain.ArtifactPatch, 1, []byte("diff --git a/x b/x\n"))
	if !bytes.Equal(got, wantFramed) {
		t.Fatalf("S3 Get mismatch: %q != %q", got, wantFramed)
	}
	if err := store.Verify(ctx, art); err != nil {
		t.Fatalf("S3 Verify: %v", err)
	}
	// Verify path-style URI layout includes bucket and prefix.
	mock.mu.Lock()
	lastPath := mock.paths[len(mock.paths)-1]
	mock.mu.Unlock()
	if wantPath := "/teuet-cas/artifacts/v1/" + string(art.SHA256); lastPath != wantPath {
		t.Fatalf("S3 path = %q, want %q", lastPath, wantPath)
	}

	// Redacted & blocked Put.
	redArt, err := store.Put(ctx, domain.ArtifactLog, 1, "", []byte("Authorization: Bearer tok_supersecret12345"))
	if err != nil {
		t.Fatalf("S3 Put redacted: %v", err)
	}
	if redArt.SecretScan != domain.ScanRedacted {
		t.Fatalf("SecretScan = %q, want redacted", redArt.SecretScan)
	}
	if err := store.Verify(ctx, redArt); err != nil {
		t.Fatalf("S3 Verify redacted: %v", err)
	}
	if _, err := store.Put(ctx, domain.ArtifactLog, 1, "", []byte("-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----")); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("S3 Put private key = %v, want ErrSecretBlocked", err)
	}

	// Missing object returns ErrNotFound.
	missing := domain.Hash(strings.Repeat("f", 64))
	if _, err := store.Get(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("S3 Get missing = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("S3 Stat missing = %v, want ErrNotFound", err)
	}
	for range 2 {
		if err := store.Delete(ctx, art.SHA256); err != nil {
			t.Fatalf("S3 Delete: %v", err)
		}
	}
	if _, err := store.Get(ctx, art.SHA256); !errors.Is(err, ErrNotFound) {
		t.Fatalf("S3 Get after Delete = %v, want ErrNotFound", err)
	}

	// Direct node upload via PresignUpload + plain HTTP client PUT + Verify + PresignDownload.
	directBody := []byte("verifier output passed")
	directFramed, directDigest := Envelope(domain.ArtifactAcceptanceReceipt, 1, directBody)
	upURL, err := store.PresignUpload(ctx, directDigest, int64(len(directFramed)), 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}
	if upURL.Method != http.MethodPut {
		t.Fatalf("Method = %q, want PUT", upURL.Method)
	}
	putReq, err := http.NewRequestWithContext(ctx, upURL.Method, upURL.URL, bytes.NewReader(directFramed))
	if err != nil {
		t.Fatal(err)
	}
	putResp, err := srv.Client().Do(putReq)
	if err != nil {
		t.Fatalf("presigned PUT: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("presigned PUT status = %d, want 200", putResp.StatusCode)
	}
	directArt := domain.Artifact{
		SHA256: directDigest, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(directDigest), Size: int64(len(directFramed)),
		RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	if err := store.Verify(ctx, directArt); err != nil {
		t.Fatalf("Verify after presigned upload: %v", err)
	}
	staleArt := directArt
	staleArt.SchemaVer++
	if err := store.Verify(ctx, staleArt); !errors.Is(err, ErrDigestMismatch) {
		t.Errorf("Verify presigned object with mismatched schema = %v, want ErrDigestMismatch", err)
	}

	dlURL, err := store.PresignDownload(ctx, directDigest, 2*time.Minute)
	if err != nil {
		t.Fatalf("PresignDownload: %v", err)
	}
	getResp, err := srv.Client().Get(dlURL.URL)
	if err != nil {
		t.Fatalf("presigned GET: %v", err)
	}
	dlBytes, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(dlBytes, directFramed) {
		t.Fatalf("presigned GET status=%d bytes=%q", getResp.StatusCode, dlBytes)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "text assignment", body: "token=supersecretvalue999"},
		{name: "JSON credential field", body: `{"token":"samplevalue123"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			framed, digest := Envelope(domain.ArtifactLog, 1, []byte(tc.body))
			if err := store.PutRaw(ctx, digest, framed); !errors.Is(err, ErrSecretBlocked) {
				t.Errorf("PutRaw unredacted object = %v, want ErrSecretBlocked", err)
			}
			if _, err := store.Get(ctx, digest); !errors.Is(err, ErrNotFound) {
				t.Errorf("Get after refused PutRaw = %v, want ErrNotFound", err)
			}

			upload, err := store.PresignUpload(ctx, digest, int64(len(framed)), 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, upload.Method, upload.URL, bytes.NewReader(framed))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("presigned PUT status = %d, want 200", resp.StatusCode)
			}
			if err := store.Verify(ctx, domain.Artifact{
				SHA256: digest, Type: domain.ArtifactLog, SchemaVer: 1,
				CASRef: "cas:sha256:" + string(digest), Size: int64(len(framed)),
				RetentionClass: "log", SecretScan: domain.ScanClean,
			}); !errors.Is(err, ErrSecretBlocked) {
				t.Fatalf("Verify unredacted presigned object = %v, want ErrSecretBlocked", err)
			}
		})
	}

	// Expired presigned download URL rejected by mock S3.
	clk.Advance(3 * time.Minute)
	expResp, err := srv.Client().Get(dlURL.URL)
	if err != nil {
		t.Fatal(err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired presigned GET status = %d, want 403", expResp.StatusCode)
	}

	// Corrupted object in S3 detected on Get.
	parsedSrv, _ := url.Parse(srv.URL)
	mock.mu.Lock()
	mock.objects[parsedSrv.Host+"|/teuet-cas/artifacts/v1/"+string(art.SHA256)] = []byte("corrupted")
	mock.mu.Unlock()
	if _, err := store.Get(ctx, art.SHA256); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("S3 Get corrupt = %v, want ErrDigestMismatch", err)
	}

	// TTL > 7d rejected.
	if _, err := store.PresignDownload(ctx, art.SHA256, 8*24*time.Hour); err == nil {
		t.Fatal("expected error for TTL exceeding 7 days")
	}
}

func TestS3StoreVirtualHostStyle(t *testing.T) {
	ctx := context.Background()
	clk := &fixedClock{now: time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)}
	mock, srv := newMockS3(t, "AKIA_VHOST", "secret-vhost", "us-east-1", clk)
	srvAddr := strings.TrimPrefix(srv.URL, "http://")

	// Route virtual-host DNS <bucket>.s3.local directly to the httptest server.
	dialer := &net.Dialer{}
	vhostClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, srvAddr)
			},
		},
	}

	store, err := NewS3(S3Config{
		Endpoint:        "http://s3.local:9000",
		Bucket:          "fleet-artifacts",
		AccessKeyID:     "AKIA_VHOST",
		SecretAccessKey: "secret-vhost",
		UsePathStyle:    false,
		HTTPClient:      vhostClient,
		Clock:           clk,
	})
	if err != nil {
		t.Fatalf("NewS3 virtual-host: %v", err)
	}

	art, err := store.Put(ctx, domain.ArtifactContract, 1, "evidence", []byte("schema=v1"))
	if err != nil {
		t.Fatalf("virtual-host Put: %v", err)
	}
	if err := store.Verify(ctx, art); err != nil {
		t.Fatalf("virtual-host Verify: %v", err)
	}

	dl, err := store.PresignDownload(ctx, art.SHA256, time.Minute)
	if err != nil {
		t.Fatalf("virtual-host PresignDownload: %v", err)
	}
	resp, err := vhostClient.Get(dl.URL)
	if err != nil {
		t.Fatalf("virtual-host presigned GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || int64(len(body)) != art.Size {
		t.Fatalf("virtual-host presigned GET status=%d len=%d want=%d", resp.StatusCode, len(body), art.Size)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.hosts) == 0 || mock.hosts[0] != "fleet-artifacts.s3.local:9000" {
		t.Fatalf("expected virtual-host Host header, got %v", mock.hosts)
	}
	if mock.paths[0] != "/"+string(art.SHA256) {
		t.Fatalf("expected root-key path /<digest>, got %q", mock.paths[0])
	}
}

func TestRedactJSONEvidence(t *testing.T) {
	ctx := t.Context()
	store, err := NewLocal(LocalConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	assertNoSecretLeak := func(t *testing.T, raw []byte, parts ...string) {
		t.Helper()
		for _, secret := range parts {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("plain secret %q leaked in %s", secret, raw)
			}
			escaped, err := json.Marshal(secret)
			if err != nil {
				t.Fatal(err)
			}
			// Strip surrounding quotes from JSON-encoded form.
			escapedInner := escaped[1 : len(escaped)-1]
			if bytes.Contains(raw, escapedInner) {
				t.Fatalf("JSON-escaped secret %q leaked in %s", escapedInner, raw)
			}
		}
	}

	t.Run("connection string and key followed by escaped quote", func(t *testing.T) {
		pgPass := "s3cr3t" + "Pass99"
		pgHost := "db." + "internal:5432"
		dsn := "postgres://" + "alice:" + pgPass + "@" + pgHost + "/app"
		apiKey := "sk-" + "1234567890" + "abcdef1234"
		credVal := "hunter2" + "secret99"
		cred := "password=" + credVal

		raw, err := json.Marshal(map[string]any{
			"stdout": fmt.Sprintf("url=%q key=%q %s\"", dsn, apiKey, cred),
			"exit":   0,
			"ok":     true,
			"order":  []any{3, 1, 2},
			"big":    json.Number("9007199254740993"),
		})
		if err != nil {
			t.Fatal(err)
		}

		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanRedacted {
			t.Fatalf("ScanContent status = %q, want redacted", scan)
		}
		if !json.Valid(out) {
			t.Fatalf("redacted output is not valid JSON: %s", out)
		}
		if _, rescan := ScanContent(domain.ArtifactLog, out); rescan != domain.ScanClean {
			t.Fatalf("raw rescan = %q, want clean: %s", rescan, out)
		}
		assertNoSecretLeak(t, out, dsn, pgPass, pgHost, apiKey, credVal)

		dec := json.NewDecoder(bytes.NewReader(out))
		dec.UseNumber()
		var decoded map[string]any
		if err := dec.Decode(&decoded); err != nil {
			t.Fatalf("decode redacted JSON: %v", err)
		}
		if decoded["exit"] != json.Number("0") || decoded["ok"] != true || decoded["big"] != json.Number("9007199254740993") {
			t.Fatalf("non-string values altered: %#v", decoded)
		}
		order, ok := decoded["order"].([]any)
		if !ok || len(order) != 3 || order[0] != json.Number("3") || order[1] != json.Number("1") || order[2] != json.Number("2") {
			t.Fatalf("array order altered: %#v", decoded["order"])
		}

		art, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", raw)
		if err != nil {
			t.Fatalf("store.Put: %v", err)
		}
		if art.SecretScan != domain.ScanRedacted {
			t.Fatalf("art.SecretScan = %q, want redacted", art.SecretScan)
		}
		if err := store.Verify(ctx, art); err != nil {
			t.Fatalf("store.Verify: %v", err)
		}
	})

	t.Run("private key with escaped newlines is blocked", func(t *testing.T) {
		keyBody := "MIIEpAIBAAKCAQEA" + "samplekeybody"
		pem := "-----BEGIN " + "RSA PRIVATE KEY-----\n" + keyBody + "\n-----END " + "RSA PRIVATE KEY-----"
		raw, err := json.Marshal(map[string]any{"stdout": pem, "ok": false})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(`\n`)) {
			t.Fatalf("expected JSON-escaped newlines in %s", raw)
		}
		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanBlocked || out != nil {
			t.Fatalf("ScanContent = (%q, %q), want (nil, blocked)", out, scan)
		}
		if kind := SecretRuleKind(raw); kind != "private_key" {
			t.Fatalf("SecretRuleKind = %q, want private_key", kind)
		}
		if _, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", raw); !errors.Is(err, ErrSecretBlocked) {
			t.Fatalf("store.Put = %v, want ErrSecretBlocked", err)
		}
	})

	t.Run("secret in object key", func(t *testing.T) {
		pass := "vaultpass" + "8899"
		secretKey := "https://" + "bob:" + pass + "@vault.internal/token"
		raw, err := json.Marshal(map[string]any{
			secretKey: "present",
			"count":   7,
			"ok":      true,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanRedacted {
			t.Fatalf("ScanContent status = %q, want redacted", scan)
		}
		if !json.Valid(out) {
			t.Fatalf("redacted output is not valid JSON: %s", out)
		}
		if _, rescan := ScanContent(domain.ArtifactLog, out); rescan != domain.ScanClean {
			t.Fatalf("raw rescan = %q, want clean: %s", rescan, out)
		}
		assertNoSecretLeak(t, out, secretKey, pass, "vault.internal")

		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("unmarshal redacted JSON: %v", err)
		}
		if decoded["[REDACTED_URL]"] != "present" || decoded["ok"] != true {
			t.Fatalf("decoded object = %#v", decoded)
		}
		art, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", raw)
		if err != nil {
			t.Fatalf("store.Put: %v", err)
		}
		if err := store.Verify(ctx, art); err != nil {
			t.Fatalf("store.Verify: %v", err)
		}
	})

	t.Run("match reaching across two neighbouring strings or boundary is blocked", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      []byte
			wantKind string
		}{
			{
				name:     "private key split across neighbouring strings",
				raw:      []byte(`["-----BEGIN ` + `RSA PRIVATE KEY-----","-----END ` + `RSA PRIVATE KEY-----"]`),
				wantKind: "private_key",
			},
			{
				name:     "credential across key quote into number",
				raw:      []byte(`{"` + `password=":123456}`),
				wantKind: "credential",
			},
			{
				name:     "credential using escaped newline in raw JSON",
				raw:      []byte(`{"stdout":"` + `secret=12345\n"}`),
				wantKind: "credential",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if !json.Valid(tc.raw) {
					t.Fatalf("test fixture is not valid JSON: %s", tc.raw)
				}
				out, scan := ScanContent(domain.ArtifactLog, tc.raw)
				if scan != domain.ScanBlocked || out != nil {
					t.Fatalf("ScanContent = (%q, %q), want (nil, blocked)", out, scan)
				}
				if kind := SecretRuleKind(tc.raw); kind != tc.wantKind {
					t.Fatalf("SecretRuleKind = %q, want %q", kind, tc.wantKind)
				}
				if _, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", tc.raw); !errors.Is(err, ErrSecretBlocked) {
					t.Fatalf("store.Put = %v, want ErrSecretBlocked", err)
				}
			})
		}
	})

	t.Run("clean JSON document stays byte for byte identical", func(t *testing.T) {
		raw := []byte("{\n  \"z\": 9007199254740993,\n  \"a\": [true, false, null, \"alice and bob\"]\n}\n")
		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanClean {
			t.Fatalf("ScanContent status = %q, want clean", scan)
		}
		if !bytes.Equal(out, raw) {
			t.Fatalf("clean JSON mutated:\ngot:  %q\nwant: %q", out, raw)
		}
	})

	t.Run("ordinary token and key result evidence survives storage", func(t *testing.T) {
		// A sanitized runtime usage event and excerpts from the efficiency and progress views.
		for _, raw := range []string{
			`{"type": "assistant", "message": {"role": "assistant", "usage": {"input_tokens": 2, "cache_creation_input_tokens": 14283, "cache_read_input_tokens": 15355, "output_tokens": 2870}}}` + "\n",
			`{"token_report": {"total_tokens": 500, "stages": [{"name": "rework", "cache_read": 500}]}}`,
			`{"password":"Password","properties":{"password":{"type":"string"}},"token":null,"secret":"","api_key":"short","passwd":123}`,
			`{"key_results": [{"key_result": {"title": "Keep the checks green"}, "confirmed_count": 2}]}`,
		} {
			art, err := store.Put(ctx, domain.ArtifactTestReceipt, 1, "", []byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			stored, err := store.Get(ctx, art.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := Envelope(domain.ArtifactTestReceipt, 1, []byte(raw))
			if art.SecretScan != domain.ScanClean || !bytes.Equal(stored, want) {
				t.Fatalf("ordinary evidence changed (scan=%s): %s", art.SecretScan, raw)
			}
		}
	})

	t.Run("two path keys in one object", func(t *testing.T) {
		pgPass := "s3cr3t" + "Pass99"
		pgHost := "db." + "internal:5432"
		dsn := "postgres://" + "alice:" + pgPass + "@" + pgHost + "/app"
		pathA := "/home/" + "alice/a.go"
		pathB := "/home/" + "bob/b.go"
		raw, err := json.Marshal(map[string]any{
			pathB:    2,
			pathA:    1,
			"stdout": fmt.Sprintf("url=%q", dsn),
		})
		if err != nil {
			t.Fatal(err)
		}
		if rawRedacted, _ := domain.RedactText(string(raw)); json.Valid([]byte(rawRedacted)) {
			t.Fatalf("fixture did not break JSON on raw redaction: %s", rawRedacted)
		}

		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanRedacted {
			t.Fatalf("ScanContent status = %q, want redacted", scan)
		}
		if !json.Valid(out) {
			t.Fatalf("redacted output is not valid JSON: %s", out)
		}
		if _, rescan := ScanContent(domain.ArtifactLog, out); rescan != domain.ScanClean {
			t.Fatalf("raw rescan = %q, want clean: %s", rescan, out)
		}
		assertNoSecretLeak(t, out, dsn, pgPass, pgHost, pathA, pathB)

		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("unmarshal redacted JSON: %v", err)
		}
		if decoded["[REDACTED_PATH]"] != float64(1) || decoded["[REDACTED_PATH]#2"] != float64(2) {
			t.Fatalf("deterministic suffixed path keys mismatch: %#v", decoded)
		}

		art, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", raw)
		if err != nil {
			t.Fatalf("store.Put: %v", err)
		}
		if err := store.Verify(ctx, art); err != nil {
			t.Fatalf("store.Verify: %v", err)
		}
	})

	t.Run("invalid token newline next to JSON-breaking secret", func(t *testing.T) {
		pgPass := "s3cr3t" + "Pass99"
		pgHost := "db." + "internal:5432"
		dsn := "postgres://" + "alice:" + pgPass + "@" + pgHost + "/app"
		raw, err := json.Marshal(map[string]any{
			"msg":     "invalid token:\n--- FAIL",
			"encoded": "invalid token:\n---- FAIL",
			"stdout":  fmt.Sprintf("url=%q", dsn),
		})
		if err != nil {
			t.Fatal(err)
		}
		if rawRedacted, _ := domain.RedactText(string(raw)); json.Valid([]byte(rawRedacted)) {
			t.Fatalf("fixture did not break JSON on raw redaction: %s", rawRedacted)
		}

		out, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanRedacted {
			t.Fatalf("ScanContent status = %q, want redacted", scan)
		}
		if !json.Valid(out) {
			t.Fatalf("redacted output is not valid JSON: %s", out)
		}
		if _, rescan := ScanContent(domain.ArtifactLog, out); rescan != domain.ScanClean {
			t.Fatalf("raw rescan = %q, want clean: %s", rescan, out)
		}
		assertNoSecretLeak(t, out, dsn, pgPass, pgHost)

		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("unmarshal redacted JSON: %v", err)
		}
		if msg, _ := decoded["msg"].(string); msg != "invalid token:\n--- FAIL" {
			t.Fatalf("unexpected msg = %q", msg)
		}
		if enc, _ := decoded["encoded"].(string); enc != "invalid [REDACTED_CREDENTIAL] FAIL" {
			t.Fatalf("unexpected encoded = %q", enc)
		}

		art, err := store.Put(ctx, domain.ArtifactAcceptanceReceipt, 1, "evidence", raw)
		if err != nil {
			t.Fatalf("store.Put: %v", err)
		}
		if err := store.Verify(ctx, art); err != nil {
			t.Fatalf("store.Verify: %v", err)
		}
	})

	t.Run("same body twice gives identical bytes", func(t *testing.T) {
		pgPass := "s3cr3t" + "Pass99"
		pgHost := "db." + "internal:5432"
		dsn := "postgres://" + "alice:" + pgPass + "@" + pgHost + "/app"
		raw, err := json.Marshal(map[string]any{
			"/home/" + "bob/b.go":   2,
			"/home/" + "alice/a.go": 1,
			"/home/" + "bob/c.go":   3,
			"stdout":                fmt.Sprintf("url=%q", dsn),
		})
		if err != nil {
			t.Fatal(err)
		}
		first, scan := ScanContent(domain.ArtifactLog, raw)
		if scan != domain.ScanRedacted {
			t.Fatalf("ScanContent status = %q, want redacted", scan)
		}
		for i := range 8 {
			got, gotScan := ScanContent(domain.ArtifactLog, raw)
			if gotScan != scan || !bytes.Equal(got, first) {
				t.Fatalf("iteration %d: got (%q, %q), want (%q, %q)", i, got, gotScan, first, scan)
			}
		}
	})

	t.Run("bodies unchanged from raw scan", func(t *testing.T) {
		tok := "tok_" + "supersecret12345"
		pem := "-----BEGIN " + "PRIVATE KEY-----\n" + "samplekeybody" + "\n-----END " + "PRIVATE KEY-----"
		cases := []struct {
			name     string
			raw      []byte
			wantScan domain.SecretScan
		}{
			{
				name:     "non-JSON text with bearer token",
				raw:      []byte("Authorization: Bearer " + tok + "\n"),
				wantScan: domain.ScanRedacted,
			},
			{
				name:     "clean JSON with unsorted keys duplicate key and large number",
				raw:      []byte(`{"z":1,"a":"alice","z":2,"big":9007199254740993}`),
				wantScan: domain.ScanClean,
			},
			{
				name:     "JSON with secret keeping unsorted keys duplicate key and large number",
				raw:      []byte(`{"z":1,"a":"Authorization: Bearer ` + tok + `","z":2,"big":9007199254740993}`),
				wantScan: domain.ScanRedacted,
			},
			{
				name:     "JSON with two path keys where raw redaction stays valid JSON",
				raw:      []byte(`{"/home/bob/b":2,"/home/alice/a":1}`),
				wantScan: domain.ScanRedacted,
			},
			{
				name:     "JSON with invalid token newline alone (clean)",
				raw:      []byte(`{"msg":"invalid token:\n--- FAIL"}`),
				wantScan: domain.ScanClean,
			},
			{
				name:     "JSON with invalid token newline alone (raw rule match)",
				raw:      []byte(`{"msg":"invalid token:\n---- FAIL"}`),
				wantScan: domain.ScanRedacted,
			},
			{
				name:     "non-JSON private key blocked",
				raw:      []byte(pem),
				wantScan: domain.ScanBlocked,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, scan := ScanContent(domain.ArtifactLog, tc.raw)
				if scan != tc.wantScan {
					t.Fatalf("ScanContent status = %q, want %q", scan, tc.wantScan)
				}
				switch tc.wantScan {
				case domain.ScanBlocked:
					if got != nil {
						t.Fatalf("blocked scan returned %q, want nil", got)
					}
				case domain.ScanClean:
					if !bytes.Equal(got, tc.raw) {
						t.Fatalf("clean scan mutated bytes:\ngot:  %q\nwant: %q", got, tc.raw)
					}
				case domain.ScanRedacted:
					want, _ := domain.RedactText(string(tc.raw))
					if !bytes.Equal(got, []byte(want)) {
						t.Fatalf("redacted bytes differ from raw scan:\ngot:  %q\nwant: %q", got, want)
					}
				}
			})
		}
	})
}

func TestEvidenceJSONRedactsCredentialField(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := NewLocal(LocalConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	value := strings.Repeat("sample", 3)
	raw := []byte(`{"password":"` + value + `","password":"[REDACTED_CREDENTIAL]","entries":[{"API\u005fKEY":"` + value + `"}]}`)
	art, err := store.Put(ctx, domain.ArtifactTestReceipt, 1, "", raw)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get(ctx, art.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := Envelope(domain.ArtifactTestReceipt, 1, []byte(`{"password":"[REDACTED_CREDENTIAL]","password":"[REDACTED_CREDENTIAL]","entries":[{"API\u005fKEY":"[REDACTED_CREDENTIAL]"}]}`))
	if art.SecretScan != domain.ScanRedacted || !bytes.Equal(stored, want) {
		t.Fatalf("stored JSON credential fields were not redacted correctly (scan=%s)", art.SecretScan)
	}
	if err := store.Verify(ctx, art); err != nil {
		t.Fatalf("verify redacted evidence: %v", err)
	}

	framed, digest := Envelope(art.Type, art.SchemaVer, raw)
	if err := store.PutRaw(ctx, digest, framed); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("raw upload = %v, want ErrSecretBlocked", err)
	}
	if _, err := store.Get(ctx, digest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get refused upload = %v, want ErrNotFound", err)
	}
	if _, err := store.Put(ctx, domain.ArtifactOther, 1, "", raw); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("bundle file = %v, want ErrSecretBlocked", err)
	}

	// Match a pre-existing object, or one uploaded directly to object storage.
	if err := os.WriteFile(filepath.Join(root, string(digest)), framed, 0o600); err != nil {
		t.Fatal(err)
	}
	art.SHA256, art.CASRef, art.Size, art.SecretScan = digest, casRef(digest), int64(len(framed)), domain.ScanClean
	if err := store.Verify(ctx, art); !errors.Is(err, ErrSecretBlocked) {
		t.Fatalf("verify unredacted evidence = %v, want ErrSecretBlocked", err)
	}
}

func TestVerifyRejectsStaleArtifactSchema(t *testing.T) {
	ctx := t.Context()
	store, err := NewLocal(LocalConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	art, err := store.Put(ctx, domain.ArtifactReview, 1, "", []byte("Review complete."))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, art); err != nil {
		t.Fatalf("verify original metadata: %v", err)
	}
	wrongType := art
	wrongType.Type = domain.ArtifactLog
	if err := store.Verify(ctx, wrongType); !errors.Is(err, ErrDigestMismatch) {
		t.Errorf("verify mismatched type = %v, want ErrDigestMismatch", err)
	}
	art.SchemaVer++
	if err := store.Verify(ctx, art); !errors.Is(err, ErrDigestMismatch) {
		t.Errorf("verify mismatched schema = %v, want ErrDigestMismatch", err)
	}

	// Multi-repository deliveries have an existing commit-set frame.
	manifest, digest := Envelope("commit-set", 1, []byte(`[]`))
	if err := store.PutRaw(ctx, digest, manifest); err != nil {
		t.Fatal(err)
	}
	commitSet := domain.Artifact{
		Type: domain.ArtifactCommit, SchemaVer: 1, SHA256: digest,
		CASRef: casRef(digest), Size: int64(len(manifest)), SecretScan: domain.ScanClean,
	}
	if err := store.Verify(ctx, commitSet); err != nil {
		t.Fatalf("verify commit-set: %v", err)
	}
	commitSet.SchemaVer++
	if err := store.Verify(ctx, commitSet); !errors.Is(err, ErrDigestMismatch) {
		t.Errorf("verify mismatched commit-set schema = %v, want ErrDigestMismatch", err)
	}
}

func TestLogRedactsJSONCredentialFieldsAmongOutput(t *testing.T) {
	store, err := NewLocal(LocalConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	value := strings.Repeat("sample", 3)
	raw := "started\n" + `{"token":"` + value + `","token_report":{"count":4}}` + "\n" +
		`output: {"password":"` + value + `"}` + "\ndone\n"
	body := []byte(raw)
	wrapped, err := json.Marshal(map[string]string{"stdout": raw})
	if err != nil {
		t.Fatal(err)
	}
	framedReceipt, receiptDigest := Envelope(domain.ArtifactAcceptanceReceipt, 1, wrapped)
	if err := store.PutRaw(t.Context(), receiptDigest, framedReceipt); !errors.Is(err, ErrSecretBlocked) {
		t.Errorf("PutRaw verifier output = %v, want ErrSecretBlocked", err)
	}
	framed, digest := Envelope(domain.ArtifactLog, 1, body)
	if err := store.PutRaw(t.Context(), digest, framed); !errors.Is(err, ErrSecretBlocked) {
		t.Errorf("PutRaw mixed output = %v, want ErrSecretBlocked", err)
	}
	art, err := store.Put(t.Context(), domain.ArtifactLog, 1, "", body)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get(t.Context(), art.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := Envelope(domain.ArtifactLog, 1, []byte(strings.ReplaceAll(raw, value, "[REDACTED_CREDENTIAL]")))
	if art.SecretScan != domain.ScanRedacted || !bytes.Equal(stored, want) {
		t.Fatalf("mixed output credential scan = %s or changed unrelated content", art.SecretScan)
	}
}

func TestJSONCredentialNamesAndWholeValues(t *testing.T) {
	store, err := NewLocal(LocalConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const marker = "[REDACTED_CREDENTIAL]"
	for _, tc := range []struct{ name, value, want string }{
		{"password", "samplevalue,9xK2", marker},
		{"password", "sample value 9xK2", marker},
		{"password", "sample;value", marker},
		{"password", `sample"value'9xK2`, marker},
		{"x-api-key", "samplevalue123", marker},
		{"db.password", "samplevalue123", marker},
		{"client-secret", "samplevalue123", marker},
		{"login.password", "Password", "Password"},
		{"token_report", "four, five and six", "four, five and six"},
		{"input_tokens", "samplevalue123", "samplevalue123"},
		{"key_results", "samplevalue123", "samplevalue123"},
	} {
		t.Run(tc.name+"/"+tc.value, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{tc.name: tc.value})
			body, _ := json.Marshal(map[string]string{tc.name: tc.want})
			art, err := store.Put(t.Context(), domain.ArtifactTestReceipt, 1, "", raw)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := store.Get(t.Context(), art.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := Envelope(domain.ArtifactTestReceipt, 1, body)
			if !bytes.Equal(stored, want) || (art.SecretScan == domain.ScanRedacted) != (tc.want == marker) {
				t.Fatalf("stored %q (scan=%s), want %q", stored, art.SecretScan, want)
			}
		})
	}
}
