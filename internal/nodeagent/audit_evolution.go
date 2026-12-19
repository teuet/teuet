package nodeagent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) finishAuditRun(ctx context.Context, run domain.Run, output string, receipt *kernel.RunReceipt) {
	findings, err := parseAuditFindings(output, run.DossierID)
	if err != nil {
		failReceipt(receipt, plugin.ErrorFailure, "decode auditor output: %v", err)
		return
	}
	if len(findings) == 0 {
		return
	}
	submitRunResult(ctx, receipt, "submit audit findings", a.client.SubmitAuditFindings, kernel.SubmitAuditFindingsRequest{
		RunID:      run.ID,
		LeaseEpoch: run.LeaseEpoch,
		Findings:   findings,
	})
}

func (a *agent) finishProposerRun(ctx context.Context, run domain.Run, output string, receipt *kernel.RunReceipt) {
	draft, err := parseProposalDraft(output)
	if err != nil {
		failReceipt(receipt, plugin.ErrorFailure, "decode proposer output: %v", err)
		return
	}
	if draft == nil {
		return
	}
	draft.ProposerRunID = nil // L0 attributes the draft to the authenticated lease.
	submitRunResult(ctx, receipt, "submit proposal", a.client.SubmitProposal, kernel.SubmitProposalRequest{
		RunID:      &run.ID,
		LeaseEpoch: run.LeaseEpoch,
		Draft:      *draft,
	})
}

func (a *agent) finishShadowRun(ctx context.Context, run domain.Run, worktreePath string, checks []domain.Check, receipt *kernel.RunReceipt) {
	// Do not record infrastructure failures (quota/auth/environment) as policy-quality shadow observations.
	if receipt.Outcome != domain.RunSucceeded && receipt.ErrorClass != string(plugin.ErrorFailure) {
		return
	}

	shadowFirstPass := receipt.Outcome == domain.RunSucceeded
	if shadowFirstPass && a.verifier != nil && len(checks) > 0 {
		shadowFirstPass = a.evaluateShadowChecks(ctx, run, worktreePath, checks)
	}

	submitRunResult(ctx, receipt, "record shadow result", a.client.RecordShadowResult, kernel.RecordShadowResultRequest{
		RunID:      run.ID,
		LeaseEpoch: run.LeaseEpoch,
		Result: evolution.ShadowObservationDraft{
			InstructionSurfaceDigest: a.runtimeInstructionSurfaceDigest(run.Runtime),
			ShadowFirstPass:          shadowFirstPass,
			ShadowCost:               receipt.Cost,
		},
	})
}

func submitRunResult[Request, Result any](ctx context.Context, receipt *kernel.RunReceipt, action string,
	submit func(context.Context, Request) (Result, error), req Request,
) {
	if err := retryTransient(ctx, func() error {
		_, err := submit(ctx, req)
		return err
	}); err != nil {
		failReceipt(receipt, plugin.ErrorFailure, "%s: %v", action, err)
	}
}

func (a *agent) evaluateShadowChecks(ctx context.Context, run domain.Run, worktreePath string, checks []domain.Check) bool {
	var dossierID domain.ID
	if run.DossierID != nil {
		dossierID = *run.DossierID
	}
	hasRequired := slices.ContainsFunc(checks, func(check domain.Check) bool { return check.Required })
	passedAll := true
	for _, chk := range checks {
		res, err := a.verifier.Verify(ctx, plugin.VerifyRequest{
			RunID:      run.ID,
			LeaseEpoch: run.LeaseEpoch,
			DossierID:  dossierID,
			IntentRev:  run.IntentRev,
			Check:      chk,
			Worktree:   worktreePath,
			Env:        a.cpuEnv(),
		})
		passed := err == nil && res.Result == domain.VerificationPass
		if !passed && (chk.Required || !hasRequired) {
			passedAll = false
		}
	}
	return passedAll
}

func parseAuditFindings(output string, defaultDossierID *domain.ID) ([]audit.FindingDraft, error) {
	if strings.TrimSpace(output) == "" {
		return nil, nil
	}
	findings, err := decodeLastJSON(output, decodeAuditFindings)
	if err != nil {
		return nil, err
	}
	if defaultDossierID != nil && *defaultDossierID != "" {
		for i := range findings {
			if findings[i].DossierID == "" {
				findings[i].DossierID = *defaultDossierID
			}
		}
	}
	return findings, nil
}

