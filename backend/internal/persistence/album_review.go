package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

var ErrLocalOutputUnconfirmed = errors.New("cannot confirm Local tags or path against CURRENT")

type AlbumReview struct {
	Reason      string      `json:"reason" enum:"track_missing,assignment_unconfirmed,replacement_blocked"`
	Token       string      `json:"token"`
	PositionIDs []uuid.UUID `json:"position_ids" bun:"position_ids,type:jsonb"`
}

// The outer query joins local_release as album. One unresolved CURRENT
// blocks automatic tag refreshes for every position on that album.
const activeAlbumReviewSQL = `album.matching_review IS NOT NULL AND EXISTS (
	SELECT 1 FROM release_track reviewed JOIN track_publication pub ON pub.position_id=reviewed.id
	JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=pub.epoch
	WHERE reviewed.release_id=album.id AND album.matching_review->>'epoch'=pub.epoch::text
	AND album.matching_review->'sources'->>pub.position_id::text=encode(pub.source_sha256,'hex'))`

// The source survives a tag rewrite. A new publication epoch or different
// audio must not inherit a warning about the old assignment.
func recordAlbumReview(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, reason string, positions ...uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `UPDATE local_release album SET matching_review=(
		SELECT COALESCE(previous.data,'{}'::jsonb) || jsonb_build_object('id',?::uuid,
			'reason',CASE WHEN previous.data->>'reason'='track_missing' THEN 'track_missing' ELSE ?::text END,
			'epoch',p.epoch,'sources',COALESCE(previous.data->'sources','{}'::jsonb) ||
				jsonb_object_agg(p.position_id,encode(p.source_sha256,'hex')))
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		CROSS JOIN (SELECT CASE WHEN `+activeAlbumReviewSQL+` THEN album.matching_review END AS data) previous
		WHERE r.release_id=album.id AND (? OR p.position_id IN (?)) GROUP BY p.epoch,previous.data
	) WHERE album.id=?`, uuid.New(), reason, len(positions) == 0, bun.List(positions), releaseID)
	return err
}

// The review screen and catalog preview share the same CURRENT snapshot.
const albumSnapshotTokenSQL = `encode(sha256(convert_to(jsonb_build_array(a.matching_review,a.metadata_revision,
			CASE WHEN a.matching_review#>>'{proposal,decision_key}' IS NOT NULL THEN
				jsonb_build_array((SELECT jsonb_agg(to_jsonb(policy) ORDER BY policy.code) FROM (` + catalogPoliciesSQL + `) policy),
					(SELECT setting_value FROM app_setting WHERE setting_name='` + appsettings.MatchingPairThresholdKey + `'),
					jsonb_agg(p.source_probe_result_id ORDER BY p.position_id)) END,
			jsonb_agg(jsonb_build_array(p.position_id,p.generation,p.source_sha256,r.track_id,r.medium,r.position,auth.revision,
				r.metadata_revision,track.metadata_revision,r.recording_id,recording.metadata_revision)
				ORDER BY p.position_id),
			(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=a.id),
			(SELECT jsonb_agg(jsonb_build_array(b.provider_release_id,pt.id,t.local_track_id,pt.present,
					pt.medium,pt.position,pt.recording_id,CASE WHEN b.provider_id=? THEN jsonb_build_array(
						pr.title,pr.metadata,pt.metadata,rec.title,rec.metadata) END,s.id,st.present,st.medium,st.position,st.recording_id,entity.content_revision)
					ORDER BY b.provider_release_id,pt.id,s.id)
				FROM (SELECT provider_id,provider_release_id FROM provider_local_release WHERE local_release_id=a.id
					UNION SELECT provider_id,id FROM provider_release
						WHERE id=(a.matching_review->'proposal'->>'provider_release_id')::uuid) b
				JOIN provider_release pr ON pr.id=b.provider_release_id
				LEFT JOIN provider_release_track pt ON pt.release_id=pr.id
				LEFT JOIN provider_recording rec ON rec.id=pt.recording_id
				LEFT JOIN provider_local_track t ON t.provider_track_id=pt.id AND t.provider_id=b.provider_id
				LEFT JOIN provider_source s ON s.provider_id=b.provider_id AND s.configuration_identity=(
					SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity')
				LEFT JOIN provider_source_release_track st ON st.provider_source_id=s.id AND st.track_id=pt.id
				LEFT JOIN provider_source_entity entity ON entity.provider_source_id=s.id
					AND entity.entity_kind='release' AND entity.provider_key=pr.provider_key)
		)::text,'UTF8')),'hex') AS token`

