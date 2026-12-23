package kernel

import (
	"errors"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const unfiledObjective domain.ID = "unfiled-objective"

// unfiled creates the standing item destination in the same transaction as its first use.
func (c command) unfiled() (domain.ID, error) {
	const id = domain.UnfiledKR
	if _, err := c.tx.KeyResult(c.ctx, id); !errors.Is(err, store.ErrNotFound) {
		return id, err
	}
	n, err := c.tx.NextOrdinal(c.ctx, domain.EntityObjective, "")
	if err != nil {
		return "", err
	}
	o := domain.Objective{ID: unfiledObjective, Title: "Unfiled", CreatedBy: l0, CreatedAt: c.at,
		Handle: domain.NewHandle("", "O", n)}
	if err := c.tx.InsertObjective(c.ctx, o, c.event(domain.EventOKREntered, domain.EntityObjective, o.ID, nil)); err != nil {
		return "", err
	}
	kr := domain.KeyResult{ID: id, ObjectiveID: o.ID, Title: o.Title, CreatedBy: l0, CreatedAt: c.at,
		Handle: domain.NewHandle(o.Handle.Handle, "KR", 1)}
	ev := c.event(domain.EventOKREntered, domain.EntityKeyResult, id, nil)
	ev.Detail.RelatedIDs = []domain.ID{o.ID}
	return id, c.tx.InsertKeyResult(c.ctx, kr, ev)
}
