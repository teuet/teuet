package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// singleDashFlagName matches the stdlib flag package's own single-dash flag reference
// (e.g. "flag provided but not defined: -node", "flag needs an argument: -node") inside
// an error message: the flag name is always preceded by a space and a lone dash, and
// followed by a colon or the end of the message.
var singleDashFlagName = regexp.MustCompile(` -([A-Za-z][\w-]*)(:|$)`)

// doubleDashFlagNames rewrites the stdlib flag package's own error text to name every
// flag the way this CLI's own docs and usage text do (--name), not the single dash the
// flag package's error strings use internally.
func doubleDashFlagNames(msg string) string {
	return singleDashFlagName.ReplaceAllString(msg, " --$1$2")
}

type outputMode int

const (
	outputAuto outputMode = iota
	outputText
	outputJSON
)

type options struct {
	*flag.FlagSet
	required        []string
	maxPositional   int
	positionalUsage string
	helpText        string
	positionals     []string
	jsonFlag        *bool
	textFlag        *bool
	hidden          []string
	input           io.Reader
}

// hide keeps flags out of --help: for a test hook (one no operator is meant to reach for),
// --help should show only the flags a real operator can use, not every escape hatch the test
// suite needs. The flag still parses normally when passed explicitly.
func (p *options) hide(names ...string) {
	p.hidden = append(p.hidden, names...)
}

// printDefaults is flag.FlagSet.PrintDefaults filtered to skip hidden flags, reusing the
// stdlib's own formatting (including its default-value rendering) by copying every visible
// flag onto a throwaway FlagSet instead of reimplementing that formatting here.
func (p *options) printDefaults(w io.Writer) {
	visible := flag.NewFlagSet(p.Name(), flag.ContinueOnError)
	visible.SetOutput(w)
	p.VisitAll(func(f *flag.Flag) {
		if slices.Contains(p.hidden, f.Name) {
			return
		}
		visible.Var(f.Value, f.Name, f.Usage)
		visible.Lookup(f.Name).DefValue = f.DefValue
	})
	visible.PrintDefaults()
}

