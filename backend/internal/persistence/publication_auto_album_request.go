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
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

const PublicationAutoAlbumQueue = "publication-auto-album"

type PublicationAutoAlbumArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	// Delivery identifies the exact current album job. A resumed delivery has
	// a fresh identity so uniqueness and the album request CAS remain fenced.
	Delivery uuid.UUID `json:"delivery"`
	// FirstLyricsPosition distinguishes durable result signals from dispatchers
	// that may have read before the result committed.
	FirstLyricsPosition *uuid.UUID `json:"first_lyrics_position,omitempty"`
	FirstLyricsVersion  int64      `json:"first_lyrics_version,omitempty"`
}

// ErrPublicationAlbumDeliveryStale means the durable album request belongs to a
// newer album job. The stale delivery must neither admit nor settle it.
var ErrPublicationAlbumDeliveryStale = errors.New("automatic album delivery is stale")

func (PublicationAutoAlbumArgs) Kind() string { return "publication_auto_album_v1" }

type PublicationAutoAlbumPosition struct {
	PositionID      uuid.UUID                       `json:"position_id"`
	ProviderTrackID uuid.UUID                       `json:"provider_track_id"`
	WorkIDs         []uuid.UUID                     `json:"work_ids"`
	Sources         []PublicationAutoAlbumSource    `json:"sources,omitempty"`
	ProviderEdition *publicationAutoProviderEdition `json:"provider_edition,omitempty"`
}

type publicationAutoProviderEdition struct {
	ProviderID uuid.UUID `json:"provider_id"`
	SourceID   uuid.UUID `json:"source_id"`
	ReleaseID  uuid.UUID `json:"release_id"`
	Threshold  string    `json:"threshold"`
	Medium     int       `json:"medium"`
	Position   int       `json:"position"`
}

// PublicationAutoAlbumSource is the exact association and inventory source
// accepted for one position, not any source that later appears on its track.
type PublicationAutoAlbumSource struct {
	WorkID         uuid.UUID             `json:"work_id"`
	LocationID     uuid.UUID             `json:"location_id"`
	MediaVariantID domain.MediaVariantID `json:"media_variant_id"`
	TrackSourceID  uuid.UUID             `json:"track_source_id"`
}

type PublicationAutoAlbumRequest struct {
	// Exhaustion belongs to this delivery and exact query. It is never a provider result.
	ExhaustedLyrics  map[uuid.UUID]string           `bun:"-" json:"exhausted_lyrics,omitempty"`
	ApplyOperationID uuid.UUID                      `bun:"apply_operation_id"`
	Delivery         uuid.UUID                      `bun:"album_delivery"`
	OutputEpoch      uuid.UUID                      `bun:"output_epoch"`
	ReleaseID        uuid.UUID                      `bun:"release_id"`
	Scope            []PublicationAutoAlbumPosition `bun:"scope,type:jsonb"`
	// LocalLayout also anchors recovery to the original Local operation. A non-null
	// value binds this request to one succeeded matching_evaluation_v1
	// local_fallback_applied operation and its exact Local source evidence.
	LocalLayout      json.RawMessage `bun:"local_layout"`
	ConfirmationID   uuid.UUID       `bun:"confirmation_id"`
	ConfirmationKind string          `bun:"confirmation_kind"`
}

func (request PublicationAutoAlbumRequest) PositionWorkIDs(positionID uuid.UUID) []uuid.UUID {
	return request.position(positionID).WorkIDs
}

func (request PublicationAutoAlbumRequest) position(positionID uuid.UUID) PublicationAutoAlbumPosition {
	for _, position := range request.Scope {
		if position.PositionID == positionID {
			return position
		}
	}
	return PublicationAutoAlbumPosition{}
}

func (request PublicationAutoAlbumRequest) AllowsPositionSource(positionID uuid.UUID, source PublicationSourceSelection, associationID uuid.UUID) bool {
	position := request.position(positionID)
	if len(position.Sources) == 0 {
		return slices.Contains(position.WorkIDs, source.WorkID)
	}
	return slices.ContainsFunc(position.Sources, func(accepted PublicationAutoAlbumSource) bool {
		return accepted.WorkID == source.WorkID && accepted.LocationID == source.LocationID &&
			accepted.MediaVariantID == source.MediaVariantID && accepted.TrackSourceID == associationID
	})
}

func (request PublicationAutoAlbumRequest) PositionReceiptKind(positionID uuid.UUID) string {
	if request.position(positionID).PositionID == uuid.Nil {
		return ""
	}
	return request.ConfirmationKind
}

// PositionSourceDecisionMethod is matching provenance, independent of how
// playback source selection is performed for first publication.
func (request PublicationAutoAlbumRequest) PositionSourceDecisionMethod(positionID uuid.UUID) string {
	if request.PositionReceiptKind(positionID) != "" {
		return "manual"
	}
	return "automatic"
}

