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
