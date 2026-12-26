package cli

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDoPriorityFlag(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"", ""},
		{"0", "0"},
		{"-1", "-1"},
		{"0x2", "2"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			p := newOperatorOptions("do")
			_, validate, create := createItemOptions(p)
			args := []string{"--goal", "Add a file"}
			if tc.value != "" {
				args = append(args, "--priority", tc.value)
			}
			if err := p.parse(args); err != nil {
				t.Fatal(err)
			}
			if err := validate(); err != nil {
				t.Fatal(err)
			}
			l0 := new(routes)
			if _, err := create(t.Context(), &operator{l0: l0, actor: testActor}, ""); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(l0.invoked[2].(domain.DossierDraft))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			if string(fields["priority"]) != tc.want {
				t.Fatalf("unexpected priority in %s", body)
			}
		})
	}
}

// L0 adds the check of a rule, so it must not take the place of the default check.
func TestDoChecksKeepTheDefaultBesideACheckOfARule(t *testing.T) {
	rule := domain.ID("rule-1")
	found := domain.VerifierScript{ID: "found", Spec: "grep -q x", RuleID: &rule}
	team := domain.VerifierScript{ID: "team", Spec: "true"}
	for _, tc := range []struct {
		scripts []domain.VerifierScript
		want    []domain.ID
	}{
		{[]domain.VerifierScript{found}, []domain.ID{"delivery-review"}},
		{[]domain.VerifierScript{team, found}, []domain.ID{"team"}},
	} {
		got := mapList(doChecks(t.Context(), t.TempDir(), "", nil, tc.scripts), func(c domain.Check) domain.ID { return c.ID })
		if !slices.Equal(got, tc.want) {
			t.Errorf("checks = %v, want %v", got, tc.want)
		}
	}
}

// Without a commit no run could start, so do says so before it creates an item or protects a branch.
func TestDoAsksForAFirstCommit(t *testing.T) {
	root, home := t.TempDir(), filepath.Join(t.TempDir(), "home")
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	t.Chdir(root)
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{"--home", home, "do", "Add a file"}, nil, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "Make a first commit") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	if hooks, _ := filepath.Glob(filepath.Join(root, ".git", "hooks", "reference-transaction")); len(hooks) != 0 {
		t.Fatal("the branches are protected before the first commit")
	}
}

func TestDoOutsideACheckoutSaysWhereToStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TEUET_HOME", "")
	t.Chdir(t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"do", "Add a file"}, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "inside a Git checkout") {
		t.Fatalf("code %d, stderr %q", code, &stderr)
	}
}

func TestDoOnlineMatchesWindowsCapability(t *testing.T) {
	node := domain.NodeStatus{ID: "builder", Healthy: true, Runtimes: []string{"fake"}, Capabilities: []string{"windows"}}
	view := domain.NowView{Nodes: domain.Measured([]domain.NodeStatus{node}, testTime)}
	if doOnline(view, "", "", "", "", "", false) || !doOnline(view, "", "", "", "", "", true) {
		t.Fatal("only a Windows item should see the Windows worker as ready")
	}
}
