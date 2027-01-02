package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// The callers of the table. Bob owns the target of every row, carol is his deputy, dave is another
// member, and alice is the space owner. A session is the person's credential with the proof of
// their supervisor's session.
const (
	owner             = "owner"
	ownerL3           = "owner's supervisor"
	ownerSession      = "owner's supervisor session"
	ownerNode         = "owner's node"
	deputy            = "deputy"
	deputySession     = "deputy's supervisor session"
	otherMember       = "another member"
	otherL3           = "another member's supervisor"
	otherRun          = "another member's run"
	otherNode         = "another member's node"
	spaceOwner        = "space owner"
	spaceOwnerSession = "space owner's supervisor session"
	viewer            = "viewer"
)

// authority says who may call an entry: who passes and who is refused. In the refused list a
// session stands after its person, whose own planner writes it ends.
type authority struct {
	name           string
	passes, refuse []string
}

var (
	// The owner of the item, goal or machine in person, or their supervisor.
	ownerSide = authority{"owner-side", []string{owner, ownerL3}, []string{otherMember, otherL3, deputy, deputySession, otherRun, viewer}}
	// Owner-side, and the owner's deputy in person.
	ownerOrDeputy = authority{"owner-side or deputy", []string{owner, ownerL3, deputy}, []string{otherMember, otherL3, deputySession, otherRun, viewer}}
	// The owner with a human credential; L0 takes it with a session as well.
	ownerCredential = authority{"owner's human credential", []string{owner}, []string{ownerL3, otherMember, otherL3, deputy, deputySession, otherRun, viewer}}
	// The owner in person only.
	ownerInPerson = authority{"owner in person", []string{owner}, []string{ownerL3, ownerSession, otherMember, otherL3, deputy, deputySession, otherRun, viewer}}
	// The space owner in person only.
	spaceOwnerOnly = authority{"space owner", []string{spaceOwner}, []string{owner, ownerL3, otherMember, otherL3, deputy, deputySession, spaceOwnerSession, otherRun, viewer}}
	// The shared layer: every member and every supervisor.
	everyone = authority{"everyone", []string{otherMember, otherL3}, []string{otherRun, viewer}}
	// Every member with a human credential.
	everyPerson = authority{"every person", []string{otherMember, deputySession}, []string{otherL3, otherRun, viewer}}
	// Every member in person, never a supervisor.
	everyPersonOnly = authority{"every person in person", []string{otherMember}, []string{otherL3, deputySession, otherRun, viewer}}
	// Every member may call it, and it changes nothing of another member (checked on bob's state).
	recordOnly = authority{"record-only", []string{otherMember, otherL3}, []string{otherRun, viewer}}
	// Only the owner's node with its own credential.
	nodeProtocol = authority{"node protocol", []string{ownerNode}, []string{otherNode, owner, ownerL3, otherMember, otherL3, deputy, otherRun, viewer}}
	// Writes no ledger row: a session cookie or a read sent as POST.
	noLedger = authority{name: "no ledger write"}
)

type fields = map[string]any

// row is one write entry of the ledger. An entry with several rules has several rows.
type row struct {
	entry  string // the route pattern, or "" for local commands and authentication
	method string // the kernel method behind it
	note   string // tells rows of one entry apart
	who    authority
	setup  func(*world)
	body   func(w *world, as string) (id domain.ID, body fields)
	direct func(w *world, ctx context.Context, actor domain.Principal) error
	// reaches marks a protocol call with a shortened body: whoever passes gets beyond the authority
	// check and may then fail on the content.
	reaches bool
	// otherwise marks a refusal that is a conflict or a not-found instead of forbidden.
	otherwise bool
	// unrelayed leaves out the words of its person that a supervisor needs for a shared goal.
	unrelayed bool
	query     string               // optional query on the registered route
	check     func(*world, caller) // effect of a successful call
}

func (r row) name() string {
	return strings.TrimSpace(strings.TrimSpace(r.entry+" "+r.method) + " " + r.note)
}

