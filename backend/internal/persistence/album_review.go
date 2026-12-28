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
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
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

// Hash pending work even for positions without CURRENT.
const metadataWorkVersionSQL = `encode(sha256(convert_to(jsonb_build_array(
	(SELECT jsonb_agg(g ORDER BY g.position_id) FROM metadata_source_guard g
		JOIN release_track r ON r.id=g.position_id WHERE r.release_id=owner.id),
	(SELECT jsonb_agg(d ORDER BY d.position_id,d.output_epoch,d.scope) FROM publication_reconciliation_dirty_scope d
		JOIN release_track r ON r.id=d.position_id WHERE r.release_id=owner.id),
	(SELECT jsonb_agg(q ORDER BY q.position_id,q.output_epoch) FROM publication_reconciliation_request q
		JOIN release_track r ON r.id=q.position_id WHERE r.release_id=owner.id),
	(SELECT jsonb_agg(t ORDER BY t.position_id,t.operation_id) FROM track_publication_attempt t
		JOIN release_track r ON r.id=t.position_id WHERE r.release_id=owner.id),
	(SELECT jsonb_agg(i ORDER BY i.position_id,i.token) FROM publication_prepared_install_permit i
		JOIN release_track r ON r.id=i.position_id WHERE r.release_id=owner.id)
	)::text,'UTF8')),'hex')`

