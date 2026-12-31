package plugin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/observer"
)

type commandVerifier struct {
	casRoot string
}

const verifierOutputLimit = 4 << 20

// NewCommandVerifier runs local acceptance checks and stores their evidence in casRoot.
func NewCommandVerifier(casRoot string) Verifier {
	return &commandVerifier{casRoot: casRoot}
}

type verifyEvidenceEnvelope struct {
	RunID          domain.ID                 `json:"run_id"`
	LeaseEpoch     int64                     `json:"lease_epoch"`
	DossierID      domain.ID                 `json:"dossier_id"`
	IntentRev      domain.Revision           `json:"intent_rev"`
	DeliverySHA256 domain.Hash               `json:"delivery_sha256"`
	Commit         string                    `json:"commit,omitempty"`
	CheckID        domain.ID                 `json:"check_id"`
	CheckSpec      string                    `json:"check_spec"`
	Result         domain.VerificationResult `json:"result"`
	*commandEvidence
	Mutation      *mutationEvidence     `json:"mutation,omitempty"`
	FailOnBase    *failOnBaseEvidence   `json:"fail_on_base,omitempty"`
	Scoped        *scopedEvidence       `json:"scoped,omitempty"`
	ScopedTimeout *domain.ScopedTimeout `json:"scoped_timeout,omitempty"`
	CoveredBy     map[string]domain.ID  `json:"covered_by,omitempty"`
}

// failOnBaseEvidence records a probe's run on the dossier's base commit and on the delivery,
// so the receipt proves the change rather than a probe that is green on any commit (SPEC §2.1, §3.4).
type failOnBaseEvidence struct {
	Base     *commandEvidence `json:"base,omitempty"`
	Delivery *commandEvidence `json:"delivery,omitempty"`
	Reason   string           `json:"reason"`
	// Classification explains why the overlaid probe failed on base: "compile" when the
	// overlaid test does not build against base's code (the feature or fix is absent), or
	// "test_fail" when it builds and fails on an assertion. Set only when the base run fails
	// for a reason other than selecting no tests.
	Classification string `json:"classification,omitempty"`
}

// VerifyEnv returns the environment a command verifier passes to a probe.
func VerifyEnv(req VerifyRequest) []string {
	extra := map[string]string{
		"TEUET_RUN_ID": string(req.RunID), "TEUET_LEASE_EPOCH": strconv.FormatInt(req.LeaseEpoch, 10),
		"TEUET_DOSSIER_ID": string(req.DossierID), "TEUET_INTENT_REV": strconv.FormatInt(int64(req.IntentRev), 10),
		"TEUET_DELIVERY_SHA256": string(req.DeliverySHA256), "TEUET_CHECK_ID": string(req.Check.ID),
	}
	maps.Copy(extra, req.Env)
	if req.Fresh && req.DossierID == "" {
		// Batch receipts need to distinguish passing tests from tests never selected.
		extra["GOFLAGS"] = strings.TrimSpace(cmp.Or(extra["GOFLAGS"], os.Getenv("GOFLAGS")) + " -v")
	}
	if domain.ValidOID(req.ItemBase) {
		extra[domain.ItemBaseEnv] = req.ItemBase
		return MergeEnv(nil, extra)
	}
	// An inherited value would give a check a fictitious starting point.
	return slices.DeleteFunc(MergeEnv(nil, extra), func(entry string) bool {
		return strings.HasPrefix(entry, domain.ItemBaseEnv+"=")
	})
}