func (request PublicationAutoAlbumRequest) HasPositionAssociation(positionID, associationID uuid.UUID) bool {
	return slices.ContainsFunc(request.position(positionID).Sources, func(source PublicationAutoAlbumSource) bool {
		return source.TrackSourceID == associationID
	})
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
		Decision   json.RawMessage `bun:"evaluation_evidence"`
		ProviderID uuid.UUID       `bun:"provider_id"`
		Threshold  *string         `bun:"current_threshold"`
		ResultKind string          `bun:"result_kind"`
		Revision   string          `bun:"evaluation_revision"`
	}
	err := tx.NewRaw(`SELECT evaluation.evaluation_evidence,evaluation.provider_id,
			evaluation.evaluation_evidence->>'layout_pair_threshold' AS current_threshold,evaluation.result_kind,evaluation.evaluation_revision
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
	threshold, err := readMatchingLayoutPairThreshold(ctx, tx, false)
	if err != nil {
		return err
	}
	if evidence.Threshold == nil || *evidence.Threshold != threshold {
		return nil
	}
	source, err := readCurrentArtistSource(ctx, tx, false)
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
	if decision.Outcome != "unique" || decision.SelectedRelease == nil {
		return nil
	}
	var releases []catalogdb.MatchingRelease
	if err := readMatchingReleases(ctx, tx, source.ID, evidence.ProviderID, []string{decision.SelectedRelease.ProviderReleaseKey}, &releases); err != nil {
		return fmt.Errorf("read automatic album accepted edition: %w", err)
	}
	if len(releases) != 1 || releases[0].ID != decision.SelectedRelease.ProviderReleaseID {
		return nil
	}
	byTrack := make(map[uuid.UUID][]PublicationAutoAlbumSource)
	if err := readCurrentArtistAutoAlbumWorks(ctx, tx, groupID, evidence.ProviderID, decision, byTrack); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) {
			return nil
		}
		return err
	}
	request := PublicationAutoAlbumRequest{ApplyOperationID: operationID}
	for _, track := range releases[0].Tracks {
		if len(byTrack[track.ID]) == 0 {
			continue
		}
		position := PublicationAutoAlbumPosition{
			ProviderTrackID: track.ID,
			Sources:         byTrack[track.ID],
			ProviderEdition: &publicationAutoProviderEdition{
				ProviderID: source.ProviderID, SourceID: source.ID, ReleaseID: releases[0].ID, Threshold: threshold,
				Medium: track.Medium, Position: track.Position,
			},
		}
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
		for _, accepted := range position.Sources {
			position.WorkIDs = append(position.WorkIDs, accepted.WorkID)
		}
		sort.Slice(position.WorkIDs, func(i, j int) bool { return position.WorkIDs[i].String() < position.WorkIDs[j].String() })
		position.WorkIDs = slices.Compact(position.WorkIDs)
		request.Scope = append(request.Scope, position)
	}
	if len(request.Scope) == 0 || len(request.Scope) != len(byTrack) {
		return nil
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
	insert, err := tx.NewRaw(`INSERT INTO publication_automatic_album (apply_operation_id,album_delivery,output_epoch,release_id,scope)
		SELECT ?,?,namespace.output_epoch,?,?::jsonb
		FROM publication_namespace_state namespace
		WHERE `+automaticAlbumRequestEpochSQL+`
			AND EXISTS (SELECT 1 FROM app_setting
				WHERE setting_name='musicbrainz_config_identity' AND setting_value=?)
			AND EXISTS (SELECT 1 FROM provider_source source
				WHERE source.id=? AND source.provider_id=? AND source.endpoint=? AND source.configuration_identity=?)`,
		operationID, delivery, request.ReleaseID, string(payload), request.OutputEpoch,
		source.ConfigurationIdentity, source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity).Exec(ctx)
	if created, err := automaticAlbumRequestCreated(insert, err); err != nil || !created {
		return err
	}
	job, err := repository.riverInserter.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{ApplyOperationID: operationID, Delivery: delivery}, &river.InsertOpts{Queue: PublicationAutoAlbumQueue})
	if err != nil {
		return err
	}
	return recordScanPipelineAlbum(ctx, tx, operationID, job.Job.ID)
}

const automaticAlbumRequestEpochSQL = `namespace.singleton AND namespace.output_epoch=?
	AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_auto_complete_albums' AND setting_value='true')`

func automaticAlbumRequestCreated(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("store automatic album request: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read automatic album request insertion count: %w", err)
	}
	return count == 1, nil
}

// ReadPublicationAutoAlbumDelivery loads only the exact current album job. A
// request owned by another delivery is reported as stale, never nil, so the
// worker cannot settle newer work.
func (repository *SetupManagerRepository) ReadPublicationAutoAlbumDelivery(ctx context.Context, applyID, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	return readPublicationAutoAlbum(ctx, repository.db, applyID, delivery)
}

