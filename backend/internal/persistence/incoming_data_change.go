package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func notifyIncomingGroups(ctx context.Context, tx bun.IDB, list, count bool, groups ...uuid.UUID) error {
	if len(groups) == 0 {
		return nil
	}
	return notifyIncomingGroupQuery(ctx, tx, list, count,
		`SELECT DISTINCT group_id FROM unnest(ARRAY[?]::uuid[]) AS ids(group_id)`, bun.List(groups))
}

func notifyIncomingGroupQuery(ctx context.Context, tx bun.IDB, list, count bool, groupsSQL string, args ...any) error {
	if _, err := tx.NewRaw(`WITH groups AS (`+groupsSQL+`), changes AS (
		SELECT jsonb_build_object('scope','incoming-group','id',group_id) AS payload FROM groups
		UNION ALL SELECT jsonb_build_object('scope','incoming-list') WHERE ? AND EXISTS (SELECT 1 FROM groups)
		UNION ALL SELECT jsonb_build_object('scope','incoming-count') WHERE ? AND EXISTS (SELECT 1 FROM groups)
	)
	SELECT pg_notify(?, payload::text) FROM changes`, append(args, list, count, DataChangeChannel)...).Exec(ctx); err != nil {
		return fmt.Errorf("notify incoming group changes: %w", err)
	}
	return nil
}

func notifyIncomingMetadataResults(ctx context.Context, tx bun.IDB, resultIDs []uuid.UUID) error {
	if len(resultIDs) == 0 {
		return nil
	}
	return notifyIncomingGroupQuery(ctx, tx, true, false, `
		SELECT DISTINCT member.group_id
		FROM source_analysis_step step
		JOIN incoming_group_location_execution member ON member.work_id=step.work_id
		WHERE step.step='metadata' AND step.success_metadata_result_id IN (?)`, bun.List(resultIDs))
}

// Only visible metadata changes invalidate incoming rows; provenance, cover,
// and other observation bookkeeping are not part of this notification.
func updateIncomingMetadataResult(ctx context.Context, tx bun.IDB, statement string, args ...any) error {
	var changes []struct {
		ID      uuid.UUID
		Changed bool
	}
	if err := artistSearchWriteReturning(tx, artistSearchMetadataMutation, statement,
		`new.id, (old.observed_tags, old.tag_encoding) IS DISTINCT FROM (new.observed_tags, new.tag_encoding) AS changed`,
		`id, changed`, args...).Scan(ctx, &changes); err != nil {
		return err
	}
	var resultIDs []uuid.UUID
	for _, change := range changes {
		if change.Changed {
			resultIDs = append(resultIDs, change.ID)
		}
	}
	return notifyIncomingMetadataResults(ctx, tx, resultIDs)
}
