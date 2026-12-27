package domain

import (
	"regexp"
	"strings"
)

var (
	checkEnvName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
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
	return parseGoTest(spec, false)
}

// ParseGoTestForRetry also recognizes options the retry preserves even though they can
// change what reaches compilation.
func ParseGoTestForRetry(spec string) (GoTestCommand, bool) {
	return parseGoTest(spec, true)
}

func parseGoTest(spec string, retry bool) (GoTestCommand, bool) {
	if strings.ContainsAny(strings.TrimSpace(spec), "\r\n") {
		return GoTestCommand{}, false
	}
	fields := strings.Fields(spec)
	var cmd GoTestCommand
	if len(fields) > 0 && fields[0] == "env" {
		fields = fields[1:]
		if retry && len(fields) > 0 && fields[0] == "-u" {
			cmd.Env = append(cmd.Env, "env")
			for len(fields) > 0 && fields[0] == "-u" {
				if len(fields) < 2 || !checkEnvName.MatchString(fields[1]) {
					return GoTestCommand{}, false
				}
				cmd.Env, fields = append(cmd.Env, fields[:2]...), fields[2:]
			}
		}
	}
	for len(fields) > 0 && checkAssignment.MatchString(fields[0]) {
		key, _, _ := strings.Cut(fields[0], "=")
		switch key {
		case "PATH", "GOFLAGS", "GOENV", "GOTOOLCHAIN", "GOROOT", "GOPATH", "GO111MODULE":
			return GoTestCommand{}, false
		case "GOWORK":
			if !retry {
				return GoTestCommand{}, false
			}
		}
		cmd.Env, fields = append(cmd.Env, fields[0]), fields[1:]
	}
	if len(fields) < 3 || fields[0] != "go" || fields[1] != "test" {
		return GoTestCommand{}, false
	}
	plain := len(cmd.Env) == 0
	for _, arg := range fields[2:] {
		switch {
		case arg == "-race", retry && arg == "-mod=vendor":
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
