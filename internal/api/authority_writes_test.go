package api

import (
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Follow local helpers by name, including callbacks and method values. Keep the
// kernel and API separate so a client method cannot stand in for the service.
type functions map[string][]*ast.BlockStmt

func (f functions) reaches(root ast.Node, writers map[string]bool) bool {
	seen := map[ast.Node]bool{}
	var visit func(ast.Node) bool
	visit = func(root ast.Node) bool {
		if seen[root] {
			return false
		}
		seen[root] = true
		for node := range ast.Preorder(root) {
			var name string
			switch n := node.(type) {
			case *ast.SelectorExpr:
				// An unbound receiver is a package qualifier such as errors.Join.
				if id, ok := n.X.(*ast.Ident); ok && id.Obj == nil {
					continue
				}
				name = n.Sel.Name
			case *ast.Ident:
				// Follow a handler assigned to a local before registration.
				if n.Obj != nil && n.Obj.Kind != ast.Fun {
					assign, ok := n.Obj.Decl.(*ast.AssignStmt)
					if ok && len(assign.Rhs) == 1 && visit(assign.Rhs[0]) {
						return true
					}
					continue
				}
				// Unbound exported names also occur in selectors and struct fields.
				if n.Obj == nil && ast.IsExported(n.Name) {
					continue
				}
				name = n.Name
			default:
				continue
			}
			if writers[name] {
				return true
			}
			for _, body := range f[name] {
				if visit(body) {
					return true
				}
			}
		}
		return false
	}
	return visit(root)
}

func sourceFunctions(t *testing.T, dir string) functions {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	bodies := functions{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		bodies.add(t, file, nil)
	}
	return bodies
}

func (f functions) add(t *testing.T, file string, source any) {
	t.Helper()
	src, err := parser.ParseFile(gotoken.NewFileSet(), file, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range src.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			name := fn.Name.Name
			f[name] = append(f[name], fn.Body)
		}
	}
}

func (f functions) ledgerWriters(t *testing.T, service reflect.Type) map[string]bool {
	t.Helper()
	// Store.View is a snapshot. Update and the separate heartbeat both write.
	storeWrites := map[string]bool{"Update": true, "RecordL3Heartbeat": true}
	writers := map[string]bool{}
	for i := range service.NumMethod() {
		name := service.Method(i).Name
		if len(f[name]) == 0 {
			t.Fatalf("cannot inspect %s.%s", service, name)
		}
		for _, body := range f[name] {
			if f.reaches(body, storeWrites) {
				writers[name] = true
			}
		}
	}
	return writers
}

// The last argument is the handler, outside the shared authentication gate.
// Keep a result even for reads so missing source fails.
func (f functions) getWrites(writers map[string]bool) map[string]bool {
	handlers := map[string]bool{}
	for _, bodies := range f {
		for _, body := range bodies {
			for node := range ast.Preorder(body) {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					continue
				}
				if pattern := getPattern(call); pattern != "" {
					handler := call.Args[len(call.Args)-1]
					handlers[pattern] = handlers[pattern] || f.reaches(handler, writers)
				}
			}
		}
	}
	return handlers
}

func getPattern(call *ast.CallExpr) string {
	// open and handle take the pattern first. query and readView take the router first.
	for _, arg := range call.Args[:2] {
		if pattern := routePattern(arg); strings.HasPrefix(pattern, "GET ") {
			return pattern
		}
	}
	return ""
}

func TestWritingQueryAndGET(t *testing.T) {
	type queries interface {
		Remember()
		Lookup()
	}
	service := functions{}
	service.add(t, "kernel.go", `package kernel
		func (s *service) Remember() { s.save() }
		func (s *service) save() { s.db.Update(ctx, apply) }
		func (s *service) Lookup() { s.db.View(ctx, read) }
	`)
	writers := service.ledgerWriters(t, reflect.TypeFor[queries]())
	if !writers["Remember"] || writers["Lookup"] {
		t.Fatalf("expected only Remember to write, got %v", writers)
	}
	api := functions{}
	api.add(t, "api.go", `package api
		func (rt router) reads() {
			handler := rt.remember
			query(rt, "GET /remember", planners, handler)
			readView(rt, "GET /lookup", rt.cfg.Service.Lookup)
		}
		func (rt router) remember() { rt.cfg.Service.Remember() }
	`)
	gets := api.getWrites(writers)
	if !gets["GET /remember"] || gets["GET /lookup"] {
		t.Fatalf("expected only GET /remember to write, got %v", gets)
	}
}

func routePattern(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(e.Value)
		return s
	case *ast.BinaryExpr:
		if e.Op == gotoken.ADD {
			return routePattern(e.X) + routePattern(e.Y)
		}
	case *ast.Ident:
		if e.Obj != nil && e.Obj.Kind == ast.Con {
			spec := e.Obj.Decl.(*ast.ValueSpec)
			if len(spec.Values) == 1 {
				return routePattern(spec.Values[0])
			}
		}
	}
	return ""
}
