package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/teuet/teuet/internal/nodeagent"
)

const nodeConfigName = "node.json"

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
	cfg, err := strictJSON[struct {
		Runtimes []json.RawMessage `json:"runtimes"`
	}](file)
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