func newOptions(name string) *options {
	fs := flag.NewFlagSet("teuet "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return &options{FlagSet: fs}
}

func newOperatorOptions(name string) *options {
	p := newOptions(name)
	p.jsonFlag = p.Bool("json", false, "output raw JSON")
	p.textFlag = p.Bool("text", false, "output human-readable text")
	return p
}

func (p *options) outputMode() outputMode {
	if p.jsonFlag != nil && *p.jsonFlag {
		return outputJSON
	}
	if p.textFlag != nil && *p.textFlag {
		return outputText
	}
	return outputAuto
}

func (p *options) idArg(flagName, label string) *string {
	p.maxPositional = 1
	p.positionalUsage = "[" + flagName + "]"
	return p.String(flagName, "", label+" ID (or pass as positional argument)")
}

func resolveIDArg(flagName, label, flagVal string, positionals []string) (domain.ID, error) {
	flagVal = strings.TrimSpace(flagVal)
	var posVal string
	if len(positionals) > 0 {
		posVal = strings.TrimSpace(positionals[0])
	}
	if flagVal != "" && posVal != "" {
		return "", fmt.Errorf("specify %s ID either positionally or with --%s, not both", label, flagName)
	}
	if id := cmp.Or(flagVal, posVal); id != "" {
		return domain.ID(id), nil
	}
	return "", fmt.Errorf("--%s (or positional %s ID) is required", flagName, label)
}

func (p *options) buildID(args []string, flagName, label string, kind domain.EntityKind, validate func() error, run func(context.Context, *operator, domain.ID) (opResult, error)) (parsedOp, error) {
	idFlag := p.idArg(flagName, label)
	var rawID domain.ID
	return p.build(args, func() error {
		var err error
		if rawID, err = resolveIDArg(flagName, label, *idFlag, p.positionals); err != nil {
			return err
		}
		if validate != nil {
			return validate()
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		if kind == "" {
			return run(ctx, s, rawID)
		}
		id, err := resolveID(ctx, s, kind, rawID)
		if err != nil {
			return opResult{}, err
		}
		return run(ctx, s, id)
	})
}

func (p *options) actionToken() *string {
	return p.String("action-token", "", "replay key: the same token and request returns the original result; a different request under it conflicts")
}

func (p *options) dossierArg() *string {
	return p.idArg("dossier", "dossier")
}

func resolveDossierArg(flagVal string, positionals []string) (domain.ID, error) {
	return resolveIDArg("dossier", "dossier", flagVal, positionals)
}

func resolveDossierArgs(flagVal string, positionals []string) ([]domain.ID, error) {
	flagVal = strings.TrimSpace(flagVal)
	var ids []domain.ID
	for _, pos := range positionals {
		if trimmed := strings.TrimSpace(pos); trimmed != "" {
			ids = append(ids, domain.ID(trimmed))
		}
	}
	if flagVal != "" && len(ids) > 0 {
		return nil, errors.New("specify dossier ID either positionally or with --dossier, not both")
	}
	if flagVal != "" {
		return []domain.ID{domain.ID(flagVal)}, nil
	}
	if len(ids) == 0 {
		return nil, errors.New("--dossier (or positional dossier ID) is required")
	}
	return ids, nil
}

func (p *options) parse(args []string) error {
	var positionals []string
	for len(args) > 0 {
		if err := p.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				var output bytes.Buffer
				if p.positionalUsage != "" {
					fmt.Fprintf(&output, "Usage: %s %s [options]\n", p.Name(), p.positionalUsage)
				} else {
					fmt.Fprintf(&output, "Usage: %s [options]\n", p.Name())
				}
				if p.helpText != "" {
					fmt.Fprintln(&output, p.helpText)
				}
				p.SetOutput(&output)
				p.printDefaults(&output)
				return helpError(output.String())
			}
			return errors.New(doubleDashFlagNames(err.Error()))
		}
		rest := p.Args()
		if len(rest) == 0 {
			break
		}
		if p.maxPositional == 0 || (len(args) > len(rest) && args[len(args)-len(rest)-1] == "--") {
			positionals = append(positionals, rest...)
			break
		}
		positionals = append(positionals, rest[0])
		args = rest[1:]
	}
	if len(positionals) > p.maxPositional {
		return errors.New("unexpected positional arguments")
	}
	p.positionals = positionals
	if p.jsonFlag != nil && p.textFlag != nil && *p.jsonFlag && *p.textFlag {
		return errors.New("--json and --text cannot be used together")
	}
	for _, name := range p.required {
		if strings.TrimSpace(p.Lookup(name).Value.String()) == "" {
			return fmt.Errorf("--%s is required", name)
		}
	}
	return nil
}

func (p *options) text(name, usage string) *string {
	p.required = append(p.required, name)
	return p.String(name, "", usage+" (required)")
}

func optional[T any](p *options, name, usage string, parse func(string) (T, error)) **T {
	var result *T
	p.Func(name, usage, func(raw string) error {
		value, err := parse(raw)
		if err == nil {
			result = &value
		}
		return err
	})
	return &result
}

func repeated[T any](p *options, name, usage string, parse func(string) (T, error)) *[]T {
	values := []T{}
	p.Func(name, usage, func(raw string) error {
		value, err := parse(raw)
		if err == nil {
			values = append(values, value)
		}
		return err
	})
	return &values
}

func nonempty[T ~string](raw string) (T, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("value must not be empty")
	}
	return T(raw), nil
}

func jsonObject(raw string) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return nil, errors.New("value must be a JSON object")
	}
	return json.RawMessage(raw), nil
}

func positiveInt64(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, errors.New("value must be a positive integer")
	}
	return n, nil
}

