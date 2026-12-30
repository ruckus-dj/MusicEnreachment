package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type mediaProviderArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
	jobKind     string
}

func (a mediaProviderArgs) Kind() string { return a.jobKind }

// Admission and installation of the media checkpoint share the operation lock.
// An operation finishing during admission still counts for this intent, even
// if its River history has since been removed.
func AttachMediaLookup(ctx context.Context, tx bun.Tx, client RiverInserter, sourceID uuid.UUID, identity, kind, mbid string, mediaJob int64, cutoff time.Time) (uuid.UUID, int, error) {
	if client == nil || kind != "artist" && kind != "release" || !validCanonicalID(mbid) || cutoff.IsZero() {
		return uuid.Nil, 0, ErrMediaStorage
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return uuid.Nil, 0, err
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return uuid.Nil, 0, err
	}
	if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
		return uuid.Nil, 0, err
	}
	var current string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &current); err != nil {
		return uuid.Nil, 0, err
	}
	if err := lockMusicBrainzSource(ctx, tx, sourceID, current, identity); err != nil {
		return uuid.Nil, 0, err
	}
	key := kind + "-lookup:" + mbid
	opKind := "provider_" + kind + "_lookup"
	lock := fmt.Sprintf("%s:%s:%s:%s", opKind, sourceID, identity, key)
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('active-provider-operation'),hashtext(?))`, lock); err != nil {
		return uuid.Nil, 0, err
	}
	var since time.Time
	var priority int
	if err := tx.NewRaw(`SELECT created_at,priority FROM river_job WHERE id=? AND state='running'`, mediaJob).Scan(ctx, &since, &priority); err != nil {
		return uuid.Nil, 0, err
	}
	var id uuid.UUID
	var attempt int
	err := tx.NewRaw(`SELECT op.id,op.attempt FROM operation op
		WHERE op.kind=? AND op.provider_source_id=? AND op.provider_configuration_identity=? AND op.provider_cache_key=?
		AND op.input_snapshot->>'mbid'=? AND op.input_snapshot->>'schema_version'='1'
		AND op.input_snapshot - ARRAY['mbid','schema_version','ttl_refresh','media_cutoff']='{}'::jsonb
		AND NOT op.provider_explicit_refresh AND NOT op.mandatory_artist_search AND op.river_job_id IS NOT NULL
		AND (op.state IN ('queued','running') OR op.finished_at>=?)
		AND NOT EXISTS (SELECT FROM river_job delivery WHERE delivery.id=op.river_job_id
			AND ((`+operationDiagnosticDeliveryMatch+`) AND (`+providerExecutionArgs+`)) IS NOT TRUE)
		ORDER BY (op.state IN ('queued','running')) DESC, op.created_at DESC,op.id LIMIT 1 FOR UPDATE OF op`,
		opKind, sourceID, identity, key, mbid, since).Scan(ctx, &id, &attempt)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, attempt, err
	}
	input, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": mbid, "media_cutoff": cutoff.UTC()})
	if err != nil {
		return uuid.Nil, 0, err
	}
	op := &Operation{ID: uuid.New(), Kind: opKind, State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: input,
		ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key}
	if err := guardStandardRefresh(ctx, tx, op); err != nil {
		return uuid.Nil, 0, err
	}
	args := mediaProviderArgs{OperationID: op.ID, jobKind: mandatoryArtistSearchJobKind}
	repo := SetupManagerRepository{}
	if err := repo.createOperationAndEnqueueTx(ctx, tx, op, client, args, &river.InsertOpts{Queue: MusicBrainzFetchQueue, Priority: priority}); err != nil {
		return uuid.Nil, 0, err
	}
	return op.ID, op.Attempt, nil
}

const mediaLookupWaitSQL = `EXISTS (SELECT FROM library_artwork_delivery
	WHERE mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'='waiting'
	UNION ALL SELECT FROM publication_automatic_album_cover_demand
	WHERE mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'='waiting')`

func waitingMediaLookup(ctx context.Context, tx bun.Tx, id uuid.UUID, attempt int) (bool, error) {
	var waiting bool
	err := tx.NewRaw("SELECT "+mediaLookupWaitSQL, id, attempt, id, attempt).Scan(ctx, &waiting)
	return waiting, err
}

func SettleAttachedMediaLookup(ctx context.Context, tx bun.Tx, client RiverInserter, id uuid.UUID, attempt int) error {
	var op Operation
	if err := tx.NewSelect().Model(&op).ColumnExpr("operation.*").Where("id=? AND attempt=?", id, attempt).For("UPDATE").Scan(ctx); err != nil {
		return err
	}
	return settleMediaProvider(ctx, tx, client, &op, true)
}

func settleMediaProvider(ctx context.Context, tx bun.Tx, client RiverInserter, op *Operation, attaching bool) error {
	if op.Kind != "provider_artist_lookup" && op.Kind != "provider_release_lookup" {
		return nil
	}
	if op.State != "succeeded" && op.State != "failed" {
		return nil
	}
	// Cancellation and replacement take the media row before releasing the
	// version. Keep that order here as well, including multi-owner outcomes.
	waiting, err := waitingMediaLookup(ctx, tx, op.ID, op.Attempt)
	if err != nil || !waiting {
		return err
	}
	waiting = false
	for _, owner := range []mediaOwner{libraryMedia, albumMedia} {
		var rows []int64
		if err := tx.NewRaw(`SELECT `+owner.id+` FROM `+owner.table+` WHERE mb_operation_id=? AND mb_attempt=?
			AND mb_checkpoint->>'stage'='waiting' ORDER BY 1 FOR UPDATE`, op.ID, op.Attempt).Scan(ctx, &rows); err != nil {
			return err
		}
		waiting = waiting || len(rows) != 0
	}
	if !waiting {
		return nil
	}
	version := ""
	if op.State == "succeeded" && op.Stage != "provider_fallback_release_not_found" || op.Stage == MusicBrainzUnavailableStage || mediaAccepted(op) {
		// An accepted response was pinned inside the graph write. A late
		// subscriber, including one racing that write, cannot manufacture a
		// replacement from a newer cache entry. Only cache reuse and outage
		// fallback select their version at the original terminal transition.
		version, err = pinMediaVersion(ctx, tx, op, !attaching && !mediaAccepted(op))
		if err != nil {
			return err
		}
	}
	outcome := "failure"
	if version != "" {
		outcome = "success"
	}
	if err := ResolveMediaLookupTx(ctx, tx, client, op.ID, op.Attempt, outcome, version); err != nil {
		return err
	}
	return CleanupMediaLookupTx(ctx, tx, op.ID, op.Attempt)
}

func mediaAccepted(op *Operation) bool {
	return op.ProviderResultKind != nil && *op.ProviderResultKind == "response" &&
		op.ProviderResultEpoch != nil && *op.ProviderResultEpoch == op.ProviderExecutionEpoch
}