// authorityTable lists every entry that writes the ledger.
//
// POST /command runs the operator commands of internal/cli as the local owner. Those with a route
// call the same kernel method as the route. The methods reached only by local commands are
// objective renumber, okr prune, repo add, repo bind, node registration, blind-sample review,
// proposal replay and side-effect resolve.
//
// Outside the API, teuet init (initialize in internal/cli/home.go), teuet ledger move --pg
// and schema migration on open in internal/cli/watch.go require host file access, not a credential.
var authorityTable = []row{
	{method: "AuthenticateToken", note: "supervisor token advances only its owner's heartbeat",
		who: authority{"own heartbeat", []string{ownerL3, otherL3}, nil},
		direct: func(w *world, ctx context.Context, actor domain.Principal) error {
			_, err := w.svc.AuthenticateToken(ctx, TokenHash(string(actor.ID)+"-"+string(actor.Kind)))
			return err
		}, check: (*world).checkHeartbeat},
	{entry: "GET /api/v1/l3/brief", method: "L3Brief", note: "record only the caller's own unread policy version",
		who: recordOnly, setup: (*world).rule, body: at("", nil), check: func(w *world, c caller) {
			w.oneEvent(domain.EventL3BriefGenerated, c.member)
		}},
	{entry: "GET /api/v1/l3/brief", method: "L3Brief", note: "another member's brief writes nothing",
		who:   authority{"space owner in person", []string{spaceOwner}, []string{spaceOwnerSession, otherMember, otherL3, deputy, otherRun, viewer}},
		setup: (*world).rule, query: "?owner=bob", body: at("", nil), check: func(w *world, _ caller) {
			if rows := w.audit(domain.EventL3BriefGenerated); len(rows) != 0 {
				w.t.Errorf("reading another member's brief recorded %v", rows)
			}
		}},

	// Goals, shared by all.
	{entry: "POST /api/v1/objectives", method: "CreateObjective", who: everyone, body: at("", fields{"title": "New", "priority": 2})},
	{entry: "POST /api/v1/objectives/{id}/priority", method: "SetObjectivePriority", who: everyone, body: at("objective", fields{"priority": 4})},
	{entry: "POST /api/v1/objectives/{id}/edit", method: "EditObjective", who: everyone, body: at("objective", fields{"title": "Renamed"})},
	{entry: "POST /api/v1/objectives/{id}/closed", method: "SetObjectiveClosed", who: everyone, body: at("empty objective", fields{"closed": true})},
	{entry: "POST /api/v1/key-results", method: "CreateKeyResult", who: everyone, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"objective_id": w.ids["objective"], "title": "New"}
	}},
	{entry: "POST /api/v1/key-results/{id}/edit", method: "EditKeyResult", who: everyone, body: at("kr", fields{"title": "Renamed"})},
	{entry: "POST /api/v1/key-results/{id}/edit", method: "EditKeyResult", note: "current value without the person's words",
		who: authority{"owner-side", []string{owner, ownerL3}, []string{otherL3, otherRun, viewer}}, unrelayed: true, body: at("kr", fields{"current_value": "3"})},
	{entry: "POST /api/v1/key-results/{id}/closed", method: "SetKeyResultClosed", who: everyone, body: at("empty kr", fields{"closed": true})},
	{entry: "POST /api/v1/key-results/{id}/closed", method: "SetKeyResultClosed", note: "without the person's words",
		who: authority{"owner-side", []string{owner, ownerL3}, []string{otherL3, otherRun, viewer}}, unrelayed: true, body: at("closed kr", fields{"closed": true, "reason": "met"})},
	{entry: "POST /api/v1/key-results/{id}/move", method: "MoveKeyResult", who: everyone, body: func(w *world, _ string) (domain.ID, fields) {
		return w.ids["kr"], fields{"objective_id": w.ids["empty objective"]}
	}},
	{entry: "POST /api/v1/okr/relayed/{id}/revert", method: "RevertRelayedGoal", who: ownerCredential, setup: (*world).relayGoal, body: at("relayed event", fields{})},

	// Items.
	{entry: "POST /api/v1/dossiers", method: "CreateDossier", note: "in another member's name",
		who:  authority{"owner-side", []string{owner, ownerL3}, []string{otherMember, deputy, deputySession, otherRun, viewer}}, // a supervisor files only for its own otherMember
		body: func(w *world, _ string) (domain.ID, fields) { return "", w.draft("bob") }},
	{entry: "POST /api/v1/dossiers", method: "CreateDossier", note: "own item after another member's", who: recordOnly,
		body: func(w *world, as string) (domain.ID, fields) {
			draft := w.draft(w.callers[as].member)
			draft["depends_on"] = []domain.ID{w.ids["open"]}
			return "", draft
		}},
	{entry: "POST /api/v1/join/trial", method: "JoinTrial", who: ownerInPerson, body: at("", fields{"node_id": "bob-node"})},
	{entry: "POST /api/v1/dossiers/{id}/dependencies", method: "SetDependencies", who: ownerSide, body: dependencies(false)},
	{entry: "POST /api/v1/dossiers/{id}/first", method: "SetFirst", who: ownerSide, body: at("open", fields{"reason": "now"})},
	{entry: "POST /api/v1/dossiers/{id}/await", method: "AwaitDossier", who: recordOnly, body: at("open", fields{})},
	{entry: "POST /api/v1/dossiers/{id}/read", method: "RecordItemRead", who: authority{recordOnly.name, []string{otherL3, deputySession}, []string{otherRun, viewer}}, body: at("open", fields{})},
	{entry: "POST /api/v1/dossiers/{id}/title", method: "RetitleDossier", who: ownerSide, body: at("open", fields{"title": "Renamed"})},
	{entry: "POST /api/v1/dossiers/{id}/move", method: "MoveDossier", who: ownerSide, body: func(w *world, _ string) (domain.ID, fields) {
		return w.ids["open"], fields{"base_rev": w.rev("open"), "kr_id": w.ids["empty kr"]}
	}},
	{entry: "POST /api/v1/dossiers/{id}/fold", method: "FoldDossier", who: ownerSide, setup: func(w *world) {
		w.ids["beside closed"] = got(w.svc.CreateDossier(w.t.Context(), w.callers[owner].principal, domain.DossierDraft{KRID: w.ids["closed kr"], Owner: "bob",
			Intent: domain.IntentDraft{Goal: "Done again"}}))(w.t).ID
	}, body: func(w *world, _ string) (domain.ID, fields) {
		return w.ids["closed"], fields{"base_rev": w.rev("closed"), "parent_id": w.ids["beside closed"]}
	}},
	{entry: "POST /api/v1/dossiers/{id}/transfer", method: "TransferDossier", who: ownerInPerson, body: at("open", fields{"to": "dave", "reason": "handover"})},
	{entry: "POST /api/v1/dossiers/{id}/reopen", method: "ReopenDossier", who: ownerOrDeputy, body: at("closed", fields{"reason": "wrong", "evidence": []string{"file.go:1"}})},
	{entry: "POST /api/v1/dossiers/{id}/close-as-right", method: "CloseAsRight", who: ownerOrDeputy, setup: func(w *world) {
		w.must("POST /api/v1/dossiers/{id}/reopen", owner, w.ids["closed"], fields{"reason": "wrong", "evidence": []string{"file.go:1"}})
	}, body: at("closed", fields{"reason": "was right", "evidence": []string{"file.go:1"}})},
	{entry: "POST /api/v1/dossiers/{id}/steer", method: "ApplySteer", who: ownerSide, body: steering("priority", fields{"priority": 3})},
	{entry: "POST /api/v1/dossiers/{id}/steer", method: "ApplySteer", note: "cap",
		who:  authority{"owner-side", []string{owner, ownerL3}, append([]string{spaceOwner}, ownerSide.refuse...)}, // not even the space owner (SPEC §2.7)
		body: steering("goal_acceptance", fields{"tokens_cap": 500000})},
	{entry: "POST /api/v1/dossiers/{id}/steer", method: "ApplySteer", note: "remark", who: recordOnly,
		body: at("live", fields{"kind": "append_only", "scope": "info", "live": true, "payload": fields{"note": "Have you seen this?"}})},
	{entry: "POST /api/v1/defects", method: "ReportDefect", who: ownerSide, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"dossier_id": w.ids["closed"], "repaired_by": w.ids["open"]}
	}},

	// Settings.
	{entry: "POST /api/v1/limits", method: "SetRunLimit", note: "key result", who: ownerSide, body: limit("kr")},
	{entry: "POST /api/v1/limits", method: "SetRunLimit", note: "machine",
		who: authority{"owner-side", []string{owner, ownerL3}, append([]string{spaceOwner}, ownerSide.refuse...)}, body: at("", fields{"scope": "node/bob-node", "max": 2})},
	{entry: "POST /api/v1/limits", method: "SetRunLimit", note: "shared key result", who: everyone, body: limit("empty kr")},
	{entry: "POST /api/v1/limits", method: "SetRunLimit", note: "pin on a shared key result",
		who: everyone, check: (*world).checkPin, body: func(w *world, _ string) (domain.ID, fields) {
			return "", fields{"scope": w.ids["empty kr"], "max": 2, "pin": true}
		}},
	{entry: "POST /api/v1/l2", method: "SwitchL2", note: "item", who: ownerSide, body: l2Off("open")},
	{entry: "POST /api/v1/l2", method: "SwitchL2", note: "key result", who: ownerSide, body: l2Off("kr")},
	{entry: "POST /api/v1/budget", method: "SetRollingCap", who: spaceOwnerOnly, body: at("", fields{"daily_cap_usd": 5})},
	{entry: "POST /api/v1/budget", method: "SetRollingCap", note: "key result", who: ownerCredential, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"scope": "kr:" + w.ids["kr"], "daily_cap_usd": 5}
	}},
	{entry: "POST /api/v1/autonomy", method: "SetAutonomy", who: spaceOwnerOnly, reaches: true, body: at("", fields{})},

	// Verdicts, questions and findings.
	{entry: "POST /api/v1/verdicts", method: "RecordVerdict", who: ownerOrDeputy, body: (*world).verdict},
	{entry: "POST /api/v1/verdicts/{id}/deny", method: "DenyVerdict", who: ownerCredential, setup: (*world).relayVerdict, body: at("verdict", fields{"reason": "never said"})},
	{entry: "POST /api/v1/asks", method: "OpenAsk", who: ownerSide, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"kind": "product_tradeoff", "dossier_ids": []domain.ID{w.ids["open"]}, "question": "Which?", "options": []string{"a", "b"}, "timeout_default": "park"}
	}},
	{entry: "POST /api/v1/asks", method: "OpenAsk", note: "without an item",
		who: authority{"own question", []string{owner, ownerL3, ownerSession, deputy, deputySession, otherMember, otherL3, spaceOwner, spaceOwnerSession},
			[]string{ownerNode, otherNode, otherRun, viewer}},
		body: at("", fields{"kind": "product_tradeoff", "question": "Which?", "options": []string{"a", "b"}})},
	{entry: "POST /api/v1/asks", method: "OpenAsk", note: "work request", who: recordOnly, body: at("", fields{"addressee": "bob", "work": fields{"goal": "Please build it", "title": "Build it"}})},
	{entry: "POST /api/v1/asks/{id}/answer", method: "AnswerAsk",
		who: authority{"addressee", []string{owner}, []string{otherMember, otherL3, deputy, deputySession, otherRun, viewer}}, setup: (*world).ask, body: at("ask", fields{"option": "a"})},
	{entry: "POST /api/v1/asks/{id}/withdraw", method: "WithdrawAsk", who: ownerCredential, setup: (*world).ask, body: at("ask", nil)},
	{entry: "POST /api/v1/asks/{id}/withdraw", method: "WithdrawAsk", note: "opener of a question addressed to another member",
		who: authority{"opener", []string{owner}, nil}, setup: (*world).askDave, body: at("ask", nil)},
	{entry: "POST /api/v1/asks/{id}/withdraw", method: "WithdrawAsk", note: "human addressee on another member's item applies the timeout default",
		who:   authority{"addressee", []string{otherMember}, []string{otherL3, ownerL3, deputy, deputySession, otherRun, viewer}},
		setup: (*world).askDave, body: at("ask", nil), check: func(w *world, c caller) {
			ev := w.oneEvent(domain.EventAskTimedOut, w.ids["ask"])
			ask := got(w.svc.Ask(w.t.Context(), w.ids["ask"]))(w.t)
			d := got(w.svc.Dossier(w.t.Context(), w.ids["open"]))(w.t)
			if ev.Actor != c.principal || ev.Detail.ReasonCode != string(domain.TimeoutKeepWaiting) ||
				ask.State != domain.AskTimedOut || d.State != domain.DossierOpen || d.WaitingOn != domain.WaitHuman {
				w.t.Errorf("want addressee timeout that keeps the item waiting, got actor %v, ask %s, item %s/%s", ev.Actor, ask.State, d.State, d.WaitingOn)
			}
		}},
	{entry: "POST /api/v1/alerts/{id}/answer", method: "AnswerAlert", who: ownerSide, setup: (*world).alert, body: at("alert", fields{"option": "accepted", "reason": "known"})},
	{entry: "POST /api/v1/findings/{id}/decide", method: "DecideFinding", who: ownerOrDeputy, setup: (*world).finding, body: at("finding", fields{"action": "acknowledged"})},
	{method: "ReviewBlindSample", note: "that reopens", who: authority{ownerOrDeputy.name, []string{owner, deputy}, []string{otherMember, otherL3, deputySession, otherRun, viewer}},
		setup: (*world).sample, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
			_, err := w.svc.ReviewBlindSample(ctx, actor, kernel.ReviewBlindSampleRequest{SampleID: "sample", Result: domain.BlindSampleMissedDrift,
				MissedCategory: ptr(domain.AuditIntentDeviation), Notes: "Wrong", EvidenceRefs: []string{"x"}, StillOnTarget: true})
			return err
		}},
	{method: "ReviewBlindSample", note: "clean", who: authority{recordOnly.name, []string{otherMember}, []string{otherL3, otherRun, viewer}},
		setup: (*world).sample, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
			_, err := w.svc.ReviewBlindSample(ctx, actor, kernel.ReviewBlindSampleRequest{SampleID: "sample", Result: domain.BlindSampleReviewedClean})
			return err
		}},

	// Rules, proposals and the space page, shared by all except the words of a person.
	{entry: "POST /api/v1/proposals", method: "SubmitProposal", who: everyone, reaches: true, body: (*world).proposalDraft},
	{entry: "POST /api/v1/proposals/{id}/approve", method: "ApproveProposal", who: everyPersonOnly, setup: (*world).proposal, body: at("proposal", fields{})},
	{entry: "POST /api/v1/proposals/{id}/reject", method: "RejectProposal", who: everyone, setup: (*world).proposal, body: at("proposal", fields{"reason": "no"})},
	{method: "RunProposalReplay", who: everyone, setup: (*world).proposal, reaches: true, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.RunProposalReplay(ctx, actor, w.ids["proposal"])
		return err
	}},
	{entry: "POST /api/v1/genome/rollback", method: "RollbackGenome", who: everyPersonOnly, setup: (*world).rule, body: at("", fields{"track": "policy_pack"})},
	{entry: "POST /api/v1/rules", method: "AddRule", who: everyone, body: at("", fields{"text": "Name the cause", "role": "worker", "why": "twice"})},
	{entry: "POST /api/v1/rules/{id}/decide", method: "DecideRule", who: ownerSide, setup: (*world).rule, otherwise: true, body: at("rule", fields{"keep": false, "reason": "done"})},
	{entry: "POST /api/v1/rules/{id}/again", method: "RepeatRule", who: everyone, setup: (*world).rule, body: func(w *world, _ string) (domain.ID, fields) {
		return w.ids["rule"], fields{"dossier_id": w.ids["open"]}
	}},
	{entry: "POST /api/v1/eval-cases", method: "AddEvalCase", who: everyPersonOnly, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"dossier_id": w.ids["closed"], "source": "correction", "category": "execution_defect", "description": "missed"}
	}},
	{entry: "POST /api/v1/known", method: "KnownMutate", who: everyone, body: func(w *world, as string) (domain.ID, fields) {
		body := fields{"action": "add", "expected_version": 0, "text": "The build is green", "dossier_id": w.ids["open"]}
		if w.callers[as].principal.Kind == domain.PrincipalL3 {
			body["source"] = "supervisor"
			return "", body
		}
		return "", body
	}},
	{entry: "POST /api/v1/branch-checks", method: "ReportBranchChecks", note: "owner may send the landing back",
		who: authority{"owner-side", ownerSide.passes, nil}, setup: (*world).landing, body: failedBranch,
		check: func(w *world, _ caller) {
			d := got(w.svc.Dossier(w.t.Context(), w.ids["closed"]))(w.t)
			if d.State != domain.DossierRunning {
				w.t.Errorf("owner's failure left the item %s, want it reopened", d.State)
			}
		}},
	{entry: "POST /api/v1/branch-checks", method: "ReportBranchChecks", note: "another member's failure is held for the reporter only",
		who: recordOnly, setup: (*world).landing, body: failedBranch, check: (*world).checkHeldReport},

	// Machines.
	{entry: "POST /api/v1/nodes/retire", method: "RetireNode", // a machine that never reported counts as lost (SPEC §8.3)
		who: authority{"owner's human credential, or the space owner for a lost machine", []string{owner, spaceOwner},
			append([]string{spaceOwnerSession}, ownerCredential.refuse...)}, body: at("", fields{"node_id": "bob-node", "reason": "old"})},
	{entry: "POST /api/v1/nodes/serve-team", method: "ServeTeam", who: ownerInPerson, body: at("", fields{"node_id": "bob-node", "on": true})},
	{method: "RegisterNode", who: ownerCredential, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.RegisterNode(ctx, actor, kernel.RegisterNodeRequest{ID: "bob-second", Owner: "bob", TokenHash: TokenHash("bob-second")})
		return err
	}},
	{method: "RegisterRepository", who: everyPerson, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.RegisterRepository(ctx, actor, "/srv/project")
		return err
	}},
	{method: "RegisterRepositoryWithOptions", who: everyPerson, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.RegisterRepositoryWithOptions(ctx, actor, work.RegisterRequest{Root: "/srv/project", All: true})
		return err
	}},
	{method: "BindRef", who: ownerCredential, reaches: true, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.BindRef(ctx, actor, work.BindRequest{DossierID: w.ids["open"], RepoID: "none", Ref: "refs/heads/topic"})
		return err
	}},

	// A member's supervisor, journal and words.
	{entry: "POST /api/v1/l3/switch", method: "SwitchL3", note: "own selection", who: everyPersonOnly, body: at("", fields{"mode": "paused", "expected_epoch": 0})},
	{entry: "POST /api/v1/l3/renew", method: "RenewL3", note: "own lease", who: authority{recordOnly.name, []string{deputySession}, []string{otherRun, viewer}}, body: at("", fields{})},
	{entry: "POST /api/v1/l3/journal", method: "L3JournalSet", who: ownerSide, body: at("", fields{"owner": "bob", "content": "Next steps", "expected_version": 0})},
	{entry: "POST /api/v1/l3/say", method: "SayToSupervisor", who: recordOnly, body: at("", fields{"to": "bob", "text": "Please look"})},
	{entry: "POST /api/v1/l3/say", method: "SayToSupervisor", note: "close", who: ownerSide, setup: func(w *world) {
		w.must("POST /api/v1/l3/say", otherMember, "", fields{"to": "bob", "text": "Please look"})
	}, body: at("", fields{"to": "bob", "close": "say-1", "text": "done"})},

	// Credentials and members.
	{entry: "POST /api/v1/tokens", method: "IssueToken", who: ownerCredential, body: token("l3", "bob", "bob")},
	{entry: "POST /api/v1/tokens", method: "IssueToken", note: "machine", who: ownerCredential, body: token("node", "bob-node", "bob")},
	{entry: "POST /api/v1/tokens", method: "IssueToken", note: "viewer in a member's name",
		who: authority{"owner or space owner", []string{owner, spaceOwner}, append([]string{spaceOwnerSession}, ownerCredential.refuse...)}, body: token("viewer", "bob", "bob")},
	{entry: "POST /api/v1/tokens", method: "IssueToken", note: "supervisor in a free name", who: spaceOwnerOnly, body: token("l3", "erin", "erin")},
	{entry: "POST /api/v1/tokens", method: "IssueToken", note: "viewer in a free name", who: spaceOwnerOnly, body: token("viewer", "erin", "erin")},
	{entry: "POST /api/v1/tokens", method: "IssueToken", note: "run", who: authority{"nobody", nil, []string{owner, spaceOwner, otherMember, otherL3, otherRun, viewer}},
		body: func(w *world, _ string) (domain.ID, fields) {
			_, body := token("run", string(w.ids["live run"]), "bob")(w, "")
			body["scope"] = fields{"run_id": w.ids["live run"], "dossier_id": w.ids["live"], "lease_epoch": 1}
			return "", body
		}},
	{entry: "POST /api/v1/tokens/{id}/revoke", method: "RevokeToken", who: everyPerson, body: at("bob's token", nil)}, // a team can shut out a stolen credential (SPEC §9.2)
	{entry: "POST /api/v1/invites", method: "Invite", who: authority{everyone.name, everyone.passes, append([]string{deputySession}, everyone.refuse...)},
		body: at("", fields{"member_id": "erin", "token_hash": TokenHash("erin-invitation")})},
	{entry: "POST /api/v1/invites/revoke", method: "RevokeInvites", who: ownerSide, setup: invited(owner), otherwise: true, body: at("", fields{"member_id": "erin"})},
	{entry: "POST /api/v1/members/profile", method: "UpsertMember", who: ownerCredential, body: at("", fields{"member_id": "bob", "timezone": "UTC", "deputy_id": "dave"})},
	{entry: "POST /api/v1/members/profile", method: "UpsertMember", note: "free name", who: spaceOwnerOnly, body: at("", fields{"member_id": "erin", "timezone": "UTC"})},
	{entry: "POST /api/v1/members/profile", method: "UpsertMember", note: "name invited by the owner",
		who: authority{"inviter or space owner", []string{owner, spaceOwner}, ownerCredential.refuse}, setup: invited(owner), body: at("", fields{"member_id": "erin", "timezone": "UTC"})},
	{entry: "POST /api/v1/grants", method: "CreateGrant", note: "own items", who: everyPersonOnly, body: at("", fields{"grantee_id": "dave", "scope": "acceptance"})},
	{entry: "POST /api/v1/grants/{id}/revoke", method: "RevokeGrant", who: ownerInPerson, body: at("grant", nil)},
	{entry: "POST /api/v1/join", method: "Join", who: ownerCredential, body: at("", fields{"member_id": "bob", "human_token_hash": TokenHash("bob-again")})},

	// The node and run protocol.
	{entry: "POST /node/pull-lease", method: "PullLease", who: nodeProtocol, body: at("", fields{"node_id": "bob-node"})},
	{entry: "POST /node/host-l3", method: "RequestHostL3", who: nodeProtocol, reaches: true, setup: func(w *world) {
		w.must("POST /node/heartbeat", ownerNode, "", fields{"node_id": "bob-node", "instance": "i", "host_runtime": "local", "hosting": true})
		w.must("POST /node/heartbeat", otherNode, "", fields{"node_id": "dave-node", "instance": "i", "host_runtime": "local", "hosting": true})
	}, body: func(w *world, as string) (domain.ID, fields) { // each node asks for bob's session with its own name
		return "", fields{"member_id": "bob", "runtime": "local", "instance": "i", "acquire": true, "proof_hash": TokenHash("host")}
	}},
	{entry: "POST /node/heartbeat", method: "Heartbeat", who: nodeProtocol, body: at("", fields{"node_id": "bob-node"})},
	{entry: "POST /node/live-messages", method: "LiveMessages", who: nodeProtocol, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"start": fields{"run_id": w.ids["live run"], "lease_epoch": 1}}
	}},
	{entry: "POST /node/sync-runtimes", method: "SyncNodeDeclaration", who: nodeProtocol, body: at("", fields{"node_id": "bob-node", "runtimes": []string{"other"}, "repos": []string{}})},
	{entry: "POST /node/report-probe", method: "ReportProbe", who: nodeProtocol, body: at("", fields{"node_id": "bob-node", "pool_id": "pool", "runtime": "local", "ok": true})},
	{entry: "POST /node/report-login-challenge", method: "ReportLoginChallenge", who: nodeProtocol, body: at("", fields{
		"node_id": "bob-node", "pool_id": "pool", "device_url": "https://example.invalid/device", "expires_at": testTime.Add(time.Hour),
	})},
	{entry: "POST /node/receipt", method: "RecordReceipt", who: nodeProtocol, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"run_id": w.ids["live run"], "lease_epoch": 1, "outcome": "failed", "error_class": "environment"}
	}},
	{entry: "POST /node/check-side-effect", method: "CheckSideEffect", who: nodeProtocol, reaches: true, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"dossier_id": w.ids["live"], "run_id": w.ids["live run"], "lease_epoch": 1, "intent_rev": 1, "action": "push", "target": "refs/heads/topic"}
	}},
	{entry: "POST /node/record-side-effect", method: "RecordSideEffect", who: nodeProtocol, reaches: true, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"run_id": w.ids["live run"], "op_id": TokenHash("op"), "lease_epoch": 1, "state": "committed"}
	}},
	{entry: "POST /node/resolve-side-effect", method: "ResolveSideEffect", who: nodeProtocol, setup: (*world).unknownEffect, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"op_id": w.ids["op"], "run_id": w.ids["live run"], "state": "fence_rejected"}
	}},
	{method: "ResolveSideEffect", note: "by a person", who: authority{ownerCredential.name, []string{owner}, append([]string{spaceOwner}, ownerCredential.refuse...)},
		setup: (*world).unknownEffect, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
			_, err := w.svc.ResolveSideEffect(ctx, actor, kernel.ResolveSideEffectRequest{OpID: domain.Hash(w.ids["op"]), State: domain.SideEffectFenceRejected})
			return err
		}},
	{entry: "POST /node/coordinator-decision", method: "ApplyCoordinatorDecision", who: nodeProtocol, reaches: true, setup: leased(domain.RunCoordinator), body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"run_id": w.ids["leased"], "lease_epoch": 1, "decision": fields{"dossier_id": w.ids["live"], "decision": "no_action", "base_rev": 1}}
	}},
	{entry: "POST /node/audit-findings", method: "SubmitAuditFindings", who: nodeProtocol, reaches: true, setup: leased(domain.RunAuditor), body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"run_id": w.ids["leased"], "lease_epoch": 1, "findings": []fields{}}
	}},
	{entry: "POST /node/proposal", method: "SubmitProposal", who: nodeProtocol, reaches: true, setup: leased(domain.RunProposer), body: func(w *world, _ string) (domain.ID, fields) {
		_, body := w.proposalDraft("")
		body["run_id"], body["lease_epoch"] = w.ids["leased"], 1
		return "", body
	}},
	{entry: "POST /node/shadow-result", method: "RecordShadowResult", who: nodeProtocol, reaches: true, body: func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"run_id": w.ids["live run"], "lease_epoch": 1, "result": fields{}}
	}},
	{entry: "POST /deadman/alert", method: "RecordDeadmanAlert", note: "to another member",
		who:  authority{"addressee", []string{owner, ownerNode}, []string{otherMember, otherNode, otherL3, deputy, deputySession, spaceOwner, otherRun, viewer}},
		body: at("", fields{"period_key": "2026-01-01", "addressee": "bob", "message": "No digest"})},
	{entry: "POST /deadman/alert", method: "RecordDeadmanAlert", note: "to oneself", who: authority{recordOnly.name, []string{otherMember, otherNode}, []string{otherL3, otherRun, viewer}},
		body: at("", fields{"period_key": "2026-01-01", "message": "No digest"})},

	// The housekeeping of goals, by local command.
	{method: "RenumberObjectives", who: everyPerson, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		return w.svc.RenumberObjectives(ctx, actor)
	}},
	{method: "OKRPrune", note: "with a cancelled item", who: ownerSide, setup: (*world).cancelled, direct: func(w *world, ctx context.Context, actor domain.Principal) error {
		_, err := w.svc.OKRPrune(ctx, actor, true)
		return err
	}},
	{entry: "POST /command", note: "as the local owner; see above", who: noLedger},

	{entry: "POST /api/v1/auth/session", who: noLedger},
	{entry: "DELETE /api/v1/auth/session", who: noLedger},
	{entry: "POST /api/v1/auth/demo", who: noLedger},
	{entry: "POST /api/v1/cas/presign", who: noLedger},
	// TestSignedCASUploadAuditsScanRejection exercises the signed URL without a principal.
	{entry: "PUT /api/v1/cas/objects/{sha256}", method: "RecordArtifactScanBlocked", note: "L0 records a blocked scan",
		who: authority{name: "signed URL, no principal"}},
	{entry: "POST /node/repositories", who: noLedger},
	{entry: "POST /node/shared-repositories", who: noLedger},
	{entry: "POST /node/match-repository", who: noLedger},
	{entry: "POST /node/terminal-dossiers", who: noLedger},
	{entry: "POST /deadman/digests", who: noLedger},
	{entry: "POST /deadman/notifier-status", who: noLedger},
	// Proxies to a registered team extension; writes no ledger row.
	{entry: "POST /x/", who: noLedger},
	{entry: "PUT /x/", who: noLedger},
	{entry: "PATCH /x/", who: noLedger},
	{entry: "DELETE /x/", who: noLedger},
}

