package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// Only the admission that changed false to true can return this selection.
// A same-value write can leave manual_track_revision unchanged, so also
// compare the actual row versions, including both inventory identities.
type localFirstSelection struct {
	HoldID          uuid.UUID `json:"hold_id"`
	RecheckID       uuid.UUID `json:"recheck_id"`
	OwnerRevision   int64     `json:"owner_revision"`
	TrackRevision   int64     `json:"track_revision"`
	SourceVersion   string    `json:"source_version"`
	LocationVersion string    `json:"location_version"`
	WorkVersion     string    `json:"work_version"`
}

// Recovered MusicBrainz also carries LocalLayout, but has a provider edition
// and no original Local grant for the association.
func localFirstSelectionCandidate(album *PublicationAutoAlbumRequest, position, association uuid.UUID, source PublicationSourceSelection) (*publicationAutoAlbumLocalLayout, *publicationAutoAlbumLocalSource) {
	if album.position(position).ProviderEdition != nil || album.PositionSourceDecisionMethod(position) != "automatic" ||
		!album.AllowsPositionSource(position, source, association) {
		return nil, nil
	}
	layout, err := decodePublicationLocalLayout(album.LocalLayout)
	if err != nil || layout.LocalApplyOperationID != album.ApplyOperationID || layout.LocalReleaseID != album.ReleaseID {
		return nil, nil
	}
	for i := range layout.Sources {
		entry := &layout.Sources[i]
		if entry.TrackSourceInserted && entry.TrackSourceID == association && entry.ReleaseTrackID == position &&
			entry.LocalTrackID != uuid.Nil && publicationLocalSourceMatchesSelection(*entry, &source) {
			return &layout, entry
		}
	}
	return nil, nil
}

// Follow settlement's location -> work -> variant -> recheck order before
// taking authority, album or publication ownership. Separate statements keep
// the order independent of the join plan. The proof below rechecks membership.
// Reset already owns the queued attempt under the exclusive output gate.
// A busy source must abort the transaction, never look like missing evidence.
func lockLocalFirstSelection(ctx context.Context, tx bun.Tx, source PublicationSourceSelection, applyID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT id FROM source_location WHERE id=? FOR SHARE NOWAIT`, source.LocationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM source_analysis_work WHERE id=? FOR SHARE NOWAIT`, source.WorkID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT source_sha256 FROM media_variant WHERE source_sha256=? FOR NO KEY UPDATE NOWAIT`, source.MediaVariantID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT id FROM matching_local_recheck WHERE local_apply_operation_id=? FOR SHARE NOWAIT`, applyID)
	return err
}

func localFirstAdmissionError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" {
		return fmt.Errorf("%w: %w", ErrAutomaticAlbumCurrentInputsChanged, err)
	}
	return err
}

