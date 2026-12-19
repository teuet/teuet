package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

type viewerFilter struct {
	aliases map[string]string
	handles *regexp.Regexp
}

// The demo serves a read-only ledger. Build one immutable mapping for all
// transports and sessions, including principals known only through old tokens.
func demoFilter(svc kernel.Service) (viewerFilter, error) {
	ctx := context.Background()
	members, err := svc.Members(ctx)
	if err != nil {
		return viewerFilter{}, err
	}
	tokens, err := svc.Tokens(ctx, nil)
	if err != nil {
		return viewerFilter{}, err
	}
	var ids []string
	for _, m := range members {
		ids = append(ids, string(m.ID))
	}
	for _, token := range tokens {
		switch token.Principal.Kind {
		case domain.PrincipalHuman, domain.PrincipalL3:
			ids = append(ids, string(token.Principal.ID), string(token.Owner))
		}
	}
	slices.Sort(ids)
	f := viewerFilter{aliases: make(map[string]string)}
	var patterns []string
	for _, id := range slices.Compact(ids) {
		if id == "" || id == string(demoViewer.ID) {
			continue
		}
		f.aliases[id] = "member-" + strconv.Itoa(len(f.aliases)+1)
		pattern := regexp.QuoteMeta(id)
		if syntax.IsWordChar(rune(id[0])) {
			pattern = `\b` + pattern
		}
		if syntax.IsWordChar(rune(id[len(id)-1])) {
			pattern += `\b`
		}
		patterns = append(patterns, pattern)
	}
	if len(patterns) > 0 {
		f.handles, err = regexp.Compile(strings.Join(patterns, "|"))
		if err != nil {
			return viewerFilter{}, err
		}
		f.handles.Longest()
	}
	return f, nil
}

// idShape matches the ledger's opaque IDs, hashes, and enum-like handles: a run of
// identifier characters with none of the separators domain.RedactText's rules key on
// (a dot, a slash, an "@", or whitespace). A value in this shape is left unredacted so
// dossier/run/kind-style fields stay usable in a viewer's demo UI (SPEC §14.3-§14.4);
// a secret, URL, email, path, IP, or hostname always carries one of those separators and
// falls through to RedactText instead.
var idShape = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_:\-]*$`)

// viewerSafe reports whether s is an ID/handle/enum value or an RFC3339 timestamp, so it
// must pass through a viewer's response filter unchanged rather than through RedactText.
func viewerSafe(s string) bool {
	if s == "" || idShape.MatchString(s) {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}

// redactForViewer walks a value decoded from JSON (string, float64, bool, nil,
// []any, or map[string]any — the shapes encoding/json produces) and redacts every
// member ID in a public demo. Other IDs and timestamps pass through. Free text uses the same
// domain.RedactText rules the external snapshot uses (SPEC §14.3). It mutates slices
// and maps in place and returns the (possibly replaced) value, so a field added to a
// response later is covered automatically without touching this function.
func (f viewerFilter) redactForViewer(v any) any {
	switch t := v.(type) {
	case string:
		if alias, ok := f.aliases[t]; ok {
			return alias
		}
		if viewerSafe(t) {
			return t
		}
		safe, _ := domain.RedactText(t)
		if f.handles != nil {
			return f.handles.ReplaceAllStringFunc(safe, func(id string) string { return f.aliases[id] })
		}
		return safe
	case []any:
		for i, e := range t {
			t[i] = f.redactForViewer(e)
		}
		return t
	case map[string]any:
		for k, e := range t {
			t[k] = f.redactForViewer(e)
		}
		return t
	default:
		return v
	}
}

// redactJSONBody decodes body as a JSON document, redacts every string value for a
// viewer, and re-encodes it. A body that is not a JSON document it can decode (a
// non-JSON SSE comment line, say) is returned unchanged.
func (f viewerFilter) redactJSONBody(body []byte) []byte {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return body
	}
	out, err := json.Marshal(f.redactForViewer(decoded))
	if err != nil {
		return body
	}
	return out
}

// sseDataLine isolates an SSE frame's "data: <json>" line so its JSON payload can be
// redacted without disturbing the frame's id/event lines (cursor numbers and event
// kinds are enum/ID-shaped already and carry no secret).
var sseDataLine = regexp.MustCompile(`(?m)^data: (.*)$`)

// redactResponseBytes applies redactJSONBody to one write's bytes: the whole body
// when it is a JSON document (writeJSON writes its entire response in one Write
// call), or just the "data: " line's payload when it is one SSE frame (the stream
// handler writes one frame, or one keepalive/comment line, per Write call).
func (f viewerFilter) redactResponseBytes(p []byte) []byte {
	if trimmed := bytes.TrimSpace(p); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return f.redactJSONBody(p)
	}
	return sseDataLine.ReplaceAllFunc(p, func(line []byte) []byte {
		m := sseDataLine.FindSubmatch(line)
		if len(m) != 2 {
			return line
		}
		return append([]byte("data: "), f.redactJSONBody(m[1])...)
	})
}

// redactingWriter is the single response-layer filter a viewer principal's output
// passes through (SPEC §14.3-§14.4): every byte slice written — one JSON response
// body, or one SSE frame — is redacted before it reaches the real ResponseWriter, so
// a newly added field or route is covered without per-handler redaction to remember.
type redactingWriter struct {
	http.ResponseWriter
	viewerFilter
}

func (w redactingWriter) Write(p []byte) (int, error) {
	if _, err := w.ResponseWriter.Write(w.redactResponseBytes(p)); err != nil {
		return 0, err
	}
	// Report the original length written, matching what Write's caller (writeJSON's
	// single call, or the SSE stream's one frame per flush) expects to see succeed.
	return len(p), nil
}

// Unwrap lets http.ResponseController reach the underlying ResponseWriter's Flush,
// SetWriteDeadline, and Hijack, which redactingWriter does not implement itself.
func (w redactingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
