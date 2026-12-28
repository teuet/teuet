package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestNamedResourceObservationIgnoresStaleActivity(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "node.json")
	if err := writePrivateLine(config, `{"resources":{"compile":3}}`); err != nil {
		t.Fatal(err)
	}
	dir := resourceDir(home, "compile")
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	defer recordResourceActivity(dir, resourceActivity{Held: 2})()
	defer recordResourceActivity(dir, resourceActivity{Run: "run-1", Held: 1})()
	waitDone := recordResourceActivity(dir, resourceActivity{Run: "run-2"})
	defer waitDone()
	stale := filepath.Join(dir, activityPrefix+"stale")
	if err := writePrivateLine(stale, ` {"Run":"finished","Held":3}`); err != nil {
		t.Fatal(err)
	}
	reading := readNamedResources(home)["compile"]
	if reading.Total != 3 || reading.Held != 3 || reading.Holders["run-1"] != 1 ||
		len(reading.Holders) != 1 || !slices.Equal(reading.Waiting, []domain.ID{"run-2"}) {
		t.Fatalf("compile = %+v", reading)
	}
	waitDone()
	if got := readNamedResources(home)["compile"]; len(got.Waiting) != 0 || got.Held != 3 {
		t.Fatalf("after waiter exited: %+v", got)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if got := readNamedResources(home); got != nil {
		t.Fatalf("unconfigured home reported %+v", got)
	}
}
