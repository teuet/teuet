package cli

import (
	"crypto/sha256"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

const (
	nodesDirName  = "nodes"
	worktreeDir   = "worktrees"
	maxTokenBytes = 4096
)

func validateTokenHash(h domain.Hash) error {
	if len(h) != sha256.Size*2 || !domain.ValidOID(string(h)) {
		return errors.New("token hash must be a 64-character lowercase hexadecimal SHA-256 digest")
	}
	return nil
}

func defaultNodeTokenPath(home string, nodeID domain.ID) string {
	return filepath.Join(home, nodesDirName, sanitizeFileToken(string(nodeID))+".token")
}

// joinURL is the one-link form of an invite: the raw token and the member it was minted for
// stay in the fragment, so neither is ever sent to the server (K5). The public /join page
// reads both client-side only, and still accepts an older token-only fragment.
func joinURL(baseURL, member, token string) string {
	frag := url.Values{"member": {member}, "token": {token}}.Encode()
	return strings.TrimRight(baseURL, "/") + "/join#" + frag
}

func quotePowerShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func sanitizeFileToken(raw string) string {
	if raw == "" {
		return "node"
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, raw)
}

func readTokenFile(path string) (string, error) {
	file, err := openPrivate(path, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(data) > maxTokenBytes || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("token file must contain one nonempty token")
	}
	return token, nil
}