func readPublicationAutoAlbum(ctx context.Context, db bun.IDB, applyID, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	request, err := readPublicationAutoAlbumGrant(ctx, db, applyID, delivery)
	if err != nil || request == nil {
		return request, err
	}
	var exhausted []automaticFirstLyricsLookup
	if err := db.NewRaw(`SELECT position_id,lookup_key FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND album_delivery=? AND exhausted`, applyID, delivery).Scan(ctx, &exhausted); err != nil {
		return nil, err
	}
	if len(exhausted) > 0 {
		request.ExhaustedLyrics = make(map[uuid.UUID]string, len(exhausted))
		for _, lookup := range exhausted {
			request.ExhaustedLyrics[lookup.PositionID] = lookup.Key
		}
	}
	return request, nil
}

func readPublicationAutoAlbumGrant(ctx context.Context, db bun.IDB, applyID, delivery uuid.UUID) (*PublicationAutoAlbumRequest, error) {
	if applyID == uuid.Nil || delivery == uuid.Nil {
		return nil, ErrPublicationAlbumDeliveryStale
	}
	if local, err := readPublicationLocalAutoAlbum(ctx, db, applyID, delivery); err != nil || local != nil {
		return local, err
	}
	if manual, err := readPublicationManualAutoAlbum(ctx, db, applyID, delivery); err != nil || manual != nil {
		return manual, err
	}
	var row struct {
		PublicationAutoAlbumRequest `bun:",extend"`
		NeedsRefresh                bool `bun:"needs_refresh"`
	}
	query := `SELECT album.apply_operation_id,album.album_delivery,album.output_epoch,album.release_id,album.scope,grouping.needs_refresh
		FROM publication_automatic_album album
		JOIN publication_namespace_state state ON state.singleton AND state.output_epoch=album.output_epoch
		JOIN matching_apply_receipt receipt ON receipt.apply_operation_id=album.apply_operation_id AND receipt.outcome='applied'
		JOIN matching_apply_request apply ON apply.apply_operation_id=receipt.apply_operation_id AND apply.group_id=receipt.group_id
		JOIN operation op ON op.id=receipt.apply_operation_id
		JOIN incoming_grouping_state grouping ON grouping.singleton
		WHERE album.apply_operation_id=? AND album.local_layout IS NULL
		AND apply.schema_version=?
		AND op.kind='matching_apply_v1' AND op.state='succeeded' AND op.stage='applied'
		AND album.album_delivery=?
		AND op.input_snapshot->>'evaluation_revision'=apply.evaluation_revision
		AND op.input_snapshot->>'group_id'=apply.group_id::text
		AND op.input_snapshot->>'parent_run_id'=apply.parent_run_id::text
		AND EXISTS (SELECT 1 FROM app_setting WHERE setting_name='publication_auto_complete_albums' AND setting_value='true')`
	err := db.NewRaw(query, applyID, CurrentArtistApplySchemaVersion, delivery).Scan(ctx, &row)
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
	// Regrouping can replace the evaluation. An
	// accepted apply receipt, not its replaceable review row, owns this request.
	if row.NeedsRefresh {
		return nil, ErrMatchingTargetNeedsRefresh
	}
	return &row.PublicationAutoAlbumRequest, nil
}

// automaticAlbumReadSnapshot is retained for existing snapshot callers.
type automaticAlbumReadSnapshot struct{ bun.IDB }

