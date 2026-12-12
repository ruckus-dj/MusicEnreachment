package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

// Call after the output admission gate and before any delivery or epoch lock.
func lockMatchingRecheckOperationRetirement(ctx context.Context, tx bun.Tx, operationID, epoch uuid.UUID) error {
	read := func() (publicationMatchingRecheckMember, error) {
		var member publicationMatchingRecheckMember
		err := tx.NewRaw(`SELECT * FROM matching_local_recheck_publication
			WHERE operation_id=? AND output_epoch=? AND same_path AND predecessor_position_id<>position_id
				AND committed_at IS NULL`, operationID, epoch).Scan(ctx, &member)
		return member, matchingRetirementConflict(err)
	}
	member, err := read()
	if err != nil {
		return err
	}
	if err := lockMatchingRecheckRetirementSources(ctx, tx, member.RecheckID); err != nil {
		return err
	}
	var active uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`).Scan(ctx, &active); err != nil {
		return err
	}
	if active != epoch || member.PredecessorPositionID == nil {
		return ErrPublicationAdmissionConflict
	}
	if err := lockMatchingRecheckRetirementPositions(ctx, tx, []uuid.UUID{*member.PredecessorPositionID, member.PositionID}); err != nil {
		return err
	}
	confirmed, err := read()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(member, confirmed) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func readMatchingRecheckRetirementIncumbent(ctx context.Context, tx bun.Tx, recheckID uuid.UUID) (string, matchingLocalRecheckSnapshot, error) {
	var raw string
	var snapshot matchingLocalRecheckSnapshot
	if err := tx.NewRaw(`SELECT incumbent_snapshot::text FROM matching_local_recheck
		WHERE id=? AND state IN ('waiting','publishing')`, recheckID).Scan(ctx, &raw); err != nil {
		return "", snapshot, matchingRetirementConflict(err)
	}
	if err := decodeStrictJSON([]byte(raw), &snapshot); err != nil || snapshot.Version != 1 || len(snapshot.Sources) == 0 {
		return "", snapshot, ErrPublicationAdmissionConflict
	}
	return raw, snapshot, nil
}

// Take source locks before output epoch/catalog/position locks. The complete
// incumbent matters: manual protection on any of its sources vetoes retirement.
// The mapping set is rediscovered after locking both FK ends and existing rows.
func lockMatchingRecheckRetirementSources(ctx context.Context, tx bun.Tx, recheckID uuid.UUID) error {
	if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
		return err
	}
	raw, snapshot, err := readMatchingRecheckRetirementIncumbent(ctx, tx, recheckID)
	if err != nil {
		return err
	}
	var roots, locations, works, variants []uuid.UUID
	for _, source := range snapshot.Sources {
		roots = appendMatchingRetirementID(roots, source.SourceRootID)
		locations = appendMatchingRetirementID(locations, source.SourceLocationID)
		works = appendMatchingRetirementID(works, source.WorkID)
		variants = appendMatchingRetirementID(variants, source.MediaVariantID)
	}
	if len(variants) == 0 {
		return ErrPublicationAdmissionConflict
	}
	readMappings := func() ([]matchingDeliverySourceLocation, error) {
		var mappings []matchingDeliverySourceLocation
		err := tx.NewRaw(`SELECT work.source_root_id,work.location_id,work.id AS work_id,identity.media_variant_id
			FROM source_work_variant_identity identity JOIN source_analysis_work work ON work.id=identity.work_id
			WHERE identity.media_variant_id IN (?) ORDER BY work.id`, bun.List(variants)).Scan(ctx, &mappings)
		return mappings, err
	}
	mappings, err := readMappings()
	if err != nil {
		return err
	}
	for _, mapping := range mappings {
		roots = appendMatchingRetirementID(roots, mapping.RootID)
		locations = appendMatchingRetirementID(locations, mapping.LocationID)
		works = appendMatchingRetirementID(works, mapping.WorkID)
	}
	for _, scope := range []struct {
		query string
		ids   []uuid.UUID
	}{
		{`SELECT id FROM source_root WHERE id IN (?) ORDER BY id FOR SHARE NOWAIT`, roots},
		{`SELECT id FROM source_location WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, locations},
		{`SELECT id FROM source_analysis_work WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, works},
		{`SELECT id FROM media_variant WHERE id IN (?) ORDER BY source_sha256 NULLS LAST,id FOR UPDATE NOWAIT`, variants},
		{`SELECT work_id FROM source_work_variant_identity WHERE media_variant_id IN (?) ORDER BY work_id FOR SHARE NOWAIT`, variants},
		{`SELECT id FROM track_source WHERE media_variant_id IN (?) ORDER BY id FOR UPDATE NOWAIT`, variants},
		{`SELECT id FROM media_metadata_result result WHERE EXISTS (
			SELECT 1 FROM track_source source WHERE source.media_variant_id IN (?) AND source.source_metadata_result_id=result.id
		) ORDER BY id FOR UPDATE NOWAIT`, variants},
	} {
		if len(scope.ids) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, scope.query, bun.List(scope.ids)); err != nil {
			return fmt.Errorf("guard incumbent retirement source: %w", matchingRetirementConflict(err))
		}
	}
	confirmedMappings, err := readMappings()
	if err != nil {
		return err
	}
	if !slices.Equal(mappings, confirmedMappings) {
		return ErrPublicationAdmissionConflict
	}
	if len(locations) != 0 {
		// Optimistic grouping replaces location memberships under this shared
		// revision fence. Authority changes use exact advisory group keys,
		// including when no authority row has been created.
		if _, err := tx.ExecContext(ctx, `SELECT revision FROM incoming_grouping_state WHERE singleton=true FOR SHARE NOWAIT`); err != nil {
			return matchingRetirementConflict(err)
		}
		var guarded bool
		if err := tx.NewRaw(`SELECT COALESCE(bool_and(pg_try_advisory_xact_lock_shared(key)),true) FROM (
			SELECT DISTINCT hashtext('incoming-group-matching-authority:' || group_id::text) AS key
			FROM incoming_group_member_location WHERE location_id IN (?) ORDER BY key
		) groups`, bun.List(locations)).Scan(ctx, &guarded); err != nil {
			return err
		}
		if !guarded {
			return ErrPublicationAdmissionConflict
		}
	}
	confirmedRaw, _, err := readMatchingRecheckRetirementIncumbent(ctx, tx, recheckID)
	if err != nil {
		return err
	}
	if confirmedRaw != raw {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func appendMatchingRetirementID(ids []uuid.UUID, id uuid.UUID) []uuid.UUID {
	if id != uuid.Nil {
		return append(ids, id)
	}
	return ids
}

func lockMatchingRecheckRetirementPositions(ctx context.Context, tx bun.Tx, ids []uuid.UUID) error {
	type endpoint struct {
		ID          uuid.UUID
		ReleaseID   uuid.UUID
		TrackID     uuid.UUID
		RecordingID *uuid.UUID
	}
	read := func() ([]endpoint, error) {
		var rows []endpoint
		err := tx.NewRaw(`SELECT id,release_id,track_id,recording_id FROM release_track WHERE id IN (?) ORDER BY id`,
			bun.List(ids)).Scan(ctx, &rows)
		return rows, err
	}
	positions, err := read()
	if err != nil {
		return err
	}
	required := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		required[id] = struct{}{}
	}
	if len(positions) == 0 || len(positions) != len(required) {
		return ErrPublicationAdmissionConflict
	}
	var releases, tracks, recordings []uuid.UUID
	for _, position := range positions {
		releases = append(releases, position.ReleaseID)
		tracks = append(tracks, position.TrackID)
		if position.RecordingID != nil {
			recordings = append(recordings, *position.RecordingID)
		}
	}
	for _, scope := range []struct {
		query string
		ids   []uuid.UUID
	}{
		{`SELECT id FROM local_release WHERE id IN (?) ORDER BY id FOR SHARE NOWAIT`, releases},
		{`SELECT id FROM local_track WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, tracks},
		{`SELECT id FROM local_recording WHERE id IN (?) ORDER BY id FOR SHARE NOWAIT`, recordings},
		{`SELECT id FROM release_track WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, ids},
		{`SELECT position_id FROM position_source_authority WHERE position_id IN (?) ORDER BY position_id FOR UPDATE NOWAIT`, ids},
		{`SELECT id FROM track_source WHERE track_id IN (?) ORDER BY id FOR SHARE NOWAIT`, tracks},
	} {
		if len(scope.ids) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, scope.query, bun.List(scope.ids)); err != nil {
			return fmt.Errorf("guard matching retirement endpoint: %w", matchingRetirementConflict(err))
		}
	}
	confirmed, err := read()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(positions, confirmed) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func matchingRetirementConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return err
}
