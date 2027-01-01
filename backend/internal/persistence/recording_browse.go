package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// A browse competes with direct writes on the same per-recording reservation.
// It never supplies a response for the direct lookup cache.
type RecordingBrowseObservation struct {
	Item     musicbrainz.BrowsedRecording
	Revision int64
}

func validateRecordingBrowse(ctx context.Context, tx bun.Tx, source ProviderSource, response ProviderSuccessfulResponse) error {
	item := response.Browse.Item
	id, ok := strings.CutPrefix(response.Ticket.CacheKey, "recording-lookup:")
	graph := response.Graph
	if !ok || response.Delivery != nil || !item.Matches(source.Endpoint, id) || !bytes.Equal(response.Payload, item.Raw) ||
		len(graph.Entities) != 1 || len(graph.Recordings) != 1 || len(graph.Releases)+len(graph.Tracks)+len(graph.Credits) != 0 {
		return musicbrainz.ErrInvalidResponse
	}
	entity := graph.Entities[0]
	marker := entity.FieldEvidence[RecordingBrowseEvidence]
	proof := marker.Browse
	recording := graph.Recordings[0]
	if entity.Kind != "recording" || entity.ProviderKey != id || entity.Authority != 3 || marker.Authority != 3 ||
		proof == nil || proof.ReleaseID != item.ReleaseID || proof.Offset != item.Offset || proof.Index != item.Index || proof.Count != item.Count ||
		!bytes.Equal(entity.RawSource, item.Raw) || recording.ProviderKey != id || !bytes.Equal(recording.RawSource, item.Raw) ||
		recording.Title != entity.Name || len(recording.Metadata) != 0 || entity.Complete || graph.Complete ||
		!item.MatchesProjection(entity.Fields, entity.Name) {
		return musicbrainz.ErrInvalidResponse
	}
	if _, direct := entity.FieldEvidence[DirectRecordingLookupEvidence]; direct {
		return musicbrainz.ErrInvalidResponse
	}
	for key, evidence := range entity.FieldEvidence {
		if evidence.Authority != 3 || evidence.FetchOrder != 0 || key != RecordingBrowseEvidence && evidence.Browse != nil {
			return musicbrainz.ErrInvalidResponse
		}
	}
	for _, artist := range graph.Artists {
		if artist.Name != "" || len(artist.Metadata)+len(artist.RawSource) != 0 {
			return musicbrainz.ErrInvalidResponse
		}
	}
	var revision int64
	err := tx.NewRaw(`SELECT content_revision FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?
		AND content_revision=? AND content_revision>0 AND `+directReleaseTracksSQL+`
		AND jsonb_array_length(fields->'normalized_tracks')=?
		AND fields->'normalized_tracks' @> jsonb_build_array(jsonb_build_object('recording_provider_key',?::text))
		AND NOT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue i
			WHERE i.provider_source_id=? AND i.configuration_identity=? AND i.entity_kind='recording'
			AND (i.mbid=?::uuid OR i.replacement_mbid=?::uuid))
		FOR SHARE`, source.ID, item.ReleaseID, response.Browse.Revision, item.Count, id,
		source.ID, source.ConfigurationIdentity, id, id).Scan(ctx, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMatchingCanonicalDependenciesStale
	}
	return err
}

// Equal fields do not prove that the cached D still represents this recording.
// In particular D(old) -> B(new) -> D(new) needs to install the last wire body.
func reusableRecordingProof(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, id string, browse bool) (bool, error) {
	var evidence, raw []byte
	var cached bool
	err := tx.NewRaw(`SELECT e.field_evidence,e.raw_source,COALESCE(c.accepted_configuration_identity=? AND c.payload=e.raw_source,false)
		FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id
		WHERE e.provider_source_id=? AND e.entity_kind='recording' AND e.provider_key=? AND c.cache_key=?`,
		ticket.ConfigurationIdentity, ticket.ProviderSourceID, id, ticket.CacheKey).Scan(ctx, &evidence, &raw, &cached)
	if err != nil {
		return false, err
	}
	if cached && storedRecordingSource(evidence) == DirectRecordingLookupEvidence && musicbrainz.ValidateLookupPayload("recording", id, raw) == nil {
		return true, nil
	}
	return browse && storedRecordingSource(evidence) == RecordingBrowseEvidence && musicbrainz.ValidateBrowsedRecording(id, raw), nil
}

