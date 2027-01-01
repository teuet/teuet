package webui

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	startupAsset      = "startup.js"
	portalStylesAsset = "portal.css"
)

var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	blankLines = regexp.MustCompile(`\n(?:[ \t]*\n)+`)
	cssIndent  = regexp.MustCompile(`(?m)^[ \t]+|[ \t]+$`)
	cssSpacing = strings.NewReplacer(
		"; ", ";", ": ", ":", ", ", ",", " {", "{", "{ ", "{",
		";\n", ";", "{\n", "{", "}\n", "}", ",\n", ",",
	)
)

// portalStyles joins the stylesheets without their comments, blank lines, or indentation,
// which every cold open would otherwise pay for.
var portalStyles = sync.OnceValue(func() []byte {
	root := StaticFS()
	var styles strings.Builder
	for _, name := range []string{
		"styles.css", "css/shell.css", "css/tree.css", "css/goal-map.css", "css/detail.css",
		"css/attention.css", "css/activity.css", "css/fleet.css", "css/insights.css", "css/motion.css",
	} {
		data, err := fs.ReadFile(root, name)
		if err != nil {
			panic(err)
		}
		styles.Write(data)
		styles.WriteByte('\n')
	}
	stripped := cssComment.ReplaceAllString(styles.String(), "")
	stripped = cssIndent.ReplaceAllString(stripped, "")
	return []byte(cssSpacing.Replace(strings.TrimSpace(blankLines.ReplaceAllString(stripped, "\n"))))
})

var extensionStyles = sync.OnceValue(func() []byte {
	extra, err := fs.ReadFile(StaticFS(), "css/extensions.css")
	if err != nil {
		panic(err)
	}
	return bytes.Join([][]byte{portalStyles(), extra}, []byte("\n"))
})

// The browser selects the first view from the hash. Deferred imports carry
// that same selection so they share the shell's module instances.
var startupBundles = map[string]func() bundle{
	"":         startupBundle("work"),
	"activity": startupBundle("activity"),
	"fleet":    startupBundle("fleet"),
	"insights": startupBundle("insights"),
	"ext":      startupBundle("ext"),
}

func startupBundle(view string) func() bundle {
	return sync.OnceValue(func() bundle {
		return buildBundle(StaticFS(), view)
	})
}

type bundle struct {
	script  []byte
	query   string
	exports map[string][]string
}

var (
	// Startup modules use standalone line comments for source notes.
	sourceNote   = regexp.MustCompile(`(?m)^[ \t]*//[^\n]*`)
	staticImport = regexp.MustCompile(`(?m)^import +(?s:(\{[^}]*\}|\* as \w+)) +from +["'](\.{1,2}/[^"']+\.js)["'];[ \t]*$`)
	exportDecl   = regexp.MustCompile(`(?m)^export ((?:async )?function|class|const) ([A-Za-z_$][\w$]*)`)
	moduleDecl   = regexp.MustCompile(`(?m)^(import|export)\s`)
	dynamicJS    = regexp.MustCompile(`\bimport\(["'](\.{1,2}/[^"']+\.js)["']\)`)
)

func localModule(from, specifier string) string {
	return path.Join(path.Dir(from), specifier)
}

func moduleBinding(binding, name string) string {
	binding = strings.TrimPrefix(binding, "* as ")
	// Named import aliases become object destructuring aliases.
	binding = strings.ReplaceAll(binding, " as ", ": ")
	return fmt.Sprintf("const %s = loadModule(%q);", binding, name)
}

