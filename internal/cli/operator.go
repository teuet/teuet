package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

type operator struct {
	l0                operatorLedger
	artifactStore     cas.Store
	casRoot           string
	git               observer.Observer
	metrics           metrics.Reporter
	actor             domain.Principal
	supervised        bool // the command carries a supervisor's session proof
	clock             domain.Clock
	ids               domain.IDGenerator
	currentBranch     func(context.Context, string) (string, error)
	protectRepository func(context.Context, string) error
	scanSoon          func()
}

func (s *operator) local() kernel.Service { return s.l0.(kernel.Service) }

func (s *operator) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now().UTC()
}

func (s *operator) branch(ctx context.Context, dir string) (string, error) {
	if s.currentBranch != nil {
		return s.currentBranch(ctx, dir)
	}
	return gitCurrentBranch(ctx, dir)
}

type opResult struct {
	data any
	text string
}

type operation func(context.Context, *operator, string) (opResult, error)

type parsedOp struct {
	run            operation
	output         outputMode
	localOnly      bool
	localPlanner   bool
	journalContent []byte
}

type success struct {
	OK bool `json:"ok"`
}

func (p *options) build(args []string, validate func() error, run operation) (parsedOp, error) {
	if err := p.parse(args); err != nil {
		return parsedOp{}, err
	}
	if validate != nil {
		if err := validate(); err != nil {
			return parsedOp{}, err
		}
	}
	return parsedOp{run: run, output: p.outputMode()}, nil
}

var operatorGroups = []string{"node", "alias", "objective", "kr", "okr", "dossier", "repo", "ask", "side-effect", "defect",
	"budget", "finding", "blind-sample", "eval", "proposal", "rule", "genome", "autonomy", "token", "member", "grant", "l3", "snapshot", "publisher"}

func localOperation(parsed parsedOp, err error) (parsedOp, error) {
	parsed.localOnly = true
	return parsed, err
}

func parseOperator(args []string) (parsedOp, error) {
	return parseOperatorInput(args, os.Stdin)
}

