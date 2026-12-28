package nodeagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

const ResourceReceiptsEnv = "TEUET_RESOURCE_RECEIPTS"

func readResourceReceipts(dir string) map[string]domain.NamedResourceUsage {
	entries, _ := os.ReadDir(dir)
	var totals map[string]domain.NamedResourceUsage
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "use-") || !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		var usages map[string]domain.NamedResourceUsage
		if err != nil || json.Unmarshal(data, &usages) != nil {
			continue
		}
		for name, usage := range usages {
			if !domain.ValidResourceName(name) || !usage.Valid() {
				continue
			}
			total := totals[name]
			total.WaitSeconds += usage.WaitSeconds
			total.HeldSeconds += usage.HeldSeconds
			if total.Valid() {
				if totals == nil {
					totals = make(map[string]domain.NamedResourceUsage)
				}
				totals[name] = total
			}
		}
	}
	return totals
}