// Each exception names the effect already covered elsewhere or the reason no caller is checked.
var authorityExceptions = map[string]string{
	"StartLeases": "the server before accepting requests as leader",
	"Ingest":      "the observer inside the server", "Sweep": "the timer inside the server",
	"ActionResult": "reads the caller's own action", "Invites": "reads the caller's own invitations",
	"GET /api/v1/l3/wait":              "rechecks the token during the wait, covered by AuthenticateToken",
	"GET /api/v1/events/stream":        "rechecks the token during the stream, covered by AuthenticateToken",
	"GET /api/v1/cas/objects/{sha256}": "casObject records blocked scans only on PUT",
}

// TestEveryWriteEntryIsInTheAuthorityTable fails for a route or kernel method that nobody has
// given a rule.
func TestEveryWriteEntryIsInTheAuthorityTable(t *testing.T) {
	writers := sourceFunctions(t, "../kernel").ledgerWriters(t, reflect.TypeFor[kernel.Service]())
	gets := sourceFunctions(t, ".").getWrites(writers)
	entries, methods := map[string]bool{}, map[string]bool{}
	for _, r := range authorityTable {
		entries[r.entry], methods[r.method] = true, true
	}
	registered := map[string]bool{"": true}
	local := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	for _, cfg := range []Config{
		{Service: newTestKernel(), LocalOwner: &local, LocalCommand: http.NotFoundHandler()},
		{Service: newTestKernel(), SigningSecret: []byte("demo-signing-secret"), Demo: true},
	} {
		for _, transport := range []TransportKind{TransportUnix, TransportHTTP} {
			for _, rec := range *newTestServer(t, cfg).routes(transport).registered {
				registered[rec.pattern] = true
				if entries[rec.pattern] || authorityExceptions[rec.pattern] != "" {
					continue
				}
				if strings.HasPrefix(rec.pattern, "GET ") {
					writes, ok := gets[rec.pattern]
					if !ok {
						t.Errorf("cannot inspect handler for %s", rec.pattern)
						continue
					}
					if !writes {
						continue
					}
				}
				t.Errorf("%s is not in authorityTable: add a row that says who may call it", rec.pattern)
			}
		}
	}
	for entry := range entries {
		if !registered[entry] {
			t.Errorf("authorityTable lists %s, which is not registered", entry)
		}
	}
	for _, iface := range []reflect.Type{reflect.TypeFor[kernel.Commands](), reflect.TypeFor[kernel.Queries]()} {
		for i := range iface.NumMethod() {
			name := iface.Method(i).Name
			if iface == reflect.TypeFor[kernel.Queries]() && !writers[name] {
				continue
			}
			if !methods[name] && authorityExceptions[name] == "" {
				t.Errorf("%s.%s is not in authorityTable: add a row that says who may call it", iface, name)
			}
		}
	}
}

