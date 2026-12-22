package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

const nodeConfigName = "node.json"

type nodeConfig struct {
	Runtimes []json.RawMessage `json:"runtimes"`
}

func readNodeConfig(home string) (nodeConfig, error) {
	file, err := openPrivate(filepath.Join(home, nodeConfigName), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nodeConfig{}, nil
	}
	if err != nil {
		return nodeConfig{}, fmt.Errorf("open %s: %w", nodeConfigName, err)
	}
	defer file.Close()
	cfg, err := strictJSON[nodeConfig](file)
	if err != nil {
		return nodeConfig{}, fmt.Errorf("read %s: %w", nodeConfigName, err)
	}
	if cfg.Runtimes == nil {
		return nodeConfig{}, fmt.Errorf("%s requires a runtimes array", nodeConfigName)
	}
	return cfg, nil
}

// readNodeRuntimes returns nil when the node has no local declarations file.
func readNodeRuntimes(home string) ([]nodeagent.RuntimeSpec, error) {
	cfg, err := readNodeConfig(home)
	if err != nil || cfg.Runtimes == nil {
		return nil, err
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

func saveApprovedDeclarations(home string, current nodeagent.RuntimeSpec, changes []domain.DeclarationChange) error {
	cfg, err := readNodeConfig(home)
	if err != nil {
		return err
	}
	for i, raw := range cfg.Runtimes {
		spec, err := parseRuntimeSpec(string(raw))
		if err != nil {
			return err
		}
		if spec.Name != current.Name || spec.PoolID != current.PoolID {
			continue
		}
		if !applyApprovedDeclarations(&spec, changes) {
			return nil
		}
		cfg.Runtimes[i], err = json.Marshal(spec)
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		return writePrivateLine(filepath.Join(home, nodeConfigName), string(data))
	}
	return fmt.Errorf("%s no longer declares pool %s", nodeConfigName, current.PoolID)
}

func saveJoinedDeclarations(home, tokenDir string, current nodeagent.RuntimeSpec, changes []domain.DeclarationChange) error {
	profile, err := readRemote(home)
	if err != nil {
		return err
	}
	if profile.TokenDir != tokenDir {
		return errors.New("joined profile changed since node startup")
	}
	for i := range profile.Runtimes {
		spec := &profile.Runtimes[i]
		if spec.Name != current.Name || spec.PoolID != current.PoolID {
			continue
		}
		if !applyApprovedDeclarations(spec, changes) && reflect.DeepEqual(spec.DeclarationsAt, current.DeclarationsAt) {
			return nil
		}
		spec.DeclarationsAt = current.DeclarationsAt
		data, err := json.Marshal(profile)
		if err != nil {
			return err
		}
		return writePrivateLine(filepath.Join(home, remoteName), string(data))
	}
	return fmt.Errorf("joined profile no longer declares pool %s", current.PoolID)
}

func applyApprovedDeclarations(spec *nodeagent.RuntimeSpec, changes []domain.DeclarationChange) bool {
	caps := domain.ApplyDeclarationChanges(spec.ModelCapabilities, spec.Models, changes)
	if reflect.DeepEqual(caps, spec.ModelCapabilities) {
		return false
	}
	spec.ModelCapabilities = caps
	return true
}
