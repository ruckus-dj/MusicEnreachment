package persistence

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func mergeFreshAfter(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func readMusicBrainzMergeBindingPositions(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, error) {
	return readPublicationBindingPositions(ctx, tx, merge.Kind, merge.ProviderID,
		[]uuid.UUID{merge.OldOwnerID, merge.TargetOwnerID},
		[]uuid.UUID{merge.OldProviderEntityID, merge.TargetProviderEntityID})
}