func validatePublicationAutoAlbum(ctx context.Context, tx bun.Tx, admission PublicationAdmission, expected *PublicationAutoAlbumRequest) error {
	if admission.Source == nil || !slices.Contains(expected.PositionWorkIDs(admission.PositionID), admission.Source.WorkID) ||
		expected.ReleaseID != admission.ExpectedReleaseID || expected.OutputEpoch != admission.ExpectedEpoch {
		return ErrPublicationAdmissionConflict
	}
	position := expected.position(admission.PositionID)
	if admission.firstAdmission != nil && expected.LocalLayout != nil && position.ProviderEdition != nil {
		var recovery struct {
			GroupID    uuid.UUID `json:"group_id"`
			Generation int64     `json:"generation"`
		}
		if json.Unmarshal(expected.LocalLayout, &recovery) != nil || recovery.GroupID == uuid.Nil || recovery.Generation < 1 {
			return ErrAutomaticAlbumPositionSuperseded
		}
		if _, err := requireAutomaticMatchingAuthority(ctx, tx, recovery.GroupID); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				return ErrAutomaticAlbumPositionSuperseded
			}
			return err
		}
		if _, err := lockAutomaticLocalFallbackGeneration(ctx, tx, "admit recovered MusicBrainz album", recovery.GroupID, recovery.Generation); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				return ErrAutomaticAlbumPositionSuperseded
			}
			return err
		}
	}
	current, err := readPublicationAutoAlbum(ctx, tx, expected.ApplyOperationID, expected.Delivery)
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return ErrAutomaticAlbumPositionSuperseded
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, expected) {
		return ErrAutomaticAlbumPositionSuperseded
	}
	if expected.LocalLayout != nil && position.ProviderEdition == nil {
		return validatePublicationLocalAutoAlbum(ctx, tx, admission, expected)
	}
	if expected.ConfirmationID != uuid.Nil {
		if err := validatePublicationManualEdition(ctx, tx, expected.ReleaseID, position); err != nil {
			return err
		}
		return validatePublicationAutoAlbumSource(ctx, tx, admission, expected, position)
	}
	threshold, err := readMatchingLayoutPairThreshold(ctx, tx, false)
	if err != nil {
		return err
	}
	edition := position.ProviderEdition
	if edition == nil {
		return ErrPublicationAdmissionConflict
	}
	if edition.Threshold != threshold {
		return ErrAutomaticAlbumPositionSuperseded
	}
	// The caller already fences configuration and the selected release graph.
	source, ok, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	if !ok || edition.SourceID != source.ID || edition.ProviderID != source.ProviderID {
		return ErrAutomaticAlbumPositionSuperseded
	}
	var bound bool
	err = tx.NewRaw(`SELECT EXISTS(SELECT 1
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
		JOIN provider_local_track track_binding ON track_binding.provider_id=edge.provider_id
			AND track_binding.provider_track_id=edge.track_id
		JOIN release_track position ON position.release_id=binding.local_release_id
			AND position.track_id=track_binding.local_track_id AND position.medium=edge.medium AND position.position=edge.position
		WHERE binding.local_release_id=? AND position.id=? AND edge.track_id=?
		AND release.id=? AND position.medium=? AND position.position=?)`, source.ID, expected.ReleaseID, admission.PositionID,
		position.ProviderTrackID, edition.ReleaseID, edition.Medium, edition.Position).Scan(ctx, &bound)
	if err != nil {
		return fmt.Errorf("revalidate automatic publication edition position: %w", err)
	}
	if !bound {
		return ErrAutomaticAlbumPositionSuperseded
	}
	return validatePublicationAutoAlbumSource(ctx, tx, admission, expected, position)
}

func validatePublicationAutoAlbumSource(ctx context.Context, tx bun.Tx, admission PublicationAdmission, expected *PublicationAutoAlbumRequest, position PublicationAutoAlbumPosition) error {
	if len(position.Sources) == 0 {
		return ErrPublicationAdmissionConflict
	}
	method := expected.PositionSourceDecisionMethod(position.PositionID)
	var associationID uuid.UUID
	err := tx.NewRaw(`SELECT link.id FROM release_track placement
		JOIN track_source link ON link.track_id=placement.track_id AND link.media_variant_id=?
		JOIN source_work_variant_identity identity ON identity.media_variant_id=link.media_variant_id AND identity.work_id=?
		JOIN source_analysis_work work ON work.id=identity.work_id AND work.current_location_id=? AND work.invalidated_at IS NULL
		WHERE placement.id=? AND placement.release_id=? AND link.compatible AND link.decision_method=?`,
		admission.Source.MediaVariantID, admission.Source.WorkID, admission.Source.LocationID,
		admission.PositionID, admission.ExpectedReleaseID, method).Scan(ctx, &associationID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAutomaticAlbumPositionSuperseded
	}
	if err != nil {
		return fmt.Errorf("revalidate accepted publication source: %w", err)
	}
	if !expected.AllowsPositionSource(admission.PositionID, *admission.Source, associationID) {
		return ErrAutomaticAlbumPositionSuperseded
	}
	if expected.ConfirmationID != uuid.Nil {
		return readMatchingReceiptPublicationSource(ctx, tx, expected.ReleaseID, admission.PositionID, admission.Source.MediaVariantID,
			MatchingReceiptPublicationSource{Kind: expected.ConfirmationKind, RequestID: expected.ConfirmationID, TrackSourceID: associationID})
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
	return repository.SettleAutomaticAlbumPlanner(ctx, applyID, delivery, failed, nil)
}

// AutomaticAlbumPositionsAlreadyDispatched prevents planner replays from
// reacquiring assets after ownership has passed to the position jobs.
func (repository *SetupManagerRepository) AutomaticAlbumPositionsAlreadyDispatched(ctx context.Context, applyID, delivery uuid.UUID) (bool, error) {
	var ready bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=?
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position p
			WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery AND NOT p.done)
	)`, applyID, delivery).Scan(ctx, &ready)
	return ready, err
}