func parseOperatorInput(args []string, input io.Reader) (parsedOp, error) {
	if len(args) == 0 {
		return parsedOp{}, errors.New("missing operator command")
	}
	name, rest := args[0], args[1:]
	if slices.Contains(operatorGroups, name) || (name == "verdict" && len(rest) > 0 && rest[0] == "deny") {
		if len(rest) == 0 {
			return parsedOp{}, fmt.Errorf("%s requires a subcommand", name)
		}
		name, rest = name+" "+rest[0], rest[1:]
	}
	if name == "known" && len(rest) > 0 && slices.Contains([]string{"add", "remove", "history"}, rest[0]) {
		name, rest = name+" "+rest[0], rest[1:]
	}
	// "l3 journal set|show" is the one three-word operator command: a second grouping pass
	// folds in its own subcommand the same way the first folded in "journal".
	if name == "l3 journal" {
		if len(rest) == 0 {
			return parsedOp{}, fmt.Errorf("%s requires a subcommand", name)
		}
		name, rest = name+" "+rest[0], rest[1:]
	}
	p := newOperatorOptions(name)
	var validate func() error
	var op operation
	switch name {
	case "known", "known add", "known remove", "known history":
		return parseKnownCommand(name, p, rest)
	case "objective add":
		fields := goalFlags(p, false)
		title := p.text("title", "Objective title")
		priority := p.Int("priority", 0, "priority rank (lower ranks come first)")
		emergency := p.Bool("emergency", false, "mark P0 work: dispatched ahead of all ranked work (human-only)")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			patch := fields()
			if *emergency && (s.actor.Kind != domain.PrincipalHuman || patch.MessageRelay.Any()) {
				return opResult{}, goalRefused(fmt.Errorf("%w: emergency objective stays with the person", kernel.ErrForbidden), s, patch.MessageRelay)
			}
			var eventID domain.ID
			o, err := s.l0.CreateObjective(domain.CaptureEventID(ctx, &eventID), s.actor, *title, *priority, patch)
			if err != nil {
				return opResult{}, goalRefused(err, s, patch.MessageRelay)
			}
			if *emergency {
				if err := s.l0.SetObjectiveEmergency(ctx, s.actor, o.ID, true); err != nil {
					return opResult{}, err
				}
				o.Emergency = true
			}
			res := summary(o, "objective %s created: %q (priority %d, emergency %t)", shortID(o.ID), o.Title, o.Priority, o.Emergency)
			return withRelayedGoalLine(res, patch.MessageRelay, eventID), nil
		}
	case "objective priority":
		id := p.text("objective", "Objective ID")
		priority := optional(p, "priority", "new priority rank (required)", integer)
		relay := relayFlags(p)
		validate = func() error {
			if *priority == nil {
				return errors.New("--priority is required")
			}
			return nil
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			resolved, err := resolveID(ctx, s, domain.EntityObjective, domain.ID(*id))
			if err != nil {
				return opResult{}, err
			}
			r := relay()
			var eventID domain.ID
			if err := s.l0.SetObjectivePriority(domain.CaptureEventID(ctx, &eventID), s.actor, resolved, **priority, r); err != nil {
				return opResult{}, goalRefused(err, s, r)
			}
			res := summary(success{true}, "objective %s priority set to %d", shortID(resolved), **priority)
			return withRelayedGoalLine(res, r, eventID), nil
		}
	case "objective emergency":
		id := p.text("objective", "Objective ID")
		emergency := p.Bool("emergency", true, "mark (true) or clear (false) P0 work: dispatched ahead of all ranked work (human-only)")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			resolved, err := resolveID(ctx, s, domain.EntityObjective, domain.ID(*id))
			if err != nil {
				return opResult{}, err
			}
			if err := s.l0.SetObjectiveEmergency(ctx, s.actor, resolved, *emergency); err != nil {
				return opResult{}, goalRefused(err, s, domain.MessageRelay{})
			}
			return summary(success{true}, "objective %s emergency set to %t", shortID(resolved), *emergency), nil
		}
	case "objective renumber":
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			if err := s.local().RenumberObjectives(ctx, s.actor); err != nil {
				return opResult{}, err
			}
			return summary(success{true}, "objectives renumbered: open ones O1.., archived ones A1.. (old handles still resolve)"), nil
		}
	case "okr revert":
		rawArg := p.idArg("id", "relayed goal event ID")
		var raw domain.ID
		validate = func() (err error) {
			raw, err = resolveIDArg("id", "relayed goal event ID", *rawArg, p.positionals)
			return err
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			if err := s.l0.RevertRelayedGoal(ctx, s.actor, raw); err != nil {
				return opResult{}, err
			}
			return summary(success{true}, "reverted relayed goal change %s", shortID(raw)), nil
		}
	case "okr prune":
		apply := p.Bool("apply", false, "remove the listed records instead of only listing them (human or L3 only)")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			report, err := s.local().OKRPrune(ctx, s.actor, *apply)
			if err != nil {
				return opResult{}, err
			}
			verb := "would remove"
			if report.Applied {
				verb = "removed"
			}
			if len(report.Removed) == 0 {
				return summary(report, "okr prune: nothing to remove"), nil
			}
			names := make([]string, len(report.Removed))
			for i, rec := range report.Removed {
				names[i] = string(rec.Kind) + " " + rec.Handle + " (" + rec.Title + ")"
			}
			return summary(report, "okr prune: %s %d record(s): %s", verb, len(report.Removed), strings.Join(names, ", ")), nil
		}
	case "alias set":
		kind := p.text("kind", "objective, kr, or dossier")
		target := p.text("target", "ID, handle (O1.KR2.W3), or current alias")
		alias := p.String("alias", "", "new alias; empty clears it")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			entity, ok := map[string]domain.EntityKind{"objective": domain.EntityObjective, "kr": domain.EntityKeyResult, "dossier": domain.EntityDossier}[*kind]
			if !ok {
				return opResult{}, fmt.Errorf("--kind must be objective, kr, or dossier")
			}
			id, err := resolveID(ctx, s, entity, domain.ID(*target))
			if err != nil {
				return opResult{}, err
			}
			if err := s.l0.SetAlias(ctx, s.actor, entity, id, *alias); err != nil {
				return opResult{}, err
			}
			return summary(success{true}, "%s %s alias set to %q", *kind, shortID(id), *alias), nil
		}
	case "kr add":
		fields := goalFlags(p, true)
		objective := p.text("objective", "parent Objective ID")
		title := p.text("title", "Key Result title")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			objID, err := resolveID(ctx, s, domain.EntityObjective, domain.ID(*objective))
			if err != nil {
				return opResult{}, err
			}
			patch := fields()
			var eventID domain.ID
			kr, err := s.l0.CreateKeyResult(domain.CaptureEventID(ctx, &eventID), s.actor, objID, *title, patch)
			if err != nil {
				return opResult{}, goalRefused(err, s, patch.MessageRelay)
			}
			res := summary(kr, "kr %s created under objective %s: %q", shortID(kr.ID), shortID(kr.ObjectiveID), kr.Title)
			return withRelayedGoalLine(res, patch.MessageRelay, eventID), nil
		}
	case "dossier add":
		return parsedOp{}, errors.New("dossier add was removed; use teuet do --detach")
	case "show", "dossier show":
		dossierFlag := p.dossierArg()
		var rawID domain.ID
		validate = func() (err error) {
			rawID, err = resolveDossierArg(*dossierFlag, p.positionals)
			return err
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			id, err := resolveID(ctx, s, domain.EntityDossier, rawID)
			if err != nil {
				return opResult{}, err
			}
			view, err := s.l0.DossierView(ctx, id)
			if err != nil {
				return opResult{}, notFound(domain.EntityDossier, id, err)
			}
			if s.supervised || s.actor.Kind == domain.PrincipalL3 {
				if err := s.l0.RecordItemRead(ctx, s.actor, id); err != nil {
					return opResult{}, err
				}
			}
			data := encodeDossier(view)
			if name == "dossier show" { // JSON only; `teuet show` is for reading
				return opResult{data: data}, nil
			}
			now, err := s.l0.Now(ctx)
			if err != nil {
				return opResult{}, err
			}
			if i := slices.IndexFunc(now.Status, func(l domain.StatusLine) bool { return l.DossierID == id }); i >= 0 {
				data.Status = &now.Status[i]
			}
			return opResult{data: data, text: formatDossierView(data, s.now())}, nil
		}
	case "dossier retitle":
		dossierFlag := p.dossierArg()
		title := p.String("title", "", "new title, at most 80 characters")
		due := optional(p, "due", "calendar date (YYYY-MM-DD), or none", clearable[string])
		reason := p.String("reason", "", "reason for changing or clearing the date")
		var rawID domain.ID
		validate = func() (err error) {
			if rawID, err = resolveDossierArg(*dossierFlag, p.positionals); err != nil {
				return err
			}
			if strings.TrimSpace(*title) == "" && *due == nil {
				return errors.New("--title is required")
			}
			return nil
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			id, err := resolveID(ctx, s, domain.EntityDossier, rawID)
			if err != nil {
				return opResult{}, err
			}
			d, err := s.l0.RetitleDossier(ctx, s.actor, id, *title, domain.GoalFields{DueOn: *due, Reason: *reason})
			if err != nil {
				return opResult{}, err
			}
			if *due != nil && *title == "" {
				return summary(d, "dossier %s due date updated", shortID(d.ID)), nil
			}
			return summary(d, "dossier %s retitled: %q", shortID(d.ID), d.Intent.Title), nil
		}
	case "budget set":
		return budgetSetOperation(p, rest)
	case "repo add":
		return localOperation(repoAddOperation(p, rest))
	case "repo bind":
		return localOperation(bindOperation(p, rest))
	case "claim":
		return claimOperation(p, rest)
	case "unclaimed":
		return unclaimedOperation(p, rest)
	case "route":
		return routeOperation(p, rest)
	case "l2":
		return l2Operation(p, rest)
	case "await":
		return awaitOperation(p, rest)
	case "order", "limit", "first":
		return settingOperation(p, name, rest)
	case "steer":
		return steerOperation(p, rest)
	case "say":
		return sayOperation(p, rest)
	case "recall":
		return recallOperation(p, rest)
	case "decisions":
		return decisionsOperation(p, rest)
	case "verdict":
		return verdictOperation(p, rest, "", false)
	case "approve":
		return verdictOperation(p, rest, domain.DecisionApprove, false)
	case "reject":
		return verdictOperation(p, rest, domain.DecisionReject, true)
	case "ask open":
		return openAskOperation(p, rest)
	case "ask request":
		return requestAskOperation(p, rest)
	case "side-effect resolve":
		opID := p.text("op-id", "operation SHA-256 from the resolution Ask")
		outcome := p.text("outcome", "verified target outcome (committed or not_applied)")
		resultRef := p.String("result-ref", "", "target commit, deployment, or receipt ID")
		reason := p.text("reason", "how the target outcome was verified")
		var state domain.SideEffectState
		validate = func() error {
			if err := validateTokenHash(domain.Hash(*opID)); err != nil {
				return errors.New("--op-id must be a lowercase SHA-256 digest")
			}
			switch *outcome {
			case "committed":
				state = domain.SideEffectCommitted
			case "not_applied":
				state = domain.SideEffectFenceRejected
			default:
				return errors.New("--outcome must be committed or not_applied")
			}
			return nil
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			resolved, err := s.local().ResolveSideEffect(ctx, s.actor, kernel.ResolveSideEffectRequest{
				OpID: domain.Hash(*opID), State: state, ResultRef: *resultRef, Reason: *reason,
			})
			if err != nil {
				return opResult{}, err
			}
			if resolved.State == domain.SideEffectSubmitted {
				return summary(resolved, "side effect %s is not settled yet: a node asks the publisher and compares what landed", resolved.OpID), nil
			}
			return summary(resolved, "side effect %s resolved as %s", resolved.OpID, *outcome), nil
		}
	case "ask answer":
		id := p.text("ask", "Ask ID")
		option := p.String("option", "", "selected option (required when answering)")
		verdict := optional(p, "verdict", "verdict ID anchoring the answer", nonempty[domain.ID])
		reason := p.String("reason", "", "why the supervisor answers under a grant, transfers to the owner, refuses, or explains")
		toOwner := p.Bool("to-owner", false, "transfer the question to its owner without answering")
		kr := optional(p, "kr", "Key Result ID for an accepted work request", nonempty[domain.ID])
		goal := p.String("goal", "", "changed goal for an accepted work request")
		ansChecks := checks(p)
		token := p.String("action-token", "", "replay key: the same token and request returns the original result; a different request under it conflicts")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			if !*toOwner && strings.TrimSpace(*option) == "" {
				return opResult{}, errors.New("--option is required")
			}
			askID, err := resolveID(ctx, s, domain.EntityAsk, domain.ID(*id))
			if err != nil {
				return opResult{}, err
			}
			verdictID, err := resolveOptID(ctx, s, domain.EntityVerdict, *verdict)
			if err != nil {
				return opResult{}, err
			}
			var krID domain.ID
			if *kr != nil {
				if krID, err = resolveID(ctx, s, domain.EntityKeyResult, **kr); err != nil {
					return opResult{}, err
				}
			}
			var ansCheckList []domain.Check
			if len(*ansChecks) > 0 {
				ansCheckList = *ansChecks
			}
			a, err := s.l0.AnswerAsk(ctx, s.actor, kernel.AskAnswer{
				AskID: askID, ToOwner: *toOwner, Option: *option, VerdictID: verdictID,
				Reason: *reason, ActionToken: strings.TrimSpace(*token),
				KRID: krID, Goal: *goal, Checks: ansCheckList,
			})
			if err != nil {
				return opResult{}, err
			}
			if *toOwner {
				return summary(a, "ask %s transferred to %s", shortID(a.ID), a.Addressee), nil
			}
			if a.AnswerSummary != "" {
				return summary(a, "ask %s answered: %q — %s", shortID(a.ID), *option, a.AnswerSummary), nil
			}
			return summary(a, "ask %s answered: %q", shortID(a.ID), *option), nil
		}
	case "ask withdraw":
		id := p.text("ask", "Ask ID")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			askID, err := resolveID(ctx, s, domain.EntityAsk, domain.ID(*id))
			if err != nil {
				return opResult{}, err
			}
			a, err := s.l0.WithdrawAsk(ctx, s.actor, askID)
			if err != nil {
				return opResult{}, err
			}
			return summary(a, "ask %s withdrawn", shortID(a.ID)), nil
		}
	case "reopen":
		id := p.idArg("dossier", "confirmed item")
		reason := p.text("reason", "finding this round has to settle (or why the result was right)")
		evidence := repeated(p, "evidence", "artifact, run, check, commit, or file:line (repeatable)", nonempty[string])
		closeRight := p.Bool("close", false, "close a reopened item again as right with the given evidence")
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			rawID, err := resolveIDArg("dossier", "item", *id, p.positionals)
			if err != nil {
				return opResult{}, err
			}
			dossierID, err := resolveID(ctx, s, domain.EntityDossier, rawID)
			if err != nil {
				return opResult{}, err
			}
			if *closeRight {
				d, err := s.l0.CloseAsRight(ctx, s.actor, kernel.CloseAsRightRequest{
					DossierID: dossierID, Reason: *reason, Evidence: *evidence,
				})
				if err != nil {
					return opResult{}, err
				}
				return summary(d, "item %s closed as right (rev %d)", shortID(d.ID), d.Rev), nil
			}
			d, err := s.l0.ReopenDossier(ctx, s.actor, kernel.ReopenRequest{
				DossierID: dossierID, Reason: *reason, Evidence: *evidence,
			})
			if err != nil {
				return opResult{}, err
			}
			return summary(d, "item %s reopened (intent rev %d, rev %d)", shortID(d.ID), d.Intent.Rev, d.Rev), nil
		}
	case "defect report":
		id := p.text("dossier", "confirmed dossier ID")
		evidence := optional(p, "evidence", "evidence SHA-256", nonempty[domain.Hash])
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			dossierID, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(*id))
			if err != nil {
				return opResult{}, err
			}
			if err := s.l0.ReportDefect(ctx, s.actor, kernel.DefectReport{
				DossierID: dossierID, EvidenceSHA256: *evidence,
			}); err != nil {
				return opResult{}, err
			}
			return summary(success{true}, "defect reported on dossier %s", shortID(dossierID)), nil
		}
	case "finding ack":
		return decideFindingOperation(p, rest, domain.FindingAcknowledged)
	case "finding act":
		return decideFindingOperation(p, rest, domain.FindingActed)
	case "finding dismiss":
		return decideFindingOperation(p, rest, domain.FindingDismissed)
	case "blind-sample review":
		return localOperation(reviewBlindSampleOperation(p, rest))
	case "eval add":
		return addEvalCaseOperation(p, rest)
	case "eval cold-start":
		return evalColdStartOperation(p, rest)
	case "proposal show":
		return showProposalOperation(p, rest)
	case "proposal replay":
		return localOperation(proposalReplayOperation(p, rest))
	case "proposal approve":
		return approveProposalOperation(p, rest)
	case "proposal reject":
		return rejectProposalOperation(p, rest)
	case "autonomy show":
		return autonomyShowOperation(p, rest)
	case "autonomy set":
		return autonomySetOperation(p, rest)
	case "genome rollback":
		return rollbackGenomeOperation(p, rest)
	case "rules":
		return rulesListOperation(p, rest)
	case "rule add":
		return ruleAddOperation(p, rest)
	case "rule keep":
		return ruleDecideOperation(p, rest, true)
	case "rule drop":
		return ruleDecideOperation(p, rest, false)
	case "rule again":
		return ruleAgainOperation(p, rest)
	case "rule rollback":
		return rollbackGenomeOperation(p, append([]string{"--track", string(domain.TrackPolicyPack)}, rest...))
	case "node retire":
		return retireNodeOperation(p, rest)
	case "status":
		all := p.Bool("all", false, "show every line, and retired nodes in JSON")
		people := p.Bool("people", false, "show one line per member: what runs, waits, next date, and risk")
		since := optional(p, "since", "only lines that changed since a time or within a duration (e.g. 2h, 1d)", parseRetroSince)
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			view, err := readNow(ctx, s.l0, *all)
			if err != nil {
				return opResult{}, err
			}
			if view.Status == nil {
				return opResult{}, errors.New("this server does not report the status yet; upgrade it first")
			}
			if *people {
				return opResult{data: encodeNow(view), text: formatPeople(view.People, view.AsOf)}, nil
			}
			if *since != nil {
				from := (*since).from(view.AsOf)
				view.Status = slices.DeleteFunc(slices.Clone(view.Status), func(l domain.StatusLine) bool { return l.Since.Before(from) })
			}
			return opResult{data: encodeNow(view), text: formatStatus(view.Status, append(shortcutsText(view.Shortcuts), view.Warnings...), view.AsOf, *all, view.Nodes.Value)}, nil
		}
	case "goals":
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			view, err := s.l0.GoalsView(ctx)
			if err != nil {
				return opResult{}, err
			}
			return opResult{data: view, text: formatGoalsView(view, s.now())}, nil
		}
	case "efficiency":
		return efficiencyOperation(p, rest)
	case "evidence":
		return evidenceOperation(p, rest)
	case "evolution":
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			view, err := s.l0.EvolutionView(ctx)
			if err != nil {
				return opResult{}, err
			}
			return opResult{data: view, text: formatEvolutionView(view, s.now())}, nil
		}
	case "metrics":
		return localOperation(metricsOperation(p, rest))
	case "events":
		after := p.Int64("after", 0, "exclusive outbox cursor")
		limit := p.Int("limit", 100, "maximum number of events")
		validate = func() error {
			if *after < 0 || *limit < 1 {
				return errors.New("--after must be nonnegative and --limit must be positive")
			}
			return nil
		}
		op = func(ctx context.Context, s *operator, _ string) (opResult, error) {
			events, err := s.l0.Outbox(ctx, *after, *limit)
			if err != nil {
				return opResult{}, err
			}
			rows := domain.NonNilSlice(events)
			return opResult{data: rows, text: formatEvents(rows, *after, s.now())}, nil
		}
	default:
		if parsed, ok, err := parseFoldOperator(name, p, rest); ok {
			return parsed, err
		}
		if parsed, ok, err := parseTransferOperator(name, p, rest); ok {
			return parsed, err
		}
		if parsed, ok, err := parseOKROperator(name, p, rest); ok {
			return parsed, err
		}
		return parseTeamOperator(name, p, rest, input)
	}
	parsed, err := p.build(rest, validate, op)
	parsed.localPlanner = name == "objective renumber" || name == "okr prune"
	parsed.localOnly = name == "side-effect resolve" || parsed.localPlanner
	return parsed, err
}