// The review screen and catalog preview share the same CURRENT snapshot.
const albumSnapshotTokenSQL = `encode(sha256(convert_to(jsonb_build_array(a.matching_review,a.metadata_revision,
			(SELECT jsonb_agg(to_jsonb(policy) ORDER BY policy.code) FROM (` + catalogPoliciesSQL + `) policy),
			CASE WHEN a.matching_review#>>'{proposal,decision_key}' IS NOT NULL THEN
				jsonb_build_array((SELECT setting_value FROM app_setting WHERE setting_name='` + appsettings.MatchingPairThresholdKey + `'),
					jsonb_agg(p.source_probe_result_id ORDER BY p.position_id)) END,
			jsonb_agg(jsonb_build_array(p.position_id,p.generation,p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id,
				p.source_sha256,r.track_id,r.medium,r.position,auth.revision,
				r.metadata_revision,track.metadata_revision,r.recording_id,recording.metadata_revision)
				ORDER BY p.position_id),
			(SELECT ` + metadataGraphVersionSQL + ` FROM local_release owner WHERE owner.id=a.id),
			(SELECT ` + metadataWorkVersionSQL + ` FROM local_release owner WHERE owner.id=a.id),
			(SELECT jsonb_agg(jsonb_build_array(b.provider_release_id,pt.id,t.local_track_id,pt.present,
					pt.medium,pt.position,pt.recording_id,CASE WHEN b.provider_id=? THEN jsonb_build_array(
						pr.title,pr.metadata,pt.metadata,rec.title,rec.metadata) END,s.id,st.present,st.medium,st.position,st.recording_id,entity.content_revision)
					ORDER BY b.provider_release_id,pt.id,s.id)
				FROM (SELECT provider_id,provider_release_id FROM provider_local_release WHERE local_release_id=a.id
					UNION SELECT provider_id,provider_release_id FROM metadata_edition WHERE release_id=a.id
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

// Compare every position, including hidden pairs. Coverage and file work
// concern CURRENT only. A pin contributes its saved track, never a live edge.
const albumCoverageSQL = `WITH pairs AS (
	SELECT r.id,p.position_id IS NOT NULL AS published,e.position_id IS NOT NULL AS pinned,
		m.provider_track_id IS DISTINCT FROM b.provider_track_id AS changed,
		b.provider_track_id AS candidate_track,
		CASE WHEN e.position_id IS NULL THEN b.provider_track_id ELSE pin.provider_track_id END AS provider_track_id,
		COALESCE(e.provider_release_id,target.edition) AS edition
	FROM (VALUES (?::uuid,?::uuid)) target(edition,album)
	JOIN release_track r ON r.release_id=target.album
	JOIN publication_namespace_state n ON n.singleton
	LEFT JOIN track_publication p ON p.position_id=r.id AND p.epoch=n.output_epoch
	LEFT JOIN metadata_edition e ON e.release_id=r.release_id AND e.position_id=r.id AND e.pinned
	LEFT JOIN metadata_edition_track pin ON pin.decision_id=e.decision_id AND pin.position_id=r.id
	LEFT JOIN metadata_edition saved ON saved.release_id=r.release_id AND saved.position_id IS NULL
	LEFT JOIN metadata_edition_track m ON m.decision_id=saved.decision_id AND m.position_id=r.id
	LEFT JOIN bound_metadata_pair b ON b.position_id=r.id AND b.provider_release_id=target.edition
)
SELECT count(*) FILTER (WHERE published) AS total,
	count(*) FILTER (WHERE published AND pinned) AS pinned_positions,
	COALESCE(bool_or(changed),false) AS map_changed,
	count(candidate_track)<>count(DISTINCT candidate_track) AS duplicate_track,
	jsonb_agg(id ORDER BY id) FILTER (WHERE published AND NOT pinned AND NOT changed) AS unchanged,
	count(DISTINCT provider_track_id) FILTER (WHERE published AND EXISTS (
		SELECT FROM provider_release_track pt JOIN provider c ON c.id=pt.provider_id
		WHERE pt.id=pairs.provider_track_id AND pt.release_id=pairs.edition AND (
			(c.code='local' AND pt.present) OR (c.code='musicbrainz' AND EXISTS (
				SELECT FROM provider_source_release_track st JOIN provider_source s ON s.id=st.provider_source_id
				JOIN app_setting cfg ON cfg.setting_name='musicbrainz_config_identity' AND cfg.setting_value=s.configuration_identity
				WHERE st.track_id=pt.id AND st.release_id=pt.release_id AND st.present)))
	)) AS covered FROM pairs`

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
	keys, err := readAlbumCardKeys(ctx, tx, source, albums)
	if err != nil || keys.empty() {
		return nil, err
	}
	var revisions string
	err = tx.NewRaw(`SELECT COALESCE(jsonb_agg(jsonb_build_array(entity_kind,provider_key,content_revision)
 ORDER BY entity_kind,provider_key)::text,'') FROM provider_source_entity WHERE provider_source_id=?
 AND ((entity_kind='artist' AND provider_key IN (?)) OR (entity_kind='recording' AND provider_key IN (?)))`,
		source.ID, bun.List(keys.artists), bun.List(keys.recordings)).Scan(ctx, &revisions)
	return &revisions, err
}

type albumCardKeys struct {
	releases, artists, recordings []string
}

func (keys albumCardKeys) empty() bool {
	return len(keys.releases)+len(keys.recordings)+len(keys.artists) == 0
}

// Local tracks may use an external recording unrelated to the bound MB
// release. Local recordings and album credits can also name MB artists.
func addLocalAlbumCards(ctx context.Context, tx bun.Tx, source catalogdb.Source, albums []uuid.UUID, artists, recordings map[string]bool) error {
	var cards []MatchingProjectionEntity
	err := tx.NewRaw(`WITH editions AS (
		SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (?) AND provider_id=?
		UNION SELECT provider_release_id FROM metadata_edition WHERE release_id IN (?) AND provider_id=?
	), tracks AS (
		SELECT r.provider_id,r.provider_key,r.metadata FROM provider_release_track t
		JOIN provider_recording r ON r.id=t.recording_id
		WHERE t.provider_id=? AND t.release_id IN (SELECT provider_release_id FROM editions) AND t.present
	), credits AS (
		SELECT artist_id FROM provider_release_artist_credit
		WHERE provider_id=? AND release_id IN (SELECT provider_release_id FROM editions) AND present
		UNION SELECT (c.item->>'artist_id')::uuid FROM tracks t
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(t.metadata->'credits')='array'
			THEN t.metadata->'credits' ELSE '[]'::jsonb END) c(item) WHERE t.provider_id=?
	)
	SELECT 'artist' AS kind,a.provider_key,NULL::jsonb AS fields FROM provider_artist a
		WHERE a.provider_id=? AND a.id IN (SELECT artist_id FROM credits)
	UNION ALL SELECT 'recording',t.provider_key,e.fields FROM (SELECT DISTINCT provider_key FROM tracks WHERE provider_id=?) t
		LEFT JOIN provider_source_entity e ON e.provider_source_id=? AND e.entity_kind='recording' AND e.provider_key=t.provider_key`,
		bun.List(albums), localProviderID, bun.List(albums), localProviderID, localProviderID, localProviderID, localProviderID,
		source.ProviderID, source.ProviderID, source.ID).Scan(ctx, &cards)
	if err != nil {
		return err
	}
	for _, card := range cards {
		if card.Kind == "artist" {
			artists[card.ProviderKey] = true
			continue
		}
		recordings[card.ProviderKey] = true
		for _, key := range matchingRecordingArtistKeys(card.Fields) {
			artists[key] = true
		}
	}
	return nil
}

func readAlbumCardKeys(ctx context.Context, tx bun.Tx, source catalogdb.Source, albums []uuid.UUID) (albumCardKeys, error) {
	var keys []string
	if err := tx.NewRaw(`SELECT pr.provider_key FROM provider_release pr WHERE pr.provider_id=? AND pr.id IN (
		SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (?)
		UNION SELECT provider_release_id FROM metadata_edition WHERE release_id IN (?)
		UNION SELECT (matching_review->'proposal'->>'provider_release_id')::uuid FROM local_release WHERE id IN (?)
	) ORDER BY pr.provider_key`, source.ProviderID, bun.List(albums), bun.List(albums), bun.List(albums)).Scan(ctx, &keys); err != nil {
		return albumCardKeys{}, err
	}
	artists, recordings := map[string]bool{}, map[string]bool{}
	if err := addLocalAlbumCards(ctx, tx, source, albums, artists, recordings); err != nil {
		return albumCardKeys{}, err
	}
	if len(keys) == 0 {
		return albumCardKeys{artists: mapKeys(artists), recordings: mapKeys(recordings)}, nil
	}
	snapshot, err := readMatchingProjectionRows(ctx, tx, source.Endpoint, source.ConfigurationIdentity, keys, nil, false, nil)
	if err != nil {
		return albumCardKeys{}, err
	}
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
	return albumCardKeys{releases: keys, artists: mapKeys(artists), recordings: mapKeys(recordings)}, nil
}

// Lock live album candidates before the local owner, as in bulk selection.
func lockAlbumEditionBindings(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? ORDER BY provider_release_id,provider_id FOR UPDATE`, releaseID)
	return err
}

