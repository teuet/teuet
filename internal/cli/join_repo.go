package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
)

var errJoinRepoLookup = errors.New("shared repository lookup failed. Run `teuet join` to retry")

func joinSharedRepository(ctx context.Context, client *api.Client, home, cwd string, roots map[domain.ID]string, selected []domain.ID) (string, error) {
	if len(roots) != 0 && (len(selected) == 0 || slices.ContainsFunc(selected, func(id domain.ID) bool { return roots[id] != "" })) {
		return fmt.Sprintf("serving repositories %v", slices.Sorted(maps.Keys(roots))), nil
	}
	repos, err := client.SharedRepositories(ctx)
	if err != nil {
		return "", errJoinRepoLookup
	}
	if len(selected) != 0 {
		repos = slices.DeleteFunc(repos, func(repo api.SharedRepository) bool { return !slices.Contains(selected, repo.ID) })
		if len(repos) == 0 {
			return "", errors.New("the selected repository has no shared Git address. Run `teuet join --repo ID=/path` with an existing checkout")
		}
	}
	switch len(repos) {
	case 0:
		return fmt.Sprintf("No registered repository has a shared Git address. Run `teuet --home %s join --repo ID=/path` with an existing checkout", quoteJoinHome(home)), nil
	case 1:
		repo := repos[0]
		root, err := cloneJoinRepository(ctx, home, cwd, repo)
		if err != nil {
			return "", err
		}
		roots[repo.ID] = root
		return fmt.Sprintf("serving repository %s at %s", repo.ID, root), nil
	default:
		var options []string
		for _, repo := range repos {
			options = append(options, fmt.Sprintf("%s (%s)", repo.ID, joinGitAddress(repo.Address)))
		}
		return "", fmt.Errorf("several shared repositories are available: %s. Run `teuet join --repo ID`", strings.Join(options, ", "))
	}
}

// The private receipt names a reserved directory. Moving the completed clone within it
// makes the checkout discoverable even if join stops before recording repo_roots.
type joinClone struct {
	Repo domain.ID
	Dir  string
}

func cloneJoinRepository(ctx context.Context, home, cwd string, repo api.SharedRepository) (string, error) {
	receipt := filepath.Join(home, "join-clone.json")
	var prior joinClone
	data, err := os.ReadFile(receipt)
	if err == nil {
		if err := json.Unmarshal(data, &prior); err != nil {
			return "", err
		}
		root := filepath.Join(prior.Dir, "checkout")
		if prior.Repo == repo.ID && filepath.Dir(prior.Dir) == cwd {
			if discovered, _ := observer.NewGit("").Discover(ctx, root); discovered == root && sameCloneOrigin(observer.Origin(ctx, root), repo.Address) {
				return root, nil
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	dir, err := os.MkdirTemp(cwd, "teuet-"+sanitizeFileToken(shortID(repo.ID))+"-")
	if err != nil {
		return "", err
	}
	defer os.Remove(dir) // Removes only an empty reservation.
	data, err = json.Marshal(joinClone{Repo: repo.ID, Dir: dir})
	if err != nil {
		return "", err
	}
	if err := writePrivateLine(receipt, string(data)); err != nil {
		return "", err
	}
	if err := cas.SyncDir(home); err != nil {
		return "", err
	}

	cloning, root := filepath.Join(dir, "cloning"), filepath.Join(dir, "checkout")
	if err := merge.CloneSharedGit(ctx, cwd, repo.Address, repo.Branch, cloning); err != nil {
		return "", fmt.Errorf("could not clone %s. Check this machine's Git read access, network and branch, then run `teuet join`", joinGitAddress(repo.Address))
	}
	if err := os.Rename(cloning, root); err != nil {
		return "", err
	}
	return root, cas.SyncDir(dir)
}

func sameCloneOrigin(actual, address string) bool {
	return actual == address || filepath.IsAbs(actual) && filepath.IsAbs(address) && filepath.Clean(actual) == filepath.Clean(address)
}

func joinGitAddress(raw string) string {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		u.User, u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = nil, "", "", "", false
		return u.String()
	}
	if key := observer.OriginKey(raw); key != "" {
		return key
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return "the registered Git address"
}
