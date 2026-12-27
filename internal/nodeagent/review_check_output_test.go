package nodeagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestReviewerReadsStagedCheckOutput(t *testing.T) {
	node := newBundleNode(t)
	body := `{"stdout":"passing check output"}`
	content, hash := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(body))
	if err := os.WriteFile(filepath.Join(node.client.stored, string(hash)), content, 0o600); err != nil {
		t.Fatal(err)
	}
	mark := dispatch.CheckOutputMark(hash)
	node.work = func(req plugin.StartRequest) string {
		_, after, ok := strings.Cut(req.Prompt, "output in ")
		path, _, _ := strings.Cut(after, ")")
		if !ok || strings.Contains(req.Prompt, mark) {
			t.Fatalf("prompt did not name a staged file: %s", req.Prompt)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != body {
			t.Fatalf("read %q = %s, %v", path, got, err)
		}
		return "Approve"
	}
	node.run(t, domain.RunReviewer, kernel.PullLeaseResult{Reference: dispatch.Reference{
		Text: "- check: pass (" + mark + ")\n", CheckOutputs: []domain.Hash{hash},
	}})
}
