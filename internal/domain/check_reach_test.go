package domain

import (
	"slices"
	"testing"
)

func TestParseGoTest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spec     string
		ok       bool
		plain    bool
		wildcard bool
		packages []string
		named    bool
	}{
		{name: "single package", spec: "go test ./pkg", ok: true, plain: true, packages: []string{"./pkg"}, named: true},
		{name: "multiple packages", spec: "go test ./a ./b", ok: true, plain: true, packages: []string{"./a", "./b"}, named: true},
		{name: "dot package", spec: "go test .", ok: true, plain: true, packages: []string{"."}, named: true},
		{name: "dot slash package", spec: "go test ./", ok: true, plain: true, packages: []string{"./"}, named: true},
		{name: "module wildcard", spec: "go test ./...", ok: true, plain: true, wildcard: true, packages: []string{"./..."}},
		{name: "subtree wildcard", spec: "go test ./pkg/...", ok: true, plain: true, wildcard: true, packages: []string{"./pkg/..."}},
		{name: "plain flags", spec: "go test -v -timeout=5m -parallel=2 ./pkg/...", ok: true, plain: true, wildcard: true, packages: []string{"./pkg/..."}},
		{name: "race", spec: "go test -race ./pkg", ok: true, plain: false, packages: []string{"./pkg"}, named: true},
		{name: "run filter", spec: "go test -run=TestFoo ./pkg", ok: true, plain: false, packages: []string{"./pkg"}, named: true},
		{name: "count=1", spec: "go test -count=1 ./pkg", ok: true, plain: false, packages: []string{"./pkg"}, named: true},
		{name: "count=0", spec: "go test -count=0 ./pkg", ok: true, plain: false, packages: []string{"./pkg"}, named: true},
		{name: "env prefix", spec: "CHECK_MODE=local go test ./pkg/...", ok: true, plain: false, wildcard: true, packages: []string{"./pkg/..."}},
		{name: "env command", spec: "env CHECK_MODE=local go test ./pkg", ok: true, plain: false, packages: []string{"./pkg"}, named: true},
		{name: "short rejected", spec: "go test -short ./pkg"},
		{name: "tags rejected", spec: "go test -tags=integration ./pkg"},
		{name: "go file rejected", spec: "go test ./pkg/a_test.go"},
		{name: "no packages rejected", spec: "go test -v"},
		{name: "shell chain rejected", spec: "go test ./pkg && true"},
		{name: "multiline rejected", spec: "go test ./pkg/a\ngo test ./other/d"},
		{name: "env unset rejected", spec: "env -u GOFLAGS go test ./pkg"},
		{name: "workspace override rejected", spec: "GOWORK=off go test ./pkg"},
		{name: "vendor mode rejected", spec: "go test -mod=vendor ./pkg"},
		{name: "GOFLAGS rejected", spec: "GOFLAGS=-tags=x go test ./pkg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, ok := ParseGoTest(tc.spec)
			if ok != tc.ok {
				t.Fatalf("ParseGoTest(%q) ok = %t, want %t", tc.spec, ok, tc.ok)
			}
			if !ok {
				return
			}
			if cmd.Plain != tc.plain || cmd.Wildcard != tc.wildcard || !slices.Equal(cmd.Packages, tc.packages) {
				t.Fatalf("ParseGoTest(%q) = %+v, want plain=%t wildcard=%t packages=%v", tc.spec, cmd, tc.plain, tc.wildcard, tc.packages)
			}
		})
	}
}
