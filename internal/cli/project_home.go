package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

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
	create := command == "init" || command == "join"
	if common != "" {
		return selectProject(ctx, base, common, create, command == "join")
	}
	why, err := existingHome(ctx, base, "", true)
	if why == "" && err == nil && !create {
		err = errNoProjectHome
	}
	return base, "default home", err
}

func selectProject(ctx context.Context, base, common string, create, join bool) (string, string, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(common, &stat); err != nil {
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
	path := filepath.Join(base, "projects.json")
	var entries []projectHome
	file, err := openPrivate(path, os.O_RDONLY)
	if err == nil {
		entries, err = strictJSON[[]projectHome](file)
		file.Close()
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}

	origin := observer.OriginKey(observer.Origin(ctx, common))
	digest := sha256.Sum256([]byte(common))
	name := sanitizeFileToken(filepath.Base(filepath.Dir(common)))
	dir := filepath.Join(base, "projects", fmt.Sprintf("%s-%x", name[:min(len(name), 16)], digest[:8]))
	var assigned string
	for _, entry := range entries {
		if entry.GitDir == common {
			if assigned != "" {
				return "", "", fmt.Errorf("both %s and %s claim %s", assigned, entry.Home, common)
			}
			assigned = entry.Home
			continue
		}
		_, oldErr := os.Stat(entry.GitDir)
		if entry.Home == dir || (entry.Device == uint64(stat.Dev) && entry.Inode == uint64(stat.Ino)) ||
			(origin != "" && entry.Origin == origin && errors.Is(oldErr, os.ErrNotExist)) {
			return "", "", fmt.Errorf("repository assignment conflicts between %s and %s", entry.GitDir, common)
		}
	}
	var assignedWhy string
	if assigned != "" {
		assignedWhy, err = existingHome(ctx, assigned, "", true)
		if err != nil {
			return "", "", err
		}
	}
	why, err := existingHome(ctx, base, common, assignedWhy == "")
	if err != nil {
		return "", "", err
	}
	if why == "joined team profile" {
		if assignedWhy == why {
			return "", "", fmt.Errorf("both %s and %s claim %s", base, assigned, common)
		}
		return base, why, nil
	}
	if assignedWhy != "" || assigned != "" && create {
		return assigned, cmp.Or(assignedWhy, "project ledger"), nil
	}
	if why != "" && !join {
		return base, why, nil
	}
	if !create {
		return "", "", errNoProjectHome
	}
	data, err := json.Marshal(append(entries, projectHome{common, dir, origin, uint64(stat.Dev), uint64(stat.Ino)}))
	if err == nil {
		err = writePrivateLine(path, string(data))
	}
	return dir, "project ledger", err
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
		return "project ledger", nil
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
