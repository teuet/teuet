package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunMemorySumsProportionalMemoryOfDescendants(t *testing.T) {
	proc := t.TempDir()
	for _, process := range []struct {
		pid, parent, mark, pss string
	}{
		{"101", "1", "outer", "64"},
		{"102", "101", "", "32"},
		{"103", "102", "", "32"},
		{"104", "1", "outer", "16"}, // a marked child that has been reparented
		{"105", "1", "other", "256"},
		{"106", "101", "outer.inner", "128"},
	} {
		dir := filepath.Join(proc, process.pid)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{
			"stat":         process.pid + " (tool ) name) S " + process.parent,
			"environ":      markEnv + "=" + process.mark + "\x00",
			"smaps_rollup": "Rss: 1024 kB\nPss: " + process.pss + " kB\nPss_Anon: 1 kB\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	samples, err := runMemory(proc, []string{"outer", "inner"})
	if err != nil || samples["outer"] != 144*1024 || samples["inner"] != 128*1024 {
		t.Fatalf("run memory = %v, %v", samples, err)
	}
	if err := os.Remove(filepath.Join(proc, "102", "smaps_rollup")); err != nil {
		t.Fatal(err)
	}
	if samples, err := runMemory(proc, []string{"outer"}); err == nil {
		t.Fatalf("incomplete reading should be unavailable, got %v", samples)
	}
}
