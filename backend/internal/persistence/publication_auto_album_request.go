package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const PublicationAutoAlbumQueue = "publication-auto-album"

type PublicationAutoAlbumArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	// Delivery identifies the exact current album job. A resumed delivery has
	// a fresh identity so uniqueness and the album request CAS remain fenced.
	Delivery uuid.UUID `json:"delivery"`
}

// ErrPublicationAlbumDeliveryStale means the durable album request belongs to a
// newer album job. The stale delivery must neither admit nor settle it.
var ErrPublicationAlbumDeliveryStale = errors.New("automatic album delivery is stale")

func (PublicationAutoAlbumArgs) Kind() string { return "publication_auto_album_v1" }

type PublicationAutoAlbumPosition struct {
	PositionID      uuid.UUID   `json:"position_id"`
	ProviderTrackID uuid.UUID   `json:"provider_track_id"`
	WorkIDs         []uuid.UUID `json:"work_ids"`
}

type PublicationAutoAlbumRequest struct {
	ApplyOperationID uuid.UUID                      `bun:"apply_operation_id"`
	Delivery         uuid.UUID                      `bun:"album_delivery"`
	OutputEpoch      uuid.UUID                      `bun:"output_epoch"`
	ReleaseID        uuid.UUID                      `bun:"release_id"`
	Scope            []PublicationAutoAlbumPosition `bun:"scope,type:jsonb"`
	// LocalLayout is null for the MusicBrainz matching apply path. A non-null
	// value binds this request to one succeeded matching_evaluation_v1
	// local_fallback_applied operation and its exact Local source evidence.
	LocalLayout json.RawMessage `bun:"local_layout"`
}

func (request PublicationAutoAlbumRequest) PositionWorkIDs(positionID uuid.UUID) []uuid.UUID {
	for _, position := range request.Scope {
		if position.PositionID == positionID {
			return position.WorkIDs
		}
	}
	return nil
}

