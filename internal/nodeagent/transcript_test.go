package nodeagent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// logArtifact returns the sole domain.ArtifactLog artifact in receipt.Artifacts
// (failing the test if there is not exactly one) and its decoded body, read back
// from casRoot and stripped of the CAS envelope prefix.
func logArtifact(t *testing.T, casRoot string, receipt kernel.RunReceipt) (domain.Artifact, []byte) {
	t.Helper()
	var found []domain.Artifact
	for _, art := range receipt.Artifacts {
		if art.Type == domain.ArtifactLog {
			found = append(found, art)
		}
	}
	if len(found) != 1 {
		t.Fatalf("receipt.Artifacts = %+v, want exactly one log artifact", receipt.Artifacts)
	}
	art := found[0]
	raw, err := os.ReadFile(filepath.Join(casRoot, string(art.SHA256)))
	if err != nil {
		t.Fatalf("read staged log artifact: %v", err)
	}
	prefix, _ := cas.Envelope(art.Type, art.SchemaVer, nil)
	body, ok := bytes.CutPrefix(raw, prefix)
	if !ok {
		t.Fatalf("staged log artifact %q lacks the expected envelope prefix", raw)
	}
	return art, body
}

// TestReceiptCarriesRunTranscriptLogArtifact: a fake runtime run that succeeds yields a
// receipt with exactly one log artifact whose body contains the streamed output lines
// in order (SPEC §9.1, §11.3).
func TestReceiptCarriesRunTranscriptLogArtifact(t *testing.T) {
	casRoot := t.TempDir()
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunReviewer, Runtime: "fake"}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "review"}}}
	rt := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		for _, line := range []string{"first output line", "second output line", "third output line"} {
			if err := emit(plugin.Event{Output: line}); err != nil {
				return err
			}
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{
		cfg:          Config{CASRoot: casRoot},
		client:       client,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
	}

	worked, err := ag.RunOnce(t.Context())
	if err != nil || !worked {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunSucceeded {
		t.Fatalf("receipt.Outcome = %q, want success", receipt.Outcome)
	}
	art, body := logArtifact(t, casRoot, receipt)
	if art.RetentionClass != "log" || art.SecretScan != domain.ScanClean {
		t.Fatalf("log artifact = %+v, want retention class log and a clean scan", art)
	}
	text := string(body)
	firstIdx := strings.Index(text, "first output line")
	secondIdx := strings.Index(text, "second output line")
	thirdIdx := strings.Index(text, "third output line")
	if firstIdx < 0 || secondIdx < 0 || thirdIdx < 0 || !(firstIdx < secondIdx && secondIdx < thirdIdx) {
		t.Fatalf("log body = %q, want the three streamed lines in order", text)
	}
}

// TestFailedAndWallExceededRunsStillUploadTranscript: the wall-cap and cost-cap paths
// both attach the transcript tail, even though neither ends with domain.RunSucceeded
// (SPEC §9.1, §11.3 — the receipt still carries evidence for a failed run).
func TestFailedAndWallExceededRunsStillUploadTranscript(t *testing.T) {
	t.Run("wall exceeded", func(t *testing.T) {
		casRoot := t.TempDir()
		wall := 40 * time.Millisecond
		run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunReviewer, Runtime: "fake"}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "work", WallCap: &wall}}}
		rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Output: "working before the wall hits"}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}}
		ag := &agent{
			cfg:          Config{CASRoot: casRoot, HeartbeatInterval: 5 * time.Millisecond},
			client:       client,
			runtimes:     map[string]plugin.Runtime{"fake": rt},
			activeLeases: make(map[domain.ID]int64),
		}

		worked, err := ag.RunOnce(t.Context())
		if err != nil || !worked {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		receipt := client.receipts[0]
		if receipt.Outcome != domain.RunFailed || !strings.Contains(receipt.ErrorMessage, "run_wall_exceeded") {
			t.Fatalf("receipt = %+v, want a run_wall_exceeded failure", receipt)
		}
		_, body := logArtifact(t, casRoot, receipt)
		if !strings.Contains(string(body), "working before the wall hits") || !strings.Contains(string(body), "run_wall_exceeded") {
			t.Fatalf("log body = %q, want the streamed output and the wall-exceeded error", body)
		}
	})

	t.Run("cost capped", func(t *testing.T) {
		casRoot := t.TempDir()
		capUSD := 1.0
		run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunReviewer, Runtime: "fake", CostCapUSD: &capUSD}
		client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "work"}}}
		rt := &fakeRuntime{startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			if err := emit(plugin.Event{Output: "spending before the cap hits"}); err != nil {
				return err
			}
			basis := domain.BasisMeasured
			for _, cost := range []float64{0.5, 1.5} {
				c := cost
				if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &c, Basis: &basis}}); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}}
		ag := &agent{
			cfg:          Config{CASRoot: casRoot},
			client:       client,
			runtimes:     map[string]plugin.Runtime{"fake": rt},
			activeLeases: make(map[domain.ID]int64),
		}

		worked, err := ag.RunOnce(t.Context())
		if err != nil || !worked {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if len(client.receipts) != 1 {
			t.Fatalf("receipts = %+v", client.receipts)
		}
		receipt := client.receipts[0]
		if receipt.Outcome != domain.RunFailed || receipt.ErrorClass != string(plugin.ErrorCostCap) {
			t.Fatalf("receipt = %+v, want a cost_cap failure", receipt)
		}
		_, body := logArtifact(t, casRoot, receipt)
		if !strings.Contains(string(body), "spending before the cap hits") || !strings.Contains(string(body), "crossed the run cap") {
			t.Fatalf("log body = %q, want the streamed output and the cost-cap error", body)
		}
	})
}

