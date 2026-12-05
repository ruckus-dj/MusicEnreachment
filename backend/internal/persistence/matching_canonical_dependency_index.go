package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func canonicalDependenciesJSON(deps *MatchingCanonicalDependencies) any {
	if deps == nil {
		return nil
	}
	// This snapshot contains only strings, integers, UUIDs and slices.
	encoded, _ := json.Marshal(deps)
	return string(encoded)
}

func insertMatchingCanonicalDependencyIndex(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string, deps *MatchingCanonicalDependencies) error {
	if deps == nil {
		return nil
	}
	insert := func(kind, key string, observed any) error {
		_, err := tx.NewRaw(`INSERT INTO incoming_match_canonical_dependency
			(group_id,evaluation_revision,provider_source_id,configuration_identity,entity_kind,provider_key,observed_revision)
			VALUES (?,?,?,?,?,?,?)`, groupID, revision, deps.Scope.ProviderSourceID, deps.Scope.ConfigurationIdentity, kind, key, observed).Exec(ctx)
		if err != nil {
			return fmt.Errorf("insert matching canonical dependency index: %w", err)
		}
		return nil
	}
	for _, ref := range deps.Entities {
		var observed any = ref.ContentRevision
		if ref.Absent {
			observed = nil
		}
		if err := insert(ref.Kind, ref.MBID, observed); err != nil {
			return err
		}
	}
	for _, ref := range deps.Discographies {
		if err := insert("artist_discography", ref.ArtistMBID, ref.ContentRevision); err != nil {
			return err
		}
	}
	return nil
}
