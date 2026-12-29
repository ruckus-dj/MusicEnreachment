package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type catalogMatchPlan struct {
	planner   MetadataSourcePlanner
	preview   CatalogMatchPreview
	provider  uuid.UUID
	manual    bool
	changed   int
	newManual int
	rows      []catalogMatchRow
	proof     manualRematchProof
	saved     string
}

type catalogMatchRow struct {
	PositionID, TrackID, OldTrack, OldEdition uuid.UUID
	RecordingID                               uuid.UUID `json:"-"`
	Manual, Shared, ForeignEdge               bool
	Busy, Pending, GuardValid, Proven         bool
	Origin, GuardCode, Witness                string
	BoundMBKey                                string
	BoundLocalID                              uuid.UUID
	RecordingBound                            bool
	InputRevision                             int64
}

// The effective pair comes only from the accepted map. A position pin
// suppresses even a covered album pair. The file's provenance is independent.
// Compare canonical keys for matching, but only an exact edge grants publication rights.
const catalogMatchRowsSQL = `SELECT r.id AS position_id,r.track_id,r.recording_id,b.provider_track_id AS old_track,
	b.binding_release_id AS old_edition,COALESCE(b.method='manual',false) AS manual,
	b.binding_release_id IS NOT NULL AND b.binding_release_id IS DISTINCT FROM live.provider_release_id AS foreign_edge,
	EXISTS (SELECT FROM release_track x WHERE x.track_id=r.track_id AND x.id<>r.id) AS shared,
	COALESCE(m.revision,0) AS input_revision,origin.code AS origin,gp.code AS guard_code,
	(p.position_id IS NULL OR (effective.decision_id IS NOT NULL AND pair.provider_track_id IS NOT NULL
		AND (a.position_id IS NULL OR (a.publication_epoch,a.publication_generation,a.media_variant_id)=(p.epoch,p.generation,p.source_sha256))
		AND (p.metadata_provider_id IS NULL OR EXISTS (SELECT FROM provider_release_track retained
			WHERE (retained.provider_id,retained.release_id,retained.id)=(p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id))))) AS proven,
	EXISTS (SELECT FROM track_publication_attempt t WHERE t.position_id=r.id AND t.epoch=n.output_epoch
		UNION ALL SELECT FROM publication_prepared_install_permit i WHERE i.position_id=r.id AND i.epoch=n.output_epoch
		UNION ALL SELECT FROM publication_ordinary_install_permit i WHERE i.epoch=n.output_epoch
			AND r.id IN (i.position_id,i.predecessor_position_id)
		UNION ALL SELECT FROM publication_automatic_album_position job JOIN publication_automatic_album batch
			USING (apply_operation_id,album_delivery) WHERE batch.output_epoch=n.output_epoch AND job.position_id=r.id AND NOT job.done
		UNION ALL SELECT FROM matching_local_recheck_publication h WHERE h.output_epoch=n.output_epoch
			AND (h.position_id=r.id OR (h.predecessor_position_id=r.id AND (h.committed_at IS NULL OR NOT h.same_path)))) AS busy,
	(g.position_id IS NOT NULL OR q.requested_generation>q.reconciled_generation OR EXISTS (
		SELECT FROM publication_reconciliation_dirty_scope d WHERE d.position_id=r.id AND d.output_epoch=n.output_epoch
			AND d.generation>COALESCE(q.reconciled_generation,0))) IS TRUE AS pending,
	(g.request_id IS NOT NULL AND g.generation=p.generation AND g.output_epoch=p.epoch
		AND (g.provider_id,g.edition_id,g.provider_track_id)=(effective.provider_id,effective.provider_release_id,pair.provider_track_id)
		AND NOT EXISTS (SELECT FROM publication_reconciliation_dirty_scope other
			WHERE other.position_id=g.position_id AND other.output_epoch=g.output_epoch
			AND other.generation>q.reconciled_generation AND other.scope<>g.scope)
		AND EXISTS (SELECT FROM publication_reconciliation_dirty_scope d
			WHERE d.position_id=g.position_id AND d.output_epoch=g.output_epoch AND d.scope=g.scope
			AND d.generation>q.reconciled_generation AND d.generation<=q.requested_generation AND
			((gp.code='local' AND g.scope='` + localReviewScope + `' AND pt.id IS NOT NULL AND d.provider_delta IS NULL) OR
			(gp.code='musicbrainz' AND g.scope='` + musicbrainzMetadataReconciliationScope + `' AND st.track_id IS NOT NULL
				AND d.provider_delta IS NOT NULL)))) IS TRUE AS guard_valid,
	loc.provider_recording_id AS bound_local_id,
	COALESCE(mb_alias.target_provider_key,mb.binding_provider_key) AS bound_mb_key,
	EXISTS (SELECT FROM provider_local_recording rb
		WHERE rb.local_recording_id=r.recording_id AND rb.provider_id=rec.provider_id
		AND rb.provider_recording_id=rec.id) AS recording_bound,
	jsonb_build_array(r,track.metadata_revision,lr.metadata_revision,a,own.revision,rec.id,rec.provider_key,st,
		rp.code,rec.title,alias.target_mbid,
		p.source_probe_result_id,p.source_filename,p.validated_at,
		(SELECT jsonb_agg(s ORDER BY s.id) FROM track_source s WHERE s.track_id=r.track_id),
		(SELECT jsonb_agg(rb ORDER BY rb.provider_id) FROM provider_local_recording rb WHERE rb.local_recording_id=r.recording_id))::text AS witness
	FROM release_track r CROSS JOIN publication_namespace_state n
	JOIN local_track track ON track.id=r.track_id
	LEFT JOIN local_recording lr ON lr.id=r.recording_id
	LEFT JOIN provider_local_recording loc ON loc.local_recording_id=r.recording_id
		AND loc.provider_id=(SELECT id FROM provider WHERE code='local')
	LEFT JOIN provider_local_recording mb ON mb.local_recording_id=r.recording_id
		AND mb.provider_id=(SELECT id FROM provider WHERE code='musicbrainz')
	LEFT JOIN musicbrainz_accepted_alias mb_alias ON mb_alias.provider_id=mb.provider_id
		AND mb_alias.entity_kind='recording' AND mb_alias.old_provider_key=mb.binding_provider_key
	LEFT JOIN manual_track_revision m ON m.track_id=r.track_id
	LEFT JOIN publication_owner_revision own ON own.position_id=r.id
	LEFT JOIN position_source_authority a ON a.position_id=r.id
	LEFT JOIN provider_local_release live ON live.local_release_id=r.release_id AND live.provider_id=?
	LEFT JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.provider_id=?
	LEFT JOIN track_publication p ON p.position_id=r.id AND p.epoch=n.output_epoch
	LEFT JOIN provider origin ON origin.id=p.metadata_provider_id
	LEFT JOIN publication_reconciliation_request q ON q.position_id=r.id AND q.output_epoch=n.output_epoch
	LEFT JOIN metadata_source_guard g ON g.position_id=r.id
	LEFT JOIN provider gp ON gp.id=g.provider_id
	LEFT JOIN LATERAL (SELECT * FROM metadata_edition e WHERE e.release_id=r.release_id
		AND (e.position_id=r.id OR e.position_id IS NULL) ORDER BY e.position_id NULLS LAST LIMIT 1) effective ON true
	LEFT JOIN metadata_edition_track pair ON pair.decision_id=effective.decision_id AND pair.position_id=r.id
	LEFT JOIN provider_release ed ON ed.id=effective.provider_release_id
	LEFT JOIN provider_source src ON src.id=? AND src.provider_id=effective.provider_id
	LEFT JOIN provider_source_release_track st ON st.provider_source_id=src.id AND st.track_id=pair.provider_track_id
		AND st.release_id=ed.id AND st.present
	LEFT JOIN provider_release_track pt ON pt.id=pair.provider_track_id AND pt.release_id=ed.id AND pt.present
	LEFT JOIN provider_recording rec ON rec.id=CASE WHEN effective.provider_id=? THEN pt.recording_id ELSE st.recording_id END
	LEFT JOIN provider rp ON rp.id=rec.provider_id
	LEFT JOIN musicbrainz_accepted_alias alias ON alias.provider_id=rec.provider_id AND alias.entity_kind='recording'
		AND alias.old_provider_key=rec.binding_provider_key
	WHERE n.singleton AND r.release_id=? ORDER BY r.medium,r.position,r.id`

