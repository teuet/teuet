package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/work"
)

func TestBindRefRefusesAnotherMembersItem(t *testing.T) {
	wf := newWorkRequestFixture(t, false)
	ctx := t.Context()
	wf.svc.(*service).intake = work.New(wf.ids)
	wf.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: "/alice/project", Rev: 1}}
	item := wf.newItem(t, wf.alice, wf.aliceKR.ID, "Export dashboard", "Build the export dashboard")
	req := work.BindRequest{RepoID: "repo-1", RepoRev: 1, Ref: "refs/heads/fleet/export", DossierID: item.ID, BaseRev: item.Rev}

	if _, err := wf.svc.BindRef(ctx, wf.bob, req); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob binding alice's item = %v, want ErrForbidden", err)
	}
	equal(t, "bindings after refusal", len(unwrap(wf.db.tx.Repository(ctx, "repo-1"))(t).Bindings), 0)
	equal(t, "bindings by the owner", len(unwrap(wf.svc.BindRef(ctx, wf.alice, req))(t).Bindings), 1)
}