var (
	plainGoPkg       = regexp.MustCompile(`^(\./)?[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	plainGoValueFlag = regexp.MustCompile(`^-(timeout|parallel|count|p)=[A-Za-z0-9_./:-]+$`)
	plainGoTagsFlag  = regexp.MustCompile(`^-tags=[A-Za-z0-9_,.-]+$`)
	plainGoRunValue  = regexp.MustCompile(`^([A-Za-z0-9_./:^()+-]+|'([A-Za-z0-9_./:^|()+-]|\$[|)])*\$?')$`)
)

// reusableGoCommand reports whether spec is a plain `go test`, `go vet`, or `go build`
// command whose inputs stay within the tested tree without shell syntax, environment
// overrides, or flags that invoke external tools or paths.
func reusableGoCommand(spec string) bool {
	if strings.ContainsAny(strings.TrimSpace(spec), "\r\n") {
		return false
	}
	fields := strings.Fields(spec)
	if len(fields) < 2 || fields[0] != "go" {
		return false
	}
	sub := fields[1]
	if sub != "test" && sub != "vet" && sub != "build" {
		return false
	}
	for i := 2; i < len(fields); i++ {
		arg := fields[i]
		switch {
		case arg == "-v", arg == "-json", plainGoTagsFlag.MatchString(arg):
		case (sub == "test" || sub == "build") && arg == "-race":
		case sub == "test" && (arg == "-cover" || arg == "-short" || arg == "-failfast" || arg == "-vet=off" || plainGoValueFlag.MatchString(arg)):
		case sub == "test" && strings.HasPrefix(arg, "-run="):
			if !plainGoRunValue.MatchString(strings.TrimPrefix(arg, "-run=")) {
				return false
			}
		case sub == "test" && arg == "-run":
			i++
			if i >= len(fields) || !plainGoRunValue.MatchString(fields[i]) {
				return false
			}
		case arg == ".", arg == "./", arg == "./...":
		case plainGoPkg.MatchString(arg) && !strings.HasSuffix(arg, ".go") && !slices.Contains(strings.Split(arg, "/"), ".."):
		default:
			return false
		}
	}
	return true
}

func reusableCheck(check domain.Check, reuseScoped bool) bool {
	if check.BeforeLanding || check.Kind == domain.CheckMutation || check.Kind == domain.CheckProbe && check.FailOnBase {
		return false
	}
	if check.ID == domain.ScopedCheckID {
		return reuseScoped && check.Spec != domain.ScopedCheckSpec
	}
	return (check.Kind == "" || check.Kind == domain.CheckProbe) && reusableGoCommand(check.Spec)
}

func (v *commandVerifier) Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error) {
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	if strings.TrimSpace(v.casRoot) == "" || strings.TrimSpace(req.Check.Spec) == "" {
		return VerifyResult{}, errors.New("verifier requires non-empty casRoot and check spec")
	}
	if req.Check.Kind != "" && !req.Check.Kind.IsCommand() {
		return VerifyResult{}, fmt.Errorf("unsupported command check kind %q", req.Check.Kind)
	}
	if req.Check.Kind != domain.CheckMutation && req.Worktree != "" {
		if info, err := os.Stat(req.Worktree); err != nil || !info.IsDir() {
			return VerifyResult{}, fmt.Errorf("invalid verifier worktree %q", req.Worktree)
		}
	}

	env := VerifyEnv(req)
	evidence := verifyEvidenceEnvelope{
		RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, DossierID: req.DossierID,
		IntentRev: req.IntentRev, DeliverySHA256: req.DeliverySHA256, Commit: req.Commit,
		CheckID: req.Check.ID, CheckSpec: req.Check.Spec,
		CoveredBy: req.CoveredBy,
	}
	if err := req.Check.Validate(); err != nil {
		return VerifyResult{}, err
	}
	// Probe result reuse (SPEC §4.11): only commands whose inputs are confined to the
	// tested Git tree (plain `go test`, `go vet`, or `go build` commands without shell
	// syntax, env overrides, or external paths, and declared `scoped-go-test` runs)
	// reuse a prior pass on the same tree. Any other command, including outside scripts,
	// runs again. A bundle has no Git tree of its own: a .git directory in it says
	// nothing about its files.
	scoped := req.Check.ID == domain.ScopedCheckID
	reusable := req.Unavailable == "" && !req.Bundle && !req.Fresh && reusableCheck(req.Check, req.ReuseScoped)
	var probeTree string
	if reusable {
		probeTree = probeTreeSHA(ctx, req.Worktree, "HEAD")
		if cached, ok := reusedProbeResult(v.casRoot, probeTree, req.ItemBase, req.Check.Spec, scoped); ok {
			return cached, nil
		}
	}
	start := time.Now()
	regression := false
	switch {
	case req.Unavailable != "":
		evidence.Result = domain.VerificationInconclusive
		evidence.commandEvidence = &commandEvidence{Error: req.Unavailable, FailureClass: domain.FailureEnvironment}
	case req.Check.ID == domain.ScopedCheckID && req.Check.Spec == domain.ScopedCheckSpec:
		evidence.Result = domain.VerificationPass
		if len(req.CoveredBy) > 0 {
			evidence.commandEvidence = &commandEvidence{Stdout: formatCoveredPackages(req.CoveredBy)}
		} else {
			evidence.commandEvidence = &commandEvidence{Stdout: "No affected Go packages. No command ran."}
		}
	case req.Check.Kind == domain.CheckMutation:
		evidence.Result, evidence.Mutation = v.verifyMutation(ctx, req, env)
	case req.Check.Kind == domain.CheckProbe && req.Check.FailOnBase:
		evidence.Result, evidence.FailOnBase = v.verifyFailOnBase(ctx, req, env)
	default:
		cmdRes, runErr := req.runCommand(ctx, req.Worktree, env, req.Check.Spec)
		if ctx.Err() != nil {
			return VerifyResult{Result: domain.VerificationInconclusive}, ctx.Err()
		}
		evidence.Result = domain.VerificationFail
		if scoped {
			evidence.ScopedTimeout = ScopedGoTimeout(cmdRes)
		}
		// A probe that exits 0 having selected zero tests everywhere (a -run filter that
		// matches nothing, or a stale test name) proves nothing: it is a defect in the
		// check itself, not a passing probe. A filter that matches in some packages and
		// not others still ran real tests, so it keeps the ordinary pass path.
		noTests := runErr == nil && cmdRes.ExitCode == 0 && goTestSelectedNoTests(cmdRes.Stdout)
		switch {
		case noTests || evidence.ScopedTimeout != nil:
			evidence.Result = domain.VerificationInconclusive
		case runErr == nil && cmdRes.ExitCode == 0:
			evidence.Result = domain.VerificationPass
		case cmdRes.ExitCode == 126 || cmdRes.ExitCode == 127 || cmdRes.ExitCode < 0:
			evidence.Result = domain.VerificationInconclusive
		}
		evidence.commandEvidence = capturedCommand(cmdRes)
		if evidence.Result == domain.VerificationInconclusive {
			evidence.commandEvidence.FailureClass = domain.FailureEnvironment
			if evidence.ScopedTimeout != nil {
				evidence.commandEvidence.Error = "Scoped Go tests reached their time limit without a failed test."
			}
			if noTests {
				evidence.commandEvidence.FailureClass = domain.FailureVerificationDefect
			}
		}
		if req.Check.ID == domain.ScopedCheckID && evidence.Result == domain.VerificationFail {
			evidence.Scoped, evidence.Result = v.judgeScoped(ctx, req, env, cmdRes)
			regression = len(evidence.Scoped.Regressions) > 0
		}
	}
	result := VerifyResult{Result: evidence.Result, Regression: regression, ScopedTimeout: evidence.ScopedTimeout}
	if command := evidence.decidingCommand(); command != nil {
		result.Execution = command.execution
		if result.Result == domain.VerificationFail && req.Fresh && req.DossierID == "" {
			result.FailedTests = GoTestFailures(RunCommandResult{
				ExitCode: command.ExitCode, Stdout: command.Stdout, Stderr: command.Stderr,
			})
			result.CompilerDiagnostics = GoCompilerDiagnostics(command.Stderr + "\n" + command.Stdout)
			if len(result.FailedTests) == 1 {
				for pkg, tests := range result.FailedTests {
					if len(tests) == 0 && missingGoTestPackage(pkg, command.Stdout+"\n"+command.Stderr) {
						result.MissingTestPackage = pkg
					}
				}
			}
		}
	}

	if req.Unavailable == "" {
		ms := max(int64(0), time.Since(start).Milliseconds())
		result.DurationMs = &ms
		result.PackageDurations = parseGoTestPackageDurations(evidenceStdouts(evidence)...)
	}
	if evidence.Scoped != nil {
		result.BrokenOnBase = evidence.Scoped.SkippedBrokenBase
	}
	art, err := v.storeEvidence(evidence)
	if err != nil {
		return result, fmt.Errorf("store verifier evidence: %w", err)
	}
	result.Evidence = []domain.Artifact{art}
	// Only a pass is cached. A failure or an inconclusive run may come from the check
	// script, which can live outside the tree and be repaired later, so the retry that
	// L0 grants a failed check must run the command again.
	// A pass with excused failures depends on the base as well as the delivery tree.
	if reusable && probeTree != "" && evidence.Result == domain.VerificationPass && len(result.BrokenOnBase) == 0 {
		recordProbeResult(v.casRoot, probeTree, req.ItemBase, req.Check.Spec, scoped, evidence.Result, art)
	}
	return result, nil
}

func formatCoveredPackages(coveredBy map[string]domain.ID) string {
	var b strings.Builder
	b.WriteString("Covered by declared checks:")
	for _, pkg := range slices.Sorted(maps.Keys(coveredBy)) {
		fmt.Fprintf(&b, " %s (%s)", pkg, coveredBy[pkg])
	}
	b.WriteString(". No command ran.")
	return b.String()
}

func (v *commandVerifier) storeEvidence(evidence verifyEvidenceEnvelope) (domain.Artifact, error) {
	if v.casRoot == "" {
		return domain.Artifact{}, errors.New("verifier requires a CAS directory")
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("marshal verifier evidence: %w", err)
	}
	raw, redacted := scanAndRedactSecrets(append(raw, '\n'))
	scanned, scanStatus := cas.ScanContent(domain.ArtifactAcceptanceReceipt, raw)
	if scanStatus == domain.ScanBlocked || !json.Valid(scanned) {
		return domain.Artifact{}, fmt.Errorf("check %s evidence withheld by secret scan (%s): %w",
			evidence.CheckID, cas.SecretRuleKind(raw), cas.ErrSecretBlocked)
	}
	if redacted {
		scanStatus = domain.ScanRedacted
	}
	framed, digest := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, scanned)
	return publishCASArtifact(v.casRoot, domain.ArtifactAcceptanceReceipt, framed, digest, scanStatus)
}

func (e verifyEvidenceEnvelope) decidingCommand() *commandEvidence {
	switch {
	case e.Mutation != nil:
		return e.Mutation.Delivered
	case e.FailOnBase != nil:
		if e.FailOnBase.Delivery != nil {
			return e.FailOnBase.Delivery
		}
		return e.FailOnBase.Base
	default:
		return e.commandEvidence
	}
}

// PutCommit stores the sanitized commit envelope used by repository observation.
func PutCommit(casRoot, oid string) (domain.Artifact, error) {
	if !domain.ValidOID(oid) {
		return domain.Artifact{}, errors.New("invalid commit ID for CAS envelope")
	}
	content, digest := cas.CommitEnvelope(oid)
	return publishCASArtifact(casRoot, domain.ArtifactCommit, content, digest, domain.ScanClean)
}

const deliveryFrame = "commit-set\x001\x00"

// DeliveryManifest is the canonical content of a delivery that is more than one commit: an entry for
// each repository and, when files go with them, a last one naming their bundle.
func DeliveryManifest(repos []domain.RepositoryDelivery, files domain.Hash) []byte {
	parts := make([]any, len(repos), len(repos)+1)
	for i, repo := range repos {
		parts[i] = repo
	}
	if files != "" {
		parts = append(parts, struct{ Files domain.Hash }{files})
	}
	raw, _ := json.Marshal(parts)
	return append([]byte(deliveryFrame), raw...)
}

// ParseDelivery reads a DeliveryManifest after checking it against its hash. ok is false for other
// content.
func ParseDelivery(hash domain.Hash, content []byte) (repos []domain.RepositoryDelivery, files domain.Hash, ok bool) {
	raw, framed := bytes.CutPrefix(content, []byte(deliveryFrame))
	var parts []struct {
		domain.RepositoryDelivery
		Files domain.Hash
	}
	if !framed || domain.SHA256Hex(content) != hash || json.Unmarshal(raw, &parts) != nil {
		return nil, "", false
	}
	for _, part := range parts {
		if part.Files != "" {
			files = part.Files
			continue
		}
		repos = append(repos, part.RepositoryDelivery)
	}
	return repos, files, true
}

// CommitOf returns the Git object ID a delivery of one repository pins: its commit artifact, or the
// only commit of its manifest. read returns the stored bytes of an artifact.
func CommitOf(read func(domain.Hash) ([]byte, error), hash domain.Hash) (string, error) {
	content, err := read(hash)
	if err != nil {
		return "", err
	}
	if repos, _, ok := ParseDelivery(hash, content); ok && len(repos) == 1 {
		hash = repos[0].CommitSHA256
		if content, err = read(hash); err != nil {
			return "", err
		}
	}
	return ParseCommit(hash, content)
}

// PutDelivery stores the manifest that binds every target to its commit artifact.
func PutDelivery(casRoot string, repos []domain.RepositoryDelivery) (domain.Artifact, error) {
	content := DeliveryManifest(repos, "")
	return publishCASArtifact(casRoot, domain.ArtifactCommit, content, domain.SHA256Hex(content), domain.ScanClean)
}

// ReadCommit is CommitOf over a local CAS.
func ReadCommit(casRoot string, hash domain.Hash) (string, error) {
	return CommitOf(func(h domain.Hash) ([]byte, error) {
		if casRoot == "" || len(h) != 64 || !domain.ValidOID(string(h)) {
			return nil, errors.New("invalid commit artifact location")
		}
		file, err := os.Open(filepath.Join(casRoot, string(h)))
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return io.ReadAll(io.LimitReader(file, 4096))
	}, hash)
}

// ParseCommit verifies a framed commit envelope in memory and returns the pinned Git object ID.
func ParseCommit(hash domain.Hash, body []byte) (string, error) {
	if len(hash) != 64 || !domain.ValidOID(string(hash)) {
		return "", errors.New("invalid commit artifact location")
	}
	sum := sha256.Sum256(body)
	oid, hasPrefix := strings.CutPrefix(string(body), "commit\x001\x00")
	oid, hasSuffix := strings.CutSuffix(oid, "\n")
	if !hasPrefix || !hasSuffix || !domain.ValidOID(oid) || hex.EncodeToString(sum[:]) != string(hash) {
		return "", errors.New("invalid commit artifact envelope")
	}
	return oid, nil
}

func publishCASArtifact(casRoot string, artType domain.ArtifactType, content []byte, digest domain.Hash, scan domain.SecretScan) (domain.Artifact, error) {
	if err := os.MkdirAll(casRoot, 0o700); err != nil {
		return domain.Artifact{}, err
	}
	if err := observer.PutCAS(filepath.Join(casRoot, string(digest)), content); err != nil {
		return domain.Artifact{}, err
	}
	return domain.Artifact{
		SHA256: digest, Type: artType, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(digest), Size: int64(len(content)),
		RetentionClass: "evidence", SecretScan: scan,
	}, nil
}

const mutationTimeout = 5 * time.Minute

type MutationSpec struct {
	Command   string `json:"command"`
	Assertion string `json:"assertion"`
}

// ParseMutationSpec validates the command and the diagnostic a changed test must print.
func ParseMutationSpec(raw string) (MutationSpec, error) {
	var spec MutationSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil ||
		strings.TrimSpace(spec.Command) == "" || strings.TrimSpace(spec.Assertion) == "" {
		return MutationSpec{}, errors.New(`mutation check spec requires JSON {"command":"go test ./...","assertion":"incorrect answer"}; a reverted failure counts only when a changed test's diagnostic text is exactly that assertion`)
	}
	return spec, nil
}