const albumSnapshotFromSQL = `
		FROM local_release a JOIN release_track r ON r.release_id=a.id
		JOIN track_publication p ON p.position_id=r.id
		JOIN local_track track ON track.id=r.track_id
		LEFT JOIN local_recording recording ON recording.id=r.recording_id
		LEFT JOIN position_source_authority auth ON auth.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch`

// A position pin outranks the album. Count distinct live targets so two
// CURRENT positions cannot collapse onto one provider track.
const albumCoverageSQL = `SELECT count(*) AS total,count(DISTINCT t.provider_track_id) AS covered,count(e.position_id) AS pinned_positions
	FROM release_track r JOIN track_publication p ON p.position_id=r.id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
	LEFT JOIN metadata_edition e ON e.release_id=r.release_id AND e.position_id=r.id AND e.pinned
	LEFT JOIN provider_local_track t ON t.local_track_id=r.track_id
		AND t.binding_release_id=COALESCE(e.provider_release_id,?::uuid)
		AND EXISTS (SELECT 1 FROM provider c WHERE c.id=t.provider_id AND (
			(c.code='local' AND EXISTS (SELECT 1 FROM provider_release_track pt WHERE pt.id=t.provider_track_id
				AND pt.release_id=t.binding_release_id AND pt.present))
			OR (c.code='musicbrainz' AND EXISTS (SELECT 1 FROM provider_source_release_track pt
				JOIN provider_source s ON s.id=pt.provider_source_id
				JOIN app_setting cfg ON cfg.setting_name='musicbrainz_config_identity' AND cfg.setting_value=s.configuration_identity
				WHERE pt.track_id=t.provider_track_id AND pt.release_id=t.binding_release_id AND pt.present))
		))
	WHERE r.release_id=?`