// TestAuthorityTable tries every row as everybody: a refusal is forbidden and writes nothing, and
// nobody entitled is refused.
func TestAuthorityTable(t *testing.T) {
	seed := newSeed(t)
	for _, r := range authorityTable {
		if len(r.who.passes) == 0 && len(r.who.refuse) == 0 {
			continue
		}
		t.Run(r.name(), func(t *testing.T) {
			t.Parallel()
			w := seed.world(t, r)
			for _, as := range r.who.refuse {
				w.actAs(as)
				before := w.events()
				err := w.call(r, as)
				after := w.events()
				refused := errors.Is(err, kernel.ErrForbidden) || r.otherwise && err != nil
				if !refused || after != before {
					t.Errorf("%s (%s): err %v and %d new events, want a refusal that writes nothing", as, r.who.name, err, after-before)
					w = seed.world(t, r)
				}
			}
			for _, as := range r.who.passes {
				w := seed.world(t, r)
				w.actAs(as)
				before := w.stateOfBob()
				err := w.call(r, as)
				if err != nil && (!r.reaches || errors.Is(err, kernel.ErrForbidden)) {
					t.Errorf("%s (%s): %v, want it to pass", as, r.who.name, err)
				}
				if err == nil && r.check != nil {
					r.check(w, w.callers[as])
				}
				if r.who.name == recordOnly.name && w.stateOfBob() != before {
					t.Errorf("%s changed the state of bob:\n%s\n%s", as, before, w.stateOfBob())
				}
			}
		})
	}
}

