package webui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func serve(t *testing.T, url string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != 200 {
		t.Fatalf("GET %s = %d", url, rec.Code)
	}
	return rec.Body.String()
}

func TestEntryModuleCarriesBuildVersion(t *testing.T) {
	want := `data-startup="/startup.js?v=` + AssetsVersion() + `"`
	if !strings.Contains(serve(t, "/"), want) {
		t.Fatalf("index.html lacks %s", want)
	}
}

func TestServedImportsCarryBuildVersion(t *testing.T) {
	v := "?v=" + AssetsVersion()
	if !strings.Contains(serve(t, "/views/efficiency.js"), "components.js"+v) {
		t.Fatal("efficiency.js import of components.js not versioned")
	}
	unversioned := regexp.MustCompile(`(?m)(\bfrom\s*|\bimport\s*\(\s*|^\s*import\s*)["']\.{1,2}/[^"'?]*\.js["']`)
	_ = fs.WalkDir(StaticFS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(name, ".js") {
			if m := unversioned.FindString(serve(t, "/"+name)); m != "" {
				t.Errorf("%s: unversioned specifier %s", name, m)
			}
		}
		return err
	})
}

func TestVersionModulesTouchesOnlyLocalJSSpecifiers(t *testing.T) {
	v := "?v=" + AssetsVersion()
	in := `import a from './a.js';
import { b } from "../lib/b.js";
export * from './c.js';
import './side.js';
const d = await import('./d.js');
import x from 'lodash';
import y from 'https://cdn.test/y.js';
import z from './data.json';
const s = "see ./e.js";
`
	got := string(versionModules("m.js", []byte(in)))
	for _, w := range []string{"'./a.js" + v + "'", `"../lib/b.js` + v + `"`, "'./c.js" + v + "'", "'./side.js" + v + "'", "('./d.js" + v + "')"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %s in\n%s", w, got)
		}
	}
	for _, w := range []string{"'lodash'", "'https://cdn.test/y.js'", "'./data.json'", `"see ./e.js"`} {
		if !strings.Contains(got, w) {
			t.Errorf("%s was altered in\n%s", w, got)
		}
	}
	if n := strings.Count(got, "?v="); n != 5 {
		t.Errorf("want 5 versioned specifiers, got %d", n)
	}
	if string(versionModules("x.css", []byte(in))) != in {
		t.Error("non-js/html asset rewritten")
	}
}

func TestVersionedURLResolvesSameFile(t *testing.T) {
	for _, p := range []string{"/lib/components.js", "/views/efficiency.js"} {
		if serve(t, p) != serve(t, p+"?v="+AssetsVersion()) {
			t.Errorf("%s differs with version query", p)
		}
	}
}

func TestStylesheetAndFontLinksCarryBuildVersion(t *testing.T) {
	v := "?v=" + AssetsVersion()
	html := serve(t, "/")
	links := regexp.MustCompile(`<link\b[^>]*\bhref="(/[^"]*\.(?:css|woff2)[^"]*)"`).FindAllStringSubmatch(html, -1)
	if len(links) != 1 {
		t.Fatalf("want one bundled stylesheet link, got %v", links)
	}
	for _, m := range links {
		if !strings.HasSuffix(m[1], v) {
			t.Errorf("link %s lacks %s", m[1], v)
			continue
		}
		p := strings.TrimSuffix(m[1], v)
		if serve(t, p) != serve(t, m[1]) {
			t.Errorf("%s differs with version query", p)
		}
	}
	got := string(versionModules("index.html", []byte(`<link rel="stylesheet" href="/a.css?v=1"><link href="https://x.test/b.css">`)))
	if strings.Count(got, "?v=") != 1 || strings.Contains(got, "b.css"+v) {
		t.Errorf("already-versioned or external link altered: %s", got)
	}
}
