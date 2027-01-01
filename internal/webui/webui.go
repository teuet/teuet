// Package webui embeds and serves the lightweight no-build white-box visibility SPA
// (ES modules + HTML/CSS, no separate build) over the kernel's read contract (SPEC §14).
package webui

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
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

// Inline the route selection so the first view module can download with the
// stylesheet. The CSP permits only these fixed bytes.
//
//go:embed static/lib/efficiency-window.js
var efficiencyWindow string

var selectView = strings.ReplaceAll(efficiencyWindow, "\nexport ", "\n") + `const entry = document.currentScript;
const [path, query] = location.hash.slice(1).split("?", 2);
const [first = "", section] = path.split("/").filter(Boolean);
const head = first.toLowerCase();
const view = {team:"activity", efficiency:"insights", evolution:"insights"}[head] || head;
const url = new URL(entry.dataset.startup, location.href);
const paths = {
  work: ["board"],
  now: new URLSearchParams(query).has("ask") ? [] : ["board"],
  activity: section === "decisions" ? [] : ["team"],
  fleet: ["now", "team"],
  ext: [],
  insights: head === "evolution" || section === "evolution" ? [] : ["goals"],
};
if (location.pathname !== "/join") {
  const reads = new Map();
  globalThis.portalReads = reads;
  const get = (path) => fetch(path, { credentials: "include", headers: { Accept: "application/json" } });
  const me = get("/api/v1/auth/me");
  me.catch(() => {});
  reads.set("/api/v1/auth/me", me);
  addEventListener("hashchange", () => reads.clear(), { once: true });
  for (const name of paths[view] || paths.work) {
    const path = "/api/v1/views/" + name;
    const result = me.then((res) => res.ok ? get(path) : null);
    result.catch(() => {});
    reads.set(path, result);
    if (name === "goals") {
      const efficiency = result.then(async (res) => {
        if (!res?.ok) return null;
        const goals = await res.clone().json();
        const to = new Date(goals.as_of);
        if (!Number.isFinite(to.getTime())) return null;
        const requested = Number(new URLSearchParams(query).get("days"));
        const days = WINDOWS.includes(requested) ? requested : DEFAULT_DAYS;
        const effective = Math.min(days, allowedWindows(historyDays(goals)).at(-1));
        const path = "/api/v1/views/efficiency?" + new URLSearchParams(efficiencyRange(effective, to));
        const response = get(path);
        response.catch(() => {});
        return { path, response };
      });
      efficiency.catch(() => {});
      reads.set("efficiency", efficiency);
    }
  }
}
if (["activity", "fleet", "insights", "ext"].includes(view)) url.searchParams.set("view", view);
const script = document.createElement("script");
script.id = "app-entry";
script.type = "module";
script.fetchPriority = "high";
script.src = url;
entry.replaceWith(script);`

var selectViewCSP = func() string {
	hash := sha256.Sum256([]byte(selectView))
	return " 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'"
}()

// ExtensionCSP permits the portal to frame a trusted team page.
func ExtensionCSP() string {
	return strings.Replace(cspHeader, "frame-ancestors 'none'", "frame-ancestors 'self'", 1)
}

func portalCSP(policy string) string {
	return strings.Replace(policy, "script-src 'self'", "script-src 'self'"+selectViewCSP, 1)
}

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

type extensionsKey struct{}

