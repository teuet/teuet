package dispatch

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
)

func referenceSteer(id, item domain.ID, text string, at int) domain.Steer {
	return domain.Steer{
		ID: id, DossierID: item, Author: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}, Scope: domain.SteerInfo,
		CreatedAt: time.Date(2026, 5, 10, 12, at, 0, 0, time.UTC), Payload: domain.SteerPayload{Note: &text, Decision: true},
	}
}

// The limits hold for the whole block with every note, mark and path, however much there is to say.
func TestReferenceLimits(t *testing.T) {
	for _, count := range []int{1, 4, 5, 14, 15, 60} {
		t.Run(fmt.Sprint(count, " upstream items"), func(t *testing.T) {
			tx := newFakeTx()
			child := domain.Dossier{ID: "child", KRID: "kr"}
			for i := range count {
				id := domain.ID(fmt.Sprintf("id-UPSTREAM%018d", i))
				child.DependsOn = append(child.DependsOn, id)
				tx.dossiers[id] = domain.Dossier{
					ID: id, KRID: "kr", Owner: "alice", State: domain.DossierConfirmed,
					Intent:   domain.Intent{IntentDraft: domain.IntentDraft{Title: strings.Repeat("é", 900), Goal: strings.Repeat("ü", 900)}, Rev: 1},
					Delivery: &domain.Delivery{ArtifactSHA256: domain.SHA256Hex([]byte(id)), IntentRev: 1},
					Attempts: []domain.Attempt{{IntentRev: 1, Approach: strings.Repeat("ä", 4000)}},
				}
			}
			tx.dossiers[child.ID] = child
			for i := range 59 {
				tx.steers = append(tx.steers, referenceSteer(domain.ID(fmt.Sprint("steer-", i)), child.ID, strings.Repeat("ö", 200), i))
			}
			ref, err := leaseReference(t.Context(), tx, &child, domain.Run{Role: domain.RunWorker}, "")
			if err != nil {
				t.Fatal(err)
			}
			text := ref.Text
			for id := range ref.Files {
				if strings.Count(text, FilesMark(id)) != 1 {
					t.Errorf("no place for the files of %s", id)
				}
				text = strings.Replace(text, FilesMark(id), strings.Repeat("p", referencePathCap), 1)
			}
			if len(text) > workerReferenceCap || !utf8.ValidString(text) {
				t.Errorf("the block has %d bytes, valid %t", len(text), utf8.ValidString(text))
			}
			for item := range strings.SplitSeq(text, "\nItem ") {
				if item, _, _ = strings.Cut(item, "\nDecisions:"); len(item) > referenceItemCap {
					t.Errorf("an item has %d bytes", len(item))
				}
			}
			if left := count - len(ref.Files); left > 0 != strings.Contains(text, "Not shown: ") {
				t.Errorf("%d items left out:\n%s", left, text)
			}
			for _, want := range []string{"[cut; run: teuet dossier show id-UPSTREAM", "[cut; run: teuet decisions]", "steer-58 "} {
				if !strings.Contains(text, want) {
					t.Errorf("the block lacks %q", want)
				}
			}
			if !strings.HasSuffix(text, referenceTail) {
				t.Error("the block is not closed")
			}
		})
	}
}

func TestReferenceNamesDeliveredCommits(t *testing.T) {
	tx := newFakeTx()
	const oid = "0123456789abcdef0123456789abcdef01234567"
	failed := domain.FailureOther
	target := func(repo domain.ID) domain.RepoTarget {
		return domain.RepoTarget{RepoID: repo, Branch: "refs/heads/main"}
	}
	add := func(id domain.ID, intentRev domain.Revision, repos ...domain.ID) {
		d := domain.Dossier{
			ID: id, Owner: "alice", State: domain.DossierConfirmed, Intent: domain.Intent{Rev: 2},
			Delivery: &domain.Delivery{ArtifactSHA256: domain.SHA256Hex([]byte(id)), IntentRev: intentRev},
			Attempts: []domain.Attempt{{Approach: "By the worker of " + string(id)}, {Approach: "By the coordinator", FailureClass: &failed}},
		}
		for _, repo := range repos {
			tx.repos[repo] = domain.Repository{ID: repo, Root: "/tmp/" + string(repo)}
			d.RepoTargets = append(d.RepoTargets, target(repo))
		}
		tx.dossiers[id] = d
	}
	add("published", 2, "repo-1")
	add("waiting", 2, "repo-1")
	add("outdated", 1, "repo-1")
	run, item := domain.ID("merge"), domain.ID("published")
	hash := []domain.Hash{domain.SHA256Hex([]byte(item))}
	tx.audit = append(tx.audit,
		domain.AuditRow{Kind: domain.EventDossierStateChanged, EntityID: item, DossierID: &item, Detail: domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: hash}},
		domain.AuditRow{Kind: domain.EventRunLeased, EntityID: run, DossierID: &item, Detail: domain.EventDetail{ArtifactHashes: hash}})
	tx.sideEffects = append(tx.sideEffects, domain.SideEffect{
		OpID: domain.SideEffectOpID(item, 2, domain.ActionMerge, "refs/heads/main"), DossierID: item, RunID: run, IntentRev: 2,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted, ResultRef: oid,
	})
	child := domain.Dossier{ID: "child", DependsOn: []domain.ID{"published", "waiting", "outdated", "missing"}}
	ref, err := leaseReference(t.Context(), tx, &child, domain.Run{Role: domain.RunReviewer}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Delivered: commit " + oid + "\n", "Delivered: a commit that is not published yet\n",
		"Delivered: nothing for its current goal\n", "Conclusion: By the worker of published\n",
	} {
		if strings.Count(ref.Text, want) != 1 {
			t.Errorf("want one %q in:\n%s", want, ref.Text)
		}
	}
	if strings.Contains(ref.Text, "By the coordinator") || len(ref.Files) != 0 {
		t.Errorf("reference = %+v", ref)
	}
	for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunMerge, domain.RunAuditor} {
		if ref, err := leaseReference(t.Context(), tx, &child, domain.Run{Role: role}, ""); ref.Text != "" || err != nil {
			t.Errorf("%s got a reference: %+v, %v", role, ref, err)
		}
	}
}
