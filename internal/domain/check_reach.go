package domain

import (
	"regexp"
	"strings"
)

var (
	checkAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[A-Za-z0-9_./,:+=-]*$`)
	checkPackage    = regexp.MustCompile(`^(\./)?[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	checkGoFlag     = regexp.MustCompile(`^-(count|run|timeout|parallel)=[A-Za-z0-9_./:-]+$`)
)

// NamedGoTest recognizes commands whose package graph can be inspected without
// evaluating shell code. An assignment may affect which packages Go loads.
func NamedGoTest(spec string) (env, flags, packages []string) {
	fields := strings.Fields(spec)
	if len(fields) > 0 && fields[0] == "env" {
		fields = fields[1:]
	}
	for len(fields) > 0 && checkAssignment.MatchString(fields[0]) {
		key, _, _ := strings.Cut(fields[0], "=")
		switch key {
		case "PATH", "GOFLAGS", "GOWORK", "GOENV", "GOTOOLCHAIN", "GOROOT", "GOPATH", "GO111MODULE":
			return nil, nil, nil
		}
		env, fields = append(env, fields[0]), fields[1:]
	}
	if len(fields) < 3 || fields[0] != "go" || fields[1] != "test" {
		return nil, nil, nil
	}
	for _, arg := range fields[2:] {
		switch {
		case arg == "-race":
			flags = append(flags, arg)
		case arg == "-v", checkGoFlag.MatchString(arg):
		case arg == ".", checkPackage.MatchString(arg) && !strings.Contains(arg, "...") && !strings.HasSuffix(arg, ".go"):
			packages = append(packages, arg)
		default:
			return nil, nil, nil
		}
	}
	return env, flags, packages
}

// CanCompareReach identifies probes for which the node can attempt a Git comparison.
func (c Check) CanCompareReach() bool {
	if c.Kind != CheckProbe || c.FailOnBase {
		return false
	}
	if c.Reads != "" || c.ID == ScopedCheckID && c.Spec == ScopedCheckSpec {
		return true
	}
	_, _, packages := NamedGoTest(c.Spec)
	return len(packages) != 0
}