// decodeAuditFindings accepts a {"findings":[...]} wrapper, a bare array of finding
// drafts, or a single finding draft.
func decodeAuditFindings(raw []byte) ([]audit.FindingDraft, error) {
	var findings []audit.FindingDraft
	switch raw[0] {
	case '[':
		if err := json.Unmarshal(raw, &findings); err != nil {
			return nil, err
		}
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		if field, ok := obj["findings"]; ok {
			if err := json.Unmarshal(field, &findings); err != nil {
				return nil, err
			}
			break
		}
		var single audit.FindingDraft
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, err
		}
		if single.Category == "" && single.RecommendedAction == "" && len(single.EvidenceRefs) == 0 {
			return nil, errors.New("JSON object is neither a findings wrapper nor a finding draft")
		}
		findings = []audit.FindingDraft{single}
	}
	return findings, nil
}

func parseProposalDraft(output string) (*evolution.ProposalDraft, error) {
	if strings.TrimSpace(output) == "" {
		return nil, fmt.Errorf("%w: proposer output is empty", errOutputFormat)
	}
	return decodeLastJSON(output, decodeProposalDraft)
}

// decodeProposalDraft accepts a {"proposal":...} or {"draft":...} wrapper (null means no
// change is justified) or a bare draft object.
func decodeProposalDraft(raw []byte) (*evolution.ProposalDraft, error) {
	if raw[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	payload := raw
	for _, key := range []string{"proposal", "draft"} {
		if field, ok := obj[key]; ok {
			trimmed := bytes.TrimSpace(field)
			if bytes.Equal(trimmed, []byte("null")) {
				return nil, nil
			}
			payload = trimmed
			break
		}
	}

	var draft evolution.ProposalDraft
	if err := json.Unmarshal(payload, &draft); err != nil {
		return nil, err
	}
	if draft.Title == "" && draft.Track == "" && draft.LadderRung == 0 {
		return nil, errors.New("proposal JSON missing required fields")
	}
	return &draft, nil
}

type shadowBriefEnvelope struct {
	Prompt string         `json:"prompt"`
	Check  *domain.Check  `json:"check,omitempty"`
	Checks []domain.Check `json:"checks,omitempty"`
}

func parseShadowBrief(brief string) (string, []domain.Check) {
	trimmed := strings.TrimSpace(brief)
	if strings.HasPrefix(trimmed, "{") {
		var env shadowBriefEnvelope
		if json.Unmarshal([]byte(trimmed), &env) == nil && (env.Prompt != "" || env.Check != nil || len(env.Checks) > 0) {
			checks := env.Checks
			if env.Check != nil {
				checks = append([]domain.Check{*env.Check}, checks...)
			}
			return cmp.Or(env.Prompt, brief), filterProbeChecks(checks)
		}
	}

	// Older dispatchers and recoverable leases still use a prose brief.
	var checks []domain.Check
	section := ""
	for line := range strings.SplitSeq(brief, "\n") {
		t := strings.TrimSpace(line)
		switch t {
		case "Acceptance checks:":
			section = "acceptance"
			continue
		case "Verifier scripts:":
			section = "scripts"
			continue
		}
		if section == "" {
			continue
		}
		if !strings.HasPrefix(t, "- ") {
			section = ""
			continue
		}
		item := strings.TrimSpace(strings.TrimPrefix(t, "- "))
		switch section {
		case "acceptance":
			if chk, ok := parseAcceptanceBullet(item); ok {
				checks = append(checks, chk)
			}
		case "scripts":
			if name, spec, ok := strings.Cut(item, ":"); ok {
				name, spec = strings.TrimSpace(name), strings.TrimSpace(spec)
				if name != "" && spec != "" {
					checks = append(checks, domain.Check{ID: domain.ID(name), Kind: domain.CheckProbe, Spec: spec, Required: true})
				}
			}
		}
	}
	return brief, filterProbeChecks(checks)
}

func parseAcceptanceBullet(item string) (domain.Check, bool) {
	required := false
	switch {
	case strings.HasPrefix(item, "[required] "):
		required = true
		item = strings.TrimSpace(strings.TrimPrefix(item, "[required] "))
	case strings.HasPrefix(item, "[optional] "):
		item = strings.TrimSpace(strings.TrimPrefix(item, "[optional] "))
	default:
		return domain.Check{}, false
	}
	left, spec, ok := strings.Cut(item, "): ")
	if !ok {
		return domain.Check{}, false
	}
	idx := strings.LastIndex(left, " (")
	if idx <= 0 {
		return domain.Check{}, false
	}
	id := strings.TrimSpace(left[:idx])
	kind := domain.CheckKind(strings.TrimSpace(left[idx+2:]))
	spec = strings.TrimSpace(spec)
	if id == "" || spec == "" {
		return domain.Check{}, false
	}
	return domain.Check{ID: domain.ID(id), Kind: kind, Spec: spec, Required: required}, true
}

func filterProbeChecks(checks []domain.Check) []domain.Check {
	var out []domain.Check
	for _, chk := range checks {
		if strings.TrimSpace(chk.Spec) == "" {
			continue
		}
		if chk.Kind == "" || chk.Kind == domain.CheckProbe {
			chk.Kind = domain.CheckProbe
			out = append(out, chk)
		}
	}
	return out
}

// checkMetaOutput decodes output the way the role's finish step will, so a format slip can
// be retried before that step records the run's result. Roles with no JSON contract pass.
func checkMetaOutput(role domain.RunRole, brief, output string) error {
	var err error
	switch role {
	case domain.RunAuditor:
		_, err = parseAuditFindings(output, nil)
	case domain.RunProposer:
		_, err = parseProposalDraft(output)
	case domain.RunCoordinator:
		_, _, err = parseCoordinatorDecisions(brief, output)
	}
	return err
}

// errOutputFormat marks a meta run (auditor, proposer, coordinator) whose final message
// holds no JSON value of the shape its role expects. It is a format slip, not a judgment:
// executeRuntimeRun answers it with one "reply with only the JSON" follow-up before the run
// fails.
var errOutputFormat = errors.New("output did not contain valid JSON")

// outputFormatFollowUp is the whole prompt of that one follow-up turn.
const outputFormatFollowUp = "Your previous reply could not be parsed. Reply with only the JSON value the brief " +
	"asks for: no markdown fences, no prose before or after it."

// decodeLastJSON returns the last top-level JSON value in output that decode accepts.
// LLM agents wrap their answer in a ```json fence, put prose around it, or stream several
// values where the last is the answer, so everything outside the candidate values is
// ignored. Values decode rejects (wrong shape) are skipped; if none is accepted the error
// wraps errOutputFormat.
func decodeLastJSON[T any](output string, decode func([]byte) (T, error)) (T, error) {
	candidates := jsonCandidates(output)
	lastErr := errors.New("no JSON object or array found")
	for i := len(candidates) - 1; i >= 0; i-- {
		v, err := decode(candidates[i])
		if err == nil {
			return v, nil
		}
		if i == len(candidates)-1 {
			lastErr = err
		}
	}
	var zero T
	return zero, fmt.Errorf("%w: %v", errOutputFormat, lastErr)
}

// jsonCandidates returns, in order, every top-level JSON object or array in s. A balanced
// but invalid span is skipped whole (its insides are not top-level). A stray opener whose
// closer never matches is passed over. A value still open at the end of s is truncated
// output, and nothing inside it is a candidate: decoding a fragment of it would accept
// part of an answer.
func jsonCandidates(s string) [][]byte {
	var out [][]byte
	for i := 0; i < len(s); i++ {
		if s[i] != '{' && s[i] != '[' {
			continue
		}
		end, truncated := scanBalancedJSON(s, i)
		switch {
		case truncated:
			return out
		case end < 0:
			continue
		}
		if raw := []byte(s[i:end]); json.Valid(raw) {
			out = append(out, raw)
		}
		i = end - 1
	}
	return out
}

// scanBalancedJSON returns the end of the bracket-balanced span opened at s[start], or -1
// if a closer does not match its opener. truncated reports that s ended inside the span.
func scanBalancedJSON(s string, start int) (end int, truncated bool) {
	var stack []byte
	inString, escaped := false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if stack[len(stack)-1] != c {
				return -1, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i + 1, false
			}
		}
	}
	return -1, true
}
