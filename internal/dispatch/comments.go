package dispatch

import (
	"context"
	"encoding/json"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type CommentBatch struct {
	Op       domain.Hash
	Delivery domain.Hash
	Comments map[domain.ID]domain.PublicationComment
}

func ReviewComments(ctx context.Context, r store.Reader, run domain.Run) (CommentBatch, error) {
	var batch CommentBatch
	raw, _, _, err := queuedBrief(ctx, r, run)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &batch)
	}
	return batch, err
}
