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

const startupAsset = "startup.js"

var startupBundle = sync.OnceValue(func() bundle {
	return buildBundle(StaticFS(), []string{"app.js", "views/work.js", "views/activity.js", "views/fleet.js", "views/insights.js"})
})

type bundle struct {
	script  []byte
	exports map[string][]string
}

var (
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

func bundleVersion() string {
	return "?v=" + AssetsVersion() + "&bundle"
}

// A hash route is visible only to the browser. Send the shell and the four view
// graphs together, and evaluate each view's factory only when it is opened.
// Source modules use named/namespace imports and immutable exported bindings.
func buildBundle(root fs.FS, entries []string) bundle {
	var script strings.Builder
	out := bundle{exports: map[string][]string{}}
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
	for _, entry := range entries {
		add(entry)
	}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		source := dynamicJS.ReplaceAllStringFunc(sources[name], func(expr string) string {
			dep := localModule(name, dynamicJS.FindStringSubmatch(expr)[1])
			if _, bundled := out.exports[dep]; bundled {
				return fmt.Sprintf("Promise.resolve().then(() => loadModule(%q))", dep)
			}
			return fmt.Sprintf("importDeferred(%q)", "/"+dep+bundleVersion())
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
  if (requested === build) app.start();
  else app.checkBuild({ build }, requested);
}
`, AssetsVersion())
	out.script = []byte(script.String())
	return out
}

func (b bundle) module(name string, data []byte) []byte {
	if name == startupAsset {
		return b.script
	}
	entryImport := fmt.Sprintf("import { loadModule } from %q;\n", "/"+startupAsset+"?v="+AssetsVersion())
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
	return []byte(jsSpecifier.ReplaceAllString(source, "${1}${2}${3}"+bundleVersion()+"${4}"))
}