type mutationEvidence struct {
	Delivery     string              `json:"delivery_commit,omitempty"`
	Base         string              `json:"base_commit,omitempty"`
	RevertDiff   string              `json:"revert_diff,omitempty"`
	Reverted     *commandEvidence    `json:"reverted,omitempty"`
	Delivered    *commandEvidence    `json:"delivered,omitempty"`
	Reason       string              `json:"reason"`
	FailureClass domain.FailureClass `json:"failure_class,omitempty"`
}

type commandEvidence struct {
	// Execution timing travels with the result so identical evidence keeps the same digest.
	execution *domain.CheckExecution
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Error     string `json:"error,omitempty"`
	// FailureClass is environment when the command could not run at all (exit 126/127,
	// no exit status), as opposed to a probe that ran and failed.
	FailureClass domain.FailureClass `json:"failure_class,omitempty"`
}

func capturedCommand(out RunCommandResult) *commandEvidence {
	return &commandEvidence{ExitCode: out.ExitCode, Stdout: out.Stdout, Stderr: out.Stderr,
		execution: &domain.CheckExecution{ExitCode: out.ExitCode, Duration: out.Duration, TimeLimit: out.TimeLimit}}
}

func (v *commandVerifier) verifyMutation(ctx context.Context, req VerifyRequest, env []string) (domain.VerificationResult, *mutationEvidence) {
	ctx, cancel := context.WithTimeout(ctx, mutationTimeout)
	defer cancel()
	e := &mutationEvidence{}
	unavailable := func(class domain.FailureClass, reason string) (domain.VerificationResult, *mutationEvidence) {
		e.FailureClass, e.Reason = class, reason
		if ctx.Err() != nil {
			e.FailureClass, e.Reason = domain.FailureEnvironment, "mutation check interrupted: "+ctx.Err().Error()
		}
		return domain.VerificationInconclusive, e
	}
	spec, err := ParseMutationSpec(req.Check.Spec)
	if err != nil {
		return unavailable(domain.FailureVerificationDefect, err.Error())
	}
	if req.Worktree == "" {
		return unavailable(domain.FailureEnvironment, "mutation check requires a Git checkout of a single delivered commit")
	}
	var pinned string
	if req.DeliverySHA256 != "" {
		oid, err := ReadCommit(v.casRoot, req.DeliverySHA256)
		if err != nil {
			return unavailable(domain.FailureEnvironment, "mutation check requires a single delivered commit artifact: "+err.Error())
		}
		pinned = oid
	}
	delivery, err := merge.RunGit(ctx, req.Worktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return unavailable(domain.FailureEnvironment, "resolve delivered checkout: "+err.Error())
	}
	e.Delivery = strings.TrimSpace(delivery)
	if pinned != "" && pinned != e.Delivery {
		return unavailable(domain.FailureVerificationDefect, "checkout HEAD differs from the delivered commit")
	}
	e.Base, err = mutationBase(ctx, req.Worktree, e.Delivery, req.BaseOID)
	if err != nil {
		return unavailable(domain.FailureEnvironment, "mutation check is not applicable: "+err.Error())
	}
	diff, err := merge.RunGit(ctx, req.Worktree, "diff", "--name-status", "--no-renames", "-z", e.Base, e.Delivery, "--")
	if err != nil {
		return unavailable(domain.FailureEnvironment, "read delivery diff: "+err.Error())
	}
	var fixPaths, testPaths []string
	changedTests := make(map[string]bool)
	fields := strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		isTest := strings.HasSuffix(path, "_test.go")
		if isTest || slices.Contains(strings.Split(path, "/"), "testdata") {
			testPaths = append(testPaths, path)
			if isTest && status != "D" {
				changedTests[path] = true
			}
		} else {
			fixPaths = append(fixPaths, path)
		}
	}
	switch {
	case len(changedTests) == 0:
		e.Reason = "delivery has no test changes (no new or modified Go test files)"
		return domain.VerificationFail, e
	case len(fixPaths) == 0:
		e.Reason = "delivery has no non-test changes to revert"
		return domain.VerificationFail, e
	}
	tree, err := merge.RunGit(ctx, req.Worktree, "rev-parse", e.Delivery+"^{tree}")
	if err != nil {
		return unavailable(domain.FailureEnvironment, "resolve delivery tree: "+err.Error())
	}
	ctx, scratch, cleanup, err := merge.CheckoutScratch(ctx, req.Worktree, e.Delivery, "teuet-mutation-", req.ItemBase)
	if err != nil {
		return unavailable(domain.FailureEnvironment, "checkout mutation worktree: "+err.Error())
	}
	defer cleanup()
	if _, err := merge.RunGitInput(ctx, scratch, strings.NewReader(strings.Join(fixPaths, "\x00")+"\x00"),
		"--literal-pathspecs", "restore", "--source="+e.Base, "--staged", "--worktree",
		"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return unavailable(domain.FailureEnvironment, "mutation check is not applicable: cannot revert fix: "+err.Error())
	}
	for _, expected := range []struct {
		ref   string
		paths []string
	}{{e.Delivery, fixPaths}, {e.Base, testPaths}} {
		got, err := merge.RunGit(ctx, scratch, "diff", "--cached", "--name-only", "--no-renames", "-z", expected.ref, "--")
		if err != nil || got != strings.Join(expected.paths, "\x00")+"\x00" {
			return unavailable(domain.FailureVerificationDefect, "reverted tree does not match the expected fix and test paths")
		}
	}
	e.RevertDiff, err = merge.RunGit(ctx, scratch, "diff", "--cached", "--raw", "--no-abbrev", "--no-renames", e.Delivery, "--")
	if err != nil {
		return unavailable(domain.FailureVerificationDefect, "record revert diff: "+err.Error())
	}
	// Structured Go output ties the assertion marker to a failed test and its source.
	env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
	env = MergeEnv(env, map[string]string{
		// -trimpath=false: the failure locations must be absolute paths under the scratch
		// checkout so they map back to the changed test files.
		"GOFLAGS": strings.TrimSpace(envValue(env, "GOFLAGS") + " -json -count=1 -fullpath -trimpath=false"),
	})
	e.Reverted = req.runMutationCommand(ctx, scratch, env, spec.Command)
	if ctx.Err() != nil {
		return unavailable(domain.FailureEnvironment, "")
	}
	if _, err := merge.RunGit(ctx, scratch, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", e.Delivery); err != nil {
		return unavailable(domain.FailureVerificationDefect, "restore delivery tree: "+err.Error())
	}
	if _, err := merge.RunGit(ctx, scratch, "clean", "-ffdx"); err != nil {
		return unavailable(domain.FailureVerificationDefect, "clean restored worktree: "+err.Error())
	}
	restored, err := merge.RunGit(ctx, scratch, "write-tree")
	status, statusErr := merge.RunGit(ctx, scratch, "status", "--porcelain", "--ignored", "--untracked-files=all")
	if err != nil || statusErr != nil || restored != tree || status != "" {
		return unavailable(domain.FailureVerificationDefect, "restored worktree does not equal the delivered tree")
	}
	e.Delivered = req.runMutationCommand(ctx, scratch, env, spec.Command)
	if e.Delivered.ExitCode != 0 {
		return unavailable(domain.FailureEnvironment, "command failed on the delivered commit; check for flaky tests or environment errors")
	}
	if e.Reverted.ExitCode == 0 {
		e.Reason = "tests still pass after reverting the fix"
		return domain.VerificationFail, e
	}
	if len(e.Reverted.Stdout) == verifierOutputLimit || len(e.Delivered.Stdout) == verifierOutputLimit {
		return unavailable(domain.FailureEnvironment, "test output reached the evidence limit before failures could be attributed")
	}
	targeted, buildFailed := mutationTestFailure(e.Reverted.Stdout, e.Delivered.Stdout, scratch, changedTests, spec.Assertion)
	if buildFailed {
		return unavailable(domain.FailureEnvironment, "mutation check is not applicable: reverted tree failed to build or set up tests")
	}
	if !targeted || e.Reverted.ExitCode != 1 {
		return unavailable(domain.FailureEnvironment, "could not confirm an assertion failure confined to changed Go tests and a pass for those tests on delivery; check for flaky or skipped tests or environment errors")
	}
	e.Reason = "changed tests failed after reverting the fix and passed on the delivered commit"
	return domain.VerificationPass, e
}

