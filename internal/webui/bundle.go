package webui

import (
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

var cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)

// portalStyles joins the stylesheets without their comments, which every cold open would pay for.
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
	return cssComment.ReplaceAll([]byte(styles.String()), nil)
})

// The browser selects the first view from the hash. Deferred imports carry
// that same selection so they share the shell's module instances.
var startupBundles = map[string]func() bundle{
	"":         startupBundle("work"),
	"activity": startupBundle("activity"),
	"fleet":    startupBundle("fleet"),
	"insights": startupBundle("insights"),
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
		source := dynamicJS.ReplaceAllStringFunc(sources[name], func(expr string) string {
			dep := localModule(name, dynamicJS.FindStringSubmatch(expr)[1])
			if _, bundled := out.exports[dep]; bundled {
				return fmt.Sprintf("Promise.resolve().then(() => loadModule(%q))", dep)
			}
			return fmt.Sprintf("importDeferred(%q)", "/"+dep+out.query+"&bundle")
		})
		fmt.Fprintf(&script, "\n// %s\nfactories[%q] = () => {\n%s\nreturn Object.freeze({%s});\n};\n",
			name, name, source, strings.Join(out.exports[name], ", "))
	}
	fmt.Fprintf(&script, `
const build = %q;
async function importDeferred(url) {
  try {
    return await import(url);
  } catch (error) {
    const health = await loadModule("lib/api.js").getHealth().catch(() => null);
    loadModule("app.js").checkBuild(health, build);
    throw error;
  }
}
if (globalThis.document?.getElementById("app-entry")?.src === import.meta.url) {
  const app = loadModule("app.js");
  const requested = new URL(import.meta.url).searchParams.get("v");
  if (requested !== build) app.checkBuild({ build }, requested);
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", app.start, { once: true });
  else app.start();
}
`, AssetsVersion())
	out.script = []byte(sourceNote.ReplaceAllString(script.String(), ""))
	return out
}

func (b bundle) module(name string, data []byte) []byte {
	entryImport := fmt.Sprintf("import { loadModule } from %q;\n", "/"+startupAsset+b.query)
	if names, ok := b.exports[name]; ok {
		return []byte(entryImport + fmt.Sprintf("export const { %s } = loadModule(%q);\n", strings.Join(names, ", "), name))
	}
	// Deferred modules use namespaces already loaded by startup alongside
	// native imports of other deferred modules.
	usesBundle := false
	source := staticImport.ReplaceAllStringFunc(string(data), func(decl string) string {
		m := staticImport.FindStringSubmatch(decl)
		dep := localModule(name, m[2])
		if _, bundled := b.exports[dep]; bundled {
			usesBundle = true
			return moduleBinding(m[1], dep)
		}
		return decl
	})
	if usesBundle {
		source = entryImport + source
	}
	return []byte(jsSpecifier.ReplaceAllString(source, "${1}${2}${3}"+b.query+"&bundle"+"${4}"))
}