func catalogRecording(code string, id uuid.UUID, key, label string) *CatalogMatchRecording {
	switch code {
	case "musicbrainz":
		if !providerValidMBID(key) {
			return nil
		}
		id = uuid.MustParse(key)
	case "local":
		if id == uuid.Nil {
			return nil
		}
	default:
		return nil
	}
	return &CatalogMatchRecording{code, id, label}
}

func (plan *catalogMatchPlan) positions(ctx context.Context, tx bun.Tx, source catalogdb.Source) (string, error) {
	preview := &plan.preview
	var snapshot metadataSourceSnapshot
	state, err := snapshot.read(ctx, tx, preview.ReleaseID)
	if err != nil {
		return "", err
	}
	inputs := metadataSourceInputs{planner: plan.planner}
	if err := inputs.read(ctx, tx, preview.ReleaseID, source); err != nil {
		return "", err
	}
	if len(inputs.Current) == 0 {
		return "", sql.ErrNoRows
	}
	preview.AlbumPinned = state.Album.Pinned != nil
	current := make(map[uuid.UUID]TrackPublication)
	for _, pub := range inputs.Current {
		current[pub.PositionID] = pub
	}
	guards := make(map[uuid.UUID]MetadataSourceGuard)
	for _, guard := range inputs.Guards {
		guards[guard.PositionID] = guard
	}
	if err := tx.NewRaw(catalogMatchRowsSQL, plan.provider, plan.provider, source.ID, localProviderID, preview.ReleaseID).Scan(ctx, &plan.rows); err != nil {
		return "", err
	}
	if len(plan.rows) != len(state.Tracks) {
		return "", ErrCatalogMatchStale
	}
	for i, track := range state.Tracks {
		row := &plan.rows[i]
		if track.ID != row.PositionID {
			return "", ErrCatalogMatchStale
		}
		p := CatalogMatchPosition{
			PositionID: track.ID, RecordingID: row.RecordingID, Medium: track.Medium, Position: track.Position, Title: track.Title,
			Pending: row.Pending || row.Busy, Comparison: "unknown", RecordingBound: row.RecordingBound,
		}
		if snapshot.album.DecisionID != uuid.Nil {
			p.Album = snapshot.accepted(track.ID, nil)
		}
		if track.Pinned != nil {
			p.Pin = snapshot.accepted(track.ID, track.Pinned)
		}
		if row.OldTrack != uuid.Nil {
			p.Before = &MetadataSourceKey{preview.Provider, row.OldEdition, row.OldTrack}
		}
		if pub, ok := current[track.ID]; ok {
			p.Published, p.RelativePath = true, pub.RelativePath
			var tags PublicationCommitMetadata
			var ownership PublicationCurrentOwnership
			row.Proven = row.Proven && pub.Generation != uuid.Nil && frozenPublicationRelativePath(pub.RelativePath) &&
				strictMetadata(pub.ActualMetadata, &tags) == nil && tags.Version == 1 &&
				decodePublicationCurrentContract(pub.Ownership, &ownership) == nil && validInstalledPublicationOwnership(ownership)
			origin := PublicationMetadataSource{pub.MetadataProviderID, pub.MetadataReleaseID, pub.MetadataTrackID}
			p.OriginUnknown = !origin.complete() || row.Origin == ""
			if !p.OriginUnknown {
				p.Current = &MetadataSourceKey{row.Origin, origin.EditionID, origin.ProviderTrackID}
			}
		}
		if guard, ok := guards[track.ID]; ok {
			p.PendingSource = &MetadataSourceKey{row.GuardCode, guard.EditionID, guard.ProviderTrackID}
			if row.Proven && row.GuardValid && !row.Busy && !inputs.Active && guard.RequestID != uuid.Nil {
				err := inputs.checkCatalogMatchGuard(ctx, tx, preview.ReleaseID, current[track.ID], guard, source, nil)
				if catalogConfirmationBusy(err) {
					return "", err
				}
				if err != nil && !errors.Is(err, ErrPublicationAdmissionConflict) && !errors.Is(err, sql.ErrNoRows) &&
					!errors.Is(err, ErrPublicationAssetPreparationConflict) && !errors.Is(err, ErrLocalOutputUnconfirmed) &&
					!errors.Is(err, ErrIncomingMatchConflict) && !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
					return "", err
				}
				p.PendingProven = err == nil
			}
		}
		preview.Positions = append(preview.Positions, p)
	}
	return metadataDigest(state.Token, inputs, plan.rows)
}