func revision(raw string) (domain.Revision, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, errors.New("revision must be a positive integer")
	}
	return domain.Revision(n), nil
}

func date(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, errors.New("time must be an RFC3339 timestamp")
	}
	return t.UTC(), nil
}

type retroSinceValue struct {
	at  *time.Time
	dur *time.Duration
}

func (v retroSinceValue) from(now time.Time) time.Time {
	if v.at != nil {
		return *v.at
	}
	return now.Add(-*v.dur)
}

func parseRetroSince(raw string) (retroSinceValue, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return retroSinceValue{}, errors.New("--since must not be empty")
	}
	if u, err := date(raw); err == nil {
		return retroSinceValue{at: &u}, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		u := t.UTC()
		return retroSinceValue{at: &u}, nil
	}
	if d, err := parseDurationWithDays(raw); err == nil {
		return retroSinceValue{dur: &d}, nil
	}
	return retroSinceValue{}, errors.New("--since must be a nonnegative duration (e.g. 7d, 48h) or UTC date (YYYY-MM-DD or RFC3339)")
}

func parseDurationWithDays(raw string) (time.Duration, error) {
	if raw == "" || strings.HasPrefix(raw, "-") {
		return 0, errors.New("duration must be nonnegative")
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d, nil
	}
	var total time.Duration
	for rest := raw; rest != ""; {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == 0 || i == len(rest) {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		if rest[i] != 'w' && rest[i] != 'd' {
			tail, err := time.ParseDuration(rest)
			if err != nil || tail < 0 {
				return 0, fmt.Errorf("invalid duration %q", raw)
			}
			return total + tail, nil
		}
		n, err := strconv.ParseInt(rest[:i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		unit := 24 * time.Hour
		if rest[i] == 'w' {
			unit *= 7
		}
		total += time.Duration(n) * unit
		rest = rest[i+1:]
	}
	return total, nil
}

func dollars(raw string) (float64, error) {
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, errors.New("USD amount must be finite and nonnegative")
	}
	return n, nil
}

func strictJSON[T any](reader io.Reader) (T, error) {
	var result T
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return result, err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return result, errors.New("expected exactly one JSON value")
	}
	return result, nil
}

func commandCheck(command string) domain.Check {
	digest := sha256.Sum256([]byte(command))
	return domain.Check{ID: domain.ID(fmt.Sprintf("check-%x", digest[:8])), Kind: domain.CheckProbe, Spec: command, Required: true}
}

func checks(p *options) *[]domain.Check {
	return repeated(p, "check", `command or acceptance check as JSON {"id":"…","kind":"human","spec":"…","required":true} (repeatable; command check JSON accepts "before_landing":true to require a pass before landing or "final":true to skip the automatic retry after a failure); an item closes by itself when its checks pass, a required human check keeps it open until somebody approves`, func(raw string) (domain.Check, error) {
		if command := strings.TrimSpace(raw); command != "" && !strings.HasPrefix(command, "{") {
			return commandCheck(command), nil
		}
		check, err := strictJSON[domain.Check](strings.NewReader(raw))
		if err == nil && check.Kind == domain.CheckMutation && check.ID == "" {
			digest := sha256.Sum256([]byte(check.Spec))
			check.ID = domain.ID(fmt.Sprintf("mutation-%x", digest[:8]))
		}
		return check, err
	})
}

type dossierOptions struct {
	kr           *string
	goal         *string
	title        *string
	acceptance   *[]domain.Check
	complexity   **domain.ComplexityTier
	taskType     *string
	tags         *[]string
	dependsOn    *[]domain.ID
	targets      *[]domain.RepoTarget
	noRepo       *bool
	designFirst  *bool
	tokens       **int64
	cost         **float64
	wall         **time.Duration
	minModelTier **domain.ModelTier
	capabilities *[]string
}

func dossierFlags(p *options) dossierOptions {
	p.Func("weight", "removed", func(string) error { return errors.New(domain.WeightRemoved) })
	return dossierOptions{
		kr:         p.String("kr", "", "Key Result ID (optional)"),
		goal:       p.String("goal", "", "goal (required for a new dossier)"),
		title:      p.String("title", "", "short title, at most 80 characters (optional; derived from the goal when empty)"),
		acceptance: checks(p),
		complexity: optional(p, "complexity", "complexity tier (S, M, or L)", nonempty[domain.ComplexityTier]),
		taskType:   p.String("task-type", "", "task type for routing"),
		tags:       repeated(p, "tag", "repo/stack tag for routing and anti-patterns (repeatable)", nonempty[string]),
		dependsOn:  repeated(p, "depends-on", "dependency dossier ID (repeatable)", nonempty[domain.ID]),
		targets: repeated(p, "repo-target", `repository target as JSON {"repo_id":"…","branch":"integration","paths_hint":["…"]} (repeatable); without a branch the item lands on main`, func(raw string) (domain.RepoTarget, error) {
			return strictJSON[domain.RepoTarget](strings.NewReader(raw))
		}),
		noRepo:      p.Bool("no-repo", false, "the item has no outside target: it delivers files and ends with its review and checks"),
		designFirst: p.Bool("design-first", false, "ask the first worker run for a one-page design artifact and one design review before writing code"),
		tokens: optional(p, "tokens-cap", "dossier token cap", func(raw string) (int64, error) {
			return strconv.ParseInt(raw, 10, 64)
		}),
		cost: optional(p, "cost-cap", "dossier reference cost in USD that scales cost in routing rewards; it limits nothing", dollars),
		wall: optional(p, "wall-cap", "dossier wall time cap (Go duration)", time.ParseDuration),
		minModelTier: optional(p, "min-model-tier", "minimum worker model tier (low, mid, high, or strong)", func(raw string) (domain.ModelTier, error) {
			tier := domain.ModelTier(raw)
			if !slices.Contains([]domain.ModelTier{domain.TierLow, domain.TierMid, domain.TierHigh, domain.TierStrong}, tier) {
				return "", errors.New("--min-model-tier must be low, mid, high, or strong")
			}
			return tier, nil
		}),
		capabilities: repeated(p, "capability", "required capability (repeatable): a node capability, a runtime (codex) or runtime/model (codex/gpt-6.2-sol) that restricts worker runs, or not:<runtime> / not:<runtime>/<model> that keeps every model run off it; a runtime is not a vendor, so exclude each runtime of a vendor", nonempty[string]),
	}
}

func (d dossierOptions) validate() error {
	if strings.TrimSpace(*d.goal) == "" {
		return errors.New("a new dossier requires a goal")
	}
	if *d.noRepo && len(*d.targets) > 0 {
		return errors.New("--no-repo and --repo-target exclude each other")
	}
	return nil
}

func (d dossierOptions) draft(owner domain.ID) domain.DossierDraft {
	var caps []string
	if d.capabilities != nil && len(*d.capabilities) > 0 {
		caps = *d.capabilities
	}
	var tags []string
	if d.tags != nil && len(*d.tags) > 0 {
		tags = *d.tags
	}
	targets := *d.targets
	if len(targets) == 0 && !*d.noRepo {
		targets = nil // unstated: L0 fills in the only repository or refuses
	}
	return domain.DossierDraft{
		KRID: domain.ID(*d.kr), Owner: owner,
		Intent:         domain.IntentDraft{Goal: *d.goal, Title: strings.TrimSpace(*d.title), Acceptance: *d.acceptance, DesignFirst: *d.designFirst},
		ComplexityTier: *d.complexity, TaskType: strings.TrimSpace(*d.taskType), Tags: tags,
		DependsOn: *d.dependsOn, RepoTargets: targets,
		Budget:       domain.Budget{TokensCap: *d.tokens, CostCap: *d.cost, WallCap: *d.wall},
		MinModelTier: *d.minModelTier, RequiredCapabilities: caps,
	}
}