func readAlbumReview(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (*AlbumReview, error) {
	var review AlbumReview
	err := tx.NewRaw(`SELECT a.matching_review->>'reason' AS reason,
		jsonb_agg(p.position_id ORDER BY p.position_id) FILTER (
			WHERE a.matching_review->'sources'->>p.position_id::text=encode(p.source_sha256,'hex')) AS position_ids,
		`+albumSnapshotTokenSQL+albumSnapshotFromSQL+`
		WHERE a.id=? AND a.matching_review IS NOT NULL AND a.matching_review->>'epoch'=p.epoch::text
		GROUP BY a.id
		HAVING bool_or(a.matching_review->'sources'->>p.position_id::text=encode(p.source_sha256,'hex'))`, localProviderID, releaseID).Scan(ctx, &review)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A cache refresh can change AcoustID scores without changing the fingerprint.
	if review.Reason == "replacement_blocked" {
		var positions []struct{ PositionID, Generation uuid.UUID }
		if err := tx.NewRaw(`SELECT p.position_id,p.generation `+albumSnapshotFromSQL+`
			WHERE a.id=? AND a.matching_review#>>'{proposal,decision_key}' IS NOT NULL ORDER BY p.position_id`, releaseID).Scan(ctx, &positions); err != nil {
			return nil, err
		}
		var captures []IncomingGroupingCapture
		for _, pos := range positions {
			capture, err := publicationMatchingCapture(ctx, tx, pos.PositionID, PublicationInputs{Rewrite: &PublicationRewriteInput{CurrentGeneration: pos.Generation}})
			if err != nil {
				return nil, err
			}
			if capture != nil {
				captures = append(captures, *capture)
			}
		}
		if len(positions) > 0 {
			raw, err := json.Marshal(publishedAnalyses(captures))
			if err != nil {
				return nil, err
			}
			digest := sha256.Sum256(append([]byte(review.Token), raw...))
			review.Token = hex.EncodeToString(digest[:])
		}
	}
	// A recording or credit can change independently of the release card.
	// Reuse publication's credit selection, including embedded track credits.
	source, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil || !available {
		return &review, err
	}
	revisions, err := albumProjectionRevisions(ctx, tx, source, []uuid.UUID{releaseID})
	if err != nil || revisions == nil {
		return &review, err
	}
	digest := sha256.Sum256([]byte(review.Token + *revisions))
	review.Token = hex.EncodeToString(digest[:])
	return &review, nil
}

func albumProjectionRevisions(ctx context.Context, tx bun.Tx, source catalogdb.Source, albums []uuid.UUID) (*string, error) {
	var keys []string
	if err := tx.NewRaw(`SELECT pr.provider_key FROM provider_release pr WHERE pr.provider_id=? AND pr.id IN (
		SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (?)
		UNION SELECT (matching_review->'proposal'->>'provider_release_id')::uuid FROM local_release WHERE id IN (?)
	) ORDER BY pr.provider_key`, source.ProviderID, bun.List(albums), bun.List(albums)).Scan(ctx, &keys); err != nil || len(keys) == 0 {
		return nil, err
	}
	snapshot, err := readMatchingProjectionRows(ctx, tx, source.Endpoint, source.ConfigurationIdentity, keys, nil, false, nil)
	if err != nil {
		return nil, err
	}
	artists, recordings := map[string]bool{}, map[string]bool{}
	byRecording := make(map[string][]MatchingProjectionEntity)
	for _, entity := range snapshot.ProjectionEntities {
		if entity.Kind == "recording" {
			byRecording[entity.ProviderKey] = []MatchingProjectionEntity{entity}
		}
	}
	for _, release := range snapshot.Releases {
		// Album credits remain relevant after the last live track disappears.
		if len(release.Tracks) == 0 {
			for _, key := range publicationProjectionArtistKeys(release, catalogdb.MatchingReleaseTrack{}, nil) {
				artists[key] = true
			}
		}
		for _, track := range release.Tracks {
			recordings[track.RecordingProviderKey] = true
			for _, key := range publicationProjectionArtistKeys(release, track, byRecording[track.RecordingProviderKey]) {
				artists[key] = true
			}
		}
	}
	var revisions string
	err = tx.NewRaw(`SELECT COALESCE(jsonb_agg(jsonb_build_array(entity_kind,provider_key,content_revision)
 ORDER BY entity_kind,provider_key)::text,'') FROM provider_source_entity WHERE provider_source_id=?
 AND ((entity_kind='artist' AND provider_key IN (?)) OR (entity_kind='recording' AND provider_key IN (?)))`,
		source.ID, bun.List(mapKeys(artists)), bun.List(mapKeys(recordings))).Scan(ctx, &revisions)
	return &revisions, err
}

// Acquire the pin's foreign key locks before local_release, in the same
// order as an automatic move of the album bindings.
func lockAlbumEditionBindings(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? ORDER BY provider_release_id,provider_id FOR KEY SHARE`, releaseID)
	return err
}

// ConfirmAlbumReview retains the current assignment unless an explicit bound
// edition was selected. A retry after successful confirmation is a no-op.
func (repository *SetupManagerRepository) ConfirmAlbumReview(ctx context.Context, releaseID uuid.UUID, token string, edition uuid.UUID) error {
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if edition != uuid.Nil {
			if err := lockAlbumEditionBindings(ctx, tx, releaseID); err != nil {
				return err
			}
		}
		receipt := token + ":" + edition.String()
		var active, replay bool
		if err := tx.NewRaw(`SELECT matching_review IS NOT NULL,(`+albumReceiptSQL+`)->>'last' IS NOT DISTINCT FROM ?
			FROM local_release WHERE id=? FOR UPDATE`, receipt, releaseID).Scan(ctx, &active, &replay); err != nil {
			return err
		}
		if !active {
			if replay {
				return nil
			}
			return ErrPublicationAdmissionConflict
		}
		if _, err := lockMatchingAlbumCurrent(ctx, tx, releaseID); err != nil {
			return err
		}
		review, err := readAlbumReview(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		if review == nil || review.Token != token {
			return ErrPublicationAdmissionConflict
		}
		keepCurrent := edition == uuid.Nil
		if !keepCurrent {
			var covered bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_release pr JOIN provider c ON c.id=pr.provider_id
					WHERE pr.id=? AND c.code IN ('local','musicbrainz'))
				AND total>0 AND total=covered,
				COALESCE((SELECT pinned AND provider_release_id=? FROM metadata_edition
					WHERE release_id=? AND position_id IS NULL FOR UPDATE),false)
				FROM (`+albumCoverageSQL+`) coverage`, edition, edition, releaseID, edition, releaseID).Scan(ctx, &covered, &keepCurrent); err != nil {
				return err
			}
			if !covered {
				return ErrPublicationAdmissionConflict
			}
			// Only the same existing album pin preserves the proposal scope.
			if !keepCurrent {
				if err := pinMetadataEdition(ctx, tx, releaseID, uuid.Nil, edition); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_release SET matching_review=NULL,
			matching_review_receipt=CASE WHEN ? AND matching_review#>>'{proposal,decision_key}' IS NULL THEN
				((`+albumReceiptSQL+`) || jsonb_build_object('last',?::text))::text
			ELSE jsonb_build_object('last',?::text,'scope',matching_review#>>'{proposal,scope}',
				'confirmed',CASE WHEN ? AND matching_review#>>'{proposal,decision_key}' IS NOT NULL THEN
					(CASE WHEN (`+albumReceiptSQL+`)->>'scope'=matching_review#>>'{proposal,scope}'
						THEN (`+albumReceiptSQL+`)->'confirmed' ELSE '{}'::jsonb END)
					|| jsonb_build_object(matching_review#>>'{proposal,provider_release_id}',matching_review#>>'{proposal,decision_key}')
				ELSE '{}'::jsonb END)::text END WHERE id=?`, keepCurrent, receipt, receipt, keepCurrent, releaseID); err != nil {
			return err
		}
		return reconcileConfirmedAlbum(ctx, tx, releaseID)
	})
	if isMatchingWriteContention(err) {
		return ErrPublicationAdmissionConflict
	}
	return err
}

// Rebuild from CURRENT and the effective edition after all pins. Never replay
// an intermediate refresh or carry a previous edition's delta across a switch.
func reconcileConfirmedAlbum(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	var current []TrackPublication
	if err := tx.NewRaw(`SELECT p.position_id,p.epoch,p.actual_audio,p.actual_metadata,p.relative_path
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		WHERE r.release_id=? ORDER BY p.position_id`, releaseID).Scan(ctx, &current); err != nil {
		return err
	}
	source, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	var template string
	if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?),?)`,
		appsettings.PublicationPathTemplateKey, *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate).Scan(ctx, &template); err != nil {
		return err
	}
	for _, row := range current {
		if _, err := tx.ExecContext(ctx, `DELETE FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope IN (?,?)`, row.Epoch, row.PositionID, musicbrainzMetadataReconciliationScope, localReviewScope); err != nil {
			return err
		}
		choice, err := readMetadataEdition(ctx, tx, releaseID, row.PositionID)
		if err != nil {
			return err
		}
		if choice.Code == "local" {
			var first *LibraryFirstPublicationContext
			if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, row.PositionID, &first); err != nil {
				if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
					return ErrLocalOutputUnconfirmed
				}
				return err
			}
			if _, _, err := LocalReviewTagInput(first, template); err != nil {
				return err
			}
			if err := requestPublicationReconciliationWith(ctx, tx, row.Epoch, []uuid.UUID{row.PositionID}, []string{localReviewScope}); err != nil {
				return err
			}
			continue
		}
		var provider *PublicationProviderTagContext
		if choice.Code == "musicbrainz" && available {
			var pending bool
			err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, row.PositionID,
				source.Endpoint, source.ConfigurationIdentity, &provider, &pending)
			if err != nil && !errors.Is(err, ErrPublicationAdmissionConflict) {
				return err
			}
			if pending || err != nil {
				provider = nil
			}
		}
		if provider == nil {
			if err := requestPublicationReconciliationWith(ctx, tx, row.Epoch, []uuid.UUID{row.PositionID}, []string{"album_review"}); err != nil {
				return err
			}
			continue
		}
		var audio PublicationCurrentAudio
		var metadata PublicationCommitMetadata
		if decodeStrictJSON(row.ActualAudio, &audio) != nil || strictMetadata(row.ActualMetadata, &metadata) != nil {
			return ErrPublicationAdmissionConflict
		}
		provider.OutputContainer = audio.Facts.Container
		protection, err := BuildPublicationProviderTagProtection(provider)
		if err != nil {
			return err
		}
		var first *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, row.PositionID, &first); err != nil {
			return err
		}
		base := first.PublicationPathTokens()
		before := musicBrainzPublicationBefore{context: provider, base: base, tags: metadata.Tags,
			pathTokens: reviewedPathTokens(base, metadata.Tags, protection.Keys),
			protected:  protection.Keys, extension: strings.TrimPrefix(path.Ext(row.RelativePath), ".")}
		if err := reconcileMusicBrainzProjection(ctx, tx, row.Epoch, row.PositionID, provider.Source, template, before, provider); err != nil {
			return err
		}
	}
	return nil
}

