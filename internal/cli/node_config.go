package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/teuet/teuet/internal/nodeagent"
)

// readNodeConfig reads and validates <home>/node.json. A missing file is an empty one.
func readNodeConfig(home string) (nodeagent.NodeConfig, error) {
	settings, _, err := loadNodeConfig(home, false)
	return settings, err
}

// loadNodeConfig reports whether this write will create a file with auto.
func loadNodeConfig(home string, forWrite bool) (nodeagent.NodeConfig, bool, error) {
	file, err := openPrivate(filepath.Join(home, nodeagent.NodeConfigName), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		var settings nodeagent.NodeConfig
		if forWrite {
			settings.UpgradePolicy.Mode = nodeagent.UpgradeModeAuto
		}
		return settings, forWrite, nil
	}
	if err != nil {
		return nodeagent.NodeConfig{}, false, fmt.Errorf("read %s: %w", nodeagent.NodeConfigName, err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nodeagent.NodeConfig{}, false, fmt.Errorf("read %s: %w", nodeagent.NodeConfigName, err)
	}
	settings, err := nodeagent.ParseNodeConfig(data)
	return settings, false, err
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