// TestTranscriptOverCapKeepsTailAndMarksTruncation: a stream larger than the cap
// stores only the tail and a truncation marker, and never exceeds the cap (SPEC §9.1).
func TestTranscriptOverCapKeepsTailAndMarksTruncation(t *testing.T) {
	casRoot := t.TempDir()
	run := domain.Run{ID: "run", LeaseEpoch: 1, Role: domain.RunReviewer, Runtime: "fake"}
	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: "review"}}}
	const lineLen = 2000
	const lines = 200 // 400,000 bytes total, well over transcriptCap (256 KiB)
	rt := &fakeRuntime{startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
		for i := 0; i < lines; i++ {
			line := fmt.Sprintf("line-%04d-", i) + strings.Repeat("x", lineLen)
			if err := emit(plugin.Event{Output: line}); err != nil {
				return err
			}
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}}
	ag := &agent{
		cfg:          Config{CASRoot: casRoot},
		client:       client,
		runtimes:     map[string]plugin.Runtime{"fake": rt},
		activeLeases: make(map[domain.ID]int64),
	}

	worked, err := ag.RunOnce(t.Context())
	if err != nil || !worked {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}
	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %+v", client.receipts)
	}
	receipt := client.receipts[0]
	if receipt.Outcome != domain.RunSucceeded {
		t.Fatalf("receipt.Outcome = %q, want success", receipt.Outcome)
	}
	_, body := logArtifact(t, casRoot, receipt)
	if len(body) > transcriptCap {
		t.Fatalf("log body is %d bytes, want at most the %d byte cap", len(body), transcriptCap)
	}
	if !strings.HasPrefix(string(body), transcriptTruncatedMarker) {
		t.Fatalf("log body = %q, want it to start with the truncation marker", body[:min(len(body), 80)])
	}
	if strings.Contains(string(body), "line-0000-") {
		t.Fatalf("log body still contains the dropped head of the stream")
	}
	if !strings.Contains(string(body), fmt.Sprintf("line-%04d-", lines-1)) {
		t.Fatalf("log body = %q, want it to end with the most recent streamed line", body[len(body)-min(len(body), 80):])
	}
}