// The library already reflects the latest provider response. Recover the old
// spelling from CURRENT. The namespace planner must still prove the old path.
func reviewedPathTokens(base map[string]string, tags map[string][]string, protected []string) map[string]string {
	tokens := maps.Clone(base)
	for tag, key := range map[string]string{
		"ALBUM": "ALBUM_NAME", "TITLE": "TRACK_NAME", "ALBUMARTIST": "ALBUM_ARTIST", "ARTIST": "TRACK_ARTIST",
		"DISCNUMBER": "DISC_NUMBER", "TRACKNUMBER": "TRACK_NUMBER", "RELEASEDATE": "ALBUM_YEAR", "RELEASETYPE": "ALBUM_PRIMARY_TYPE",
	} {
		if len(tags[tag]) != 1 || slices.Contains(protected, tag) {
			continue
		}
		value := tags[tag][0]
		if tag == "RELEASEDATE" && len(value) >= 4 {
			value = value[:4]
		}
		tokens[key] = value
	}
	if values := tags["RELEASETYPES"]; len(values) != 0 && !slices.Contains(protected, "RELEASETYPES") {
		tokens["ALBUM_SECONDARY_TYPES"] = strings.Join(values, ", ")
	}
	if tokens["ALBUM_PRIMARY_TYPE"] != base["ALBUM_PRIMARY_TYPE"] || tokens["ALBUM_SECONDARY_TYPES"] != base["ALBUM_SECONDARY_TYPES"] {
		tokens["ALBUM_TYPE"] = firstPublicationAlbumType(tokens["ALBUM_PRIMARY_TYPE"], strings.Split(tokens["ALBUM_SECONDARY_TYPES"], ", "))
	}
	return tokens
}
