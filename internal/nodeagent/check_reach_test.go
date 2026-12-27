package nodeagent

import (
	"os"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestNamedGoCheckReach(t *testing.T) {
	root, _ := initTestRepo(t)
	commit := func(files map[string]string) string {
		t.Helper()
		writeFiles(t, root, files)
		gitIn(t, root, "add", "-A")
		gitIn(t, root, "-c", "core.hooksPath="+os.DevNull, "commit", "-qm", "change")
		return gitIn(t, root, "rev-parse", "HEAD")
	}
	base := commit(map[string]string{
		"go.mod":                   "module example.invalid/reach\n\ngo 1.24\n",
		"api/api.go":               "package api\n",
		"api/api_test.go":          "package api\nimport _ \"example.invalid/reach/dependency\"\n",
		"dependency/dependency.go": "package dependency\n",
		"dependency/embed.go":      "package dependency\nimport _ \"embed\"\n//go:embed data/*.json\nvar data string\n",
		"dependency/data/a.json":   "{}\n",
		"consumer/consumer.go":     "package consumer\nimport (\n _ \"embed\"\n _ \"example.invalid/reach/api\"\n)\n//go:embed data.json\nvar data string\n",
		"consumer/data.json":       "{}\n",
		"other/other.go":           "package other\n",
	})
	probe := domain.Check{Kind: domain.CheckProbe, Spec: "CHECK_MODE=local go test -count=1 ./api", Reads: "api/*.json"}
	checked := commit(map[string]string{"api/delivery.go": "package api\n"})
	for _, tc := range []struct {
		name, file, body string
		probe            domain.Check
		unaffected       bool
	}{
		{"test dependency", "dependency/extra.go", "package dependency\n", probe, false},
		{"separate package", "other/extra.go", "package other\n", probe, true},
		{"declared input", "api/case.json", "{}\n", probe, false},
		{"embedded input", "dependency/data/a.json", "{\"changed\":true}\n", probe, false},
		{"implicit scope embedded input", "consumer/data.json", "{\"changed\":true}\n", probe, false},
		{"outside declaration", "other/case.json", "{}\n", probe, true},
		{"no declaration", "other/case.json", "{}\n", domain.Check{Kind: probe.Kind, Spec: probe.Spec}, false},
		{"unknown command", "other/case.json", "{}\n", domain.Check{Kind: probe.Kind, Spec: "./verify"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitIn(t, root, "checkout", "--detach", base)
			tip := commit(map[string]string{tc.file: tc.body})
			replayed, err := replayedDelivery(t.Context(), root, tip, checked)
			if err != nil {
				t.Fatal(err)
			}
			reason := replayCheckChange(t.Context(), root, checked, base, replayed, tip, []domain.Check{tc.probe})
			if (reason == "") != tc.unaffected {
				t.Fatalf("proof blocker = %q, want unaffected = %t", reason, tc.unaffected)
			}
		})
	}
}
