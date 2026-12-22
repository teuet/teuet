package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/teuet/teuet/internal/nodeagent"
)

const nodeConfigName = "node.json"

type nodeConfig struct {
	Runtimes []json.RawMessage `json:"runtimes"`
}

// readNodeRuntimes returns nil when the node has no local declarations file.
func readNodeRuntimes(home string) ([]nodeagent.RuntimeSpec, error) {
	file, err := openPrivate(filepath.Join(home, nodeConfigName), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", nodeConfigName, err)
	}
	defer file.Close()
	cfg, err := strictJSON[nodeConfig](file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", nodeConfigName, err)
	}
	if cfg.Runtimes == nil {
		return nil, fmt.Errorf("%s requires a runtimes array", nodeConfigName)
	}
	runtimes := make([]nodeagent.RuntimeSpec, 0, len(cfg.Runtimes))
	for i, raw := range cfg.Runtimes {
		spec, err := parseRuntimeSpec(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s runtimes[%d]: %w", nodeConfigName, i, err)
		}
		runtimes = append(runtimes, spec)
	}
	return runtimes, nil
}

func modelTierChecks(spec nodeagent.RuntimeSpec, now time.Time) []doctorCheck {
	date, _ := time.Parse(time.DateOnly, spec.Date) // validated when the spec loads
	stale := !date.IsZero() && now.Sub(date) > 30*24*time.Hour
	profiles := spec.ModelProfiles()
	checks := make([]doctorCheck, 0, len(profiles))
	for i, profile := range profiles {
		tier := string(profile.Tier)
		if tier == "" {
			tier = "below low"
		}
		detail := fmt.Sprintf("score=%s cost=%s tier=%s (%s)", profileValue(profile.Score),
			profileValue(profile.Cost), tier, profile.Basis)
		if spec.Source != "" {
			detail += fmt.Sprintf(" source=%q", spec.Source)
		}
		if spec.Date != "" {
			detail += " date=" + spec.Date
		}
		if stale {
			detail += " (older than 30 days)"
		}
		dominated := false
		for j, other := range profiles {
			if i != j && profile.Score != nil && other.Score != nil && *other.Score >= *profile.Score &&
				profile.Cost != nil && other.Cost != nil && *other.Cost <= *profile.Cost {
				dominated = true
				detail += " dominated by " + other.Model + "@" + other.Effort
				break
			}
		}
		checks = append(checks, doctorCheck{Name: spec.Name + " " + profile.Model + "@" + profile.Effort,
			OK: true, Warning: stale || dominated, Detail: detail})
	}
	return checks
}

func profileValue(value *float64) string {
	if value == nil {
		return "missing"
	}
	return strconv.FormatFloat(*value, 'g', -1, 64)
}
