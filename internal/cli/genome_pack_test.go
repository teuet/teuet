package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
)

type packClient struct {
	commandClient
	view     domain.EvolutionView
	imported []byte
}

func (c *packClient) EvolutionView(context.Context) (domain.EvolutionView, error) {
	return c.view, nil
}

func (c *packClient) SubmitProposal(_ context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	c.imported = req.Draft.PolicyPackArchive
	return domain.Proposal{ID: "proposal-1", State: domain.ProposalDraft}, nil
}

func TestGenomePackCLIRoundTrip(t *testing.T) {
	home := t.TempDir()
	tokenFile := filepath.Join(home, "bearer.token")
	if err := writePrivateLine(tokenFile, "archive-fixture-token"); err != nil {
		t.Fatal(err)
	}
	const url = "http://127.0.0.1:12345"
	historical := domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 1, PayloadJSON: "{}", DiffJSON: "{}",
		SHA256: domain.Hash(fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))),
	}
	active := historical
	active.Version, active.ParentVer = 2, &historical.Version
	client := &packClient{view: domain.EvolutionView{ActivePolicy: &active, PolicyVersions: []domain.GenomeVersion{historical, active}}}

	run := func(remote bool, wantCode int, wantOutput string, args ...string) {
		t.Helper()
		argv := []string{"--home", home}
		dial := func(cfg api.ClientConfig) (commandClient, error) {
			t.Helper()
			if remote {
				if cfg.BaseURL != url || cfg.UnixSocket != "" || cfg.Token != "archive-fixture-token" {
					t.Fatal("policy pack command did not dial the authenticated remote target")
				}
			} else if cfg.UnixSocket != filepath.Join(home, socketName) || cfg.BaseURL != "" || cfg.Token != "" {
				t.Fatal("policy pack command did not dial the local socket")
			}
			return client, nil
		}
		if remote {
			argv = append(argv, "--server", url, "--token-file", tokenFile)
		}
		var stdout, stderr bytes.Buffer
		code := runCLI(t.Context(), append(argv, args...), &stdout, &stderr, dial, watchDeps{}, nil)
		if code != wantCode || !strings.Contains(stdout.String()+stderr.String(), wantOutput) {
			t.Fatalf("%v exited %d, stdout=%q, stderr=%q", args, code, stdout.String(), stderr.String())
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "archive.json")
	run(false, 0, "Exported policy_pack v2", "genome", "export", "--track", "policy_pack", "--out", path, "--text")
	run(false, 0, `"ver": 1`, "genome", "export", "--track", "policy_pack", "--ver", "1", "--out", path, "--json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := genome.DecodePolicyPackArchive(raw)
	if err != nil || archive.Version != 1 || !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("historical export = %s, error = %v", raw, err)
	}

	run(true, 0, "Created policy_pack proposal", "genome", "import", path)
	if !bytes.Equal(client.imported, raw) {
		t.Fatal("import did not submit the exported archive bytes")
	}
	run(true, 1, "rename", "genome", "export", "--track", "policy_pack", "--out", dir)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(true, 1, "decode policy pack archive", "genome", "import", path)
	if !bytes.Equal(client.imported, raw) {
		t.Fatal("invalid archive reached proposal submission")
	}
}