// told is a response that ends its request once it holds the words, as the event stream never ends.
type told struct {
	*httptest.ResponseRecorder
	end context.CancelFunc
}

func (r told) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(domain.EventSupervisorTold)) {
		defer r.end()
	}
	return r.ResponseRecorder.Write(p)
}

func (r told) WriteString(s string) (int, error) { return r.Write([]byte(s)) }

// TestWordsToASupervisorAreReadOnlyByItsSide reads every GET entry as everybody after bob told his
// supervisor a path in every form a person writes one.
func TestWordsToASupervisorAreReadOnlyByItsSide(t *testing.T) {
	const (
		path, hidden        = "/home/bob/notes/plan-b.md", "[REDACTED_PATH]"
		forms               = " \n\tRead PATH first, `PATH` or file://PATH or file://localhostPATH, _PATH_ **PATH**, (PATH) [PATH] 请看PATH 路径：PATH 在，PATH a|PATH \n\n"
		spaceOwnerL3        = "space owner's supervisor"
		requested, inPerson = "/srv/alice/request.md", "/srv/alice/in-person.md"
		sessionPath         = "/srv/alice/session.md"
	)
	quoted := func(text string) string { return strings.Trim(string(got(json.Marshal(text))(t)), `"`) }
	said := strings.ReplaceAll(forms, "PATH", path)
	redacted := quoted(" \n\tRead " + hidden + " first, `" + hidden + "` or file://" + hidden + " or file://localhost" + hidden + ", _" + hidden + " **" + hidden)
	w := newSeed(t).world(t, row{})
	alice := w.callers[spaceOwner]
	w.callers[spaceOwnerL3] = caller{principal: domain.Principal{ID: alice.member, Kind: domain.PrincipalL3}, member: alice.member, token: "alice-l3"}
	w.must("POST /api/v1/l3/say", owner, "", fields{"to": "bob", "text": said})
	w.must("POST /api/v1/l3/say", spaceOwnerL3, "", fields{"to": "bob", "text": "See " + requested})
	w.must("POST /api/v1/l3/say", spaceOwner, "", fields{"to": "bob", "text": "See " + inPerson})
	for as, c := range w.callers {
		if c.member != "bob" {
			w.actAs(as)
		}
	}
	w.must("POST /api/v1/l3/say", spaceOwnerSession, "", fields{"to": "bob", "text": "See " + sessionPath})
	read := func(entry, query, as string) string {
		ctx, end := context.WithCancel(t.Context())
		defer end()
		_, route, _ := strings.Cut(entry, " ")
		req := httptest.NewRequestWithContext(ctx, "GET", wildcardSegment.ReplaceAllString(route, string(w.ids["open"]))+query, nil)
		req.Header.Set("Authorization", "Bearer "+w.callers[as].token)
		if w.callers[as].session {
			req.Header.Set(L3SessionHeader, "1."+browserTestProof)
		}
		res := told{httptest.NewRecorder(), end}
		w.h.ServeHTTP(res, req)
		return res.Body.String()
	}
	for _, as := range []string{owner, ownerL3} {
		for _, entry := range []string{"GET /api/v1/l3/brief", "GET /api/v1/l3/wait"} {
			if body := read(entry, "", as); !strings.Contains(body, `"`+quoted(said)+`"`) {
				t.Errorf("%s: %s lacks the words as said: %s", as, entry, body)
			}
		}
	}
	shown := map[string]bool{} // who reads the words redacted, and where
	for as, c := range w.callers {
		if c.member == "bob" {
			continue
		}
		for _, rec := range *newTestServer(t, Config{Service: w.svc}).routes(TransportHTTP).registered {
			if !strings.HasPrefix(rec.pattern, "GET ") {
				continue
			}
			for _, query := range []string{"", "?owner=bob"} {
				if rec.pattern == "GET /api/v1/l3/wait" && query == "" {
					continue // waits for news of their own, and there is none
				}
				body := read(rec.pattern, query, as)
				for _, private := range []string{path, requested, sessionPath} {
					if at := strings.Index(body, private); at >= 0 {
						t.Errorf("%s reads a path at %s%s: %q", as, rec.pattern, query, body[max(0, at-20):at+len(private)])
					}
				}
				if strings.Contains(body, redacted) {
					shown[as+" "+rec.pattern] = true
				}
			}
		}
	}
	if body := read("GET /api/v1/l3/brief", "?owner=bob", spaceOwner); !strings.Contains(body, inPerson) {
		t.Errorf("the space owner does not read their own words as said: %s", body)
	}
	for _, want := range []string{
		otherMember + " GET /api/v1/audit", otherL3 + " GET /api/v1/events", otherMember + " GET /api/v1/events/stream",
		viewer + " GET /api/v1/events/stream", spaceOwner + " GET /api/v1/l3/brief",
	} {
		if !shown[want] {
			t.Errorf("%s does not show the words redacted", want)
		}
	}
}

// TestLocalCommandsRunAsTheLocalOwner covers POST /command, whose handler is in internal/cli.
func TestLocalCommandsRunAsTheLocalOwner(t *testing.T) {
	w := newSeed(t).world(t, row{})
	local := w.callers[spaceOwner].principal
	reached := 0
	h := newTestServer(t, Config{Service: w.svc, LocalOwner: &local, LocalCommand: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ })}).Handler(TransportUnix)
	for as, c := range w.callers {
		if res := hit(h, "POST", "/command", c.token, "{}"); as != spaceOwner && as != spaceOwnerSession && res.Code != http.StatusForbidden {
			t.Errorf("%s: POST /command = %d, want 403", as, res.Code)
		}
	}
	reached = 0
	if hit(h, "POST", "/command", "", "{}"); reached != 1 {
		t.Error("the local owner does not reach the local commands")
	}
}

