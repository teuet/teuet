package kernel

import (
	"context"
	"time"

	"github.com/teuet/teuet/internal/store"
)

// electionInterval is how soon a standby notices that nobody leads.
const electionInterval = 2 * time.Second

// Lead runs maintain while this server leads the ledger, one term after another, until ctx ends
// (SPEC §11.1). The context of a term ends as soon as the lease is lost.
func Lead(ctx context.Context, elector store.Elector, maintain func(term context.Context), failed func(error)) {
	for ctx.Err() == nil {
		lease, err := elector.TryAcquire(ctx)
		if err != nil && ctx.Err() == nil {
			failed(err)
		}
		if lease != nil {
			term, end := context.WithCancel(ctx)
			go func() {
				defer end()
				select {
				case <-lease.Lost():
				case <-term.Done():
				}
			}()
			maintain(term)
			end()
			lease.Release()
		}
		select {
		case <-ctx.Done():
		case <-time.After(electionInterval):
		}
	}
}
