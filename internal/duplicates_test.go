package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

func TestNoReintroducedDuplicateHelpers(t *testing.T) {
	helpers := []struct {
		shared  string
		removed []string
	}{
		{"domain.SHA256File", []string{"cli.sha256File", "nodeagent.sha256File"}},
		{"domain.SHA256Hex", []string{"kernel.bytesHash", "kernel.loginChallengeHash"}},
		{"domain.NonNilSlice", []string{"cli.list", "kernel.viewList"}},
	}

	declared := make(map[string]bool)
	for _, dir := range []string{"cli", "domain", "kernel", "nodeagent"} {
		packages, err := parser.ParseDir(token.NewFileSet(), dir, func(file fs.FileInfo) bool {
			return !strings.HasSuffix(file.Name(), "_test.go")
		}, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		pkg := packages[dir]
		if pkg == nil {
			t.Fatalf("package %s is missing", dir)
		}
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
					declared[dir+"."+fn.Name.Name] = true
				}
			}
		}
	}
	for _, helper := range helpers {
		if !declared[helper.shared] {
			t.Errorf("shared helper %s is missing", helper.shared)
		}
		for _, name := range helper.removed {
			if declared[name] {
				t.Errorf("duplicate helper %s is declared; use %s", name, helper.shared)
			}
		}
	}
}
