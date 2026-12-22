package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/coordination"
)

// Two different HTTP keys can introduce the same MBID or add tracks to the
// same recording's reverse index. Order those writes before the transaction
// takes its snapshot. No connection is held while waiting. The preliminary
// read is only a scheduling hint: all evidence is read again inside save.
func (repository *ProviderCacheRepository) saveProviderProjection(
	ctx context.Context,
	response ProviderSuccessfulResponse,
	save func(ProviderSuccessfulResponse) error,
) error {
	graph := response.Graph
	if repository.projections != nil && len(graph.Artists)+len(graph.Releases)+len(graph.Recordings) > 0 {
		provider := response.Ticket.ProviderID
		known, err := readProviderGraphIdentities(ctx, repository.db, provider, graph)
		if err != nil {
			return fmt.Errorf("plan provider projection: %w", err)
		}
		resources := providerProjectionResources(provider, graph, known)
		release, err := repository.projections.Acquire(ctx, resources)
		if err != nil {
			return err
		}
		defer release()
	}
	return retryProviderProjection(ctx, response, save)
}

func providerProjectionResources(
	provider uuid.UUID,
	graph ProviderGraph,
	known map[graphIdentity]uuid.UUID,
) []coordination.ResourceLock {
	prefix := provider.String() + ":"
	var resources []coordination.ResourceLock
	reserve := func(kind, key string) {
		resources = append(resources, coordination.ResourceLock{
			Key: prefix + kind + ":" + key, Mode: coordination.Exclusive,
		})
	}
	// References to existing artists, releases and recordings are reads, not
	// a reason to serialize all releases by an artist or all songs on a disc.
	identity := func(kind, key string) {
		if known[graphIdentity{kind: kind, key: key}] == uuid.Nil {
			reserve(kind, key)
		}
	}
	for _, artist := range graph.Artists {
		identity("artist", artist.ProviderKey)
	}
	for _, release := range graph.Releases {
		identity("release", release.ProviderKey)
	}
	for _, recording := range graph.Recordings {
		identity("recording", recording.ProviderKey)
	}
	for _, entity := range graph.Entities {
		reserve(entity.Kind, entity.ProviderKey)
	}
	for _, track := range graph.Tracks {
		if track.RecordingProviderKey != "" {
			reserve("recording_layout", track.RecordingProviderKey)
		}
	}
	return resources
}