// ConfirmAlbumReview retains the current assignment unless an explicit bound
// edition was selected. A retry after successful confirmation is a no-op.
func (repository *SetupManagerRepository) ConfirmAlbumReview(ctx context.Context, releaseID uuid.UUID, token string, edition uuid.UUID) error {
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockAlbumEditionBindings(ctx, tx, releaseID); err != nil {
			return err
		}
		receipt := token + ":" + edition.String()
		var active, replay bool
		if err := tx.NewRaw(`SELECT matching_review IS NOT NULL,(`+albumReceiptSQL+`)->>'last' IS NOT DISTINCT FROM ?
			FROM local_release WHERE id=? FOR UPDATE NOWAIT`, receipt, releaseID).Scan(ctx, &active, &replay); err != nil {
			return err
		}
		if !active {
			if replay {
				return nil
			}
			return ErrPublicationAdmissionConflict
		}
		if err := lockMatchingAlbumRowsNowait(ctx, tx, []uuid.UUID{releaseID}); err != nil {
			return err
		}
		if err := lockAlbumSelection(ctx, tx, []uuid.UUID{releaseID}); err != nil {
			return err
		}
		review, err := readAlbumReview(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		if review == nil || review.Token != token {
			return ErrPublicationAdmissionConflict
		}
		mode := albumReviewKeep
		var unchanged []uuid.UUID
		keepCurrent := edition == uuid.Nil
		if !keepCurrent {
			var covered, changed bool
			var skip []byte
			if err := tx.NewRaw(`SELECT total>0 AND total=covered AND NOT duplicate_track,
				COALESCE(e.pinned AND e.provider_release_id=b.provider_release_id AND NOT map_changed,false),
				e.decision_id IS NOT NULL AND (e.provider_release_id<>b.provider_release_id OR map_changed),
				CASE WHEN e.provider_release_id=b.provider_release_id AND map_changed THEN unchanged END
				FROM (`+albumCoverageSQL+`) coverage
				JOIN provider_local_release b ON b.local_release_id=? AND b.provider_release_id=?
				LEFT JOIN metadata_edition e ON e.release_id=b.local_release_id AND e.position_id IS NULL`, edition, releaseID, releaseID, edition).
				Scan(ctx, &covered, &keepCurrent, &changed, &skip); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if !covered {
				return ErrPublicationAdmissionConflict
			}
			if changed {
				mode = albumReviewSwitch
			}
			if len(skip) != 0 {
				if err := json.Unmarshal(skip, &unchanged); err != nil {
					return err
				}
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
		return reconcileConfirmedAlbum(ctx, tx, releaseID, mode, unchanged...)
	})
	if isMatchingWriteContention(err) || deliverydiagnostic.SQLStateOf(err) == "55P03" {
		return ErrPublicationAdmissionConflict
	}
	return err
}

// Rebuild from CURRENT and the effective edition after all pins.
func reconcileConfirmedAlbum(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, mode albumSelectionMode, unchanged ...uuid.UUID) error {
	source, _, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	return reconcileAlbumSelection(ctx, tx, releaseID, mode, source, nil, unchanged...)
}

func readAlbumSelectionContext(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, row *TrackPublication, strict bool, choice metadataEdition) (*LibraryFirstPublicationContext, error) {
	if !strict {
		var first *LibraryFirstPublicationContext
		err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, row.PositionID, &first)
		return first, err
	}
	// As in checkLocalReviewAuthority, use CURRENT tags and path inputs only.
	// Reading the entire namespace per position would scale quadratically.
	var library *LibraryPublicationContext
	if err := readLibraryPublicationContextTx(ctx, tx, releaseID, row.PositionID, &library); err != nil {
		return nil, err
	}
	if library.ActiveEpoch != row.Epoch || library.Current == nil || library.Current.Record.Epoch != row.Epoch {
		return nil, ErrPublicationAdmissionConflict
	}
	first := &LibraryFirstPublicationContext{Library: library, TemplateTokens: make(map[string]string)}
	if err := readFirstPublicationTagsForEdition(ctx, tx, first, &firstPublicationPosition{}, choice); err != nil {
		return nil, err
	}
	return first, nil
}