func claimRecordingBrowse(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, reuse bool) error {
	// Consume the ticket even when only freshness changes. Retain the timestamp
	// of the previous release list, but never serve a superseded direct body.
	query := `UPDATE provider_response_cache SET generation=generation+1`
	if !reuse {
		query += `,accepted_generation=NULL,accepted_configuration_identity=NULL,accepted_payload_sha256=NULL`
	}
	result, err := tx.ExecContext(ctx, query+` WHERE provider_source_id=? AND cache_key=? AND generation=? AND fetch_order=?
		AND accepted_generation IS DISTINCT FROM generation AND lookup_issue_generation IS DISTINCT FROM generation`,
		ticket.ProviderSourceID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return errProviderReservationSettled
	}
	return err
}

func recordingBrowseSavesRequests(positions, targets int) bool {
	const limit = musicbrainz.RecordingBrowseLimit
	return positions > 0 && targets > (positions+limit-1)/limit
}

func (repository *ProviderCacheRepository) CheckRecordingBrowseEnabled(ctx context.Context) error {
	return CheckCatalogEnabled(ctx, repository.db, "musicbrainz")
}

// The active delivery owns acceptance. A replacement for the same operation
// attempt may settle the original registration only through journal replay.
type RecordingProbe struct {
	MBID         string
	Accepted     bool
	manual       bool
	stamp        deliverydiagnostic.ExecutionStamp
	scope        MatchingCanonicalScope
	runID        uuid.UUID
	attempt      int
	registration int64
	replaced     bool
}

type recordingProbeReservationKey struct{}

// A deferred probe must not consume its one-shot claim.
func WithRecordingProbeReservation(ctx context.Context, scope MatchingCanonicalScope, manual bool, mbid string, result *RecordingProbe) context.Context {
	return context.WithValue(ctx, recordingProbeReservationKey{}, func(tx bun.Tx) error {
		cache := ProviderCacheRepository{db: tx}
		probe, claimed, err := cache.RecordingProbe(ctx, scope, manual, mbid)
		if err != nil {
			return err
		}
		if !claimed {
			return musicbrainz.ErrTemporarilyUnavailable
		}
		*result = probe
		return nil
	})
}

func (repository *ProviderCacheRepository) RecordingProbe(ctx context.Context, scope MatchingCanonicalScope, manual bool, mbid string) (RecordingProbe, bool, error) {
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok || !stamp.Valid() || !validCanonicalScope(scope) || mbid != "" && !validCanonicalID(mbid) {
		return RecordingProbe{}, false, errMatchingClaimLost
	}
	probe := RecordingProbe{manual: manual, stamp: stamp, scope: scope}
	reserved := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		source, err := readCurrentArtistSource(ctx, tx, true)
		if err != nil {
			return err
		}
		if source.ID != scope.ProviderSourceID || source.ConfigurationIdentity != scope.ConfigurationIdentity {
			return ErrMatchingCanonicalDependenciesStale
		}
		if err := probe.lock(ctx, tx); err != nil || probe.MBID != "" || mbid == "" {
			return err
		}
		probe.MBID = mbid
		if manual {
			err = writeCurrentMatchingRow(ctx, tx, "reserve manual recording probe",
				`UPDATE river_job SET metadata=jsonb_set(metadata,'{recording_probe_mbid}',to_jsonb(?::text))
				WHERE id=? AND NOT jsonb_exists(metadata,'recording_probe_mbid') AND args->'recording_ids' @> jsonb_build_array(?::text)`, mbid, stamp.JobID, mbid)
		} else {
			err = writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "reserve matching recording probe",
				`UPDATE matching_delivery SET recording_probe_mbid=? WHERE id=? AND recording_probe_mbid IS NULL`, mbid, probe.registration)
		}
		reserved = err == nil
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errMatchingClaimLost) {
		return RecordingProbe{}, false, errMatchingClaimLost
	}
	return probe, reserved && err == nil, err
}