// TestSpaceOwnerSettingStaysOnTheItem pins what holds today: SPEC §7.3 keeps what a person set for
// that person, so the item's owner cannot lift what the space owner set on their item. Whether the
// item's owner should be able to is a pending decision of the owner of this project.
func TestSpaceOwnerSettingStaysOnTheItem(t *testing.T) {
	seed := newSeed(t)
	for _, r := range []row{
		{entry: "POST /api/v1/dossiers/{id}/dependencies", body: dependencies(false)},
		{entry: "POST /api/v1/dossiers/{id}/first", body: at("open", fields{"reason": "now"})},
		{entry: "POST /api/v1/l2", body: l2Off("open")},
	} {
		w := seed.world(t, r)
		if err := w.call(r, spaceOwner); err != nil {
			t.Fatalf("%s by the space owner: %v", r.entry, err)
		}
		if strings.HasSuffix(r.entry, "dependencies") {
			r.body = dependencies(true)
		}
		if err := w.call(r, owner); err == nil || !strings.Contains(err.Error(), "set this at") {
			t.Errorf("%s by the item's owner afterwards: %v, want that the setting stays", r.entry, err)
		}
	}
}

// Bodies. A supervisor adds the words of its person, which the verifier of the fixture accepts.

func at(name string, body fields) func(*world, string) (domain.ID, fields) {
	return func(w *world, _ string) (domain.ID, fields) { return w.ids[name], body }
}

func dependencies(none bool) func(*world, string) (domain.ID, fields) {
	return func(w *world, _ string) (domain.ID, fields) {
		after := []domain.ID{w.ids["dave's item"]}
		if none {
			after = []domain.ID{}
		}
		return w.ids["open"], fields{"base_rev": w.rev("open"), "dependencies": after}
	}
}

func steering(scope string, payload fields) func(*world, string) (domain.ID, fields) {
	return func(w *world, _ string) (domain.ID, fields) {
		return w.ids["open"], fields{"kind": "state_mutating", "scope": scope, "base_rev": w.rev("open"), "payload": payload}
	}
}

var failedBranch = at("", fields{
	"repo_id": "repo", "commit": landedOID, "result": "fail", "failed_checks": []fields{{"name": "ci", "summary": "red"}},
})

func limit(name string) func(*world, string) (domain.ID, fields) {
	return func(w *world, _ string) (domain.ID, fields) { return "", fields{"scope": w.ids[name], "max": 2} }
}

func l2Off(name string) func(*world, string) (domain.ID, fields) {
	return func(w *world, _ string) (domain.ID, fields) {
		return "", fields{"scope": w.ids[name], "on": false, "reason": "mine"}
	}
}

func token(kind, id, of string) func(*world, string) (domain.ID, fields) {
	return func(*world, string) (domain.ID, fields) {
		return "", fields{"principal": fields{"id": id, "kind": kind}, "owner": of, "token_hash": TokenHash("new-" + kind + id)}
	}
}

func invited(by string) func(*world) {
	return func(w *world) {
		w.must("POST /api/v1/invites", by, "", fields{"member_id": "erin", "token_hash": TokenHash("erin-invitation")})
	}
}

func leased(role domain.RunRole) func(*world) {
	return func(w *world) { w.ids["leased"] = w.run("live", role, "bob-node").ID }
}

func (w *world) withWords(entry, as string, body fields) fields {
	c := w.callers[as]
	if c.principal.Kind != domain.PrincipalL3 || entry == "POST /api/v1/invites/revoke" || !slices.ContainsFunc(goalEntries, func(prefix string) bool { return strings.HasPrefix(entry, prefix) }) {
		return body
	}
	out := fields{"on_behalf_of": c.member, "source_msg_id": "msg-1", "quote": "invite erin, and do the rest"}
	for k, v := range body {
		out[k] = v
	}
	return out
}

// goalEntries take the words of a person from a supervisor.
var goalEntries = []string{"POST /api/v1/objectives", "POST /api/v1/key-results", "POST /api/v1/rules", "POST /api/v1/invites"}

// The ledger of the table.

type caller struct {
	principal domain.Principal
	member    domain.ID
	token     string
	session   bool
}

func callers(runID domain.ID) map[string]caller {
	person := func(id domain.ID) caller {
		return caller{domain.Principal{ID: id, Kind: domain.PrincipalHuman}, id, string(id) + "-human", false}
	}
	session := func(id domain.ID) caller { c := person(id); c.session = true; return c }
	of := func(kind domain.PrincipalKind, id, member domain.ID) caller {
		return caller{domain.Principal{ID: id, Kind: kind}, member, string(id) + "-" + string(kind), false}
	}
	return map[string]caller{
		owner: person("bob"), ownerL3: of(domain.PrincipalL3, "bob", "bob"), ownerSession: session("bob"), ownerNode: of(domain.PrincipalNode, "bob-node", "bob"),
		deputy: person("carol"), deputySession: session("carol"),
		otherMember: person("dave"), otherL3: of(domain.PrincipalL3, "dave", "dave"), otherNode: of(domain.PrincipalNode, "dave-node", "dave"), otherRun: of(domain.PrincipalRun, runID, "dave"),
		spaceOwner: person("alice"), spaceOwnerSession: session("alice"),
		viewer: of(domain.PrincipalViewer, "lobby", "lobby"),
	}
}

// seed is one ledger that every row starts from with a copy of its own.
type seed struct {
	ledger []byte
	ids    map[string]domain.ID
}

type world struct {
	*baselineFixture
	h       http.Handler
	ids     map[string]domain.ID
	callers map[string]caller
	close   func() error
}

func openWorld(t *testing.T, path, idPrefix string) *world {
	t.Helper()
	db, err := store.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	n := 0
	ids := testIDs(func() domain.ID { n++; return domain.ID(fmt.Sprintf("%s-%04d", idPrefix, n)) })
	svc := kernel.New(db, testClock(func() time.Time { return testTime }), ids, kernel.Config{
		VerifyMessage: func(context.Context, domain.ID, string, string, time.Time) (bool, error) { return true, nil },
	}, steer.New(ids), work.New(ids))
	return &world{baselineFixture: &baselineFixture{t: t, db: db, svc: svc, path: path}, ids: map[string]domain.ID{}, close: db.Close,
		h: newTestServer(t, Config{Service: svc}).Handler(TransportHTTP)}
}

