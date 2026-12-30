package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
)

// Bob starts and goes on after Alice's landed work failed. No dependency joins the two items.
func TestWriterHearsOfFailedWorkOnItsBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason, status string
		reject, cancel       bool
	}{
		{name: "failed check", reason: "failed check lines", status: "its repair"},
		{name: "rejecting review", reason: "the second line is missing", status: "its repair", reject: true},
		{name: "cancelled repair", reason: "failed check lines", status: "its repair was cancelled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.commit("base")
			repo := f.registerRepo(g)
			for _, member := range []domain.Principal{principalAlice, principalBob} {
				_, err := f.l0.UpsertMember(f.ctx(), owner, kernel.UpsertMemberRequest{MemberID: member.ID})
				check(t, err)
			}
			node, err := f.l0.RegisterNode(f.ctx(), owner, kernel.RegisterNodeRequest{
				ID: "node", Owner: owner.ID, TokenHash: tokenHash("token-node"), AcceptFrom: []domain.ID{owner.ID, principalAlice.ID, principalBob.ID},
				Repos: []domain.ID{repo.ID}, Runtimes: []string{m1Runtime}, QuotaSharing: domain.QuotaTeamPool,
			})
			check(t, err)
			tier := domain.ComplexityM
			item := func(member domain.Principal, goal string) domain.Dossier {
				d, err := f.l0.CreateDossier(f.ctx(), member, domain.DossierDraft{KRID: f.kr(), Owner: member.ID, ComplexityTier: &tier,
					RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}}, Intent: domain.IntentDraft{Goal: goal,
						Acceptance: []domain.Check{{ID: "lines", Kind: domain.CheckProbe, Required: true, Spec: "test -f ready.txt"}}}})
				check(t, err)
				return d
			}
			const bobsGoal = "Read the two lines"
			callsOf := func(rt *scriptRuntime, bob bool) (calls []recordedInvocation) {
				for _, call := range rt.workerCalls() {
					if (strings.Contains(call.prompt, bobsGoal) || call.sessionID == "bob-session") == bob {
						calls = append(calls, call)
					}
				}
				return calls
			}
			rt := &scriptRuntime{}
			rt.handler = func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
				if domain.RunRole(req.Env["TEUET_RUN_ROLE"]) == domain.RunReviewer {
					output := "work.txt:1 is right.\nReview-Disposition: approve"
					if tc.reject {
						output = landingRejection
					}
					check(t, emit(plugin.Event{Output: output}))
					return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
				}
				session, first := "alice-session", len(rt.workerCalls()) == 1
				if strings.Contains(req.Prompt, bobsGoal) || req.SessionID == "bob-session" {
					session = "bob-session"
				}
				check(t, emit(plugin.Event{SessionID: session}))
				check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
				if !first { // no repair lands and Bob's first run stops
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
				}
				script := "echo first > work.txt"
				if tc.reject {
					script += " && echo ok > ready.txt"
				}
				check(t, runSh(ctx, req.CWD, script+" && git add . && git commit --quiet -m 'write it'"))
				check(t, emit(plugin.Event{Output: "Done."}))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			agent := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)
			until := func(what string, done func() bool) {
				t.Helper()
				for range 16 {
					if done() {
						return
					}
					f.advance(coord.CoalesceWindow)
					f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
					f.restart()
					_, err := agent.RunOnce(f.ctx())
					check(t, err)
				}
				t.Fatalf("no %s", what)
			}
			alices := item(principalAlice, "Write two lines")
			base := g.run("rev-parse", "main")
			until("failure after landing", func() bool {
				return g.run("rev-parse", "main") != base && f.dossier(alices.ID).State == domain.DossierRunning
			})
			landed := g.run("rev-parse", "main")
			if tc.cancel {
				d := f.dossier(alices.ID)
				_, err := f.l0.ApplySteer(f.ctx(), principalAlice, steer.Request{
					DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel,
				})
				check(t, err)
				equal(t, "cancelled", f.dossier(d.ID).State, domain.DossierCancelled)
				equal(t, "commit stays on main", g.run("rev-parse", "main"), landed)
			}
			item(principalBob, bobsGoal)
			until("start and continuation of Bob's writer", func() bool { return len(callsOf(rt, true)) == 2 })

			for i, call := range callsOf(rt, true) {
				equal(t, "resumed", call.resumed, i == 1)
				note, _, _ := strings.Cut(call.prompt, "\n\n")
				for _, want := range []string{alices.Handle.Handle, landed[:12], tc.reason, tc.status} {
					if !strings.Contains(note, want) {
						t.Errorf("start %d lacks %q:\n%s", i+1, want, note)
					}
				}
			}
			for _, call := range callsOf(rt, false) {
				if strings.Contains(call.prompt, "Landed work on your branch that failed") {
					t.Errorf("Alice's writer is told of her own failure:\n%s", call.prompt)
				}
			}
		})
	}
}
