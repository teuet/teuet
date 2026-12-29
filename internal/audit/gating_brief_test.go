package audit_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/docs"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// The auditor brief carries the gating rule of the active policy pack, so a change to the pack
// changes what the auditor is told and the prose cannot drift from the policy.
func TestAuditBriefGatingRuleComesFromPolicyPack(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(2 * time.Hour)
	gm := genome.New(f.ids)
	f.update(func(tx store.Tx) error { return gm.EnsureSeeded(t.Context(), tx, baseTime) })
	f.insertDossier(domain.Dossier{ID: "d-1", State: domain.DossierDelivered})

	gatingRule := func() string {
		t.Helper()
		var brief string
		if err := f.db.View(t.Context(), func(r store.Reader) error {
			triggers, err := f.eng.SelectTriggers(t.Context(), r, now)
			if len(triggers) == 1 {
				brief = triggers[0].ContextBrief
			}
			return err
		}); err != nil || brief == "" {
			t.Fatalf("select triggers: brief=%q err=%v", brief, err)
		}
		var pack struct {
			Instructions string `json:"instructions"`
			GatingRule   string `json:"gating_rule"`
		}
		if err := json.Unmarshal([]byte(brief), &pack); err != nil {
			t.Fatal(err)
		}
		if docs.AuditFindingRule == "" || !strings.Contains(pack.Instructions, docs.AuditFindingRule) {
			t.Error("auditor brief lacks the SPEC finding rule")
		}
		if !strings.Contains(pack.Instructions, "No finding is the normal answer.") || strings.Contains(pack.Instructions, "fail_on_base") {
			t.Error("auditor brief should default to no finding and stop soliciting baseline runs")
		}
		return pack.GatingRule
	}

	ratified := gatingRule()
	if !strings.Contains(ratified, "hold only the delivered to confirmed transition") || ratified != genome.GatingRule(domain.AutonomyPolicy{}) {
		t.Fatalf("default pack rule = %q", ratified)
	}

	f.update(func(tx store.Tx) error {
		_, ver, err := genome.ReadAutonomyPolicy(t.Context(), tx, "")
		if err != nil {
			return err
		}
		ver.HumanChecksGateMerge = true
		_, err = gm.PromotePolicyPack(t.Context(), tx, human, genome.PromotePolicyRequest{
			Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe, Diff: domain.PolicyDiff{Autonomy: &ver},
		}, now)
		return err
	})
	if got := gatingRule(); got == ratified || got != genome.GatingRule(domain.AutonomyPolicy{HumanChecksGateMerge: true}) {
		t.Fatalf("promoted pack rule = %q", got)
	}
}
