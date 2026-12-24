package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