// WithExtensions lets the shell discover pages after sign-in without exposing names publicly.
func WithExtensions(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), extensionsKey{}, true))
}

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
		if clean == "join" {
			w.Header().Set("Vary", "Accept")
			if !acceptsHTML(r.Header.Values("Accept")) {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				if r.Method == http.MethodGet {
					fmt.Fprint(w, "Everyone on the team shares one server. You get your own supervisor, and your own work runs on your own machine. Running items of teammates is optional and off.\nRun: teuet join '<whole invitation link>'\nPaste the entire link, including the part after #.\nOn a shared machine, run teuet join alone and paste the link at the hidden prompt.\nhttps://github.com/teuet/teuet/blob/main/docs/SETUP.md#join-a-team\n")
				}
				return
			}
		}
		if clean == startupAsset || clean == portalStylesAsset {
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

func acceptsHTML(headers []string) bool {
	for _, header := range headers {
		for entry := range strings.SplitSeq(header, ",") {
			media, params, err := mime.ParseMediaType(strings.TrimSpace(entry))
			if err == nil && media == "text/html" {
				if quality, ok := params["q"]; !ok {
					return true
				} else if q, err := strconv.ParseFloat(quality, 64); err == nil && q > 0 {
					return true
				}
			}
		}
	}
	return false
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", portalCSP(cspHeader))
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
			w.Header().Set("Content-Security-Policy", portalCSP(w.csp))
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
	entryModule = regexp.MustCompile(`(<script\b[^>]*\bdata-startup=")(/startup\.js)(">)</script>`)
	assetLink   = regexp.MustCompile(`(<link\b[^>]*\bhref="/[^"?]*\.(?:css|woff2|png))(")`)
)

// versionModules stamps every local module URL with the build version, so a
// deploy changes the whole module graph at once and no cache or edge can pair
// a new module with an old one. File lookup still ignores the query.
func versionModules(name string, data []byte) []byte {
	v := "?v=" + AssetsVersion()
	switch path.Ext(name) {
	case ".html":
		data = entryModule.ReplaceAll(data, []byte("${1}${2}"+v+"${3}"+selectView+"</script>"))
		return assetLink.ReplaceAll(data, []byte("${1}"+v+"${2}"))
	case ".js":
		return jsSpecifier.ReplaceAll(data, []byte("${1}${2}${3}"+v+"${4}"))
	}
	return data
}

// Text assets are compressed when the client accepts gzip.
var textExt = map[string]bool{".html": true, ".css": true, ".js": true, ".mjs": true, ".json": true}

var compressedStartup = func() map[string]func() []byte {
	out := make(map[string]func() []byte, len(startupBundles))
	for view, startup := range startupBundles {
		out[view] = sync.OnceValue(func() []byte {
			return gzipAsset(startup().script, gzip.BestCompression)
		})
	}
	return out
}()

var compressedPortalStyles = sync.OnceValue(func() []byte {
	return gzipAsset(portalStyles(), gzip.BestCompression)
})

var compressedExtensionStyles = sync.OnceValue(func() []byte {
	return gzipAsset(extensionStyles(), gzip.BestCompression)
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
	view := r.URL.Query().Get("view")
	if startupBundles[view] == nil {
		view = ""
	}
	var data []byte
	switch name {
	case startupAsset:
		data = startupBundles[view]().script
	case portalStylesAsset:
		data = portalStyles()
		if r.Context().Value(extensionsKey{}) == true {
			data = extensionStyles()
		}
	default:
		var err error
		data, err = fs.ReadFile(root, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if deferred {
			data = startupBundles[view]().module(name, data)
		} else {
			data = versionModules(name, data)
		}
	}
	if ct, ok := mimeByExt[strings.ToLower(path.Ext(name))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	switch {
	case shell:
		if r.Context().Value(extensionsKey{}) == true {
			data = bytes.Replace(data, []byte("<html "), []byte("<html data-extensions "), 1)
			data = bytes.Replace(data, []byte("/portal.css?v="), []byte("/portal.css?extensions&v="), 1)
		}
		// The entry document is never stored, which also keeps it out of the
		// bfcache: a restored page would keep running the pre-deploy modules.
		// Forbid proxy transformations that inject scripts the content security policy blocks.
		w.Header().Set("Cache-Control", "no-store, no-transform")
		if r.Method == http.MethodGet && r.URL.Path != "/join" {
			for _, endpoint := range []string{"/api/v1/auth/me", "/api/v1/auth/demo/config"} {
				w.Header().Add("Link", "<"+endpoint+">; rel=preload; as=fetch; crossorigin=use-credentials")
			}
		}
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
		switch name {
		case startupAsset:
			body = compressedStartup[view]()
		case portalStylesAsset:
			body = compressedPortalStyles()
			if r.Context().Value(extensionsKey{}) == true {
				body = compressedExtensionStyles()
			}
		default:
			body = gzipAsset(data, gzip.DefaultCompression)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
	}
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(body))
}
