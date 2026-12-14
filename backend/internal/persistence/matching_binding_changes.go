package persistence

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type matchingBindingScope struct {
	kind       string
	providerID uuid.UUID
}

type matchingBindingIDs struct {
	local, entities map[uuid.UUID]struct{}
}

// matchingBindingChanges collects successful writes only. A matching writer
// queues their union once, separately from any source-selection authority.
type matchingBindingChanges map[matchingBindingScope]matchingBindingIDs

func (changes matchingBindingChanges) add(kind string, providerID, localID, entityID uuid.UUID) {
	if changes == nil {
		return
	}
	scope := matchingBindingScope{kind, providerID}
	ids, ok := changes[scope]
	if !ok {
		ids = matchingBindingIDs{make(map[uuid.UUID]struct{}), make(map[uuid.UUID]struct{})}
		changes[scope] = ids
	}
	ids.local[localID] = struct{}{}
	ids.entities[entityID] = struct{}{}
}

func (changes matchingBindingChanges) request(ctx context.Context, tx bun.Tx, alreadyRequested []uuid.UUID) error {
	return changes.requestWithSources(ctx, tx, alreadyRequested, nil)
}

// Only an actual addition of a compatible source authorizes automatic audio
// comparison on other editions. Never expand this by media variant.
func (changes matchingBindingChanges) requestWithSources(ctx context.Context, tx bun.Tx, alreadyRequested, addedTracks []uuid.UUID) error {
	if len(addedTracks) != 0 {
		var siblings []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE track_id IN (?)
			AND NOT (id = ANY(ARRAY[?]::uuid[])) ORDER BY id`, bun.List(addedTracks), bun.List(alreadyRequested)).Scan(ctx, &siblings); err != nil {
			return err
		}
		if len(siblings) != 0 {
			var epoch uuid.UUID
			if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
				return err
			}
			if err := requestPublicationReconciliationWith(ctx, tx, epoch, siblings, []string{"source_selection", publicationBindingChangeScope}); err != nil {
				return err
			}
			alreadyRequested = append(slices.Clone(alreadyRequested), siblings...)
		}
	}
	var affected []uuid.UUID
	for scope, ids := range changes {
		positions, err := readPublicationBindingPositions(ctx, tx, scope.kind, scope.providerID,
			slices.Collect(maps.Keys(ids.local)), slices.Collect(maps.Keys(ids.entities)))
		if err != nil {
			return err
		}
		affected = append(affected, positions...)
	}
	if len(affected) == 0 {
		return nil
	}
	return requestPublicationBindingChanges(ctx, tx, affected, alreadyRequested)
}