func createItemOptions(p *options) (dossierOptions, func() error, operation) {
	draft := dossierFlags(p, true)
	owner := p.String("owner", "", "item owner (default: your identity)")
	due := p.String("due", "", "calendar date (YYYY-MM-DD)")
	priority := p.Int("priority", 0, "item priority within its objective")
	validate := draft.validate
	op := func(ctx context.Context, s *operator, _ string) (opResult, error) {
		built, err := resolveDraftIDs(ctx, s, draft.draft(cmp.Or(domain.ID(*owner), s.actor.ID)))
		if err != nil {
			return opResult{}, err
		}
		if *due != "none" {
			built.DueOn = *due
		}
		built.Priority = *priority
		d, err := s.l0.CreateDossier(ctx, s.actor, built)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: d}, nil
	}
	return draft, validate, op
}

func resolveDraftIDs(ctx context.Context, s *operator, draft domain.DossierDraft) (domain.DossierDraft, error) {
	var err error
	if draft.KRID != "" {
		if draft.KRID, err = resolveID(ctx, s, domain.EntityKeyResult, draft.KRID); err != nil {
			return domain.DossierDraft{}, err
		}
	}
	if draft.DependsOn, err = resolveIDs(ctx, s, domain.EntityDossier, draft.DependsOn); err != nil {
		return domain.DossierDraft{}, err
	}
	for i := range draft.RepoTargets {
		if draft.RepoTargets[i].RepoID, err = resolveID(ctx, s, domain.EntityRepository, draft.RepoTargets[i].RepoID); err != nil {
			return domain.DossierDraft{}, err
		}
	}
	return draft, nil
}

func defaultBaseRev(ctx context.Context, s *operator, dossierID domain.ID, explicit *domain.Revision) (domain.Revision, bool, error) {
	if explicit != nil {
		return *explicit, false, nil
	}
	d, err := s.l0.Dossier(ctx, dossierID)
	if err != nil {
		return 0, false, err
	}
	if d.Rev < 1 {
		return 0, false, errors.New("dossier has no current revision; pass --base-rev")
	}
	return d.Rev, true, nil
}

func bindOperation(p *options, args []string) (parsedOp, error) {
	repo := p.String("repo", "", "registered repository ID (defaults to repository containing cwd)")
	ref := p.String("ref", "", "local ref (defaults to current Git branch)")
	dossier := p.text("dossier", "target dossier ID")
	baseRev := optional(p, "base-rev", "target dossier revision (defaults to current revision)", revision)
	repoRev := optional(p, "repo-rev", "repository revision (defaults to the current snapshot)", revision)
	return p.build(args, nil, func(ctx context.Context, s *operator, cwd string) (opResult, error) {
		dossierID, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(*dossier))
		if err != nil {
			return opResult{}, err
		}
		repos, err := s.local().Repositories(ctx)
		if err != nil {
			return opResult{}, err
		}
		var r domain.Repository
		repoExplicit := strings.TrimSpace(*repo) != ""
		if repoExplicit {
			r, err = matchRepo(repos, domain.ID(*repo))
		} else {
			r, err = inferRepo(ctx, s, repos, cwd)
		}
		if err != nil {
			return opResult{}, err
		}
		if *repoRev != nil {
			r.Rev = **repoRev
		}
		refName := strings.TrimSpace(*ref)
		if refName == "" {
			branchDir := r.Root
			if cwd != "" && (!repoExplicit || pathWithin(cwd, r.Root)) {
				branchDir = cwd
			}
			if refName, err = s.branch(ctx, branchDir); err != nil {
				return opResult{}, err
			}
		}
		rev, defaultedBaseRev, err := defaultBaseRev(ctx, s, dossierID, *baseRev)
		if err != nil {
			return opResult{}, err
		}
		oid, err := s.git.ResolveRef(ctx, r.Root, refName)
		if err != nil {
			return opResult{}, err
		}
		updated, err := s.local().BindRef(ctx, s.actor, work.BindRequest{
			RepoID: r.ID, RepoRev: r.Rev, Ref: refName, BaseOID: oid, DossierID: dossierID, BaseRev: rev,
		})
		if err != nil {
			return opResult{}, err
		}
		if updated.ID == "" {
			updated.ID = r.ID
		}
		return summary(updated, "bound %s on repo %s to dossier %s (%s %d)",
			refName, shortID(updated.ID), shortID(dossierID), pick(defaultedBaseRev, "base-rev defaulted to", "base-rev"), rev), nil
	})
}