func (repository *SetupManagerRepository) requestAutoAlbumPublication(ctx context.Context, tx bun.Tx, operationID, runID, groupID uuid.UUID) error {
	if repository.riverInserter == nil {
		return nil
	}
	var enabled bool
	if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value='true' FROM app_setting WHERE setting_name='publication_auto_complete_albums'),false)`).Scan(ctx, &enabled); err != nil || !enabled {
		return err
	}
	var evidence struct {
		Decision     json.RawMessage `bun:"evaluation_evidence"`
		ProviderID   uuid.UUID       `bun:"provider_id"`
		Threshold    *string         `bun:"current_threshold"`
		ResultKind   string          `bun:"result_kind"`
		FullFallback bool            `bun:"full_fallback"`
		Revision     string          `bun:"evaluation_revision"`
	}
	err := tx.NewRaw(`SELECT evaluation.evaluation_evidence,evaluation.provider_id,
			evaluation.evaluation_evidence->>'layout_pair_threshold' AS current_threshold,evaluation.result_kind,evaluation.evaluation_revision,
			COALESCE(evaluation.evaluation_evidence->'fallback_full_edition'='true'::jsonb,false) AS full_fallback
		FROM incoming_match_evaluation evaluation
		JOIN matching_apply_request request ON request.group_id=evaluation.group_id
			AND request.parent_run_id=evaluation.target_run_id AND request.evaluation_revision=evaluation.evaluation_revision
		WHERE evaluation.group_id=? AND evaluation.target_run_id=? AND request.apply_operation_id=?
		AND request.schema_version=? AND evaluation.result_kind IN (?,?)`,
		groupID, runID, operationID, CurrentArtistApplySchemaVersion, MatchingArtistCurrentResultKind, MatchingFallbackCurrentResultKind).Scan(ctx, &evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read automatic album matching evidence: %w", err)
	}
	if evidence.ResultKind == MatchingFallbackCurrentResultKind && !evidence.FullFallback {
		return nil
	}
	threshold, err := matchingLayoutTargetPairThreshold(ctx, tx)
	if err != nil {
		return err
	}
	if evidence.Threshold == nil || *evidence.Threshold != threshold {
		return nil
	}
	source, err := readCurrentArtistSource(ctx, tx, true)
	if err != nil {
		return err
	}
	if source.ProviderID != evidence.ProviderID {
		return ErrIncomingMatchConflict
	}
	decision, err := decodePersistedMatchingDecision(evidence.Decision)
	if err != nil {
		return err
	}
	if decision.Outcome != "unique" || decision.SelectedRelease == nil || decision.SplitLeftovers {
		return nil
	}
	var releases []MatchingRelease
	if err := readMatchingReleases(ctx, tx, source.ID, evidence.ProviderID, []string{decision.SelectedRelease.ProviderReleaseKey}, &releases); err != nil {
		return fmt.Errorf("read automatic album accepted edition: %w", err)
	}
	if len(releases) != 1 || !releases[0].Complete || len(releases[0].Tracks) == 0 || releases[0].ID != decision.SelectedRelease.ProviderReleaseID {
		return nil
	}
	byTrack := make(map[uuid.UUID]map[uuid.UUID]struct{})
	if err := readCurrentArtistAutoAlbumWorks(ctx, tx, groupID, evidence.ProviderID, decision, byTrack); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) {
			return nil
		}
		return err
	}
	request := PublicationAutoAlbumRequest{ApplyOperationID: operationID}
	for _, track := range releases[0].Tracks {
		if len(byTrack[track.ID]) == 0 {
			return nil
		}
		position := PublicationAutoAlbumPosition{ProviderTrackID: track.ID}
		var releaseID uuid.UUID
		err := tx.NewRaw(`SELECT local_position.id,local_position.release_id
			FROM provider_local_release release_binding
			JOIN provider_local_track track_binding ON track_binding.provider_id=release_binding.provider_id
			JOIN release_track local_position ON local_position.release_id=release_binding.local_release_id
				AND local_position.track_id=track_binding.local_track_id AND local_position.medium=? AND local_position.position=?
			WHERE release_binding.provider_id=? AND release_binding.provider_release_id=? AND track_binding.provider_track_id=?`,
			track.Medium, track.Position, evidence.ProviderID, releases[0].ID, track.ID).Scan(ctx, &position.PositionID, &releaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read automatic album local edition: %w", err)
		}
		if request.ReleaseID != uuid.Nil && request.ReleaseID != releaseID {
			return nil
		}
		request.ReleaseID = releaseID
		for work := range byTrack[track.ID] {
			position.WorkIDs = append(position.WorkIDs, work)
		}
		sort.Slice(position.WorkIDs, func(i, j int) bool { return position.WorkIDs[i].String() < position.WorkIDs[j].String() })
		request.Scope = append(request.Scope, position)
	}
	if evidence.ResultKind == MatchingFallbackCurrentResultKind {
		eligible, err := currentFallbackAutoAlbumEligible(ctx, tx, groupID, evidence.Revision, request)
		if err != nil || !eligible {
			return err
		}
	}
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &request.OutputEpoch); err != nil {
		return fmt.Errorf("read automatic album output epoch: %w", err)
	}
	payload, err := json.Marshal(request.Scope)
	if err != nil {
		return err
	}
	delivery := uuid.New()
	_, err = tx.NewRaw(`INSERT INTO publication_automatic_album (apply_operation_id,album_delivery,output_epoch,release_id,scope)
		VALUES (?,?,?,?,?::jsonb)`, operationID, delivery, request.OutputEpoch, request.ReleaseID, string(payload)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("store automatic album request: %w", err)
	}
	job, err := repository.riverInserter.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{ApplyOperationID: operationID, Delivery: delivery}, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return err
	}
	return recordScanPipelineAlbum(ctx, tx, operationID, job.Job.ID)
}

// ReadPublicationAutoAlbumDelivery loads only the exact current album job. A
// request owned by another delivery is reported as stale, never nil, so the
// worker cannot settle newer work.
func (repository *SetupManagerRepository) ReadPublicationAutoAlbumDelivery(ctx context.Context, applyID, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	return readPublicationAutoAlbum(ctx, repository.db, applyID, delivery)
}

// publicationAutoAlbumRead keeps the transient grouping freshness flag separate
// from the durable request. Every other selected column is the exact request
// identity a caller compares against.
type publicationAutoAlbumRead struct {
	PublicationAutoAlbumRequest `bun:",extend"`
	NeedsRefresh                bool `bun:"needs_refresh"`
	ResultKind                  string
	EvaluationRevision          string
	GroupID                     uuid.UUID
}

func readPublicationAutoAlbum(ctx context.Context, db bun.IDB, applyID, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	if applyID == uuid.Nil || delivery == uuid.Nil {
		return nil, ErrPublicationAlbumDeliveryStale
	}
	if local, err := readPublicationLocalAutoAlbum(ctx, db, applyID, delivery); err != nil || local != nil {
		return local, err
	}
	var row publicationAutoAlbumRead
	query := `SELECT album.apply_operation_id,album.album_delivery,album.output_epoch,album.release_id,album.scope,grouping.needs_refresh,
		evaluation.result_kind,evaluation.evaluation_revision,evaluation.group_id
		FROM publication_automatic_album album
		JOIN publication_namespace_state state ON state.singleton AND state.output_epoch=album.output_epoch
		JOIN matching_apply_receipt receipt ON receipt.apply_operation_id=album.apply_operation_id AND receipt.outcome='applied'
		JOIN matching_apply_request apply ON apply.apply_operation_id=receipt.apply_operation_id AND apply.group_id=receipt.group_id
		JOIN matching_run_target target ON target.run_id=apply.parent_run_id AND target.group_id=receipt.group_id
		JOIN incoming_group current_group ON current_group.id=target.group_id
		JOIN incoming_grouping_state grouping ON grouping.singleton
		JOIN incoming_match_evaluation evaluation ON evaluation.group_id=target.group_id AND evaluation.evaluation_revision=apply.evaluation_revision
		JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=target.group_id
		WHERE album.apply_operation_id=? AND album.local_layout IS NULL AND COALESCE(authority.mode,'automatic')='automatic'
		AND apply.schema_version=? AND (evaluation.result_kind=? OR (evaluation.result_kind=?
			AND evaluation.evaluation_evidence->'fallback_full_edition'='true'::jsonb))
		AND evaluation.target_run_id=apply.parent_run_id AND evaluation.calc_order=generation.committed_current_artist_order
		AND album.album_delivery=?
		AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_auto_complete_albums' AND setting_value='true')`
	if _, locking := db.(bun.Tx); locking {
		query += ` FOR SHARE OF album, current_group, grouping, generation, evaluation`
	}
	err := db.NewRaw(query, applyID, CurrentArtistApplySchemaVersion, MatchingArtistCurrentResultKind, MatchingFallbackCurrentResultKind,
		delivery).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		var stale bool
		if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_automatic_album
			WHERE apply_operation_id=? AND album_delivery<>?)`,
			applyID, delivery).Scan(ctx, &stale); err != nil {
			return nil, err
		}
		if stale {
			return nil, ErrPublicationAlbumDeliveryStale
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.ResultKind == MatchingFallbackCurrentResultKind {
		eligible, err := currentFallbackAutoAlbumEligible(ctx, db, row.GroupID, row.EvaluationRevision, row.PublicationAutoAlbumRequest)
		if err != nil || !eligible {
			return nil, err
		}
	}
	// A dirty grouping projection is a temporary prerequisite: every durable
	// fence above still matched, so the worker must refresh and revalidate
	// rather than complete the request. A request that fails any other fence
	// above is no longer eligible and remains nil.
	if row.NeedsRefresh {
		return nil, ErrMatchingTargetNeedsRefresh
	}
	return &row.PublicationAutoAlbumRequest, nil
}

func validatePublicationAutoAlbum(ctx context.Context, tx bun.Tx, admission PublicationAdmission, expected *PublicationAutoAlbumRequest) error {
	if admission.Source == nil || !slices.Contains(expected.PositionWorkIDs(admission.PositionID), admission.Source.WorkID) ||
		expected.ReleaseID != admission.ExpectedReleaseID || expected.OutputEpoch != admission.ExpectedEpoch {
		return ErrPublicationAdmissionConflict
	}
	current, err := readPublicationAutoAlbum(ctx, tx, expected.ApplyOperationID, expected.Delivery)
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, expected) {
		return ErrPublicationAdmissionConflict
	}
	if expected.LocalLayout != nil {
		return validatePublicationLocalAutoAlbum(ctx, tx, admission, expected)
	}
	var capturedThreshold *string
	if err := tx.NewRaw(`SELECT evaluation.evaluation_evidence->>'layout_pair_threshold'
		FROM matching_apply_request apply
		JOIN incoming_match_evaluation evaluation ON evaluation.group_id=apply.group_id
			AND evaluation.target_run_id=apply.parent_run_id AND evaluation.evaluation_revision=apply.evaluation_revision
		WHERE apply.apply_operation_id=? AND apply.schema_version=?`,
		expected.ApplyOperationID, CurrentArtistApplySchemaVersion).Scan(ctx, &capturedThreshold); err != nil {
		return err
	}
	threshold, err := matchingLayoutTargetPairThreshold(ctx, tx)
	if err != nil {
		return err
	}
	if capturedThreshold == nil || *capturedThreshold != threshold {
		return ErrPublicationAdmissionConflict
	}
	// The first-publication guards already hold configuration and provider
	// tables stable; don't take the configuration advisory lock here.
	source, ok, err := catalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPublicationAdmissionConflict
	}
	var accepted struct {
		ReleaseID       uuid.UUID `bun:"release_id"`
		CatalogComplete bool      `bun:"complete"`
		Tracks          int       `bun:"tracks"`
		BoundTracks     int       `bun:"bound_tracks"`
	}
	keys := make([]uuid.UUID, 0, len(expected.Scope))
	for _, pos := range expected.Scope {
		keys = append(keys, pos.ProviderTrackID)
	}
	err = tx.NewRaw(`SELECT release.id AS release_id, entity.complete,
			count(edge.track_id) AS tracks, count(edge.track_id) FILTER (WHERE edge.track_id IN (?)) AS bound_tracks
		FROM provider_local_release binding
		JOIN provider_release release ON release.id=binding.provider_release_id AND release.provider_id=binding.provider_id
		JOIN provider_source_entity entity ON entity.provider_id=release.provider_id AND entity.provider_source_id=?
			AND entity.entity_kind='release' AND entity.provider_key=release.provider_key
		JOIN provider_source source ON source.id=entity.provider_source_id AND source.provider_id=entity.provider_id
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=source.configuration_identity
		JOIN provider_source_release_track edge ON edge.provider_source_id=entity.provider_source_id
			AND edge.provider_id=entity.provider_id AND edge.release_id=release.id AND edge.present
			AND edge.authority=(entity.field_evidence->'__tracks'->>'authority')::integer
			AND edge.fetch_order=(entity.field_evidence->'__tracks'->>'fetch_order')::bigint
		WHERE binding.local_release_id=?
		GROUP BY release.id,entity.complete`, bun.List(keys), source.ID, expected.ReleaseID).Scan(ctx, &accepted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("revalidate complete automatic album edition: %w", err)
	}
	if !accepted.CatalogComplete || accepted.Tracks != len(keys) || accepted.BoundTracks != accepted.Tracks {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// CompletePublicationAutoAlbumDelivery settles only the exact current album
// job. A stale predecessor delivery cannot delete newer work or complete the
// scan pipeline attribution.
func (repository *SetupManagerRepository) CompletePublicationAutoAlbumDelivery(ctx context.Context, applyID, delivery uuid.UUID, failed bool) error {
	if applyID == uuid.Nil || delivery == uuid.Nil {
		return ErrPublicationAlbumDeliveryStale
	}
	return completePublicationAutoAlbumDelivery(ctx, repository.db, applyID, delivery, failed)
}

func completePublicationAutoAlbumDelivery(ctx context.Context, db bun.IDB, applyID, delivery uuid.UUID, failed bool) error {
	_, err := db.NewRaw(`WITH request AS (
		DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
		AND NOT jsonb_path_exists(scope,?::jsonpath)
		RETURNING apply_operation_id
	) UPDATE scan_pipeline_album SET completed_at=clock_timestamp(),failed=?
	WHERE apply_operation_id IN (SELECT apply_operation_id FROM request)`, applyID, delivery, automaticAlbumActiveCurrentPositionsPath, failed).Exec(ctx)
	return err
}

// AutomaticAlbumPositionsAlreadyDispatched prevents planner replays from
// reacquiring assets after ownership has passed to the position jobs.
func (repository *SetupManagerRepository) AutomaticAlbumPositionsAlreadyDispatched(ctx context.Context, applyID, delivery uuid.UUID) (bool, error) {
	var ready bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
		AND jsonb_path_exists(scope,?::jsonpath)
	)`, applyID, delivery, automaticAlbumActiveCurrentPositionsPath).Scan(ctx, &ready)
	return ready, err
}