func observeLocalFirstSelection(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, source PublicationSourceSelection,
	owner int64, layout *publicationAutoAlbumLocalLayout, entry *publicationAutoAlbumLocalSource,
) (*localFirstSelection, error) {
	scope := attempt.CurrentFirstScope
	if scope.Version != 1 || scope.Album.OutputEpoch != attempt.Epoch || scope.PositionID != attempt.PositionID ||
		scope.ExplicitReleaseID != uuid.Nil || scope.Receipt != nil {
		return nil, nil
	}
	w := localFirstSelection{HoldID: source.HoldUUID, OwnerRevision: owner}
	err := tx.NewRaw(`SELECT r.id,m.revision,s.xmin::text,l.xmin::text,w.xmin::text
		FROM track_source s JOIN manual_track_revision m ON m.track_id=s.track_id
		JOIN release_track p ON p.track_id=s.track_id
		JOIN publication_owner_revision o ON o.position_id=p.id
		JOIN provider_local_track b ON b.local_track_id=p.track_id AND b.provider_id=? AND b.provider_track_id=?
		JOIN provider_release_track t ON t.id=b.provider_track_id AND t.provider_id=b.provider_id
			AND t.present AND t.release_id=? AND t.medium=p.medium AND t.position=p.position
		JOIN matching_local_recheck_source h ON h.media_variant_id=s.media_variant_id
		JOIN matching_local_recheck r ON r.id=h.recheck_id
		JOIN source_location l ON l.id=h.source_location_id
		JOIN source_analysis_work w ON w.id=h.work_id
		JOIN incoming_group g ON g.id=? AND g.revision=? AND NOT g.manual
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE s.id=? AND s.track_id=? AND s.media_variant_id=? AND s.selected AND s.compatible
		AND b.method='automatic' AND s.decision_method='automatic' AND s.decision_origin='local_fallback'
		AND p.id=? AND p.release_id=? AND o.revision=?
		AND h.work_id=? AND h.source_location_id=? AND h.source_root_id=?
		AND r.local_apply_operation_id=? AND r.state='waiting'
		AND EXISTS (SELECT FROM jsonb_array_elements(r.incumbent_snapshot->'sources') entry
			WHERE entry->>'track_source_id'=s.id::text AND entry->>'work_id'=w.id::text
			AND entry->>'track_source_inserted'='true' AND entry->>'track_source_selected'='false'
			AND entry->>'track_source_metadata_result_id' IS NOT DISTINCT FROM s.source_metadata_result_id::text)
		AND NOT EXISTS (SELECT FROM matching_local_recheck_source other
			WHERE other.media_variant_id=s.media_variant_id AND (other.recheck_id<>r.id OR other.work_id<>h.work_id))
		AND COALESCE(a.mode,'automatic')='automatic' AND COALESCE(a.revision,0)=?
		AND NOT EXISTS (SELECT FROM release_track WHERE track_id=s.track_id AND id<>p.id)
		AND NOT EXISTS (SELECT FROM track_source WHERE media_variant_id=s.media_variant_id AND id<>s.id)
		AND NOT EXISTS (SELECT FROM position_source_authority WHERE position_id=p.id)
		FOR SHARE OF m,o,r,h,l,w,g,b,t NOWAIT`, localProviderID, entry.ProviderTrackID, layout.ProviderReleaseID,
		layout.GroupID, layout.GroupRevision, scope.AssociationID, entry.LocalTrackID,
		source.MediaVariantID, scope.PositionID, layout.LocalReleaseID, owner, source.WorkID, source.LocationID,
		source.RootID, layout.LocalApplyOperationID, layout.AuthorityRevision).
		Scan(ctx, &w.RecheckID, &w.TrackRevision, &w.SourceVersion, &w.LocationVersion, &w.WorkVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("observe Local FIRST selection: %w", err)
	}
	return &w, nil
}

