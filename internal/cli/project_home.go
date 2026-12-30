package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/store"
)

var errNoProjectHome = errors.New("no ledger here. Run `teuet init --owner <name>` or `teuet join`")

type projectHome struct {
	GitDir, Home, Origin string
	Device, Inode        uint64
}

func selectHome(ctx context.Context, explicit, reason, command string) (string, string, error) {
	base, err := homePath(explicit)
	if err != nil || explicit != "" {
		return base, reason, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	common, _ := observer.CommonDir(ctx, cwd)
	create := command == "init" || command == "join" || command == "do"
	if common != "" {
		// A join can find the checkout's home before it commits the assignment.
		return selectProject(ctx, base, common, create && command != "join", command == "join")
	}
	why, err := existingHome(ctx, base, "", true)
	if why == "" && err == nil && !create {
		err = errNoProjectHome
	}
	return base, "default home", err
}

func selectProject(ctx context.Context, base, common string, create, join bool, requested ...string) (string, string, error) {
	device, inode, err := projectFileID(common)
	if err != nil {
		return "", "", err
	}
	if create {
		if err := ensurePrivateDir(base); err != nil {
			return "", "", err
		}
		lockDir := filepath.Join(base, "projects")
		if err := ensurePrivateDir(lockDir); err != nil {
			return "", "", err
		}
		lock, err := acquireWriter(lockDir)
		if err != nil {
			return "", "", err
		}
		defer lock.Close()
	}
	entries, err := readProjectHomes(base)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(base, "projects.json")

	origin := observer.OriginKey(observer.Origin(ctx, common))
	digest := sha256.Sum256([]byte(common))
	name := sanitizeFileToken(filepath.Base(filepath.Dir(common)))
	dir := filepath.Join(base, "projects", fmt.Sprintf("%s-%x", name[:min(len(name), 16)], digest[:8]))
	var assigned string
	var owners []string
	for _, entry := range entries {
		if entry.GitDir == common {
			owners = append(owners, entry.Home)
			assigned = entry.Home
			continue
		}
		_, oldErr := os.Stat(entry.GitDir)
		if entry.Home == dir || (entry.Device == device && entry.Inode == inode) ||
			(origin != "" && entry.Origin == origin && errors.Is(oldErr, os.ErrNotExist)) {
			return "", "", fmt.Errorf("repository assignment conflicts between %s and %s", entry.GitDir, common)
		}
	}
	if len(requested) > 0 {
		homes := []string{base}
		for _, entry := range entries {
			homes = append(homes, entry.Home)
		}
		slices.Sort(homes)
		var matches []string
		for _, home := range slices.Compact(homes) {
			if projectSpaceName(home) == requested[0] || filepath.Base(home) == requested[0] {
				if why, err := existingHome(ctx, home, "", true); err != nil {
					return "", "", err
				} else if why != "" {
					matches = append(matches, home)
				}
			}
		}
		if len(matches) != 1 {
			return "", "", fmt.Errorf("expected one project space named %q, found %d", requested[0], len(matches))
		}
		dir = matches[0]
		if !slices.Contains(owners, dir) {
			err = saveProjectHome(path, entries, projectHome{common, dir, origin, device, inode})
		}
		return dir, "project space", err
	}
	if len(owners) > 1 {
		return "", "", fmt.Errorf("repository belongs to project spaces %s. Choose with --space", strings.Join(owners, " and "))
	}

	var assignedWhy string
	if assigned != "" {
		assignedWhy, err = existingHome(ctx, assigned, "", true)
		if err != nil {
			return "", "", err
		}
	}
	why, err := existingHome(ctx, base, common, true)
	if err != nil {
		return "", "", err
	}
	if assigned != base && assignedWhy != "" && why != "" {
		return "", "", fmt.Errorf("both project spaces %s and %s claim %s. Choose with --space", base, assigned, common)
	}
	if why == "joined team profile" {
		return base, why, nil
	}
	if assignedWhy != "" || assigned != "" && (create || join) {
		return assigned, cmp.Or(assignedWhy, "project space"), nil
	}
	if why != "" && !join {
		return base, why, nil
	}
	if join && !create {
		return dir, "project space", nil
	}
	if !create {
		return "", "", errNoProjectHome
	}
	return dir, "project space", saveProjectHome(path, entries, projectHome{common, dir, origin, device, inode})
}

func existingHome(ctx context.Context, home, common string, checkLedger bool) (string, error) {
	profile, err := readRemote(home)
	if err != nil {
		return "", err
	}
	if profile.Server != "" {
		if common == "" {
			return "joined team profile", nil
		}
		cfg, err := readNodeConfig(home)
		if err != nil {
			return "", err
		}
		for _, root := range cfg.RepoRoots {
			if dir, _ := observer.CommonDir(ctx, root); dir == common {
				return "joined team profile", nil
			}
		}
	}
	if !checkLedger {
		return "", nil
	}
	path := filepath.Join(home, ledgerName)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if common == "" {
		return "project space", nil
	}
	db, err := store.OpenSQLiteReadOnly(ctx, path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var why string
	err = db.View(ctx, func(r store.Reader) error {
		repos, err := r.Repositories(ctx)
		for _, repo := range repos {
			if dir, _ := observer.CommonDir(ctx, repo.Root); !repo.External() && dir == common {
				why = "default home serves this repository"
			}
		}
		return err
	})
	return why, err
}

func readProjectHomes(base string) ([]projectHome, error) {
	file, err := openPrivate(filepath.Join(base, "projects.json"), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return strictJSON[[]projectHome](file)
}

func saveProjectHome(path string, entries []projectHome, entry projectHome) error {
	data, err := json.Marshal(append(entries, entry))
	if err != nil {
		return err
	}
	return writePrivateLine(path, string(data))
}

func assignProjectSpace(ctx context.Context, base, root, name string) (string, error) {
	common, err := observer.CommonDir(ctx, root)
	if err != nil {
		return "", err
	}
	for {
		home, _, err := selectProject(ctx, base, common, true, false, name)
		if !errors.Is(err, errWriterActive) {
			return home, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(doPoll):
		}
	}
}

func listProjectSpaces(ctx context.Context, base string, stdout io.Writer) error {
	dir, err := homePath(base)
	if err != nil {
		return err
	}
	entries, err := readProjectHomes(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if why, err := existingHome(ctx, entry.Home, "", true); err != nil {
			return err
		} else if why != "" {
			fmt.Fprintf(stdout, "%s\t%s\n", projectSpaceName(entry.Home), filepath.Dir(entry.GitDir))
		}
	}
	cfg, err := readNodeConfig(dir)
	if err != nil {
		return err
	}
	for _, root := range cfg.RepoRoots {
		if root != "" {
			fmt.Fprintf(stdout, "%s\t%s\n", projectSpaceName(dir), root)
		}
	}
	return nil
}