func repoAddOperation(p *options, args []string) (parsedOp, error) {
	path := p.String("path", "", "path inside a local Git checkout (default: the current directory)")
	external := p.String("external", "", "register an external place without a checkout under this `name` instead of a path")
	since := optional(p, "since", "retro-registration window as duration (e.g. 7d, 48h) or UTC date (YYYY-MM-DD or RFC3339); default 7d", parseRetroSince)
	all := p.Bool("all", false, "include all historical commits as unclaimed work (no retro-registration cutoff)")
	rawTargets := repeated(p, "target", `replace the list of branches deliveries land on: "<branch>:<publisher>=<external target>", "<branch>:git=<URL>#<branch>", or "<branch>:local", repeatable; "none" clears it and every branch merges locally; with --external "<publisher>=<external target>"`,
		nonempty[string])
	var targets []domain.PublicationTarget
	return p.build(args, func() error {
		if *since != nil && *all {
			return errors.New("--since and --all cannot be used together")
		}
		if *external != "" && (*path != "" || *since != nil || *all) {
			return errors.New("--external cannot be used with --path, --since or --all")
		}
		var err error
		targets, err = parseTargets(*rawTargets, *external != "")
		return err
	}, func(ctx context.Context, s *operator, cwd string) (opResult, error) {
		canonical := domain.ExternalRootPrefix + *external
		if *external == "" {
			root := *path
			if !filepath.IsAbs(root) {
				root = filepath.Join(cwd, root)
			}
			var err error
			if canonical, err = s.git.Discover(ctx, root); err != nil {
				return opResult{}, err
			}
			if s.protectRepository != nil {
				if err := s.protectRepository(ctx, canonical); err != nil {
					return opResult{}, err
				}
			}
		}
		var err error
		var repo domain.Repository
		if *since != nil || *all || targets != nil {
			req := work.RegisterRequest{Root: canonical, All: *all, Targets: targets}
			if *since != nil {
				req.Since, req.SinceDuration = (*since).at, (*since).dur
			}
			repo, err = s.local().RegisterRepositoryWithOptions(ctx, s.actor, req)
		} else {
			repo, err = s.local().RegisterRepository(ctx, s.actor, canonical)
		}
		if err != nil {
			return opResult{}, err
		}
		if s.scanSoon != nil {
			s.scanSoon()
		}
		history := "all history"
		if repo.External() {
			history = "never scanned"
		} else if repo.RetroSince != nil {
			history = "since " + repo.RetroSince.UTC().Format("2006-01-02 15:04 UTC")
		}
		return summary(repo, "repo %s registered: %s (%s)", shortID(repo.ID), repo.Root, history), nil
	})
}

// parseTargets reads the --target values. nil keeps the current list, an empty list clears it.
func parseTargets(raw []string, external bool) ([]domain.PublicationTarget, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	targets := []domain.PublicationTarget{}
	if len(raw) == 1 && raw[0] == "none" {
		return targets, nil
	}
	for _, value := range raw {
		branch, to, ok := strings.Cut(value, ":")
		if external {
			branch, to, ok = "", value, true
		}
		if !ok || to == "" || !external && to != "local" && !strings.Contains(to, "=") {
			return nil, fmt.Errorf(`--target %q: want "<branch>:<publisher>=<external target>", "<branch>:git=<URL>#<branch>", "<branch>:local" or a single "none"`, value)
		}
		if !external && branch != "" && !strings.HasPrefix(branch, "refs/") {
			branch = "refs/heads/" + branch
		}
		if !external && to == "local" {
			to = ""
		}
		targets = append(targets, domain.PublicationTarget{Branch: branch, PublishTo: to})
	}
	return targets, nil
}

func unclaimedOperation(p *options, args []string) (parsedOp, error) {
	// Keep --all and its boolean spellings for scripts. This command always lists all.
	p.Bool("all", true, "list all open unclaimed items without truncation")
	repo := p.String("repo", "", "filter by repository ID (or short ID)")
	ref := p.String("ref", "", "filter by local ref (e.g. refs/heads/main)")
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		view, err := s.l0.Now(ctx)
		if err != nil {
			return opResult{}, err
		}
		var filterRepo domain.ID
		if rawRepo := strings.TrimSpace(*repo); rawRepo != "" {
			if filterRepo, err = resolveID(ctx, s, domain.EntityRepository, domain.ID(rawRepo)); err != nil {
				return opResult{}, err
			}
		}
		filterRef := strings.TrimSpace(*ref)
		if view.Unclaimed.Value != nil && (filterRepo != "" || filterRef != "") {
			items := slices.DeleteFunc(slices.Clone(*view.Unclaimed.Value), func(item domain.UnclaimedItem) bool {
				return filterRepo != "" && item.RepoID != filterRepo || filterRef != "" && item.Ref != filterRef
			})
			view.Unclaimed.Value = &items
		}
		return unclaimedResult(view), nil
	})
}

func unclaimedResult(view domain.NowView) opResult {
	return opResult{
		data: struct {
			ContractVersion int                                 `json:"contract_version"`
			AsOf            time.Time                           `json:"as_of"`
			Unclaimed       domain.Reading[[]unclaimedItemJSON] `json:"unclaimed"`
		}{view.ContractVersion, view.AsOf, encodeUnclaimed(view.Unclaimed)},
		text: formatUnclaimed(view),
	}
}

