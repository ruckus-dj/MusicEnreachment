package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// A missing River job does not invalidate a committed response. Transfer its
// exact scope to a replay-only job. Only a genuinely pending dispatch retains
// permission to use the network, at its original time and remaining budget.
func recoverMediaProvider(ctx context.Context, tx bun.Tx, client RiverInserter, op *Operation, terminal *terminalProviderRiverStamp) (bool, error) {
	if terminal == nil || op.RiverJobID == nil || op.Kind != "provider_artist_lookup" && op.Kind != "provider_release_lookup" {
		return false, nil
	}
	old := *op.RiverJobID
	var scope, state string
	var at sql.NullTime
	var priority int
	err := tx.NewRaw(`SELECT obligation,state,scheduled_at,COALESCE((authority->>'Priority')::int,0) FROM provider_musicbrainz_delivery
		WHERE job_id=? AND state IN ('complete','failed','pending')`, old).Scan(ctx, &scope, &state, &at, &priority)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var current Operation
	err = tx.NewSelect().Model(&current).ColumnExpr("operation.*").Where("id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?",
		op.ID, op.Attempt, old, op.ProviderExecutionEpoch).Where("state=? AND stage=? AND input_snapshot=?::jsonb",
		op.State, op.Stage, string(op.InputSnapshot)).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errStaleTerminalProviderDelivery
	}
	if err != nil {
		return false, err
	}
	waiting, err := waitingMediaLookup(ctx, tx, op.ID, op.Attempt)
	if err != nil {
		return false, err
	}
	if !waiting || mediaAccepted(&current) {
		_, err := tx.ExecContext(ctx, `DELETE FROM provider_musicbrainz_delivery WHERE obligation=? AND job_id=?`, scope, old)
		return false, err
	}
	if client == nil {
		return false, ErrMediaStorage
	}
	if err := terminal.confirmRecovery(ctx, tx, &current); err != nil {
		return false, err
	}
	// The provider scope includes the physical kind (including TTL aliases).
	// Re-derive it from the locked input even if no River metadata survived.
	var digest, key string
	if err := tx.NewRaw(`SELECT encode(sha256(convert_to(jsonb_build_object('operation_id',id::text)::text,'UTF8')),'hex'),
		concat_ws(':',attempt,kind,provider_source_id,provider_cache_key,provider_explicit_refresh,
			encode(sha256(convert_to(input_snapshot::text,'UTF8')),'hex')) FROM operation WHERE id=?`, op.ID).Scan(ctx, &digest, &key); err != nil {
		return false, err
	}
	if priority < 1 || priority > 4 {
		return false, ErrMusicBrainzDeliveryJournal
	}
	kind := mandatoryArtistSearchJobKind
	if musicBrainzScope(kind, digest, *current.ProviderConfigurationIdentity, key) != scope {
		kind = MusicBrainzTTLBackgroundJobKind
		if musicBrainzScope(kind, digest, *current.ProviderConfigurationIdentity, key) != scope || !IsMusicBrainzTTLOperation(&current) {
			return false, ErrMusicBrainzDeliveryJournal
		}
	}
	metadata, err := json.Marshal(map[string]any{"mb_scope": scope, "mb_application_attempt": op.Attempt, "mb_replay_only": state != "pending"})
	if err != nil {
		return false, err
	}
	opts := &river.InsertOpts{Queue: MusicBrainzFetchQueue, Metadata: metadata, Priority: priority}
	if at.Valid && at.Time.After(time.Now()) {
		opts.ScheduledAt = at.Time
	}
	insert, err := client.InsertTx(ctx, tx.Tx, mediaProviderArgs{OperationID: op.ID, jobKind: kind}, opts)
	if err != nil {
		return false, err
	}
	if insert == nil || insert.Job == nil || insert.UniqueSkippedAsDuplicate || insert.Job.ID == old || insert.Job.ID < 1 {
		return false, ErrMediaStorage
	}
	next := insert.Job.ID
	if err := writeCurrentMatchingRow(ctx, tx, "recover media provider journal",
		`UPDATE provider_musicbrainz_delivery SET job_id=? WHERE obligation=? AND job_id=? AND state=?`, next, scope, old, state); err != nil {
		return false, err
	}
	err = writeCurrentMatchingRow(ctx, tx, "recover media provider owner", operationWriteSQL(
		`UPDATE operation SET river_job_id=?,provider_delivery_claimed_at=NULL,provider_execution_epoch=provider_execution_epoch+1,
		updated_at=clock_timestamp() WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND state IN ('queued','running')`), next, op.ID, op.Attempt, old, op.ProviderExecutionEpoch)
	return err == nil, err
}
