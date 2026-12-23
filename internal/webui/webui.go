// Package webui embeds and serves the lightweight no-build white-box visibility SPA
// (ES modules + HTML/CSS, no separate build) over the kernel's read contract (SPEC §14).
package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed all:static
var embeddedStatic embed.FS

//go:embed bundle.go
var bundleSource []byte

const (
	cspHeader          = "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data: blob:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
	turnstileCSPHeader = "default-src 'self'; style-src 'self'; script-src 'self' https://challenges.cloudflare.com; frame-src https://challenges.cloudflare.com; img-src 'self' data: blob:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
)

var mimeByExt = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".json": "application/json; charset=utf-8",
	".svg":  "image/svg+xml",
	".png":  "image/png",
	".ico":  "image/x-icon",
}

// StaticFS returns the embedded static asset tree rooted at static/.
func StaticFS() fs.FS {
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		panic("webui: embedded static root missing: " + err.Error())
	}
	return sub
}

var assetsVersion = sync.OnceValue(func() string {
	root := StaticFS()
	h := sha256.New()
	h.Write(bundleSource)
	// WalkDir visits entries in lexical order, so the digest is deterministic.
	_ = fs.WalkDir(root, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(root, name)
		if err == nil {
			fmt.Fprintf(h, "%s\x00%d\x00", name, len(data))
			h.Write(data)
		}
		return err
	})
	if v := hex.EncodeToString(h.Sum(nil))[:12]; v != "" {
		return v
	}
	return "dev"
})

// AssetsVersion identifies the embedded client files and bundle generator.
// It needs no VCS metadata, so archive-based builds get it too.
func AssetsVersion() string { return assetsVersion() }

// Handler returns an http.Handler serving the embedded SPA shell (index.html) and static ES modules
// with strict Content-Security-Policy and MIME types (SPEC §14).
func Handler() http.Handler {
	root := StaticFS()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if clean == startupAsset {
			serveEmbeddedFile(w, r, root, clean, false)
			return
		}
		if clean == "" || clean == "index.html" {
			serveEmbeddedFile(w, r, root, "index.html", true)
			return
		}

		if info, err := fs.Stat(root, clean); err == nil && !info.IsDir() {
			serveEmbeddedFile(w, r, root, clean, false)
			return
		}

		if shouldNotFallback(clean) {
			http.NotFound(w, r)
			return
		}

		serveEmbeddedFile(w, r, root, "index.html", true)
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", cspHeader)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

// WithTurnstileCSP wraps a WebUI handler so responses permit Cloudflare Turnstile's
// widget script and challenge iframe (SPEC §14.4). Used only in demo mode when a
// Turnstile site key is configured.
func WithTurnstileCSP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&cspWriter{ResponseWriter: w, csp: turnstileCSPHeader}, r)
	})
}

type cspWriter struct {
	http.ResponseWriter
	csp         string
	wroteHeader bool
}

func (w *cspWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if w.Header().Get("Content-Security-Policy") != "" {
			w.Header().Set("Content-Security-Policy", w.csp)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *cspWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *cspWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func shouldNotFallback(clean string) bool {
	if path.Ext(clean) != "" {
		return true
	}
	return clean == "api" || strings.HasPrefix(clean, "api/") ||
		clean == "node" || strings.HasPrefix(clean, "node/") ||
		clean == "deadman" || strings.HasPrefix(clean, "deadman/") ||
		clean == "lib" || strings.HasPrefix(clean, "lib/") ||
		clean == "views" || strings.HasPrefix(clean, "views/")
}

var (
	// A relative .js specifier after `from`, a bare `import`, or `import(`.
	jsSpecifier = regexp.MustCompile(`(\bfrom\s*|\bimport\s*\(\s*|(?m:^\s*)import\s*)(["'])(\.{1,2}/[^"'?#]*\.js)(["'])`)
	entryModule = regexp.MustCompile(`(<script\b[^>]*\bsrc=")(/startup\.js)(")`)
	assetLink   = regexp.MustCompile(`(<link\b[^>]*\bhref="/[^"?]*\.(?:css|woff2|png))(")`)
)

// versionModules stamps every local module URL with the build version, so a
// deploy changes the whole module graph at once and no cache or edge can pair
// a new module with an old one. File lookup still ignores the query.
func versionModules(name string, data []byte) []byte {
	v := "?v=" + AssetsVersion()
	switch path.Ext(name) {
	case ".html":
		data = entryModule.ReplaceAll(data, []byte("${1}${2}"+v+"${3}"))
		return assetLink.ReplaceAll(data, []byte("${1}"+v+"${2}"))
	case ".js":
		return jsSpecifier.ReplaceAll(data, []byte("${1}${2}${3}"+v+"${4}"))
	}
	return data
}

// Text assets are compressed when the client accepts gzip.
var textExt = map[string]bool{".html": true, ".css": true, ".js": true, ".mjs": true, ".json": true}

var compressedStartup = sync.OnceValue(func() []byte {
	return gzipAsset(startupBundle().script, gzip.BestCompression)
})

func gzipAsset(data []byte, level int) []byte {
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, level)
	_, _ = gz.Write(data)
	_ = gz.Close()
	return buf.Bytes()
}

func serveEmbeddedFile(w http.ResponseWriter, r *http.Request, root fs.FS, name string, shell bool) {
	deferred := path.Ext(name) == ".js" && r.URL.Query().Has("bundle")
	if deferred && r.URL.Query().Get("v") != AssetsVersion() {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "asset version changed", http.StatusConflict)
		return
	}
	var data []byte
	if name != startupAsset {
		var err error
		data, err = fs.ReadFile(root, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	switch {
	case name == startupAsset, deferred:
		data = startupBundle().module(name, data)
	default:
		data = versionModules(name, data)
	}
	if ct, ok := mimeByExt[strings.ToLower(path.Ext(name))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	switch {
	case shell:
		// The entry document is never stored, which also keeps it out of the
		// bfcache: a restored page would keep running the pre-deploy modules.
		// Forbid proxy transformations that inject scripts the content security policy blocks.
		w.Header().Set("Cache-Control", "no-store, no-transform")
	case path.Ext(name) == ".woff2":
		w.Header().Set("Cache-Control", "public, max-age=300")
	case r.URL.Query().Get("v") == AssetsVersion():
		// This exact URL (path + ?v=<build digest>) can only ever hold this one
		// build's bytes: versionModules stamps every reference to it with the
		// current digest, and a later deploy changes the digest (and so the URL)
		// rather than the bytes behind this one. That is what "immutable" promises,
		// so a cold load's static assets need no revalidation round trip at all
		// (W70 requirement 1) -- unlike a request for the bare path (no query, or a
		// stale digest left over from an open tab across a deploy), which still
		// revalidates below.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		// Revalidate every use: the content ETag lets a deploy propagate at
		// once while an unchanged asset costs only a 304. The ETag is always over
		// the uncompressed bytes, so it names the same version whether or not
		// this particular request ends up gzipped.
		sum := sha256.Sum256(data)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
		w.Header().Set("Cache-Control", "no-cache")
	}
	body := data
	if textExt[strings.ToLower(path.Ext(name))] && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		if name == startupAsset {
			body = compressedStartup()
		} else {
			body = gzipAsset(data, gzip.DefaultCompression)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
	}
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(body))
}