func claimOperation(p *options, args []string) (parsedOp, error) {
	item := p.String("item", "", "unclaimed item ID (mutually exclusive with --ref)")
	ref := p.String("ref", "", "local ref whose open unclaimed items will all be claimed atomically (e.g. refs/heads/x)")
	repo := p.String("repo", "", "repository ID for --ref when multiple repositories share a ref name")
	dossier := optional(p, "dossier", "existing target dossier ID", nonempty[domain.ID])
	baseRev := optional(p, "base-rev", "target dossier revision (required with --item --dossier; defaults to current rev with --ref)", revision)
	idempotencyKey := p.String("idempotency-key", "", "optional stable key for retrying this claim")
	draft := dossierFlags(p, false)
	var hasRef bool
	parsed, err := p.build(args, func() error {
		hasItem := strings.TrimSpace(*item) != ""
		hasRef = strings.TrimSpace(*ref) != ""
		switch {
		case !hasItem && !hasRef:
			return errors.New("either --item or --ref is required")
		case hasItem && hasRef:
			return errors.New("specify either --item or --ref, not both")
		case !hasRef && strings.TrimSpace(*repo) != "":
			return errors.New("--repo requires --ref")
		}
		if *dossier == nil {
			if *baseRev != nil {
				return errors.New("--base-rev requires --dossier")
			}
			return draft.validate()
		}
		if hasItem && *baseRev == nil {
			return errors.New("--base-rev is required with --dossier")
		}
		extra := false
		p.Visit(func(f *flag.Flag) {
			if !slices.Contains([]string{"item", "ref", "repo", "dossier", "base-rev", "idempotency-key", "json", "text"}, f.Name) {
				extra = true
			}
		})
		if extra {
			return errors.New("existing dossier claims take --item or --ref, --dossier, and --base-rev")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		dossierID, err := resolveOptID(ctx, s, domain.EntityDossier, *dossier)
		if err != nil {
			return opResult{}, err
		}
		var newDossier *domain.DossierDraft
		if dossierID == nil {
			d, err := resolveDraftIDs(ctx, s, draft.draft(s.actor.ID))
			if err != nil {
				return opResult{}, err
			}
			newDossier = &d
		}
		if hasRef {
			var repoID *domain.ID
			if rawRepo := strings.TrimSpace(*repo); rawRepo != "" {
				resolved, err := resolveID(ctx, s, domain.EntityRepository, domain.ID(rawRepo))
				if err != nil {
					return opResult{}, err
				}
				repoID = &resolved
			}
			rev, defaultedBaseRev := *baseRev, false
			if dossierID != nil {
				r, def, err := defaultBaseRev(ctx, s, *dossierID, rev)
				if err != nil {
					return opResult{}, err
				}
				rev, defaultedBaseRev = &r, def
			}
			res, err := s.local().ClaimRef(ctx, s.actor, work.ClaimRefRequest{
				RepoID: repoID, Ref: strings.TrimSpace(*ref), DossierID: dossierID,
				BaseRev: rev, NewDossier: newDossier, IdempotencyKey: *idempotencyKey,
			})
			if err != nil {
				return opResult{}, err
			}
			return claimSummary(res, fmt.Sprintf("%d %s on %s", len(res.Items), pick(len(res.Items) == 1, "item", "items"), res.Ref), res.Dossier, defaultedBaseRev), nil
		}
		itemID, err := resolveID(ctx, s, domain.EntityUnclaimed, domain.ID(strings.TrimSpace(*item)))
		if err != nil {
			return opResult{}, err
		}
		res, err := s.l0.Claim(ctx, s.actor, work.ClaimRequest{
			ItemID: itemID, DossierID: dossierID, BaseRev: *baseRev,
			NewDossier: newDossier, IdempotencyKey: *idempotencyKey,
		})
		if err != nil {
			return opResult{}, err
		}
		return claimSummary(res, "item "+shortID(res.Item.ID), res.Dossier, false), nil
	})
	parsed.localOnly, parsed.localPlanner = hasRef, hasRef
	return parsed, err
}

func verdictOperation(p *options, args []string, fixedDecision domain.Decision, requireReason bool) (parsedOp, error) {
	dossierFlag := p.dossierArg()
	intent := optional(p, "intent-rev", "intent revision being judged (defaults to current intent rev)", revision)
	artifact := p.String("artifact", "", "artifact SHA-256 (defaults to dossier's current delivery artifact)")
	var decision *string
	if fixedDecision == "" {
		decision = p.text("decision", "approve, reject, or modify")
	}
	var reason *string
	if requireReason {
		reason = p.text("reason", "reason for the verdict")
	} else {
		reason = p.String("reason", "", "reason for the verdict")
	}
	severity := optional(p, "severity", "review severity (P0, P1, P2, or P3)", nonempty[domain.Severity])
	scenario := p.String("production-scenario", "", "production failure scenario")
	key := p.String("idempotency-key", "", "stable key for retrying this verdict (auto-generated when omitted)")
	ask := optional(p, "ask", "open Ask ID this verdict answers", nonempty[domain.ID])
	provenance := string(domain.VerdictHuman)
	var behalf *domain.ID
	onBehalf := &behalf
	var sourceID, quote, grant string
	if fixedDecision == "" {
		p.StringVar(&provenance, "provenance", provenance, "human, human-relayed, or l3-delegated")
		onBehalf = optional(p, "on-behalf-of", "represented human member ID", nonempty[domain.ID])
		p.StringVar(&sourceID, "source-msg-id", "", "verified message ID for a relayed verdict")
		p.StringVar(&quote, "quote", "", "message excerpt for a relayed verdict")
		p.StringVar(&grant, "grant", "", "authorization grant ID for a delegated verdict")
	}
	var rawDossier domain.ID
	var chosenDecision domain.Decision
	return p.build(args, func() (err error) {
		rawDossier, err = resolveDossierArg(*dossierFlag, p.positionals)
		chosenDecision = fixedDecision
		if chosenDecision == "" {
			chosenDecision = domain.Decision(*decision)
		}
		if err != nil {
			return err
		}
		switch domain.VerdictProvenance(provenance) {
		case domain.VerdictHuman:
			if *onBehalf != nil || sourceID != "" || quote != "" || grant != "" {
				return errors.New("relayed and delegated options require matching --provenance")
			}
		case domain.VerdictHumanRelayed:
			if *onBehalf == nil || strings.TrimSpace(sourceID) == "" || strings.TrimSpace(quote) == "" || grant != "" {
				return errors.New("human-relayed verdicts require --on-behalf-of, --source-msg-id, and --quote")
			}
		case domain.VerdictL3Delegated:
			if strings.TrimSpace(grant) == "" || sourceID != "" || quote != "" {
				return errors.New("l3-delegated verdicts require --grant and take no relayed message")
			}
		default:
			return errors.New("--provenance must be human, human-relayed, or l3-delegated")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		dossierID, err := resolveID(ctx, s, domain.EntityDossier, rawDossier)
		if err != nil {
			return opResult{}, err
		}
		askID, err := resolveOptID(ctx, s, domain.EntityAsk, *ask)
		if err != nil {
			return opResult{}, err
		}
		artifactHash := domain.Hash(strings.TrimSpace(*artifact))
		var intentRev domain.Revision
		if *intent != nil {
			intentRev = **intent
		}
		if artifactHash == "" || intentRev == 0 {
			d, err := s.l0.Dossier(ctx, dossierID)
			if err != nil {
				return opResult{}, notFound(domain.EntityDossier, dossierID, err)
			}
			if artifactHash == "" {
				if d.Delivery == nil || d.Delivery.ArtifactSHA256 == "" {
					return opResult{}, errors.New("dossier has no current delivery artifact; pass --artifact")
				}
				artifactHash = d.Delivery.ArtifactSHA256
			}
			if intentRev == 0 {
				if d.Intent.Rev < 1 {
					return opResult{}, errors.New("dossier has no current intent revision; pass --intent-rev")
				}
				intentRev = d.Intent.Rev
			}
		}
		memberID, err := resolveOptID(ctx, s, domain.EntityMember, *onBehalf)
		if err != nil {
			return opResult{}, err
		}
		grantID, err := resolveID(ctx, s, domain.EntityGrant, domain.ID(strings.TrimSpace(grant)))
		if err != nil {
			return opResult{}, err
		}
		idempotencyKey := strings.TrimSpace(*key)
		if idempotencyKey == "" {
			var scope []string
			if domain.VerdictProvenance(provenance) != domain.VerdictHuman {
				member := ""
				if memberID != nil {
					member = string(*memberID)
				}
				scope = []string{provenance, member, sourceID, string(grantID)}
			}
			severityText := ""
			if sev := *severity; sev != nil {
				severityText = string(*sev)
			}
			idempotencyKey = autoVerdictKey(dossierID, intentRev, artifactHash, chosenDecision, *reason, severityText, *scenario, scope...)
		}
		req := kernel.VerdictRequest{
			DossierID: dossierID, IntentRev: intentRev, ArtifactSHA256: artifactHash,
			Decision: chosenDecision, Severity: *severity, Reason: *reason, ProductionScenario: *scenario,
			Provenance: domain.VerdictProvenance(provenance), IdempotencyKey: idempotencyKey, AskID: askID,
			OnBehalfOf: memberID, SourceMsgID: sourceID, Quote: quote, GrantRef: string(grantID),
		}
		v, err := s.l0.RecordVerdict(ctx, s.actor, req)
		if err != nil {
			return opResult{}, notFound(domain.EntityDossier, dossierID, err)
		}
		reasonSuffix := ""
		if v.Reason != "" {
			reasonSuffix = fmt.Sprintf(": %q", v.Reason)
		}
		if v.OpenReason != "" {
			reasonSuffix += "; item stays open: " + v.OpenReason
		}
		return summary(v, "verdict %s %s on dossier %s (intent rev %d, artifact %s)%s",
			shortID(v.ID), v.Decision, shortID(v.DossierID), v.IntentRev, shortHash(v.ArtifactSHA256), reasonSuffix), nil
	})
}

func openAskOperation(p *options, args []string) (parsedOp, error) {
	kind := p.text("kind", "Ask kind (authorization, irreversible_risk, product_tradeoff, or field_acceptance)")
	question := p.text("question", "question for the addressee")
	addressee := p.String("addressee", "", "human addressee ID (defaults to the local owner)")
	dossiers := repeated(p, "dossier", "affected dossier ID (repeatable)", nonempty[domain.ID])
	rootCause := p.String("root-cause", "", "root-cause grouping key")
	choices := repeated(p, "option", "answer option (repeatable)", nonempty[string])
	deadline := optional(p, "deadline", "deadline in RFC3339 (defaults in L0)", date)
	timeout := p.String("timeout", "", "timeout default (park, keep_waiting, or route_to_deputy)")
	tier := p.String("tier", "", "inbox tier (P0, P1, or FYI)")
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		recipient := domain.ID(*addressee)
		if recipient == "" {
			recipient = s.actor.ID
		}
		dossierIDs, err := resolveIDs(ctx, s, domain.EntityDossier, *dossiers)
		if err != nil {
			return opResult{}, err
		}
		a, err := s.l0.OpenAsk(ctx, s.actor, kernel.AskRequest{
			Kind: domain.AskKind(*kind), Addressee: recipient, DossierIDs: dossierIDs, RootCauseKey: *rootCause,
			Question: *question, Options: *choices, Deadline: *deadline, TimeoutDefault: domain.AskTimeout(*timeout), Tier: domain.InboxTier(*tier),
		})
		if err != nil {
			return opResult{}, err
		}
		return summary(a, "ask %s opened [%s] (%s, due %s): %q",
			shortID(a.ID), a.Tier, a.Kind, relativeTime(a.Deadline, s.now()), a.Question), nil
	})
}

