package cli

import (
	"bytes"
	"os"
	"regexp"
	"slices"
	"testing"
)

// A Windows node works only on items that require every capability it registers for Windows.
func TestWindowsTrialItemsReachItsNode(t *testing.T) {
	script, err := os.ReadFile("../../scripts/windows-trial.ps1")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`Invoke-Teuet @\('--json', 'do', ([^)]*)\)`).FindSubmatch(script)
	if call == nil {
		t.Fatal("the trial creates no item with teuet do")
	}
	var args []string
	for _, arg := range regexp.MustCompile(`'([^']*)'|\$\w+`).FindAllSubmatch(call[1], -1) {
		switch string(arg[0]) {
		case "$target":
			args = append(args, `{"repo_id":"repo-1","branch":"refs/heads/main"}`)
		case "$Check":
			args = append(args, `{"id":"trial-file","kind":"probe","required":true,"spec":"true"}`)
		default:
			args = append(args, string(arg[0]))
			if arg[1] != nil {
				args[len(args)-1] = string(arg[1])
			}
		}
	}
	p := newOperatorOptions("do")
	draft := dossierFlags(p)
	p.Bool("detach", false, "")
	p.String("runtime", "", "")
	if err := p.parse(args); err != nil {
		t.Fatal(err)
	}
	for _, capability := range registrationCapabilities(nil, "windows") {
		if !slices.Contains(*draft.capabilities, capability) {
			t.Errorf("trial items require %v, but the node takes only items with %q", *draft.capabilities, capability)
		}
	}
}

// The trial reads the state of the service from the text that node service status prints.
func TestWindowsTrialKnowsServiceStates(t *testing.T) {
	script, err := os.ReadFile("../../scripts/windows-trial.ps1")
	if err != nil {
		t.Fatal(err)
	}
	service, err := os.ReadFile("node_service_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	states := regexp.MustCompile(`\$status -(?:not)?match ('[^']*')`).FindAllSubmatch(script, -1)
	if len(states) == 0 {
		t.Fatal("the trial checks no service state")
	}
	for _, state := range states {
		if !bytes.Contains(service, state[1]) {
			t.Errorf("the trial expects the service state %s, which node service status never prints", state[1])
		}
	}
}
