package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type providerGraphKeyGroup struct {
	kind string
	keys []string
}

func providerGraphRegistryKeys(graph ProviderGraph) [3]providerGraphKeyGroup {
	artistKeys := make([]string, 0, len(graph.Artists))
	for _, artist := range graph.Artists {
		artistKeys = append(artistKeys, artist.ProviderKey)
	}
	releaseKeys := make([]string, 0, len(graph.Releases))
	for _, release := range graph.Releases {
		releaseKeys = append(releaseKeys, release.ProviderKey)
	}
	recordingKeys := make([]string, 0, len(graph.Recordings))
	for _, recording := range graph.Recordings {
		recordingKeys = append(recordingKeys, recording.ProviderKey)
	}
	return [3]providerGraphKeyGroup{{"artist", artistKeys}, {"release", releaseKeys}, {"recording", recordingKeys}}
}

// readProviderGraphIdentities reads exact registry keys, not the normalized
// keys used for topology revisions. A missing entry is not an insertion proof.
func readProviderGraphIdentities(ctx context.Context, db bun.IDB, providerID uuid.UUID, graph ProviderGraph) (map[graphIdentity]uuid.UUID, error) {
	identities := make(map[graphIdentity]uuid.UUID, len(graph.Artists)+len(graph.Releases)+len(graph.Recordings))
	for _, group := range providerGraphRegistryKeys(graph) {
		if len(group.keys) == 0 {
			continue
		}
		var rows []struct {
			ProviderKey string
			ID          uuid.UUID
		}
		query := `SELECT provider_key, id FROM ` + providerCatalogTableName(group.kind) + ` WHERE provider_id=? AND provider_key IN (?)`
		if err := db.NewRaw(query, providerID, bun.List(group.keys)).Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("read provider graph %s identities: %w", group.kind, err)
		}
		for _, row := range rows {
			identities[graphIdentity{group.kind, row.ProviderKey}] = row.ID
		}
	}
	return identities, nil
}