// A manual FIRST through another copy can confirm the same selection without
// touching either original lifecycle row. Include the original work in the
// ordered admission write once, while both rows still witness that selection.
// This leaves the candidate digest, association and manual rematch inputs intact.
func advanceManualFirstLifecycle(ctx context.Context, tx bun.Tx, epoch, association uuid.UUID, audio PublicationAudioInput) error {
	var work uuid.UUID
	var revision int64
	err := tx.NewRaw(`SELECT h.work_id,w.revision FROM track_source s
		JOIN manual_track_revision m ON m.track_id=s.track_id
		JOIN release_track p ON p.track_id=s.track_id
		JOIN track_publication_attempt a ON a.position_id=p.id AND a.epoch=?
		JOIN publication_owner_revision o ON o.position_id=p.id
		JOIN publication_source_hold h ON h.operation_id=a.operation_id AND h.media_variant_id=s.media_variant_id
		JOIN publication_source_lifecycle l ON l.identity_kind='location' AND l.identity_id=h.source_location_id
		JOIN publication_source_lifecycle w ON w.identity_kind='work' AND w.identity_id=h.work_id
		WHERE s.id=? AND s.selected AND s.media_variant_id=? AND s.decision_method='automatic' AND s.decision_origin='local_fallback'
		AND h.work_id<>? AND h.source_location_id<>? AND l.xmin=s.xmin AND w.xmin=s.xmin
		AND a.current_first_scope->>'association_id'=s.id::text
		AND a.current_first_scope#>>'{local_selection,owner_revision}'=o.revision::text
		AND a.current_first_scope#>>'{local_selection,hold_id}'=h.hold_uuid::text
		AND a.current_first_scope#>>'{local_selection,source_version}'=s.xmin::text
		AND a.current_first_scope#>>'{local_selection,track_revision}'=m.revision::text`,
		epoch, association, audio.MediaVariantID, audio.WorkID, audio.LocationID).Scan(ctx, &work, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return advancePublicationSourceLifecycle(ctx, tx, []uuid.UUID{audio.LocationID}, []uuid.UUID{audio.WorkID})
	}
	if err != nil {
		return err
	}
	if err := advancePublicationSourceLifecycle(ctx, tx, []uuid.UUID{audio.LocationID}, []uuid.UUID{audio.WorkID, work}); err != nil {
		return err
	}
	// The witness may have been consumed between the read and the upsert.
	var current int64
	if err := tx.NewRaw(`SELECT revision FROM publication_source_lifecycle WHERE identity_kind='work' AND identity_id=?`, work).Scan(ctx, &current); err != nil {
		return err
	}
	if current != revision+1 {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// Called before retiring the exact attempt and hold. Any failed retirement
// rolls back the selection write as well.
func releaseLocalFirstSelection(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, hold *PublicationSourceHold) error {
	scope := attempt.CurrentFirstScope
	if scope == nil || scope.LocalSelection == nil || attempt.IntentKind != "audio" || attempt.ResumeMode != PublicationResumeModePrepare ||
		attempt.CurrentFirstStart != nil || attempt.PreparedCandidate != nil || attempt.SourceRepublishStart != nil || attempt.ManualRewriteStart != nil ||
		attempt.ExpectedGeneration != nil || attempt.ExecutionStart != nil || hold.OperationID != attempt.OperationID ||
		hold.Epoch != attempt.Epoch || hold.ReceiptTrackSourceID != nil || hold.ReceiptTrackID != nil {
		return nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || input.SourceAuthorityMode != "automatic" || input.Audio == nil || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio) {
		return nil
	}
	source := PublicationSourceSelection{
		RootID: hold.SourceRootID, LocationID: hold.SourceLocationID, WorkID: hold.WorkID,
		MediaVariantID: hold.MediaVariantID, ConfiguredPath: hold.ConfiguredPath, InventoryPath: hold.InventoryPath,
		RelativePath: hold.RelativePath, SizeBytes: hold.SizeBytes, MTime: hold.Mtime, HoldUUID: hold.HoldUUID,
	}
	layout, entry := localFirstSelectionCandidate(&scope.Album, scope.PositionID, scope.AssociationID, source)
	if layout == nil {
		return nil
	}
	if err := lockLocalFirstSelection(ctx, tx, source, scope.Album.ApplyOperationID); err != nil {
		return err
	}
	authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, layout.GroupID)
	if err != nil || authority.Mode != "automatic" || authority.Revision != layout.AuthorityRevision {
		return err
	}
	published, err := lockMatchingAlbumCurrent(ctx, tx, scope.Album.ReleaseID)
	if err != nil || published {
		return err
	}
	// operation_source_work_hold.work_id takes KEY SHARE on the work FK.
	// Upgrade only after the blocking album locks. The subsequent statements
	// use fresh snapshots, including the final check for foreign holds.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM source_analysis_work WHERE id=? FOR UPDATE NOWAIT`, source.WorkID); err != nil {
		return err
	}
	// Fence new borrowers without waiting on an admission that already
	// owns a lifecycle row and needs a variant FK lock.
	var locked uuid.UUID
	err = tx.NewRaw(`SELECT s.id FROM track_source s
		JOIN local_track t ON t.id=s.track_id JOIN media_variant v ON v.source_sha256=s.media_variant_id
		JOIN track_publication_attempt a ON a.operation_id=? AND a.position_id=?
		JOIN publication_source_hold h ON h.operation_id=a.operation_id AND h.hold_uuid=?
		JOIN publication_source_lifecycle l ON l.identity_kind='location' AND l.identity_id=?
		JOIN publication_source_lifecycle w ON w.identity_kind='work' AND w.identity_id=?
		JOIN automatic_publication_outcome o ON o.apply_operation_id=? AND o.output_epoch=? AND o.release_id=?
			AND o.position_id=? AND o.state='admitted' AND o.publication_operation_id=?
		WHERE s.id=? AND s.media_variant_id=? AND l.xmin=s.xmin AND w.xmin=s.xmin
		FOR UPDATE OF s,t,v,a,h NOWAIT FOR SHARE OF l,w,o NOWAIT`,
		attempt.OperationID, attempt.PositionID, hold.HoldUUID, hold.SourceLocationID, hold.WorkID,
		scope.Album.ApplyOperationID, attempt.Epoch, scope.Album.ReleaseID, attempt.PositionID, attempt.OperationID,
		scope.AssociationID, hold.MediaVariantID).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	w := scope.LocalSelection
	current, err := observeLocalFirstSelection(ctx, tx, attempt, source, w.OwnerRevision, layout, entry)
	if err != nil || current == nil || *current != *w {
		return err
	}
	shared, err := matchingLocalRecheckTransferAssociationSharedTx(ctx, tx, w.RecheckID, scope.AssociationID)
	if err != nil || shared {
		return err
	}
	if err := validatePublicationSource(ctx, tx, scope.PositionID, source, *input.Audio); err != nil {
		if publicationCandidateAuthorityMismatch(err) {
			return nil
		}
		return err
	}
	_, err = trackSourceWrite(tx, `UPDATE track_source s SET selected=false,updated_at=now()
		WHERE s.id=? AND s.xmin::text=? AND s.selected AND s.media_variant_id=?
		AND NOT EXISTS (SELECT FROM publication_source_hold WHERE operation_id<>?
			AND (media_variant_id=s.media_variant_id OR work_id=? OR source_location_id=?))
		AND NOT EXISTS (SELECT FROM matching_local_recheck_source WHERE recheck_id<>?
			AND (work_id=? OR source_location_id=?))
		AND NOT EXISTS (SELECT FROM operation_source_work_hold WHERE work_id=?)
		AND NOT EXISTS (SELECT FROM source_cleanup_owner c JOIN source_work_variant_identity i ON i.work_id=c.work_id
			WHERE i.media_variant_id=s.media_variant_id)
		AND NOT EXISTS (SELECT FROM publication_install_endpoint e LEFT JOIN release_track p
			ON e.endpoint_kind='position' AND e.endpoint_value=p.id::text WHERE e.operation_id=? OR p.release_id=?)`,
		scope.AssociationID, w.SourceVersion, source.MediaVariantID,
		attempt.OperationID, source.WorkID, source.LocationID, w.RecheckID, source.WorkID, source.LocationID,
		source.WorkID, attempt.OperationID, scope.Album.ReleaseID).Exec(ctx)
	return err
}