// Source modules use named/namespace imports and immutable exported bindings.
func buildBundle(root fs.FS, view string) bundle {
	var script strings.Builder
	out := bundle{query: "?v=" + AssetsVersion(), exports: map[string][]string{}}
	if view != "work" {
		out.query += "&view=" + view
	}
	fmt.Fprintln(&script, "const factories = Object.create(null), modules = Object.create(null);")
	fmt.Fprintln(&script, "export function loadModule(name) { return modules[name] ??= factories[name](); }")

	sources := map[string]string{}
	var add func(string)
	active := map[string]bool{}
	add = func(name string) {
		if active[name] {
			panic("webui: circular startup import: " + name)
		}
		if _, ok := out.exports[name]; ok {
			return
		}
		active[name] = true
		data, err := fs.ReadFile(root, name)
		if err != nil {
			panic(err)
		}
		source := staticImport.ReplaceAllStringFunc(string(data), func(decl string) string {
			m := staticImport.FindStringSubmatch(decl)
			dep := localModule(name, m[2])
			add(dep)
			return moduleBinding(m[1], dep)
		})
		var names []string
		source = exportDecl.ReplaceAllStringFunc(source, func(decl string) string {
			names = append(names, exportDecl.FindStringSubmatch(decl)[2])
			return strings.TrimPrefix(decl, "export ")
		})
		if moduleDecl.MatchString(source) {
			panic("webui: unsupported startup module declaration: " + name + ": " + moduleDecl.FindString(source))
		}
		out.exports[name] = names
		delete(active, name)
		sources[name] = source
	}
	add("app.js")
	add("views/" + view + ".js")
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		source, _, _ := out.rewriteDynamic(name, sources[name])
		fmt.Fprintf(&script, "\n// %s\nfactories[%q] = () => {\n%s\nreturn Object.freeze({%s});\n};\n",
			name, name, source, strings.Join(out.exports[name], ", "))
	}
	fmt.Fprintf(&script, `
const build = %q;
const deferred = Object.create(null), tries = Object.create(null);
export function importDeferred(url) {
  if (deferred[url]) return deferred[url];
  const n = tries[url] || 0;
  const target = n ? `+"`${url}${url.includes(\"?\") ? \"&\" : \"?\"}try=${n}`"+` : url;
  const p = import(target).catch(async (error) => {
    if (deferred[url] === p) delete deferred[url];
    tries[url] = n + 1;
    const health = await loadModule("lib/api.js").getHealth().catch(() => null);
    loadModule("app.js").checkBuild(health, build);
    throw error;
  });
  return (deferred[url] = p);
}
if (globalThis.document?.getElementById("app-entry")?.src === import.meta.url) {
  const app = loadModule("app.js");
  const requested = new URL(import.meta.url).searchParams.get("v");
  if (requested !== build) app.checkBuild({ build }, requested);
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", app.start, { once: true });
  else app.start();
}
`, AssetsVersion())
	stripped := sourceNote.ReplaceAllString(script.String(), "")
	out.script = []byte(strings.TrimSpace(blankLines.ReplaceAllString(stripped, "\n")))
	return out
}

func (b bundle) rewriteDynamic(name, source string) (string, bool, bool) {
	usesLoad, usesDeferred := false, false
	out := dynamicJS.ReplaceAllStringFunc(source, func(expr string) string {
		dep := localModule(name, dynamicJS.FindStringSubmatch(expr)[1])
		if _, bundled := b.exports[dep]; bundled {
			usesLoad = true
			return fmt.Sprintf("Promise.resolve().then(() => loadModule(%q))", dep)
		}
		usesDeferred = true
		return fmt.Sprintf("importDeferred(%q)", "/"+dep+b.query+"&bundle")
	})
	return out, usesLoad, usesDeferred
}

func (b bundle) module(name string, data []byte) []byte {
	if names, ok := b.exports[name]; ok {
		entryImport := fmt.Sprintf("import { loadModule } from %q;\n", "/"+startupAsset+b.query)
		return []byte(entryImport + fmt.Sprintf("export const { %s } = loadModule(%q);\n", strings.Join(names, ", "), name))
	}
	// Deferred modules use namespaces already loaded by startup alongside
	// native imports of other deferred modules.
	usesLoad := false
	source := staticImport.ReplaceAllStringFunc(string(data), func(decl string) string {
		m := staticImport.FindStringSubmatch(decl)
		dep := localModule(name, m[2])
		if _, bundled := b.exports[dep]; bundled {
			usesLoad = true
			return moduleBinding(m[1], dep)
		}
		return decl
	})
	source, dynLoad, usesDeferred := b.rewriteDynamic(name, source)
	usesLoad = usesLoad || dynLoad
	if usesLoad || usesDeferred {
		var imports []string
		if usesLoad {
			imports = append(imports, "loadModule")
		}
		if usesDeferred {
			imports = append(imports, "importDeferred")
		}
		source = fmt.Sprintf("import { %s } from %q;\n", strings.Join(imports, ", "), "/"+startupAsset+b.query) + source
	}
	return []byte(jsSpecifier.ReplaceAllString(source, "${1}${2}${3}"+b.query+"&bundle"+"${4}"))
}
