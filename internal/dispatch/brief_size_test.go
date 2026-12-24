package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// workerBriefChars is the part of L0 without the reference. The test of a whole start, with all that
// the node adds, is TestWorkerStartOfALongItemStaysSmall in integration.
const workerBriefChars = 8000

// rulesOnly answers a brief with fixed rules.
type rulesOnly struct {
	genome.Router
	bc genome.BriefContext
}

func (r rulesOnly) BriefContext(context.Context, store.Reader, string, domain.RunRole, []string) (genome.BriefContext, error) {
	return r.bc, nil
}

func TestWorkerBriefOfALongItemStaysSmall(t *testing.T) {
	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, _ := seedBasicFixture(now)
	long := strings.Repeat("some words ", 200)
	at := func(minute int) time.Time { return now.Add(time.Duration(minute) * time.Minute) }

	const openFinding, newestAnswer, newestWords = "parse.go:7 drops the last line", "keep the old header", "print it in one column"
	for i := range 12 {
		id, delivery := domain.ID(fmt.Sprint("run-", i)), domain.Hash(fmt.Sprint("delivery-", i))
		tx.runs[id] = domain.Run{ID: id, DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev, QueuedAt: at(i)}
		d.Attempts = append(d.Attempts, domain.Attempt{
			AttemptNo: i + 1, IntentRev: d.Intent.Rev, RunIDs: []domain.ID{id},
			ArtifactHashes: []domain.Hash{delivery}, Approach: "Changed: " + long,
		})
		if i > 8 { // the last review is older than the two rounds shown in full
			continue
		}
		reason := long
		if i == 8 {
			reason = long[:600] + openFinding
		}
		tx.verdicts = append(tx.verdicts, domain.Verdict{
			ID: domain.ID(fmt.Sprint("verdict-", i)), DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: delivery,
			Decision: domain.DecisionReject, Provenance: domain.VerdictAgent, Reason: reason, CreatedAt: at(i),
		})
	}
	for i := range 4 {
		closed, answer := at(i), long
		if i == 3 {
			answer = newestAnswer
		}
		id := domain.ID(fmt.Sprint("ask-", i))
		tx.asks[id] = domain.Ask{
			ID: id, DossierIDs: []domain.ID{d.ID}, Question: long, State: domain.AskAnswered,
			AnswerOption: &answer, OpenedAt: now, ClosedAt: &closed,
		}
	}
	oldNote, words := long, newestWords
	tx.audit = append(tx.audit, domain.AuditRow{
		Kind: domain.EventDossierCreated, EntityID: d.ID, DossierID: &d.ID, At: at(3),
		Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "intent", After: []byte(`{"goal":"g","rev":1}`)}}},
	})
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	for i := range 6 {
		note := &oldNote
		if i == 5 {
			note = &words
		}
		tx.steers = append(tx.steers, domain.Steer{
			ID: domain.ID(fmt.Sprint("steer-", i)), DossierID: d.ID, Scope: domain.SteerInfo, Live: true, Author: alice,
			Payload: domain.SteerPayload{Note: note}, CreatedAt: now.Add(time.Duration(i*i) * 10 * time.Second),
		})
	}
	for i := range 300 {
		d.RepoTargets[0].PathsHint = append(d.RepoTargets[0].PathsHint, fmt.Sprintf("internal/part%d/file.go", i))
	}
	tx.dossiers[d.ID] = d
	putKnownVersion(tx, 1, strings.Repeat("k", workerKnownCap-200), now)

	bc := genome.BriefContext{Role: domain.RunWorker}
	for i := range 15 {
		rule := domain.GlobalRule{ID: domain.ID(fmt.Sprint("rule-", i)), Text: fmt.Sprintf("rule %d %s", i, long[:400]), AddedAt: at(i)}
		if i == 0 {
			rule.Relay = &domain.MessageRelay{OnBehalfOf: "alice"}
		}
		bc.GlobalRules = append(bc.GlobalRules, rule)
	}

	run := domain.Run{ID: "run-next", DossierID: &d.ID, Role: domain.RunWorker, IntentRev: d.Intent.Rev}
	brief, err := (&scheduler{genome: rulesOnly{bc: bc}}).renderLeaseBrief(t.Context(), tx, &d, run, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(brief) > workerBriefChars {
		t.Errorf("the brief has %d characters, want at most %d", len(brief), workerBriefChars)
	}
	for _, want := range []string{
		openFinding, newestAnswer, newestWords, "rule 0 ", "rule 14 ",
		"more learned rules apply; run: teuet rules",
		"Older history omitted; run: teuet dossier show " + string(d.ID),
		"[cut; run: teuet dossier show " + string(d.ID) + "]\n",
		"[cut; run: teuet dossier show --json " + string(d.ID) + "]",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %q", want)
		}
	}
	if strings.Contains(brief, "rule 1 ") {
		t.Error("the oldest learned rule is still there")
	}
	if t.Failed() {
		t.Log(brief)
	}
}