const recordingProbeExecutionSQL = `j.id=? AND j.queue=? AND j.kind=? AND j.state='running'
	AND j.attempt=? AND j.attempted_at=? AND jsonb_typeof(j.metadata)='object'
	AND NOT jsonb_exists(j.metadata,'cancel_attempted_at')`

func (probe *RecordingProbe) lock(ctx context.Context, tx bun.Tx) error {
	stamp, scope := probe.stamp, probe.scope
	if probe.manual {
		var raw []byte
		var args MusicBrainzCatalogEntityArgs
		err := tx.NewRaw(`SELECT j.args,COALESCE(j.metadata->>'recording_probe_mbid',''),
			COALESCE(j.metadata->'recording_probe_accepted'='true'::jsonb,false)
			FROM river_job j WHERE `+recordingProbeExecutionSQL+` FOR UPDATE`,
			stamp.JobID, MusicBrainzFetchQueue, args.Kind(), stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &raw, &probe.MBID, &probe.Accepted)
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, &args) != nil || !args.Manual || args.TTL || args.EntityKind != "recording" ||
			args.SourceID != scope.ProviderSourceID || args.ConfigurationIdentity != scope.ConfigurationIdentity ||
			!validCanonicalID(args.MBID) || len(args.RecordingIDs) == 0 ||
			probe.MBID != "" && !slices.Contains(args.RecordingIDs, probe.MBID) {
			return errMatchingClaimLost
		}
		return nil
	}
	err := tx.NewRaw(`SELECT r.id,op.attempt,d.id FROM river_job j
		JOIN operation op ON op.river_job_id=j.id AND op.kind=j.kind AND op.state='running'
		JOIN matching_run r ON r.operation_id=op.id AND r.id=op.id
		JOIN matching_delivery d ON d.run_id=r.id AND d.operation_attempt=op.attempt AND d.river_job_id=j.id
		WHERE `+recordingProbeExecutionSQL+`
		AND r.provider_source_id=? AND r.provider_configuration_identity=?
		AND r.state='running' AND r.quiesced_at IS NULL AND r.current_river_job_id=j.id
		AND r.active_river_job_id=j.id AND r.active_river_attempt=j.attempt AND r.active_execution_epoch=r.execution_epoch
		AND d.consumed_at IS NULL AND (
			(j.args=jsonb_build_object('operation_id',op.id::text)
				AND ((d.claimed_execution_epoch IS NULL AND op.stage=?)
					OR (d.claimed_execution_epoch=r.execution_epoch AND d.claimed_attempted_at=j.attempted_at
						AND j.metadata->>'melotrove_matching_epoch'=r.execution_epoch::text)))
			OR (d.claimed_execution_epoch IS NULL AND op.stage='evaluation_queued'
				AND j.args=jsonb_build_object('operation_id',op.id::text,'recovery_version',?::integer)))
		FOR UPDATE OF j,op,r,d`, stamp.JobID, MusicBrainzFetchQueue, (MatchingEvaluationWakeArgs{}).Kind(),
		stamp.Attempt, stamp.AttemptedAt, scope.ProviderSourceID, scope.ConfigurationIdentity, artistRecordingBrowseStage, policy.RecoveryPlanVersion).
		Scan(ctx, &probe.runID, &probe.attempt, &probe.registration)
	if err != nil {
		return err
	}
	// Take a fresh snapshot after locking the run. Consumed registrations
	// still own this attempt's probe.
	var registration int64
	err = tx.NewRaw(`SELECT id,recording_probe_mbid::text,recording_probe_accepted FROM matching_delivery
		WHERE run_id=? AND operation_attempt=? AND recording_probe_mbid IS NOT NULL`, probe.runID, probe.attempt).Scan(ctx, &registration, &probe.MBID, &probe.Accepted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		probe.replaced = probe.registration != registration
		probe.registration = registration
	}
	return err
}

