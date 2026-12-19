package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func (f *fixture) title(id domain.ID) string {
	f.t.Helper()
	goals := unwrap(f.svc.GoalsView(f.t.Context()))(f.t)
	return dagTitles(goals.DAG)[id]
}

func TestDossierTitleExplicitWinsAndRetitleIsAudited(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	draft := f.draft()
	draft.Intent.Goal = "Portal redesign wave 1 (owner-approved): rebuild the shell"
	draft.Intent.Title = "  Portal shell  "
	d := unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)
	equal(t, "stored title", d.Intent.Title, "Portal shell")
	equal(t, "row title", f.title(d.ID), "Portal shell")

	long := draft
	long.Intent.Title = strings.Repeat("x", domain.MaxTitleRunes+1)
	if _, err := f.svc.CreateDossier(ctx, owner, long); err == nil {
		t.Fatal("title over 80 runes was accepted")
	}

	agent := domain.Principal{ID: "agent", Kind: domain.PrincipalNode}
	if _, err := f.svc.RetitleDossier(ctx, agent, d.ID, "Hijack"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent retitle = %v, want ErrForbidden", err)
	}

	next := unwrap(f.svc.RetitleDossier(ctx, owner, d.ID, "Portal shell rebuild"))(t)
	equal(t, "row title after retitle", f.title(d.ID), "Portal shell rebuild")
	equal(t, "intent rev", next.Intent.Rev, d.Intent.Rev)
	equal(t, "intent hash", next.Intent.SHA256, d.Intent.SHA256)
	var audited int
	for _, ev := range f.db.tx.events {
		if ev.Kind == domain.EventDossierRetitled && ev.EntityID == d.ID {
			audited++
		}
	}
	equal(t, "retitled events", audited, 1)

	// Clearing the title falls back to the derived one.
	unwrap(f.svc.RetitleDossier(ctx, owner, d.ID, ""))(t)
	equal(t, "derived after clear", f.title(d.ID), "Portal redesign wave 1 (owner-approved)")
}

func TestDerivedTitleSkipsLongContextLine(t *testing.T) {
	for _, tc := range []struct{ name, goal, want string }{
		{"heading wins", "(owner-approved 2026-12-15) context\n\n# Fix the login redirect\nBody text.", "Fix the login redirect"},
		{"bracket prefix skipped", "[wave 1] background and context for this item\nAdd a retry to the sync worker", "Add a retry to the sync worker"},
		{"long line skipped", strings.Repeat("Context sentence about the portal. ", 4) + "\nShort ask: do the thing", "Short ask"},
		{"only context falls back to first line", "(context) only line", "(context) only line"},
		{"plain goal unchanged", "Add a retry. Then more.", "Add a retry"},
	} {
		t.Run(tc.name, func(t *testing.T) { equal(t, "title", domain.DerivedTitle(tc.goal), tc.want) })
	}
}