func matchesMetadataPair(first *LibraryFirstPublicationContext, choice metadataEdition) bool {
	return first.MetadataProviderID == choice.ProviderID && first.MetadataReleaseID == choice.ProviderReleaseID &&
		first.MetadataTrackID == choice.ProviderTrackID && choice.ProviderTrackID != uuid.Nil
}

type albumSelectionMode uint8

const (
	albumAutomaticRefresh albumSelectionMode = iota
	albumReviewKeep
	albumReviewSwitch
	albumPolicySwitch
)

// A policy switch needs a proven projection for every effective edition.
// The caller rolls back the entire selection on any error.
func reconcileAlbumSelection(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, mode albumSelectionMode, source catalogdb.Source, plan *catalogSelectionPlan, unchanged ...uuid.UUID) error {
	requireProjection := mode == albumPolicySwitch
	// A second review can precede installation. Recover the pending switch
	// before catalogSelectionStep.apply replaces the position's dirty scopes.
	var current []struct {
		TrackPublication
		PositionPin   bool
		PendingSwitch bool
		Guarded       bool
		GuardMatches  bool
		GuardedSwitch bool
		GuardQueued   bool
	}
	if err := tx.NewRaw(`SELECT p.position_id,p.epoch,p.actual_audio,p.actual_metadata,p.relative_path,
		p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id,
		pin.position_id IS NOT NULL AS position_pin,
		EXISTS (SELECT FROM publication_reconciliation_dirty_scope work
			WHERE work.output_epoch=g.output_epoch AND work.position_id=g.position_id AND work.scope=g.scope) AS guard_queued,
		COALESCE(d.provider_delta->>'catalog_switch'='true'
			AND d.provider_delta->>'track_key'=accepted.provider_track_id::text
			AND d.provider_delta->>'release_key'=edition.provider_key,false) AS pending_switch,
		g.position_id IS NOT NULL AS guarded,
		COALESCE(to_jsonb(g) @> jsonb_build_object('provider_id',accepted.provider_id,
			'edition_id',accepted.provider_release_id,'provider_track_id',accepted.provider_track_id),false) AS guard_matches,
		COALESCE(g.scope='musicbrainz_metadata',false) AS guarded_switch
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		LEFT JOIN metadata_source_guard g ON g.position_id=p.position_id AND g.output_epoch=p.epoch AND g.generation=p.generation
		CROSS JOIN LATERAL (SELECT r.release_id,r.id AS position_id,true AS include_saved) target
		LEFT JOIN LATERAL (`+acceptedMetadataPairSQL+`) accepted ON true
		LEFT JOIN provider_release edition ON edition.id=accepted.provider_release_id AND edition.provider_id=accepted.provider_id
		LEFT JOIN metadata_edition pin ON pin.release_id=r.release_id AND pin.position_id=r.id AND pin.pinned
		LEFT JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=p.epoch AND d.position_id=p.position_id AND d.scope=?
		WHERE r.release_id=? ORDER BY p.position_id`, musicbrainzMetadataReconciliationScope, releaseID).Scan(ctx, &current); err != nil {
		return err
	}
	if requireProjection && len(current) == 0 {
		return ErrPublicationAdmissionConflict
	}
	var template string
	if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?),?)`,
		appsettings.PublicationPathTemplateKey, *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate).Scan(ctx, &template); err != nil {
		return err
	}
	for _, row := range current {
		skip := row.PositionPin || slices.Contains(unchanged, row.PositionID)
		// A review can hide the guarded scope until its generation is
		// acknowledged. Only restore missing work for the same decision.
		if skip && (requireProjection || !row.Guarded) {
			continue
		}
		if row.Guarded && (!row.GuardMatches || requireProjection || mode == albumReviewSwitch && !skip) {
			return ErrPublicationAdmissionConflict
		}
		if row.Guarded {
			if row.GuardQueued {
				continue
			}
			if !row.GuardedSwitch {
				if err := requestPublicationReconciliationWith(ctx, tx, row.Epoch, []uuid.UUID{row.PositionID}, []string{localReviewScope}); err != nil {
					return err
				}
				continue
			}
		}
		step := catalogSelectionStep{epoch: row.Epoch, position: row.PositionID}
		// During a preview, ignore only the automatic album choice. Pins still win.
		choice, err := resolveMetadataEdition(ctx, tx, releaseID, row.PositionID, plan == nil)
		if err != nil {
			return err
		}
		if plan != nil {
			saved, err := readMetadataEdition(ctx, tx, releaseID, row.PositionID)
			if err != nil {
				return err
			}
			if saved.ProviderID == choice.ProviderID && saved.ProviderReleaseID == choice.ProviderReleaseID && saved.ProviderTrackID == choice.ProviderTrackID {
				continue
			}
		}
		step.choice = choice
		if choice.Code == "local" {
			first, err := readAlbumSelectionContext(ctx, tx, releaseID, &row.TrackPublication, requireProjection, choice)
			if err != nil {
				if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
					return ErrLocalOutputUnconfirmed
				}
				return err
			}
			if requireProjection && (!matchesMetadataPair(first, choice) || first.providerFacts == nil) {
				return ErrLocalOutputUnconfirmed
			}
			_, desired, err := LocalReviewTagInput(first, template)
			if err != nil {
				return err
			}
			if plan != nil && !catalogManualFieldsPreserved(first, first.providerFacts.RecordingBound, desired) {
				return ErrPublicationAdmissionConflict
			}
			step.scope = localReviewScope
			if err := plan.record(ctx, tx, step); err != nil {
				return err
			}
			continue
		}
		// A token-only confirmation keeps the assignment. Only a proven
		// different installed pair can turn that review into a switch.
		origin := PublicationMetadataSource{row.MetadataProviderID, row.MetadataReleaseID, row.MetadataTrackID}
		catalogSwitch := row.GuardedSwitch || row.PendingSwitch || requireProjection || mode == albumReviewSwitch ||
			mode == albumReviewKeep && choice.DecisionID != uuid.Nil && choice.ProviderTrackID != uuid.Nil &&
				origin.complete() && !origin.matches(choice)
		var provider *PublicationProviderTagContext
		if choice.Code == "musicbrainz" && source.ID != uuid.Nil {
			var pending bool
			err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, row.PositionID,
				source.Endpoint, source.ConfigurationIdentity, &provider, &pending, choice)
			if err != nil && !errors.Is(err, ErrPublicationAdmissionConflict) {
				return err
			}
			if pending || err != nil {
				provider = nil
			}
		}
		if catalogSwitch && (provider == nil || !provider.MetadataSource().matches(choice)) {
			return ErrPublicationAdmissionConflict
		}
		if provider == nil {
			step.scope = "album_review"
			if err := plan.record(ctx, tx, step); err != nil {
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
		first, err := readAlbumSelectionContext(ctx, tx, releaseID, &row.TrackPublication, catalogSwitch, choice)
		if err != nil {
			return err
		}
		if catalogSwitch && (!matchesMetadataPair(first, choice) || len(first.Blockers) != 0 ||
			first.providerFacts == nil || first.providerFacts.DiscNumber == nil) {
			return ErrPublicationAdmissionConflict
		}
		base := first.PublicationPathTokens()
		if row.GuardedSwitch {
			delta, err := metadataSwitchDelta(provider, base, metadata.Tags, protection.Keys, template, row.RelativePath)
			if err != nil {
				return err
			}
			if delta == nil {
				return ErrPublicationAdmissionConflict
			}
			if err := writeMusicBrainzPublicationDelta(ctx, tx, row.Epoch, row.PositionID, *delta); err != nil {
				return err
			}
			continue
		}
		currentTokens := reviewedPathTokens
		if catalogSwitch {
			currentTokens = metadataSourceCurrentTokens
		}
		before := musicBrainzPublicationBefore{
			catalogSwitch: catalogSwitch,
			context:       provider,
			base:          base,
			tags:          metadata.Tags,
			pathTokens:    currentTokens(base, metadata.Tags, protection.Keys),
			protected:     protection.Keys,
			extension:     strings.TrimPrefix(path.Ext(row.RelativePath), "."),
		}
		step.delta, err = musicBrainzProjectionDelta(provider.Source, template, before, provider)
		if err != nil {
			return err
		}
		if plan != nil {
			desired := metadata.Tags
			if step.delta != nil {
				desired, err = publication.ApplyProviderTagPatch(metadata.Tags, step.delta.AfterTags, protection.Keys)
				if err != nil {
					return err
				}
			}
			if !catalogManualFieldsPreserved(first, provider.RecordingBound, desired) {
				return ErrPublicationAdmissionConflict
			}
		}
		if err := plan.record(ctx, tx, step); err != nil {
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