func (probe RecordingProbe) accept(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, mbid string) error {
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok || probe.MBID != mbid || probe.Accepted || probe.scope.ProviderSourceID != ticket.ProviderSourceID ||
		probe.scope.ConfigurationIdentity != ticket.ConfigurationIdentity || stamp != probe.stamp {
		return errMatchingClaimLost
	}
	current := RecordingProbe{manual: probe.manual, stamp: stamp, scope: probe.scope}
	if err := current.lock(ctx, tx); err != nil {
		return err
	}
	if current != probe {
		return errMatchingClaimLost
	}
	if t := deliveryTickets(ctx); probe.replaced || t != nil && t.probeReleases != nil {
		if t == nil || t.probeReleases == nil || !t.replay || t.release == "" {
			return errMatchingClaimLost
		}
		var revision int64
		err := tx.NewRaw(`SELECT content_revision FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?
			AND content_revision=? AND `+directReleaseTracksSQL+`
			AND fields->'normalized_tracks' @> jsonb_build_array(jsonb_build_object('recording_provider_key',?::text))
			FOR SHARE`, ticket.ProviderSourceID, t.release, t.Revision, mbid).Scan(ctx, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMatchingCanonicalDependenciesStale
		}
		if err != nil {
			return err
		}
	}
	if probe.manual {
		return writeCurrentMatchingRow(ctx, tx, "accept manual recording probe",
			`UPDATE river_job SET metadata=jsonb_set(metadata,'{recording_probe_accepted}','true') WHERE id=?`, stamp.JobID)
	}
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "accept matching recording probe",
		`UPDATE matching_delivery SET recording_probe_accepted=true WHERE id=? AND recording_probe_mbid=?`, probe.registration, mbid)
}

// AcceptSupersededRecordingProbe settles only the journaled lookup. Its stale
// ticket cannot write a card. Require a newer authoritative observation of
// the same recording under the original release and delivery fences.
func (repository *ProviderCacheRepository) AcceptSupersededRecordingProbe(ctx context.Context, probe RecordingProbe) error {
	t := deliveryTickets(ctx)
	if t == nil || !t.replay || t.probeReleases == nil || probe.manual || probe.MBID == "" || probe.Accepted {
		return ErrMatchingCanonicalDependenciesStale
	}
	scope := probe.scope
	key := "recording-lookup:" + probe.MBID
	order := t.Orders[refreshCounterKey(scope.ProviderSourceID, scope.ConfigurationIdentity, key)]
	if order[0] <= 0 || order[1] <= 0 {
		return ErrMatchingCanonicalDependenciesStale
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		source, err := readCurrentArtistSource(ctx, tx, true)
		if err != nil {
			return err
		}
		if source.ID != scope.ProviderSourceID || source.ConfigurationIdentity != scope.ConfigurationIdentity {
			return ErrMatchingCanonicalDependenciesStale
		}
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			return err
		}
		ticket := ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: key}
		var evidence []byte
		err = tx.NewRaw(`SELECT e.field_evidence FROM provider_source_entity e
			JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=e.provider_id
			JOIN musicbrainz_evidence_revision r ON r.provider_source_id=e.provider_source_id
				AND r.entity_kind=e.entity_kind AND r.provider_key=e.provider_key
			WHERE e.provider_source_id=? AND e.entity_kind='recording' AND e.provider_key=? AND c.cache_key=?
			AND c.generation>? AND c.fetch_order>?
			FOR SHARE OF c,e,r`, source.ID, probe.MBID, key, order[0], order[1]).Scan(ctx, &evidence)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMatchingCanonicalDependenciesStale
		}
		if err != nil {
			return err
		}
		// Read again after the locks. Issue writers advance this recording's
		// evidence revision even for a redirect from another MBID.
		var disputed bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue
			WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='recording'
			AND (mbid=?::uuid OR replacement_mbid=?::uuid))`, source.ID, source.ConfigurationIdentity,
			probe.MBID, probe.MBID).Scan(ctx, &disputed); err != nil {
			return err
		}
		if disputed {
			return ErrMatchingCanonicalDependenciesStale
		}
		fields, _ := matchingRawObject(evidence)
		marker, _ := matchingRawObject(fields[storedRecordingSource(evidence)])
		var newer int64
		if json.Unmarshal(marker["fetch_order"], &newer) != nil || newer <= order[1] {
			return ErrMatchingCanonicalDependenciesStale
		}
		valid, err := reusableRecordingProof(ctx, tx, ticket, probe.MBID, true)
		if err != nil {
			return err
		}
		if !valid {
			return ErrMatchingCanonicalDependenciesStale
		}
		return probe.accept(ctx, tx, ticket, probe.MBID)
	})
}