// Only decisions and their complete maps must survive byte for byte. The
// initial-assignment marker is consumed when a new live link takes its slot.
const catalogMatchSavedSQL = `SELECT jsonb_build_array(
	(SELECT jsonb_agg(e ORDER BY e.decision_id) FROM metadata_edition e WHERE e.release_id=?),
	(SELECT jsonb_agg(m ORDER BY m.decision_id,m.position_id) FROM metadata_edition_track m WHERE m.release_id=?))::text`

func (plan *catalogMatchPlan) readOwners(ctx context.Context, tx bun.Tx, intent CatalogMatchIntent) error {
	var occupied, detached, outside, retained bool
	err := tx.NewRaw(`SELECT p.id,b.provider_release_id,COALESCE(b.method='manual',false),
		EXISTS (SELECT FROM provider_local_release other WHERE other.provider_id=p.id
			AND other.provider_release_id=t.id AND other.local_release_id<>x.album),
		EXISTS (SELECT FROM metadata_edition owner WHERE owner.provider_id=p.id
			AND owner.provider_release_id=t.id AND owner.release_id<>x.album),
		EXISTS (SELECT FROM provider_local_track link WHERE link.provider_id=p.id
			AND link.binding_release_id IN (t.id,b.provider_release_id)
			AND NOT EXISTS (SELECT FROM release_track r WHERE r.release_id=x.album AND r.track_id=link.local_track_id)),
		EXISTS (SELECT FROM track_publication c JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=c.epoch
			JOIN release_track r ON r.id=c.position_id LEFT JOIN metadata_source_guard g ON g.position_id=c.position_id
			WHERE r.release_id<>x.album AND ((c.metadata_provider_id=p.id AND c.metadata_release_id=t.id)
				OR (g.provider_id=p.id AND g.edition_id=t.id)))
		FROM (VALUES (?::uuid)) x(album) CROSS JOIN provider p JOIN provider_release t ON t.provider_id=p.id
		LEFT JOIN provider_local_release b ON b.provider_id=p.id AND b.local_release_id=x.album
		WHERE p.code=? AND t.id=?`, intent.ReleaseID, intent.Provider, intent.EditionID).
		Scan(ctx, &plan.provider, &plan.preview.BeforeEdition, &plan.manual, &occupied, &detached, &outside, &retained)
	if err != nil {
		return err
	}
	if occupied || detached || outside {
		plan.preview.block(uuid.Nil, "edition_owned")
	}
	if retained {
		plan.preview.block(uuid.Nil, "edition_retained")
	}
	if err := CheckCatalogEnabled(ctx, tx, intent.Provider); errors.Is(err, ErrCatalogDisabled) {
		plan.preview.block(uuid.Nil, "catalog_disabled")
	} else if err != nil {
		return err
	}
	return tx.NewRaw(catalogMatchSavedSQL, intent.ReleaseID, intent.ReleaseID).Scan(ctx, &plan.saved)
}