func requestAskOperation(p *options, args []string) (parsedOp, error) {
	to := p.String("to", "", "member to request work from")
	forItem := optional(p, "for", "your item that waits for the requested work", nonempty[domain.ID])
	goal := p.String("goal", "", "goal of the requested item")
	title := p.String("title", "", "short title for the requested item")
	reqChecks := checks(p)
	back := optional(p, "back", "landed item owned by another member that did not meet what was needed", nonempty[domain.ID])
	reason := p.String("reason", "", "why the landed item did not meet what was needed")
	deadline := optional(p, "deadline", "deadline in RFC3339 (defaults in L0)", date)
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		var forID, backID domain.ID
		var err error
		if *forItem != nil {
			if forID, err = resolveID(ctx, s, domain.EntityDossier, **forItem); err != nil {
				return opResult{}, err
			}
		}
		if *back != nil {
			if backID, err = resolveID(ctx, s, domain.EntityDossier, **back); err != nil {
				return opResult{}, err
			}
		}
		a, err := s.l0.OpenAsk(ctx, s.actor, kernel.AskRequest{
			Addressee: domain.ID(strings.TrimSpace(*to)),
			Deadline:  *deadline,
			Work: &domain.WorkRequest{
				ForDossierID:  forID,
				BackDossierID: backID,
				Title:         *title,
				Goal:          *goal,
				Checks:        *reqChecks,
				Reason:        *reason,
			},
		})
		if err != nil {
			return opResult{}, err
		}
		return summary(a, "request %s sent to %s (due %s): %s",
			shortID(a.ID), a.Addressee, relativeTime(a.Deadline, s.now()), a.Question), nil
	})
}

func windowFlags(p *options) (validate func() error, window *domain.TimeRange) {
	from := optional(p, "from", "inclusive UTC window start (RFC3339)", date)
	to := optional(p, "to", "exclusive UTC window end (RFC3339)", date)
	w := new(domain.TimeRange)
	return func() error {
		if *from != nil {
			w.From = **from
		}
		if *to != nil {
			w.To = **to
		}
		if *from != nil && *to != nil && !w.From.Before(w.To) {
			return errors.New("--from must precede --to")
		}
		return nil
	}, w
}

func metricsOperation(p *options, args []string) (parsedOp, error) {
	validate, window := windowFlags(p)
	return p.build(args, validate, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		view, err := renderMetrics(ctx, s, *window)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: view, text: formatMetrics(view)}, nil
	})
}

func modelTier(raw string) (domain.ModelTier, error) {
	tier := domain.ModelTier(raw)
	if !tier.Valid() && tier != domain.SteerClearModelTier {
		return "", errors.New("tier must be low, mid, high, strong, or none")
	}
	return tier, nil
}

// replacement reads a repeatable option: nil keeps the current list, and none alone clears it.
func replacement[T comparable](entries []T, none T) (*[]T, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if slices.Contains(entries, none) {
		if len(entries) != 1 {
			return nil, errors.New("none must be used alone")
		}
		entries = []T{}
	}
	return &entries, nil
}

// applySteer submits a steer. Without a base revision it reads the current item, which it returns.
func applySteer(ctx context.Context, s *operator, req steer.Request) (steer.Result, domain.Dossier, error) {
	var d domain.Dossier
	if req.Kind == domain.SteerStateMutating && req.BaseRev == nil {
		var err error
		if d, err = s.l0.Dossier(ctx, req.DossierID); err != nil {
			return steer.Result{}, d, notFound(domain.EntityDossier, req.DossierID, err)
		}
		req.BaseRev = &d.Rev
	}
	res, err := s.l0.ApplySteer(ctx, s.actor, req)
	if err != nil && res.Outcome != steer.Stale && res.Outcome != steer.RateLimited {
		return steer.Result{}, d, notFound(domain.EntityDossier, req.DossierID, err)
	}
	return res, d, nil
}

func tierLabel(tier *domain.ModelTier) domain.ModelTier {
	if tier == nil {
		return domain.SteerClearModelTier
	}
	return *tier
}

// tokensCap and wallCap read a cap to change; none is the 0 that removes it.
func tokensCap(raw string) (int64, error) {
	if raw == "none" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err == nil && n <= 0 {
		err = errors.New("a cap must be greater than 0, or none")
	}
	return n, err
}

func wallCap(raw string) (time.Duration, error) {
	if raw == "none" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err == nil && d <= 0 {
		err = errors.New("a cap must be greater than 0, or none")
	}
	return d, err
}

func routeOperation(p *options, args []string) (parsedOp, error) {
	p.positionalUsage, p.maxPositional = "<item> [<entry>...]", len(args)+1
	tier := optional(p, "tier", "minimum worker model tier (none to clear)", modelTier)
	tokens := optional(p, "tokens-cap", "token cap of the item, set by its owner (none to remove)", tokensCap)
	wall := optional(p, "wall-cap", "wall time cap of the item (Go duration), set by its owner (none to remove)", wallCap)
	now := p.Bool("now", false, "end leased runs the new routing forbids")
	var caps *[]string
	return p.build(args, func() error {
		if len(p.positionals) == 0 || len(p.positionals) == 1 && *tier == nil && *tokens == nil && *wall == nil {
			return errors.New("route requires an item and routing entries, --tier, --tokens-cap or --wall-cap")
		}
		var err error
		caps, err = replacement(p.positionals[1:], "none")
		return err
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		id, err := resolveID(ctx, s, domain.EntityDossier, domain.ID(p.positionals[0]))
		if err != nil {
			return opResult{}, err
		}
		req := steer.Request{DossierID: id, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Now: *now, Payload: domain.SteerPayload{RequiredCapabilities: caps, MinModelTier: *tier, TokensCap: *tokens, WallCap: *wall}}
		result, d, err := applySteer(ctx, s, req)
		if err != nil {
			return opResult{}, err
		}
		old := steer.RoutingOf(d)
		if result.Outcome == steer.Stale {
			d, err = s.l0.Dossier(ctx, id)
			if err != nil {
				return opResult{}, err
			}
			if reflect.DeepEqual(old, steer.RoutingOf(d)) {
				req.BaseRev = &d.Rev
				result, _, err = applySteer(ctx, s, req)
				if result.Outcome == steer.Stale {
					d, err = s.l0.Dossier(ctx, id)
				}
			}
		}
		if err != nil {
			return opResult{}, err
		}
		if result.OldRouting == nil {
			current := steer.RoutingOf(d)
			result.OldRouting, result.NewRouting = &old, &current
		}
		format := func(r *steer.Routing) string {
			return fmt.Sprintf("entries %q, tier %s", r.Capabilities, tierLabel(r.Tier))
		}
		note := ""
		if rt, model := domain.NamedWorkerModel(result.NewRouting.Capabilities); model != "" {
			if result.NewRouting.Tier != nil {
				note = fmt.Sprintf("Named model %s/%s takes precedence over minimum tier %s and difficulty tier.\n", rt, model, *result.NewRouting.Tier)
			} else {
				note = fmt.Sprintf("Named model %s/%s takes precedence over the item's difficulty tier.\n", rt, model)
			}
		}
		if result.Outcome == steer.Applied && (*tokens != nil || *wall != nil) {
			note += "Budget: " + cmp.Or(capsText(req.Payload.BudgetAfter(d.Budget)), "no caps") + "\n"
		}
		return opResult{data: result, text: formatSteerResult(result, id) +
			fmt.Sprintf("Old routing: %s\nCurrent routing: %s\n", format(result.OldRouting), format(result.NewRouting)) + note}, nil
	})
}