var goTestResultLine = regexp.MustCompile(`(?m)^ok\s+\S+.*$`)
var goTestPackageTimeLine = regexp.MustCompile(`(?m)^(?:ok|FAIL)\s+(\S+)\s+([0-9]+(?:\.[0-9]+)?)s\b`)

func evidenceStdouts(e verifyEvidenceEnvelope) []string {
	var out []string
	add := func(c *commandEvidence) {
		if c != nil && c.Stdout != "" {
			out = append(out, c.Stdout)
		}
	}
	add(e.commandEvidence)
	if e.FailOnBase != nil {
		add(e.FailOnBase.Base)
		add(e.FailOnBase.Delivery)
	}
	if e.Mutation != nil {
		add(e.Mutation.Reverted)
		add(e.Mutation.Delivered)
	}
	return out
}

// parseGoTestPackageDurations extracts per-package durations in milliseconds from go test
// text or -json stdout that the verifier already captured.
func parseGoTestPackageDurations(outputs ...string) map[string]int64 {
	var totals map[string]int64
	add := func(pkg string, sec float64) {
		if pkg == "" || sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return
		}
		if redacted, changed := scanAndRedactSecrets([]byte(pkg)); changed {
			pkg = string(redacted)
		}
		if totals == nil {
			totals = make(map[string]int64)
		}
		totals[pkg] += int64(math.Round(sec * 1000))
	}
	for _, stdout := range outputs {
		if redacted, changed := scanAndRedactSecrets([]byte(stdout)); changed {
			stdout = string(redacted)
		}
		for _, m := range goTestPackageTimeLine.FindAllStringSubmatch(stdout, -1) {
			if sec, err := strconv.ParseFloat(m[2], 64); err == nil {
				add(m[1], sec)
			}
		}
		for line := range strings.SplitSeq(stdout, "\n") {
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev struct {
				Action  string   `json:"Action"`
				Package string   `json:"Package"`
				Test    string   `json:"Test"`
				Elapsed *float64 `json:"Elapsed"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Test == "" && ev.Elapsed != nil &&
				(ev.Action == "pass" || ev.Action == "fail") {
				add(ev.Package, *ev.Elapsed)
			}
		}
	}
	return totals
}

// goTestSelectedNoTests reports whether plain or JSON "go test" output shows every reported
// package selecting zero tests (each "ok" line carries the "[no tests to run]" marker), the
// shape left by a -run filter that matches nothing anywhere, or a stale test name. A filter
// that matches real tests in some packages and not others leaves at least one "ok" line
// without the marker, so it is not treated as selecting no tests.
func goTestSelectedNoTests(stdout string) bool {
	lines := goTestResultLine.FindAllString(stdout, -1)
	for event := range goTestEvents(stdout) {
		if event.Action == "output" && event.Package != "" && event.Test == "" {
			lines = append(lines, goTestResultLine.FindAllString(event.Output, -1)...)
		}
	}
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		if !strings.Contains(line, "[no tests to run]") {
			return false
		}
	}
	return true
}

// probeCacheEntry is the recorded outcome of a probe run (SPEC §4, requirement 2): one file at
// probeCachePath for a plain probe, one in a directory there for each run of the scoped check
// on a tree, where Spec names the tested packages.
type probeCacheEntry struct {
	Spec     string                    `json:"spec,omitempty"`
	Result   domain.VerificationResult `json:"result"`
	Artifact domain.Artifact           `json:"artifact"`
}

// A Go test can read TEUET_ITEM_BASE even when the command text never mentions it.
func probeCachePath(casRoot, tree, itemBase, spec string) string {
	// Bump the prefix whenever the reuse rule tightens so entries stored under an
	// earlier rule are never reused.
	key := "probe-v5\x00" + tree + "\x00" + itemBase + "\x00" + spec
	_, digest := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(key))
	return filepath.Join(casRoot, "probe-cache", string(digest))
}

// probeTreeSHA reports the Git tree object for ref in worktree, or ""
// when worktree or ref is empty or not a Git checkout: reuse never applies without one.
func probeTreeSHA(ctx context.Context, worktree, ref string) string {
	if worktree == "" || ref == "" {
		return ""
	}
	tree, err := merge.RunGit(ctx, worktree, "rev-parse", "--verify", ref+"^{tree}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tree)
}

// reusedProbeResult looks up a prior result for this exact (tree, item base, command), or for the
// scoped check one on this tree and item base whose run tested every package that spec names. A hit returns
// the originally recorded evidence artifact with ReusedFrom set to its hash, so the receipt
// records the reuse (SPEC §4, requirement 2) without the command running again. Only a pass
// is reused: a failure may be a script defect that has since been repaired, so entries stored
// as failures by earlier versions are ignored.
func reusedProbeResult(casRoot, tree, itemBase, spec string, scoped bool) (VerifyResult, bool) {
	if casRoot == "" || tree == "" || !scoped && !reusableGoCommand(spec) {
		return VerifyResult{}, false
	}
	paths := []string{probeCachePath(casRoot, tree, itemBase, spec)}
	if scoped {
		dir := probeCachePath(casRoot, tree, itemBase, domain.ScopedCheckSpec)
		files, _ := os.ReadDir(dir)
		paths = nil
		for _, file := range files {
			paths = append(paths, filepath.Join(dir, file.Name()))
		}
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		var entry probeCacheEntry
		if err != nil || json.Unmarshal(raw, &entry) != nil || entry.Artifact.SHA256 == "" || entry.Result != domain.VerificationPass ||
			scoped && !coversPackages(entry.Spec, spec) {
			continue
		}
		return VerifyResult{
			Result:     entry.Result,
			Evidence:   []domain.Artifact{entry.Artifact},
			ReusedFrom: entry.Artifact.SHA256,
		}, true
	}
	return VerifyResult{}, false
}

// coversPackages reports whether the go test command passed names every package of spec.
func coversPackages(passed, spec string) bool {
	tested := strings.Fields(passed)
	return !slices.ContainsFunc(strings.Fields(spec), func(pkg string) bool { return !slices.Contains(tested, pkg) })
}

// recordProbeResult stores a fresh probe result for reuse by a later verify of the
// same tree. Best-effort: a write failure only costs a future reuse,
// never the already-computed and already-stored result this call is given.
func recordProbeResult(casRoot, tree, itemBase, spec string, scoped bool, result domain.VerificationResult, artifact domain.Artifact) {
	if casRoot == "" || tree == "" || !scoped && !reusableGoCommand(spec) {
		return
	}
	entry, path := probeCacheEntry{Result: result, Artifact: artifact}, probeCachePath(casRoot, tree, itemBase, spec)
	if scoped {
		entry.Spec = spec
		path = filepath.Join(probeCachePath(casRoot, tree, itemBase, domain.ScopedCheckSpec), string(artifact.SHA256))
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	_ = os.WriteFile(path, raw, 0o600)
}

const failOnBaseTimeout = 5 * time.Minute

func checkoutBase(ctx context.Context, req VerifyRequest) (context.Context, string, func(), error) {
	ctx, path, cleanup, err := merge.CheckoutScratch(ctx, req.Worktree, req.BaseOID, "teuet-failonbase-", req.ItemBase)
	if err != nil {
		err = fmt.Errorf("checkout base commit: %w", err)
	}
	return ctx, path, cleanup, err
}

// verifyFailOnBase runs a probe on the dossier's base commit and on the delivery worktree.
// Pass requires the base run to fail and the delivery run to pass, so the receipt proves the
// change rather than a probe that is green on any commit (SPEC §2.1, §3.4). A base commit or
// checkout that cannot be obtained is unavailable (K7): the check never reports pass.
//
// Before running the base leg, the delivery's added or modified *_test.go files are overlaid
// onto the base checkout: a targeted probe is almost always a new test, so without the overlay
// base has no such test and "go test -run" reports "no tests to run", proving nothing. With the
// overlay, a base run that fails to build because the tested code does not exist yet classifies
// as "compile"; one that builds and fails an assertion classifies as "test_fail"; "no tests to
// run" can still occur (the probe's own selector does not match even the overlaid test) and
// remains inconclusive rather than a base failure.
func (v *commandVerifier) verifyFailOnBase(ctx context.Context, req VerifyRequest, env []string) (domain.VerificationResult, *failOnBaseEvidence) {
	ctx, cancel := context.WithTimeout(ctx, failOnBaseTimeout)
	defer cancel()
	e := &failOnBaseEvidence{}
	unavailable := func(reason string) (domain.VerificationResult, *failOnBaseEvidence) {
		e.Reason = reason
		if ctx.Err() != nil {
			e.Reason = "fail_on_base check interrupted: " + ctx.Err().Error()
		}
		return domain.VerificationInconclusive, e
	}
	if req.Worktree == "" {
		return unavailable("fail_on_base check requires a Git checkout of the delivery")
	}
	if !domain.ValidOID(req.BaseOID) {
		return unavailable("fail_on_base check requires a base commit")
	}
	ctx, scratch, cleanup, err := checkoutBase(ctx, req)
	if err != nil {
		return unavailable(err.Error())
	}
	defer cleanup()
	delivery, err := merge.RunGit(ctx, req.Worktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return unavailable("resolve delivered checkout: " + err.Error())
	}
	if err := overlayDeliveryTests(ctx, req.Worktree, scratch, req.BaseOID, strings.TrimSpace(delivery)); err != nil {
		return unavailable(err.Error())
	}
	baseRun, baseErr := req.runCommand(ctx, scratch, env, req.Check.Spec)
	if ctx.Err() != nil {
		return unavailable("")
	}
	e.Base = capturedCommand(baseRun)
	if baseErr != nil {
		e.Base.Error = baseErr.Error()
	}
	if e.Base.ExitCode == 126 || e.Base.ExitCode == 127 || e.Base.ExitCode < 0 {
		return unavailable("probe could not run on the base commit")
	}

	switch {
	case e.Base.ExitCode == 0 && strings.Contains(e.Base.Stdout, "no tests to run"):
		return unavailable("probe selects no tests on base even after overlaying delivery's test changes")
	case e.Base.ExitCode == 0:
		e.Reason = "probe passes on base; it does not prove the change"
		return domain.VerificationFail, e
	case strings.Contains(e.Base.Stdout, "[build failed]") || strings.Contains(e.Base.Stderr, "[build failed]"):
		e.Classification = "compile"
	default:
		e.Classification = "test_fail"
	}

	result, err := v.runFailOnBaseDeliveryLeg(ctx, req, env, e)
	if err != nil {
		return unavailable(err.Error())
	}
	if result == domain.VerificationPass {
		e.Reason = "probe fails on base (" + e.Classification + ") and passes on delivery"
	}
	return result, e
}

// runFailOnBaseDeliveryLeg runs the probe on the delivery worktree and reports the resulting
// VerificationResult (never Inconclusive on a nil error): the caller fills in e.Reason. An error
// return means the leg could not run or proved nothing (exec failure, or a "no tests to run"
// selector), which the caller surfaces as Inconclusive.
func (v *commandVerifier) runFailOnBaseDeliveryLeg(ctx context.Context, req VerifyRequest, env []string, e *failOnBaseEvidence) (domain.VerificationResult, error) {
	deliveryRun, deliveryErr := req.runCommand(ctx, req.Worktree, env, req.Check.Spec)
	if ctx.Err() != nil {
		return domain.VerificationInconclusive, ctx.Err()
	}
	e.Delivery = capturedCommand(deliveryRun)
	if deliveryErr != nil {
		e.Delivery.Error = deliveryErr.Error()
	}
	if e.Delivery.ExitCode == 126 || e.Delivery.ExitCode == 127 || e.Delivery.ExitCode < 0 {
		return domain.VerificationInconclusive, errors.New("probe could not run on the delivery")
	}
	if e.Delivery.ExitCode == 0 {
		if goTestSelectedNoTests(e.Delivery.Stdout) {
			e.Delivery.FailureClass = domain.FailureVerificationDefect
			return domain.VerificationInconclusive, errors.New("probe selects no tests on delivery")
		}
		return domain.VerificationPass, nil
	}
	return domain.VerificationFail, nil
}

// overlayDeliveryTests copies the delivery's added or modified *_test.go files onto the base
// checkout at scratch, leaving every non-test file at base, so a targeted probe that is a new
// test can actually run against base instead of reporting "no tests to run".
func overlayDeliveryTests(ctx context.Context, repo, scratch, base, delivery string) error {
	diff, err := merge.RunGit(ctx, repo, "diff", "--name-status", "--no-renames", "-z", base, delivery, "--")
	if err != nil {
		return fmt.Errorf("read delivery diff: %w", err)
	}
	fields := strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if status == "D" || !strings.HasSuffix(path, "_test.go") {
			continue
		}
		content, err := merge.RunGit(ctx, repo, "show", delivery+":"+path)
		if err != nil {
			return fmt.Errorf("read delivered test file %s: %w", path, err)
		}
		dest := filepath.Join(scratch, path)
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return fmt.Errorf("create overlay directory for %s: %w", path, err)
		}
		if err := os.WriteFile(dest, []byte(content), 0o600); err != nil {
			return fmt.Errorf("write overlay test file %s: %w", path, err)
		}
	}
	return nil
}

func mutationBase(ctx context.Context, dir, delivery, base string) (string, error) {
	if base != "" {
		if !domain.ValidOID(base) {
			return "", errors.New("invalid delivery base commit")
		}
		out, err := merge.RunGit(ctx, dir, "merge-base", "--all", base, delivery)
		oid := strings.TrimSpace(out)
		if err != nil || !domain.ValidOID(oid) || oid == delivery {
			return "", errors.New("delivery has no unique merge base before its commit")
		}
		return oid, nil
	}
	out, err := merge.RunGit(ctx, dir, "rev-list", "--parents", "-n", "1", delivery)
	parents := strings.Fields(out)
	if err != nil || len(parents) != 2 {
		return "", errors.New("delivery has no unique parent commit")
	}
	return parents[1], nil
}

func (req VerifyRequest) runCommand(ctx context.Context, dir string, env []string, spec string) (RunCommandResult, error) {
	if req.Check.ID == domain.ScopedCheckID && strings.HasPrefix(spec, "go test ") {
		return RunScopedGoTest(ctx, dir, env, spec, req.OnOutput)
	}
	return runShellCommand(ctx, dir, env, verifierOutputLimit, req.OnOutput, spec)
}

func (req VerifyRequest) runMutationCommand(ctx context.Context, dir string, env []string, spec string) *commandEvidence {
	out, err := req.runCommand(ctx, dir, env, spec)
	run := capturedCommand(out)
	if err != nil {
		run.Error = err.Error()
	}
	return run
}

var goTestDiagnostic = regexp.MustCompile(`^\s*(.+?_test\.go):[0-9]+: ([^\n]*)`)

type goTestEvent struct{ Action, Package, Test, Output, FailedBuild, ImportPath string }

type goTestID struct{ pkg, name string }

func goTestEvents(output string) func(func(goTestEvent) bool) {
	return func(yield func(goTestEvent) bool) {
		for line := range strings.SplitSeq(output, "\n") {
			var event goTestEvent
			if json.Unmarshal([]byte(line), &event) == nil && !yield(event) {
				return
			}
		}
	}
}

func mutationTestFailure(reverted, delivered, dir string, changedTests map[string]bool, marker string) (targeted, buildFailed bool) {
	deliveredPasses := map[goTestID]bool{}
	for event := range goTestEvents(delivered) {
		switch event.Action {
		case "pass":
			deliveredPasses[goTestID{event.Package, event.Test}] = true
		case "fail", "build-fail":
			return false, false
		}
	}
	assertions, failures, passes := map[goTestID]bool{}, map[goTestID]bool{}, map[goTestID]bool{}
	for event := range goTestEvents(reverted) {
		key := goTestID{event.Package, event.Test}
		switch {
		case event.Action == "build-fail" || event.FailedBuild != "":
			return false, true
		case strings.HasPrefix(event.Output, "panic:") || strings.HasPrefix(event.Output, "fatal error:"):
			return false, false
		case event.Action == "fail":
			failures[key] = true
		case event.Action == "pass":
			passes[key] = true
		case event.Action == "output" && key.name != "":
			if loc := goTestDiagnostic.FindStringSubmatch(event.Output); loc != nil && strings.TrimSpace(loc[2]) == marker {
				if path, err := filepath.Rel(dir, loc[1]); err == nil && changedTests[filepath.ToSlash(path)] {
					assertions[key] = true
				}
			}
		}
	}
	unmatched := maps.Clone(failures)
	// A failed subtest also fails its containing tests and package.
	for test := range assertions {
		if !failures[test] {
			continue
		}
		if passes[test] || !deliveredPasses[test] || !deliveredPasses[goTestID{pkg: test.pkg}] {
			return false, false
		}
		targeted = true
		for {
			delete(unmatched, test)
			if test.name == "" {
				break
			}
			index := strings.LastIndex(test.name, "/")
			test.name = test.name[:max(index, 0)]
		}
	}
	return targeted && len(unmatched) == 0, false
}
