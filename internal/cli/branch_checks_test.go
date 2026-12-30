package cli

import "testing"

func TestBranchChecksArguments(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		ok   bool
	}{
		"pass":         {[]string{"repo", "commit", "pass"}, true},
		"failed":       {[]string{"repo", "commit", "fail", "--failed", `[{"name":"race","summary":"failed"}]`}, true},
		"no result":    {[]string{"repo", "commit"}, false},
		"checks as no": {[]string{"repo", "commit", "fail", "--failed", "race"}, false},
	} {
		if _, err := branchChecksOperation(newOptions("branch checks"), tc.args); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want accepted %t", name, err, tc.ok)
		}
	}
}
