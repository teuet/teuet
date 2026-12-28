package cli

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

func resourceDir(home, name string) string {
	// Distinguish names on case-insensitive filesystems and avoid reserved names.
	return filepath.Join(home, "resources", fmt.Sprintf("%x", sha256.Sum256([]byte(name))))
}

type resourceActivity struct {
	Run  domain.ID
	Held int // zero while waiting
}

const activityPrefix = "activity-"

// Activity files have their own lifetime locks, separate from place allocation.
// Publish only after locking, so a reader can distinguish a live holder from
// a file left behind by a killed process without taking a place or the gate.
func recordResourceActivity(dir string, activity resourceActivity) func() {
	path := filepath.Join(dir, activityPrefix+rand.Text())
	file, err := openPrivate(path, os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		return func() {}
	}
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(path)
	}
	if ok, _ := tryFileLock(file); !ok {
		cleanup()
		return func() {}
	}
	if _, err := file.Seek(1, io.SeekStart); err != nil {
		cleanup()
		return func() {}
	}
	if err := json.NewEncoder(file).Encode(activity); err != nil {
		cleanup()
		return func() {}
	}
	return cleanup
}

func readNamedResources(home string) map[string]domain.NamedResourceStatus {
	cfg, err := readNodeConfig(home)
	if err != nil || len(cfg.Resources) == 0 {
		return nil
	}
	out := make(map[string]domain.NamedResourceStatus, len(cfg.Resources))
	for name, total := range cfg.Resources {
		dir := resourceDir(home, name)
		reading := domain.NamedResourceStatus{Total: total}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), activityPrefix) {
				continue
			}
			if activity, live := readResourceActivity(filepath.Join(dir, entry.Name())); live {
				reading.Held += activity.Held
				switch {
				case activity.Run == "":
				case activity.Held == 0:
					reading.Waiting = append(reading.Waiting, activity.Run)
				default:
					if reading.Holders == nil {
						reading.Holders = make(map[domain.ID]int)
					}
					reading.Holders[activity.Run] += activity.Held
				}
			}
		}
		slices.Sort(reading.Waiting)
		reading.Waiting = slices.Compact(reading.Waiting)
		out[name] = reading
	}
	return out
}

func readResourceActivity(path string) (resourceActivity, bool) {
	var activity resourceActivity
	file, err := openPrivate(path, os.O_RDONLY)
	if err != nil {
		return activity, false
	}
	// Skip unpublished files before probing. On Windows byte zero is locked.
	_, err = file.Seek(1, io.SeekStart)
	if err != nil || json.NewDecoder(io.LimitReader(file, 4096)).Decode(&activity) != nil || activity.Held < 0 {
		file.Close()
		return activity, false
	}
	err = lockHandle(file, false)
	file.Close()
	if err == nil {
		_ = os.Remove(path)
	}
	return activity, err == errWriterActive
}

func resourceReceiptPath() string {
	dir := os.Getenv(nodeagent.ResourceReceiptsEnv)
	if dir == "" || ensurePrivateDir(dir) != nil {
		return ""
	}
	return filepath.Join(dir, "use-"+rand.Text())
}

// keepResourceReceipt rewrites the receipt every second until the returned
// function writes it a last time, so a killed holder loses about a second.
func keepResourceReceipt(path, name string, usage func() domain.NamedResourceUsage) func() {
	if path == "" {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for stopped := false; !stopped; {
			select {
			case <-tick.C:
			case <-stop:
				stopped = true
			}
			data, _ := json.Marshal(map[string]domain.NamedResourceUsage{name: usage()})
			_ = writeAtomicFile(path, data, false)
		}
	}()
	return func() { close(stop); <-done }
}
