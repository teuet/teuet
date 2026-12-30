package testutil

import (
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// DeliveryBases names a base for every repository of d, as a node reports it with a delivery.
func DeliveryBases(d domain.Dossier) map[domain.ID]string {
	bases := make(map[domain.ID]string, len(d.RepoTargets))
	for _, target := range d.RepoTargets {
		bases[target.RepoID] = strings.Repeat("b", 40)
	}
	return bases
}