func steerOperation(p *options, args []string) (parsedOp, error) {
	dossierFlag := p.dossierArg()
	scope := p.text("scope", "info, goal_acceptance, approach, priority, park, cancel, or reactivate")
	base := optional(p, "base-rev", "dossier revision (defaults to the current one for state changes)", revision)
	note := optional(p, "note", "append-only note for scope info", nonempty[string])
	goal := optional(p, "goal", "new goal for scope goal_acceptance", nonempty[string])
	designFirst := p.Bool("design-first", false, "ask for a one-page design and review before coding on the new goal revision")
	title := optional(p, "title", "new title for scope goal_acceptance (optional; keeps the current title unless given)", nonempty[string])
	minTier := optional(p, "min-model-tier", "minimum worker model tier for scope goal_acceptance (none to clear)", modelTier)
	now := p.Bool("now", false, "end affected leased runs immediately")
	caps := repeated(p, "capability", "replacement required capability for scope goal_acceptance (repeatable, or none to clear): a node capability, a runtime (codex) or runtime/model (codex/gpt-6.2-sol) that restricts worker runs, or not:<runtime> / not:<runtime>/<model> that keeps every model run off it; a runtime is not a vendor, so exclude each runtime of a vendor; without --goal the goal and checks stay as they are", nonempty[string])
	deps := repeated(p, "depends-on", "replacement dependency dossier ID for scope goal_acceptance (repeatable, or none to clear)", nonempty[domain.ID])
	acceptance := checks(p)
	p.Lookup("check").Usage += "; replaces the checks for scope goal_acceptance, none alone clears them"
	targets := repeated(p, "repo-target", `repository target as JSON {"repo_id":"…","paths_hint":["…"]} (repeatable); replaces the dossier's current repository targets for scope goal_acceptance when given; a kept repository without paths_hint keeps its paths`, func(raw string) (domain.RepoTarget, error) {
		return strictJSON[domain.RepoTarget](strings.NewReader(raw))
	})
	approach := optional(p, "approach", "new approach for scope approach", nonempty[string])
	priority := optional(p, "priority", "new priority rank for scope priority (lower numbers come first)", integer)
	park := optional(p, "reason", "park reason for scope park", nonempty[string])
	reactivate := optional(p, "reactivate-at", "optional RFC3339 reactivation time for scope park", date)
	ask := optional(p, "ask", "related open Ask ID", nonempty[domain.ID])
	behalf := optional(p, "on-behalf-of", "represented human member ID for a relayed steer", nonempty[domain.ID])
	sourceID := p.String("source-msg-id", "", "verified source message ID for a relayed steer")
	token := p.String("action-token", "", "replay key: the same token and request returns the original result; a different request under it conflicts")
	var req steer.Request
	var targetsGiven bool
	return p.build(args, func() error {
		rawDossier, err := resolveDossierArg(*dossierFlag, p.positionals)
		if err != nil {
			return err
		}
		req = steer.Request{
			DossierID: rawDossier, Scope: domain.SteerScope(*scope), Kind: domain.SteerStateMutating,
			BaseRev: *base, Now: *now, AskID: *ask,
			OnBehalfOf: *behalf, SourceMsgID: strings.TrimSpace(*sourceID), ActionToken: strings.TrimSpace(*token),
		}
		if (*behalf == nil) != (req.SourceMsgID == "") {
			return errors.New("relayed steers require both --on-behalf-of and --source-msg-id")
		}
		if req.Scope == domain.SteerInfo {
			req.Kind = domain.SteerAppendOnly
		}
		if req.Kind == domain.SteerAppendOnly && req.BaseRev != nil {
			return errors.New("scope info takes no revision")
		}
		var mismatch error
		p.Visit(func(f *flag.Flag) {
			targetsGiven = targetsGiven || f.Name == "repo-target"
			if expected, ok := steerPayloadScopes[f.Name]; ok && expected != req.Scope && mismatch == nil {
				mismatch = errors.New("steer contains a payload option for a different scope")
				if expected == domain.SteerPark && req.Scope == domain.SteerCancel {
					mismatch = fmt.Errorf(`--%s applies only to scope park; cancel carries no payload (SPEC 2.7). To record why, use: teuet steer <dossier> --scope info --note "..."`, f.Name)
				}
			}
		})
		if mismatch != nil {
			return mismatch
		}
		var payload domain.SteerPayload
		switch req.Scope {
		case domain.SteerInfo:
			payload.Note = *note
		case domain.SteerGoalAcceptance:
			if payload.RequiredCapabilities, err = replacement(*caps, "none"); err != nil {
				return fmt.Errorf("--capability: %w", err)
			}
			if payload.DependsOn, err = replacement(*deps, "none"); err != nil {
				return fmt.Errorf("--depends-on: %w", err)
			}
			newChecks, err := replacement(*acceptance, commandCheck("none"))
			if err != nil {
				return fmt.Errorf("--check: %w", err)
			}
			payload.MinModelTier = *minTier
			if *goal == nil && *designFirst {
				return errors.New("--design-first requires --goal")
			}
			if *goal != nil || *title != nil || newChecks != nil {
				payload.Intent = &domain.IntentDraft{DesignFirst: *designFirst}
				if *goal != nil {
					payload.Intent.Goal = **goal
				}
				if *title != nil {
					payload.Intent.Title = **title
				}
				if newChecks != nil {
					payload.Intent.Acceptance = *newChecks
				}
			}
			// A goal_acceptance steer may also replace the dossier's repository targets and
			// paths_hint in the same revision, so a scope correction never needs a new dossier (SPEC §2.1, §2.7).
			if targetsGiven {
				list := append([]domain.RepoTarget{}, *targets...)
				payload.RepoTargets = &list
			}
		case domain.SteerApproach:
			payload.Approach = *approach
		case domain.SteerPriority:
			payload.Priority = *priority
		case domain.SteerPark:
			if *park != nil {
				payload.Park = &domain.ParkReason{Kind: domain.ParkSteer, Text: **park, ReactivateWhen: *reactivate}
			}
		case domain.SteerCancel, domain.SteerReactivate:
		default:
			return errors.New("unknown steer scope")
		}
		if req.Scope != domain.SteerCancel && req.Scope != domain.SteerReactivate && reflect.DeepEqual(payload, domain.SteerPayload{}) {
			return errors.New("missing payload for steer scope; see teuet steer --help")
		}
		req.Payload = payload
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		resolved := req
		var err error
		if resolved.DossierID, err = resolveID(ctx, s, domain.EntityDossier, req.DossierID); err != nil {
			return opResult{}, err
		}
		if resolved.AskID, err = resolveOptID(ctx, s, domain.EntityAsk, req.AskID); err != nil {
			return opResult{}, err
		}
		if resolved.OnBehalfOf, err = resolveOptID(ctx, s, domain.EntityMember, req.OnBehalfOf); err != nil {
			return opResult{}, err
		}
		if resolved.Payload.DependsOn != nil {
			list, err := resolveIDs(ctx, s, domain.EntityDossier, *resolved.Payload.DependsOn)
			if err != nil {
				return opResult{}, err
			}
			resolved.Payload.DependsOn = &list
		}
		if resolved.Payload.RepoTargets != nil {
			list := append([]domain.RepoTarget{}, (*resolved.Payload.RepoTargets)...)
			for i := range list {
				if list[i].RepoID, err = resolveID(ctx, s, domain.EntityRepository, list[i].RepoID); err != nil {
					return opResult{}, err
				}
			}
			resolved.Payload.RepoTargets = &list
		}
		res, _, err := applySteer(ctx, s, resolved)
		if err != nil {
			return opResult{}, err
		}
		return opResult{data: res, text: formatSteerResult(res, resolved.DossierID)}, nil
	})
}

