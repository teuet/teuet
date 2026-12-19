package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type InactivityPolicy map[string]int

// LoadInactivityPolicy reads the historical policy versions referenced by dossiers.
// Legacy dossiers without a stored version use the original seven-day threshold.
func LoadInactivityPolicy(ctx context.Context, r store.Reader, dossiers []domain.Dossier) (InactivityPolicy, error) {
	pins := make(map[string]bool)
	for _, d := range dossiers {
		if d.PolicyPackVer != "" && !domain.TerminalState(d.State) && d.State != domain.DossierParked {
			pins[d.PolicyPackVer] = true
		}
	}
	if len(pins) == 0 {
		return nil, nil
	}
	versions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil {
		return nil, err
	}
	days := make(InactivityPolicy)
	for _, version := range versions {
		if !pins[version.Label] {
			continue
		}
		var policy domain.PolicyPackPayload
		if strings.TrimSpace(version.PayloadJSON) != "" {
			if err := json.Unmarshal([]byte(version.PayloadJSON), &policy); err != nil {
				return nil, fmt.Errorf("decode policy pack %q: %w", version.Label, err)
			}
		}
		days[version.Label] = policy.Thresholds.AutoParkDays
	}
	return days, nil
}

func (p InactivityPolicy) Days(d domain.Dossier) int {
	if days := p[d.PolicyPackVer]; days > 0 {
		return days
	}
	return defaultAutoParkDays
}

// InactivityDeadline applies the shared warning and auto-park exemptions in SPEC §3.3.
func (p InactivityPolicy) InactivityDeadline(d domain.Dossier, dossiers map[domain.ID]domain.Dossier, openAsk bool) (time.Time, bool) {
	switch d.State {
	case domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered:
	default:
		return time.Time{}, false
	}
	if openAsk {
		return time.Time{}, false
	}
	if d.WaitingOn == domain.WaitDeps {
		for _, id := range d.DependsOn {
			if upstream, ok := dossiers[id]; ok && !domain.TerminalState(upstream.State) && upstream.State != domain.DossierParked {
				return time.Time{}, false
			}
		}
	}
	return d.LastEventAt.UTC().AddDate(0, 0, p.Days(d)), true
}