func releaseQueuedLocalFirstSelections(ctx context.Context, tx bun.Tx, epoch uuid.UUID) error {
	var attempts []TrackPublicationAttempt
	if err := tx.NewRaw(`SELECT a.* FROM track_publication_attempt a
		JOIN operation o ON o.id=a.operation_id AND o.kind='publish_track_v1'
			AND o.state='queued' AND o.stage='queued' AND o.attempt=1 AND o.started_at IS NULL
		JOIN river_job j ON j.id=o.river_job_id AND j.kind='publish_track_v1' AND j.queue=? AND j.args->>'operation_id'=o.id::text
		JOIN publication_source_hold h ON h.operation_id=o.id AND h.river_job_id=j.id AND h.application_attempt=o.attempt
		WHERE a.epoch=? AND a.phase='queued' AND a.current_first_scope->'local_selection' IS NOT NULL
		AND j.state IN ('available','pending','retryable','scheduled') AND j.attempted_at IS NULL AND j.attempt=0
		ORDER BY a.position_id FOR UPDATE OF a,o,j,h NOWAIT`, publication.PreparationQueue, epoch).Scan(ctx, &attempts); err != nil {
		return err
	}
	for i := range attempts {
		attempt := &attempts[i]
		hold, err := readPublicationHandoffHold(ctx, tx, PublicationDeliveryGuard{OperationID: attempt.OperationID})
		if err != nil {
			return err
		}
		if hold != nil {
			if err := releaseLocalFirstSelection(ctx, tx, attempt, hold); err != nil {
				return err
			}
		}
	}
	return nil
}