func newSeed(t *testing.T) seed {
	t.Helper()
	ctx := t.Context()
	w := openWorld(t, filepath.Join(t.TempDir(), "seed.sqlite"), "seed")
	w.callers = callers("")
	for _, name := range []string{spaceOwner, owner, deputy, otherMember} {
		c := w.callers[name]
		for _, kind := range []domain.PrincipalKind{domain.PrincipalHuman, domain.PrincipalL3} {
			tok := got(w.svc.IssueToken(ctx, c.principal, kernel.IssueTokenRequest{Principal: domain.Principal{ID: c.member, Kind: kind}, Owner: c.member, TokenHash: TokenHash(string(c.member) + "-" + string(kind))}))(t)
			if name == owner && kind == domain.PrincipalL3 {
				w.ids["bob's token"] = tok.ID
			}
		}
		profile := kernel.UpsertMemberRequest{MemberID: c.member, Timezone: "UTC"}
		if name == owner {
			profile.DeputyID = ptr(domain.ID("carol"))
		}
		got(w.svc.UpsertMember(ctx, c.principal, profile))(t)
		if name == owner || name == otherMember {
			id := c.member + "-node"
			got(w.svc.RegisterNode(ctx, c.principal, kernel.RegisterNodeRequest{ID: id, TokenHash: TokenHash(string(id) + "-node"), Runtimes: []string{"local"}}))(t)
		}
	}
	alice, bob, dave := w.callers[spaceOwner].principal, w.callers[owner].principal, w.callers[otherMember].principal
	got(w.svc.IssueToken(ctx, alice, kernel.IssueTokenRequest{Principal: w.callers[viewer].principal, Owner: "lobby", TokenHash: TokenHash("lobby-viewer")}))(t)

	w.ids["objective"] = got(w.svc.CreateObjective(ctx, alice, "Shared", 1))(t).ID
	w.ids["empty objective"] = got(w.svc.CreateObjective(ctx, alice, "Empty", 2))(t).ID
	w.ids["kr"] = got(w.svc.CreateKeyResult(ctx, alice, w.ids["objective"], "Bob's", domain.GoalFields{Owner: &bob.ID}))(t).ID
	w.ids["empty kr"] = got(w.svc.CreateKeyResult(ctx, alice, w.ids["objective"], "Nobody's"))(t).ID
	item := func(name string, actor domain.Principal, kr domain.ID) domain.Dossier {
		d := got(w.svc.CreateDossier(ctx, actor, domain.DossierDraft{KRID: kr, Owner: actor.ID, Intent: domain.IntentDraft{Goal: name}}))(t)
		w.ids[name] = d.ID
		return d
	}
	item("open", bob, w.ids["kr"])
	item("live", bob, w.ids["kr"])
	w.ids["live run"] = w.run("live", domain.RunWorker, "bob-node").ID
	daveKR := got(w.svc.CreateKeyResult(ctx, dave, w.ids["objective"], "Dave's"))(t)
	daveItem := item("dave's item", dave, daveKR.ID)
	run := w.run("dave's item", domain.RunWorker, "dave-node")
	w.ids["dave's run"] = run.ID
	w.ids["grant"] = got(w.svc.CreateGrant(ctx, bob, kernel.CreateGrantRequest{GranteeID: "dave", Scope: "verdict"}))(t).ID

	w.baselineFixture.owner = bob
	w.ids["delivered"] = w.deliverRun("")
	w.ids["closed"] = w.deliverRun("")
	closed := got(w.svc.Dossier(ctx, w.ids["closed"]))(t)
	w.approveDelivery(closed)
	got(w.svc.RecordVerdict(ctx, bob, kernel.VerdictRequest{DossierID: closed.ID, IntentRev: closed.Intent.Rev, ArtifactSHA256: closed.Delivery.ArtifactSHA256,
		Decision: domain.DecisionApprove, Provenance: domain.VerdictHuman, IdempotencyKey: "approve"}))(t)
	w.ids["closed kr"] = closed.KRID

	// The run credential, which only L0 makes.
	w.update(domain.EventTokenIssued, domain.EntityToken, "run-token", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertToken(ctx, domain.PrincipalToken{ID: "run-token", Principal: domain.Principal{ID: run.ID, Kind: domain.PrincipalRun}, Owner: "dave",
			TokenHash: TokenHash(string(run.ID) + "-run"), Scope: domain.TokenScope{RunID: &run.ID, DossierID: &daveItem.ID, LeaseEpoch: &run.LeaseEpoch},
			CreatedBy: ev.Actor, CreatedAt: testTime}, ev)
	})
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	return seed{got(os.ReadFile(w.path))(t), w.ids}
}

func (s seed) world(t *testing.T, r row) *world {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	if err := os.WriteFile(path, s.ledger, 0o600); err != nil {
		t.Fatal(err)
	}
	w := openWorld(t, path, "row")
	w.callers = callers(s.ids["dave's run"])
	for name, id := range s.ids {
		w.ids[name] = id
	}
	if r.setup != nil {
		r.setup(w)
	}
	return w
}

func got[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// actAs starts the session of a caller that stands for one.
func (w *world) actAs(as string) {
	w.t.Helper()
	if c := w.callers[as]; c.session {
		got(w.svc.SwitchL3(w.t.Context(), c.principal, kernel.L3SwitchRequest{Mode: domain.L3Manual, Runtime: "local", ExpectedEpoch: ptr(int64(0)), ProofHash: TokenHash(browserTestProof)}))(w.t)
	}
}

func (w *world) call(r row, as string) error {
	w.t.Helper()
	c := w.callers[as]
	if r.direct != nil {
		ctx := w.t.Context()
		if c.session {
			ctx = kernel.WithL3Session(ctx, 1, TokenHash(browserTestProof))
		}
		return r.direct(w, ctx, c.principal)
	}
	id, body := r.body(w, as)
	if !r.unrelayed {
		body = w.withWords(r.entry, as, body)
	}
	return w.post(r.entry+r.query, as, id, body)
}

func (w *world) post(entry, as string, id domain.ID, body fields) error {
	w.t.Helper()
	c := w.callers[as]
	method, path, _ := strings.Cut(entry, " ")
	var raw []byte
	if body != nil {
		raw = got(json.Marshal(body))(w.t)
	}
	req := httptest.NewRequest(method, wildcardSegment.ReplaceAllString(path, string(id)), bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.session {
		req.Header.Set(L3SessionHeader, "1."+browserTestProof)
	}
	res := httptest.NewRecorder()
	w.h.ServeHTTP(res, req)
	switch {
	case res.Code < 300:
		return nil
	case res.Code == http.StatusForbidden:
		return fmt.Errorf("%w: %s", kernel.ErrForbidden, res.Body)
	}
	return fmt.Errorf("HTTP %d: %s", res.Code, res.Body)
}

func (w *world) must(entry, as string, id domain.ID, body fields) {
	w.t.Helper()
	if err := w.post(entry, as, id, w.withWords(entry, as, body)); err != nil {
		w.t.Fatalf("set up with %s: %v", entry, err)
	}
}

func (w *world) audit(kinds ...domain.EventKind) []domain.AuditRow {
	w.t.Helper()
	return got(w.svc.Audit(w.t.Context(), store.AuditFilter{Kinds: kinds}))(w.t)
}

func (w *world) oneEvent(kind domain.EventKind, id domain.ID) domain.AuditRow {
	w.t.Helper()
	rows := w.audit(kind)
	if len(rows) != 1 || rows[0].EntityID != id {
		w.t.Fatalf("want one %s for %s, got %v", kind, id, rows)
	}
	return rows[0]
}

func (w *world) view(read func(store.Reader) error) {
	w.t.Helper()
	if err := w.db.View(w.t.Context(), read); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) checkHeartbeat(c caller) {
	w.view(func(r store.Reader) error {
		beats, err := r.L3Heartbeats(w.t.Context())
		if err == nil && (len(beats) != 1 || beats[0].MemberID != c.member || !beats[0].LastSeenAt.Equal(testTime)) {
			w.t.Errorf("want only %s's heartbeat at %s, got %v", c.member, testTime, beats)
		}
		return err
	})
}

func (w *world) checkPin(c caller) {
	w.view(func(r store.Reader) error {
		limits, err := r.RunLimits(w.t.Context())
		if err == nil && (len(limits) != 1 || limits[0].Scope != w.ids["empty kr"] || limits[0].Max != 2 ||
			!limits[0].Setting.Pin || limits[0].Setting.By != c.principal) {
			w.t.Errorf("want a pin by %v on the shared key result, got %v", c.principal, limits)
		}
		return err
	})
}

func (w *world) checkHeldReport(c caller) {
	ev := w.oneEvent(domain.EventBranchChecks, "repo")
	var report struct {
		Held  bool
		Items []domain.ID
	}
	if len(ev.Detail.Changes) != 1 || json.Unmarshal(ev.Detail.Changes[0].After, &report) != nil ||
		!report.Held || !slices.Equal(report.Items, []domain.ID{w.ids["closed"]}) || ev.Actor != c.principal {
		w.t.Errorf("want a held failure by %v for bob's landing, got %v", c.principal, ev)
	}
}

// events counts the audit rows, without those of a refused relayed verdict (SPEC §7.1).
func (w *world) events() int {
	w.t.Helper()
	rows := w.audit()
	return len(slices.DeleteFunc(rows, func(row domain.AuditRow) bool {
		return row.Kind == domain.EventVerdictRejectedProvenance
	}))
}

// stateOfBob is what nobody else may change: his items, key result, questions, machine, profile and
// credentials. A note on an item moves only the time of its last event.
func (w *world) stateOfBob() string {
	w.t.Helper()
	var state []any
	w.view(func(r store.Reader) error {
		for _, name := range []string{"open", "live", "delivered", "closed"} {
			d, err := r.Dossier(w.t.Context(), w.ids[name])
			if err != nil {
				return err
			}
			d.LastEventAt = time.Time{}
			asks, err := r.Asks(w.t.Context(), &d.ID)
			if err != nil {
				return err
			}
			state = append(state, d, asks)
		}
		kr, err := r.KeyResult(w.t.Context(), w.ids["kr"])
		if err != nil {
			return err
		}
		node, err := r.Node(w.t.Context(), "bob-node")
		if err != nil {
			return err
		}
		profile, err := r.TeamMember(w.t.Context(), "bob")
		if err != nil {
			return err
		}
		tokens, err := r.Tokens(w.t.Context(), ptr(domain.ID("bob")))
		state = append(state, kr, node, profile, tokens)
		return err
	})
	return string(got(json.Marshal(state))(w.t))
}

func (w *world) rev(name string) domain.Revision {
	w.t.Helper()
	return got(w.svc.Dossier(w.t.Context(), w.ids[name]))(w.t).Rev
}

func (w *world) draft(of domain.ID) fields {
	return fields{"kr_id": w.ids["empty kr"], "owner": of, "intent": fields{"goal": "A new item"}}
}

func (w *world) run(item string, role domain.RunRole, node domain.ID) domain.Run {
	w.t.Helper()
	return testutil.SeedRun(w.t, w.db, got(w.svc.Dossier(w.t.Context(), w.ids[item]))(w.t), role, node, testTime)
}

// update writes what only L0 or a run writes.
func (w *world) update(kind domain.EventKind, entity domain.EntityKind, id domain.ID, write func(store.Tx, domain.AuditRow) error) {
	w.t.Helper()
	ev := domain.AuditRow{EventID: "seeded-" + id, Kind: kind, EntityKind: entity, EntityID: id, At: testTime,
		Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}}
	if err := w.db.Update(w.t.Context(), func(tx store.Tx) error { return write(tx, ev) }); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) verdict(as string) (domain.ID, fields) {
	w.t.Helper()
	d := got(w.svc.Dossier(w.t.Context(), w.ids["delivered"]))(w.t)
	body := fields{"dossier_id": d.ID, "intent_rev": d.Intent.Rev, "artifact_sha256": d.Delivery.ArtifactSHA256, "decision": "approve",
		"provenance": "human", "idempotency_key": "table"}
	switch c := w.callers[as]; c.principal.Kind {
	case domain.PrincipalL3:
		body["provenance"], body["on_behalf_of"], body["source_msg_id"], body["quote"] = "human-relayed", c.member, "msg-2", "approve it"
	case domain.PrincipalRun:
		body["provenance"] = "agent"
	}
	return "", body
}

func (w *world) relayVerdict() {
	w.t.Helper()
	_, body := w.verdict(ownerL3)
	w.must("POST /api/v1/verdicts", ownerL3, "", body)
	w.find(domain.EventVerdictRecorded, "verdict", func(row domain.AuditRow) domain.ID { return row.EntityID })
}

func (w *world) relayGoal() {
	w.t.Helper()
	w.must("POST /api/v1/objectives", ownerL3, "", fields{"title": "Relayed", "priority": 3})
	w.find(domain.EventOKREntered, "relayed event", func(row domain.AuditRow) domain.ID { return row.EventID })
}

// find names the ID of the last event of kind.
func (w *world) find(kind domain.EventKind, name string, id func(domain.AuditRow) domain.ID) {
	w.t.Helper()
	rows := got(w.svc.Audit(w.t.Context(), store.AuditFilter{Kinds: []domain.EventKind{kind}}))(w.t)
	w.ids[name] = id(rows[len(rows)-1])
}

func (w *world) ask()     { w.askTo("bob") }
func (w *world) askDave() { w.askTo("dave") }

func (w *world) askTo(addressee domain.ID) {
	w.t.Helper()
	w.ids["ask"] = got(w.svc.OpenAsk(w.t.Context(), w.callers[owner].principal, kernel.AskRequest{Kind: domain.AskProductTradeoff, Addressee: addressee,
		DossierIDs: []domain.ID{w.ids["open"]}, Question: "Which?", Options: []string{"a", "b"}}))(w.t).ID
}

func (w *world) alert() {
	w.t.Helper()
	w.ids["alert"] = "alert"
	w.update(domain.EventDetectorAlert, domain.EntityAlert, "alert", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertAlert(w.t.Context(), domain.Alert{ID: "alert", Kind: domain.AlertTokenWaste, RootCauseKey: metrics.TokenWasteKRRoot + string(w.ids["kr"]),
			Addressee: "bob", Tier: domain.InboxP1, Message: "Waste", DossierIDs: []domain.ID{}, State: domain.AlertOpen, OpenedAt: testTime}, ev)
	})
}

