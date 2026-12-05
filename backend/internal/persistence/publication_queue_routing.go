package persistence

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// publicationUsesPreparationQueue identifies the first-audio shape that builds
// a private candidate before installation. Rewrites, upgrades, republishes and
// matching-recheck moves stay on the sequential installer pool.
func publicationUsesPreparationQueue(input PublicationInputs, expectedGeneration *uuid.UUID, matchingRecheckMove bool) bool {
	if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		return expectedGeneration != nil && !matchingRecheckMove && validProviderTagRewrite(input)
	}
	return input.Audio != nil && expectedGeneration == nil && !matchingRecheckMove
}

// publicationTrackQueue resolves the queue for a shared TrackArgs delivery.
// A durable prepared candidate already finished preparation, so retrying it
// must install instead of rebuilding. Matching-recheck moves are recognized by
// their committed membership row, which is unavailable while admission itself
// is still inserting the job.
func publicationTrackQueue(ctx context.Context, tx bun.IDB, operationID uuid.UUID, attempt *TrackPublicationAttempt, input PublicationInputs, preparedCandidate bool) (string, error) {
	if operationID == uuid.Nil || attempt == nil {
		return "", errors.New("resolve publication queue: incomplete attempt identity")
	}
	if preparedCandidate || !publicationUsesPreparationQueue(input, attempt.ExpectedGeneration, false) {
		return publication.Queue, nil
	}
	var matchingMove bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=?)`, operationID).Scan(ctx, &matchingMove); err != nil {
		return "", err
	}
	if matchingMove {
		return publication.Queue, nil
	}
	return publication.PreparationQueue, nil
}
