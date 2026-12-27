package domain

import (
	"regexp"
	"strings"
)

var (
	checkAssignment   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[A-Za-z0-9_./,:+=-]*$`)
	checkPackage      = regexp.MustCompile(`^(\./)?[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	checkPlainGoFlag  = regexp.MustCompile(`^-(timeout|parallel)=[A-Za-z0-9_./:-]+$`)
	checkFilterGoFlag = regexp.MustCompile(`^-(count|run)=[A-Za-z0-9_./:-]+$`)
)

// GoTestCommand describes a `go test` invocation parsed without shell evaluation.
type GoTestCommand struct {
	Env      []string
	Flags    []string
	Packages []string
	Wildcard bool
	Plain    bool
}

// ParseGoTest recognizes `go test` commands whose package targets can be inspected
// without evaluating shell code. Plain is true only when no environment override,
// test filter, or option that changes what is tested is present.
func ParseGoTest(spec string) (GoTestCommand, bool) {
	if strings.ContainsAny(strings.TrimSpace(spec), "\r\n") {
		return GoTestCommand{}, false
	}
	fields := strings.Fields(spec)
	if len(fields) > 0 && fields[0] == "env" {
		fields = fields[1:]
	}
	var cmd GoTestCommand
	for len(fields) > 0 && checkAssignment.MatchString(fields[0]) {
		key, _, _ := strings.Cut(fields[0], "=")
		switch key {
		case "PATH", "GOFLAGS", "GOWORK", "GOENV", "GOTOOLCHAIN", "GOROOT", "GOPATH", "GO111MODULE":
			return GoTestCommand{}, false
		}
		cmd.Env, fields = append(cmd.Env, fields[0]), fields[1:]
	}
	if len(fields) < 3 || fields[0] != "go" || fields[1] != "test" {
		return GoTestCommand{}, false
	}
	plain := len(cmd.Env) == 0
	for _, arg := range fields[2:] {
		switch {
		case arg == "-race":
			cmd.Flags = append(cmd.Flags, arg)
			plain = false
		case arg == "-v", arg == "-json", checkPlainGoFlag.MatchString(arg):
			cmd.Flags = append(cmd.Flags, arg)
		case checkFilterGoFlag.MatchString(arg):
			plain = false
		case arg == ".", arg == "./", arg == "./...", checkPackage.MatchString(arg) && !strings.HasSuffix(arg, ".go"):
			if strings.Contains(arg, "...") {
				cmd.Wildcard = true
			}
			cmd.Packages = append(cmd.Packages, arg)
		default:
			return GoTestCommand{}, false
		}
	}
	if len(cmd.Packages) == 0 {
		return GoTestCommand{}, false
	}
	cmd.Plain = plain
	return cmd, true
}
