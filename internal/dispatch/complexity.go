package dispatch

import (
	"strings"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
)

// DeriveComplexity classifies the scope known at dossier creation (SPEC Appendix A).
func DeriveComplexity(targets []domain.RepoTarget, dependencyDepth int, intent domain.IntentDraft) domain.ComplexityTier {
	pathBreadth := 0
	for _, target := range targets {
		if len(target.PathsHint) == 0 {
			continue
		}
		hints := normalizePaths(target.PathsHint)
		if len(hints) == 0 {
			pathBreadth += 6 // An explicit whole-repository hint is broad scope.
		} else {
			pathBreadth += len(hints)
		}
	}
	score := 2*max(0, len(targets)-1) + pathBreadth/3 + 2*dependencyDepth + len(intent.Acceptance)/3
	if utf8.RuneCountInString(strings.TrimSpace(intent.Goal)) >= 500 {
		score++
	}
	switch {
	case score >= 4:
		return domain.ComplexityL
	case score >= 2:
		return domain.ComplexityM
	default:
		return domain.ComplexityS
	}
}