// sayOperation implements `teuet say <dossier> "text"` (SPEC §2.7):
// an append-only, live info steer targeted at the dossier's current active worker run
// (auto-resolved by L0; see steer.activeWorkerRunID), delivered on the node's next
// heartbeat or folded into its next run's brief when none is active yet or injection
// is unsupported. It reuses the ordinary steer pipeline, so it is attributed, audited,
// and idempotent under --action-token exactly like `teuet steer --scope info` already is.
func sayOperation(p *options, args []string) (parsedOp, error) {
	p.maxPositional, p.positionalUsage = 2, "<item> [<text>]"
	token := p.String("action-token", "", "replay key: the same token and request returns the original result; a different request under it conflicts")
	decision := p.String("decision", "", "record this text as a decision; runs see it from their next lease on, never live")
	replaces := p.String("replaces", "", "decision ID that this decision replaces")
	to := p.String("to", "", "member whose supervisor to tell, without an item")
	closes := p.String("close", "", "handle of words said to you; the text says where they went")
	var req steer.Request
	var rawDossier, rawReplaces domain.ID
	toSupervisor := func() bool { return *to != "" || *closes != "" }
	return p.build(args, func() error {
		if toSupervisor() {
			if *to != "" && *closes != "" || *decision != "" || *replaces != "" || *token != "" || len(p.positionals) != 1 {
				return errors.New("usage: teuet say --to <member> <text> | teuet say --close <handle> <where it went>")
			}
			return nil
		}
		decText, rep := strings.TrimSpace(*decision), domain.ID(strings.TrimSpace(*replaces))
		if rep != "" && decText == "" {
			return errors.New("--replaces requires --decision")
		}
		rawReplaces = rep
		text := decText
		if decText != "" && len(p.positionals) != 1 || decText == "" && len(p.positionals) != 2 {
			return errors.New("usage: teuet say <item> <text> | teuet say <item> --decision <text> [--replaces <decision>]")
		}
		rawDossier = domain.ID(strings.TrimSpace(p.positionals[0]))
		if decText == "" {
			text = strings.TrimSpace(p.positionals[1])
		}
		if rawDossier == "" || text == "" {
			return errors.New("say requires an item and nonempty message text")
		}
		req = steer.Request{
			Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: decText == "",
			Payload: domain.SteerPayload{Note: &text, Decision: decText != ""}, ActionToken: strings.TrimSpace(*token),
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		if toSupervisor() {
			member, err := resolveID(ctx, s, domain.EntityMember, domain.ID(strings.TrimSpace(*to)))
			if err != nil {
				return opResult{}, err
			}
			word, err := s.l0.SayToSupervisor(ctx, s.actor, kernel.SayToSupervisorRequest{
				To: member, Close: strings.TrimSpace(*closes), Text: p.positionals[0],
			})
			if *closes != "" {
				return summary(word, "%s closed", word.Handle), err
			}
			return summary(word, "%s recorded for the supervisor of %s", word.Handle, member), err
		}
		dossierID, err := resolveID(ctx, s, domain.EntityDossier, rawDossier)
		if err != nil {
			return opResult{}, err
		}
		if rawReplaces != "" {
			decs, err := s.l0.Decisions(ctx, nil)
			if err != nil {
				return opResult{}, err
			}
			ids := make([]domain.ID, len(decs))
			for i, d := range decs {
				ids[i] = d.ID
			}
			repID, err := matchID(domain.EntitySteer, rawReplaces, ids)
			if err != nil {
				return opResult{}, err
			}
			req.Payload.Replaces = &repID
		}
		req.DossierID = dossierID
		res, err := s.l0.ApplySteer(ctx, s.actor, req)
		if err != nil {
			return opResult{}, notFound(domain.EntityDossier, dossierID, err)
		}
		if req.Payload.Decision && res.Steer != nil {
			return opResult{data: res, text: fmt.Sprintf("decision %s recorded on item %s", shortID(res.Steer.ID), shortID(dossierID))}, nil
		}
		target := "no active run; it will reach the dossier's next run"
		if res.Steer != nil && res.Steer.TargetRunID != nil {
			target = "run " + shortID(*res.Steer.TargetRunID)
		}
		return opResult{data: res, text: fmt.Sprintf("said to dossier %s (%s)", shortID(dossierID), target)}, nil
	})
}

func recallOperation(p *options, args []string) (parsedOp, error) {
	p.maxPositional = 100
	limit := p.Int("limit", dispatch.RecallCap, "bytes to show at most")
	return p.build(args, func() error {
		if len(p.positionals) == 0 {
			return errors.New("recall requires a file, symbol or word")
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		text, err := s.l0.Recall(ctx, p.positionals, *limit)
		return opResult{data: text, text: cmp.Or(strings.TrimSuffix(text, "\n"), "nothing recorded about this")}, err
	})
}

func decisionsOperation(p *options, args []string) (parsedOp, error) {
	kr := p.String("kr", "", "filter decisions to a key result (ID, handle, or alias)")
	return p.build(args, nil, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		var krID *domain.ID
		if raw := domain.ID(strings.TrimSpace(*kr)); raw != "" {
			id, err := resolveID(ctx, s, domain.EntityKeyResult, raw)
			if err != nil {
				return opResult{}, err
			}
			krID = &id
		}
		decs, err := s.l0.Decisions(ctx, krID)
		if err != nil {
			return opResult{}, err
		}
		if len(decs) == 0 {
			return opResult{data: decs, text: "no valid decisions"}, nil
		}
		lines := make([]string, len(decs))
		for i, d := range decs {
			lines[i] = fmt.Sprintf("%s  %s  %s  %s  %s", shortID(d.ID), d.CreatedAt.UTC().Format("2006-01-02"), d.Author.ID, shortID(d.DossierID), d.Text)
		}
		return opResult{data: decs, text: strings.Join(lines, "\n")}, nil
	})
}

var steerPayloadScopes = map[string]domain.SteerScope{
	"note": domain.SteerInfo, "goal": domain.SteerGoalAcceptance, "check": domain.SteerGoalAcceptance,
	"design-first": domain.SteerGoalAcceptance,
	"title":        domain.SteerGoalAcceptance, "repo-target": domain.SteerGoalAcceptance, "min-model-tier": domain.SteerGoalAcceptance,
	"capability": domain.SteerGoalAcceptance, "depends-on": domain.SteerGoalAcceptance, "approach": domain.SteerApproach, "priority": domain.SteerPriority,
	"reason": domain.SteerPark, "reactivate-at": domain.SteerPark,
}

func integer(raw string) (int, error) { return strconv.Atoi(raw) }

func budgetSetOperation(p *options, args []string) (parsedOp, error) {
	scope := p.String("scope", "team", `budget scope ("team" or "kr:<id>")`)
	dailyUSD := optional(p, "daily-usd", "rolling daily spend cap in USD (required, positive)", dollars)
	runCap := optional(p, "default-run-cap", "cold-start default run cap in USD", dollars)
	dossierCap := optional(p, "default-dossier-cap", "cold-start default dossier cap in USD", dollars)
	var rawScope string
	return p.build(args, func() error {
		if *dailyUSD == nil || **dailyUSD <= 0 {
			return errors.New("--daily-usd is required and must be positive")
		}
		rawScope = strings.TrimSpace(*scope)
		if rawScope != "team" && (!strings.HasPrefix(rawScope, "kr:") || strings.TrimSpace(strings.TrimPrefix(rawScope, "kr:")) == "") {
			return errors.New(`--scope must be "team" or "kr:<id>"`)
		}
		return nil
	}, func(ctx context.Context, s *operator, _ string) (opResult, error) {
		resolvedScope := rawScope
		if krPart, ok := strings.CutPrefix(rawScope, "kr:"); ok {
			krID, err := resolveID(ctx, s, domain.EntityKeyResult, domain.ID(strings.TrimSpace(krPart)))
			if err != nil {
				return opResult{}, err
			}
			resolvedScope = "kr:" + string(krID)
		}
		policy, err := s.l0.SetRollingCap(ctx, s.actor, kernel.SetRollingCapRequest{
			Scope: resolvedScope, DailyCapUSD: **dailyUSD, DefaultRunCap: *runCap, DefaultDossierCap: *dossierCap,
		})
		if err != nil {
			return opResult{}, err
		}
		extra := ""
		if policy.DefaultRunCap != nil {
			extra += fmt.Sprintf(" run=$%.2f", *policy.DefaultRunCap)
		}
		if policy.DefaultDossierCap != nil {
			extra += fmt.Sprintf(" dossier=$%.2f", *policy.DefaultDossierCap)
		}
		return summary(policy, "budget scope=%s set: daily=$%.2f%s", policy.Scope, policy.DailyCapUSD, extra), nil
	})
}

func (s *operator) registerNode(ctx context.Context, reg nodeRegistration) (opResult, error) {
	if reg.ID == "" && s.ids != nil {
		reg.ID = s.ids.NewID()
	}
	known, err := s.local().Repositories(ctx)
	if err != nil {
		return opResult{}, err
	}
	repos := make([]domain.ID, len(reg.Repos))
	for i, raw := range reg.Repos {
		r, err := matchRepo(known, raw)
		if errors.Is(err, store.ErrNotFound) {
			return opResult{}, fmt.Errorf("--repo %s is not registered in this ledger; run `teuet repo add` first", raw)
		}
		if err != nil {
			return opResult{}, err
		}
		repos[i] = r.ID
	}
	if len(reg.AcceptFrom) == 0 {
		reg.AcceptFrom = []domain.ID{s.actor.ID}
	}
	node, err := s.local().RegisterNode(ctx, s.actor, kernel.RegisterNodeRequest{
		ID: reg.ID, Owner: s.actor.ID, TokenHash: reg.TokenHash, AcceptFrom: reg.AcceptFrom, Repos: repos,
		Runtimes: reg.Runtimes, Capabilities: reg.Capabilities, QuotaSharing: reg.QuotaSharing,
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return opResult{}, fmt.Errorf("node %s already exists", nodeDisplayID(reg.ID))
		}
		return opResult{}, err
	}
	runtimes := ""
	if len(node.Runtimes) > 0 {
		runtimes = fmt.Sprintf(" runtimes=[%s]", strings.Join(node.Runtimes, ","))
	}
	extra := ""
	if len(node.Repos) > 0 {
		if view, err := s.l0.Now(ctx); err == nil {
			for _, w := range view.Warnings {
				extra += "\nwarning: " + w
			}
		}
	}
	return summary(node, "node %s registered (rev %d, owner=%s, sharing=%s)%s%s",
		shortID(node.ID), node.Rev, node.Owner, node.QuotaSharing, runtimes, extra), nil
}
