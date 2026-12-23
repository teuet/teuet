package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func calibrateCLI(ctx context.Context, args []string, selectDir func() (string, error), target targetOptions, mode outputMode, stdout, stderr io.Writer, dial commandDialer) int {
	p := newOperatorOptions("calibrate")
	window := p.String("window", "14d", "telemetry lookback (e.g. 14d or 48h)")
	propose := p.Bool("propose", false, "submit one policy_pack draft to the local watcher")
	if err := p.parse(args); err != nil {
		return optionResult(err, stdout, stderr)
	}
	lookback, err := parseDurationWithDays(*window)
	if err != nil || lookback <= 0 {
		return printError(stderr, errors.New("--window must be a positive duration (e.g. 14d)"), 2)
	}
	if target != (targetOptions{}) {
		return printError(stderr, errors.New("calibrate uses a local ledger and watcher"), 2)
	}
	jsonOut, err := wantJSON(mode, p.outputMode(), stdout)
	if err != nil {
		return printError(stderr, err, 2)
	}
	dir, err := selectDir()
	if err == nil {
		err = runCalibration(ctx, dir, lookback, *propose, jsonOut, stdout, dial, wallClock{})
	}
	if err != nil {
		return printError(stderr, err, 1)
	}
	return 0
}

func runCalibration(ctx context.Context, home string, lookback time.Duration, propose, jsonOut bool, stdout io.Writer, dial commandDialer, clock domain.Clock) error {
	result := struct {
		evolution.Calibration
		Proposal       *domain.Proposal `json:"proposal,omitempty"`
		ProposalStatus string           `json:"proposal_status,omitempty"`
	}{}
	var draft *evolution.ProposalDraft
	err := viewCalibrationLedger(ctx, home, func(r store.Reader) error {
		var err error
		result.Calibration, err = evolution.Calibrate(ctx, r, lookback, clock.Now())
		if err == nil && propose {
			draft, result.ProposalStatus, err = result.Calibration.Proposal(ctx, r)
		}
		return err
	})
	if err != nil {
		return err
	}
	if draft != nil {
		result.ProposalStatus = "proposal submission failed"
		var client commandClient
		client, err = dial(api.ClientConfig{UnixSocket: filepath.Join(home, socketName)})
		if err == nil {
			var proposal domain.Proposal
			proposal, err = client.SubmitProposal(ctx, kernel.SubmitProposalRequest{Draft: *draft})
			if err == nil {
				result.Proposal = &proposal
				result.ProposalStatus = fmt.Sprintf("Created policy_pack proposal %s (%s)", shortID(proposal.ID), proposal.State)
			}
		}
	}
	text := renderCalibration(result.Calibration)
	if result.ProposalStatus != "" {
		text += result.ProposalStatus + "\n"
	}
	return errors.Join(err, writeOperationOutput(stdout, opResult{data: result, text: text}, jsonOut))
}

func viewCalibrationLedger(ctx context.Context, home string, read func(store.Reader) error) error {
	if err := requireLedgerHome(home); err != nil {
		return err
	}
	if dsn := os.Getenv("TEUET_PG"); dsn != "" {
		db, err := store.OpenPostgres(ctx, store.PostgresConfig{DSN: dsn, ReadOnly: true})
		if err != nil {
			return fmt.Errorf("open Postgres ledger: %w", redactedError(err))
		}
		defer db.Close()
		return db.View(ctx, read)
	}
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_RDONLY); err != nil {
		return err
	}
	// The shared SQLite opener can migrate. Give it a private, consistent
	// snapshot so it never changes the source, including when WAL is active.
	dir, err := os.MkdirTemp("", "teuet-calibrate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	snapshot := filepath.Join(dir, ledgerName)
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	source, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	_, err = source.ExecContext(ctx, "VACUUM INTO ?", snapshot)
	if err := errors.Join(err, source.Close()); err != nil {
		return fmt.Errorf("snapshot SQLite ledger: %w", err)
	}
	db, err := store.OpenSQLite(ctx, snapshot)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.View(ctx, read)
}

func renderCalibration(report evolution.Calibration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Calibration %s to %s (minimum n=%d)\n",
		report.From.Format(time.RFC3339), report.AsOf.Format(time.RFC3339), report.MinSamples)
	for _, p := range report.Parameters {
		fmt.Fprintf(&b, "%s [%s] n=%d", p.Name, p.Eligibility, p.N)
		if p.P50 != nil {
			fmt.Fprintf(&b, " p50=%.6g p90=%.6g %s", *p.P50, *p.P90, p.Unit)
		} else {
			b.WriteString(" p50=unavailable p90=unavailable")
		}
		if p.Recommendation != nil {
			fmt.Fprintf(&b, " recommend=%.6g %s", *p.Recommendation, p.Unit)
		}
		fmt.Fprintf(&b, " | %s\n", p.Rationale)
	}
	return b.String()
}