func (w *world) finding() {
	w.t.Helper()
	w.ids["finding"] = "finding"
	w.update(domain.EventFindingOpened, domain.EntityFinding, "finding", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertAuditFinding(w.t.Context(), domain.AuditFinding{ID: "finding", DossierID: w.ids["open"], Category: domain.AuditOverBuilding, Severity: domain.SeverityP1,
			EvidenceRefs: []string{"x"}, EvidenceHash: TokenHash("x"), DedupeKey: "x", RecommendedAction: "Cut it", Scope: "x", Addressee: "bob", ShardKey: "x",
			AuditorRunID: w.ids["live run"], PolicyPackVer: "policy-v1", State: domain.FindingOpen, CreatedAt: testTime}, ev)
	})
}

func (w *world) sample() {
	w.t.Helper()
	w.update(domain.EventBlindSampleSelected, domain.EntityBlindSample, "sample", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertBlindSample(w.t.Context(), domain.BlindSample{ID: "sample", WeekKey: "2026-W01", DossierID: w.ids["closed"], State: domain.BlindSampleOpen, SelectedAt: testTime}, ev)
	})
}

// unknownEffect leaves a merge of bob's machine without a known outcome.
func (w *world) unknownEffect() { w.effect("live", domain.SideEffectOutcomeUnknown, "") }

const landedOID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// landing records that bob's item landed.
func (w *world) landing() { w.effect("closed", domain.SideEffectCommitted, landedOID) }

func (w *world) effect(item string, state domain.SideEffectState, ref string) {
	w.t.Helper()
	w.update(domain.EventRepoRegistered, domain.EntityRepository, "repo", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertRepository(w.t.Context(), domain.Repository{ID: "repo", Root: "/srv/repo", Rev: 1, RegisteredAt: testTime, RefTips: []domain.GitTip{}, Bindings: []domain.RefBinding{}}, ev)
	})
	var run domain.Run
	w.view(func(r store.Reader) error {
		runs, err := r.Runs(w.t.Context(), ptr(w.ids[item]))
		if err == nil {
			run = runs[0]
		}
		return err
	})
	se := domain.SideEffect{DossierID: w.ids[item], RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: 1, Action: domain.ActionMerge, Target: "repo:refs/heads/main",
		Irreversible: true, State: state, ResultRef: ref, RequestedAt: testTime, UpdatedAt: testTime}
	se.OpID = domain.SideEffectOpID(se.DossierID, se.IntentRev, se.Action, se.Target)
	w.ids["op"] = domain.ID(se.OpID)
	w.update(domain.EventSideEffectRequested, domain.EntitySideEffect, w.ids["op"], func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertSideEffect(w.t.Context(), se, ev)
	})
}

func (w *world) proposalDraft(string) (domain.ID, fields) {
	return "", fields{"draft": evolution.ProposalDraft{
		Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
		Title: "Check the error paths", SkipJustification: "seen twice", NamedFailures: []domain.ID{w.ids["closed"], w.ids["delivered"]},
		Diff: domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{ID: "rule-new", Text: "Check the error paths", Role: domain.RunWorker}}},
	}}
}

func (w *world) proposal() {
	w.t.Helper()
	w.ids["proposal"] = "proposal"
	w.update(domain.EventProposalCreated, domain.EntityProposal, "proposal", func(tx store.Tx, ev domain.AuditRow) error {
		return tx.InsertProposal(w.t.Context(), domain.Proposal{ID: "proposal", Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderGlobalRule,
			Title: "Check the error paths", SkipJustification: "seen twice", NamedFailures: []domain.ID{w.ids["closed"]}, CreatedBy: ev.Actor, BaseGenomeVer: 1,
			Diff:  domain.PolicyDiff{AddGlobalRules: []domain.GlobalRule{{ID: "rule-new", Text: "Check the error paths", Role: domain.RunWorker}}},
			State: domain.ProposalDraft, CreatedAt: testTime, UpdatedAt: testTime, ExpiresAt: testTime.Add(time.Hour)}, ev)
	})
}

func (w *world) rule() {
	w.t.Helper()
	rule, _, err := w.svc.AddRule(w.t.Context(), w.callers[owner].principal, kernel.AddRuleRequest{Text: "Say what you saw", Role: domain.RunWorker})
	w.ids["rule"] = got(rule, err)(w.t).ID
}

// cancelled leaves a closed key result that only holds a cancelled item of bob.
func (w *world) cancelled() {
	w.t.Helper()
	ctx, bob := w.t.Context(), w.callers[owner].principal
	kr := got(w.svc.CreateKeyResult(ctx, bob, w.ids["objective"], "Given up"))(w.t)
	d := got(w.svc.CreateDossier(ctx, bob, domain.DossierDraft{KRID: kr.ID, Owner: bob.ID, Intent: domain.IntentDraft{Goal: "Given up"}}))(w.t)
	w.must("POST /api/v1/dossiers/{id}/steer", owner, d.ID, fields{"kind": "state_mutating", "scope": "cancel", "base_rev": d.Rev, "payload": fields{}})
	w.must("POST /api/v1/key-results/{id}/closed", owner, kr.ID, fields{"closed": true})
}
