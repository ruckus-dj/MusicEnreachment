package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type interruptedRetiredStagingStore struct {
	retiredPublicationStagingStore
	tokens []uuid.UUID
}

func (store *interruptedRetiredStagingStore) ListRetiredPublicationStagingPage(
	_ context.Context, cursor *persistence.RetiredPublicationStagingCursor,
) ([]persistence.RetiredPublicationStaging, error) {
	first := 0
	if cursor != nil && cursor.Token == store.tokens[0] {
		first = 1
	}
	var result []persistence.RetiredPublicationStaging
	for _, token := range store.tokens[first:] {
		result = append(result, persistence.RetiredPublicationStaging{Token: token})
	}
	return result, nil
}

func TestRetiredStagingSweeperAdvancesAfterInterruptedBatch(t *testing.T) {
	tokens := []uuid.UUID{{15: 1}, {15: 2}}
	sweeper := &RetiredPublicationStagingSweeper{store: &interruptedRetiredStagingStore{tokens: tokens}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstPass := func(_ context.Context, _ publicationStagingStore, batch persistence.RetiredPublicationStaging) (bool, error) {
		if batch.Token != tokens[0] {
			t.Fatalf("first pass visited %s", batch.Token)
		}
		cancel()
		return false, context.Canceled
	}
	if err := sweeper.sweep(ctx, firstPass); !errors.Is(err, context.Canceled) {
		t.Fatalf("first pass = %v, want cancellation", err)
	}
	var next uuid.UUID
	secondPass := func(_ context.Context, _ publicationStagingStore, batch persistence.RetiredPublicationStaging) (bool, error) {
		next = batch.Token
		return false, nil
	}
	if err := sweeper.sweep(t.Context(), secondPass); err != nil || next != tokens[1] {
		t.Fatalf("second pass visited %s, error %v; want %s", next, err, tokens[1])
	}
}
