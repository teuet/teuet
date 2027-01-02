package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/webui"
)

type portalExtensions struct {
	names []string
	hosts map[string]*url.URL
}

var extensionName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,39}$`)

func parsePortalExtensions(entries []string) (portalExtensions, error) {
	ext := portalExtensions{names: []string{}, hosts: make(map[string]*url.URL)}
	for _, entry := range entries {
		name, address, _ := strings.Cut(entry, "=")
		base, err := url.Parse(address)
		if !extensionName.MatchString(name) || err != nil || base.Hostname() == "" ||
			(base.Scheme != "http" && base.Scheme != "https") || base.User != nil ||
			base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
			return ext, fmt.Errorf("invalid --portal-extension: expected NAME=HTTP(S)_URL without credentials, query or fragment")
		}
		if ext.hosts[name] != nil {
			return ext, fmt.Errorf("duplicate --portal-extension name %q", name)
		}
		ext.names = append(ext.names, name)
		ext.hosts[name] = base
	}
	return ext, nil
}

var extensionClient = &http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

const (
	extensionLimit        = 4 << 20
	extensionRequestLimit = 1 << 20
)

var errBadGateway = &rpcError{http.StatusBadGateway, "bad_gateway", "extension backend unavailable"}

func (s *Server) extension(w http.ResponseWriter, r *http.Request, auth domain.AuthenticatedPrincipal) {
	// An extension call never sets a cookie, including a sliding session renewal.
	w.Header().Del("Set-Cookie")
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	path := strings.TrimPrefix(r.URL.Path, "/x/")
	if path == "" && read {
		writeJSON(w, r, http.StatusOK, s.extensions.names)
		return
	}
	name, tail, slash := strings.Cut(path, "/")
	base := s.extensions.hosts[name]
	if !slash || base == nil || strings.Contains(tail, "\\") || (read && r.ContentLength != 0) {
		http.NotFound(w, r)
		return
	}
	for _, part := range strings.Split(tail, "/") {
		if part == ".." || part == "." {
			http.NotFound(w, r)
			return
		}
	}
	var reqBody io.Reader
	if !read {
		data, err := readExtensionBody(w, r)
		if err != nil {
			w.Header().Set("Content-Security-Policy", webui.ExtensionCSP())
			writeError(w, r, err)
			return
		}
		if len(data) > 0 {
			reqBody = bytes.NewReader(data)
		}
	}
	target := *base
	target.Path = strings.TrimSuffix(base.Path, "/") + "/" + tail
	target.RawQuery = r.URL.RawQuery
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), reqBody)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req.GetBody = nil
	// Build both header sets from scratch. In particular, never forward browser
	// credentials, a claimed identity, upstream cookies or redirect locations.
	req.Header.Set("X-Teuet-Member", string(auth.Owner))
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if ct := r.Header.Get("Content-Type"); !read && ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if serveExtension(w, req, read) {
		return
	}
	if !read {
		w.Header().Set("Content-Security-Policy", webui.ExtensionCSP())
		writeError(w, r, errBadGateway)
		return
	}
	// Iframe load fires even for HTTP errors. Give the parent a marker it can read.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Header.Get("Sec-Fetch-Dest") != "iframe" {
		w.WriteHeader(http.StatusBadGateway)
	}
	_, _ = io.WriteString(w, `<!doctype html><html data-extension-unavailable></html>`)
}

func readExtensionBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	if r.ContentLength > extensionRequestLimit {
		return nil, errTooLarge
	}
	body := http.MaxBytesReader(w, r.Body, extensionRequestLimit)
	defer body.Close()
	data, err := io.ReadAll(body)
	var sizeError *http.MaxBytesError
	if errors.As(err, &sizeError) {
		return nil, errTooLarge
	}
	if err != nil {
		return nil, errBadRequest
	}
	return data, nil
}

// Buffer the bounded response so a timeout or oversized body never leaves a partial response.
func serveExtension(w http.ResponseWriter, req *http.Request, read bool) bool {
	res, err := extensionClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if read && res.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, extensionLimit+1))
	if err != nil || len(body) > extensionLimit {
		return false
	}
	w.Header().Set("Content-Security-Policy", webui.ExtensionCSP())
	if ct := res.Header.Get("Content-Type"); ct != "" || read {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(res.StatusCode)
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
	return true
}
