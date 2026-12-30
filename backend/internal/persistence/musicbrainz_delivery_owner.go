package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/uptrace/bun"
)

type musicBrainzOwner struct {
	replayOnly bool
	scope      string
	id         uuid.UUID
	attempt    int
	epoch      int64
	mandatory  bool
	revision   int64
	root       int64
}

// Every observation, reservation and settlement locks the same execution.
// The stable key excludes the changing River ID and execution epoch. A new
// application attempt, input, configuration or acquisition phase is distinct.
func (d *musicBrainzDelivery) lock(ctx context.Context, tx bun.Tx, admission bool) error {
	j := d.job
	if j == nil || j.AttemptedAt == nil || j.Queue != MusicBrainzFetchQueue || j.Kind != d.args.Kind() {
		return ErrMusicBrainzDeliveryJournal
	}
	published, isPublished := d.args.(*PublishedSearchArgs)
	if isPublished {
		if err := lockPublishedDelivery(ctx, tx, *published, j.ID, admission); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return err
	}
	var identity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
		return err
	}
	var owner musicBrainzOwner
	var prior, digest string
	var moved bool
	err := tx.NewRaw(`SELECT COALESCE((metadata->>'mb_root')::bigint,id),COALESCE(metadata->>'mb_scope',''),
		jsonb_exists(metadata,'mb_successor'),encode(sha256(convert_to(args::text,'UTF8')),'hex'),
		COALESCE((metadata->>'mb_replay_only')::boolean,false)
		FROM river_job WHERE id=? AND queue=? AND kind=? AND args=?::jsonb AND state='running'
		AND attempt=? AND attempted_at=? AND NOT jsonb_exists(metadata,'cancel_attempted_at') FOR UPDATE`,
		j.ID, j.Queue, j.Kind, string(j.EncodedArgs), j.Attempt, j.AttemptedAt).Scan(ctx, &owner.root, &prior, &moved, &digest, &owner.replayOnly)
	if errors.Is(err, sql.ErrNoRows) || moved {
		return musicbrainz.ErrDeliveryDeferred
	}
	if err != nil {
		return err
	}
	key := strconv.FormatInt(owner.root, 10)
	switch a := d.args.(type) {
	case *PublishedSearchArgs:
		owner.id = a.DeliveryID
		input, _ := ctx.Value(publishedInputsKey{}).(publishedInputs)
		key = input.digest
		if key == "" {
			return ErrMusicBrainzDeliveryJournal
		}
	case *MusicBrainzCatalogEntityArgs:
		err = lockMusicBrainzSource(ctx, tx, a.SourceID, identity, a.ConfigurationIdentity)
	case *MusicBrainzArtistCardArgs:
		err = lockMusicBrainzSource(ctx, tx, a.SourceID, identity, a.ConfigurationIdentity)
	case *MusicBrainzGroupArgs:
		if err = lockMusicBrainzSource(ctx, tx, a.SourceID, identity, a.ConfigurationIdentity); err == nil {
			err = tx.NewRaw(`SELECT last_job_id FROM provider_release_group_list
				WHERE provider_source_id=? AND configuration_identity=? AND group_mbid=? AND last_job_id=? FOR UPDATE`,
				a.SourceID, identity, a.GroupMBID, j.ID).Scan(ctx, &owner.epoch)
		}
	case *MatchingLocalRecheckFetchArgs:
		err = tx.NewRaw(`SELECT id FROM matching_local_recheck WHERE id=? AND state='waiting'
			AND next_recheck_at=? FOR UPDATE`, a.RecheckID, a.Due).Scan(ctx, &owner.id)
		key = a.RecheckID.String()
	case *FallbackArtistCatalogArgs:
		err = tx.NewRaw(`SELECT op.id,op.attempt,a.revision,concat_ws(':',op.attempt,a.revision,
			encode(sha256(convert_to(a.intent::text,'UTF8')),'hex'),p.input->>'artist_target',p.input->>'stage_index')
			FROM operation op JOIN matching_run r ON r.id=op.id AND r.operation_id=op.id
			JOIN matching_acquisition a ON a.run_id=r.id
			JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision AND p.phase=a.current_phase
			WHERE r.id=? AND op.state IN ('queued','running') AND r.quiesced_at IS NULL
			AND r.provider_configuration_identity=? AND a.current_phase=? AND p.input->>'artist_job_id'=?::text
			AND p.input->>'artist_operation_attempt'=op.attempt::text
			FOR UPDATE OF op,r,a,p`, a.RunID, identity, MatchingAcquisitionCurrentFallbackWait, j.ID).
			Scan(ctx, &owner.id, &owner.attempt, &owner.revision, &key)
	case *GenreCatalogRefreshArgs:
		err = tx.NewRaw(`SELECT op.id,op.attempt,op.attempt::text FROM genre_catalog g JOIN operation op
			ON op.id=g.refresh_operation_id AND op.river_job_id=g.refresh_job_id
			WHERE g.singleton AND g.refresh_status='running' AND g.refresh_started_identity=?
			AND op.state='running' AND op.kind='refresh_genre_catalog_v1' AND op.id=? AND g.refresh_job_id=?
			FOR UPDATE OF g,op`, identity, a.OperationID, j.ID).Scan(ctx, &owner.id, &owner.attempt, &key)
	default:
		switch j.Kind {
		case (MatchingEvaluationWakeArgs{}).Kind():
			err = tx.NewRaw(`SELECT op.id,op.attempt,r.execution_epoch,a.revision,
				concat_ws(':',op.attempt,a.revision,encode(r.plan_digest,'hex'),encode(sha256(convert_to(a.intent::text,'UTF8')),'hex'))
				FROM operation op JOIN matching_run r ON r.id=op.id AND r.operation_id=op.id
				JOIN matching_acquisition a ON a.run_id=r.id
				JOIN matching_delivery d ON d.run_id=r.id AND d.operation_attempt=op.attempt
				JOIN river_job j ON j.id=d.river_job_id AND j.args->>'operation_id'=op.id::text
				WHERE op.kind=j.kind AND op.state='running' AND op.river_job_id=j.id AND j.id=?
				AND d.consumed_at IS NULL AND r.current_river_job_id=j.id AND r.active_river_job_id=j.id
				AND r.active_river_attempt=j.attempt AND r.active_execution_epoch=r.execution_epoch
				AND r.quiesced_at IS NULL AND r.provider_configuration_identity=?
				FOR UPDATE OF op,r,a,d`, j.ID, identity).Scan(ctx, &owner.id, &owner.attempt, &owner.epoch, &owner.revision, &key)
		case mandatoryArtistSearchJobKind, MusicBrainzTTLBackgroundJobKind:
			err = tx.NewRaw(`SELECT op.id,op.attempt,op.provider_execution_epoch,op.mandatory_artist_search,
				concat_ws(':',op.attempt,op.kind,op.provider_source_id,op.provider_cache_key,op.provider_explicit_refresh,
					encode(sha256(convert_to(op.input_snapshot::text,'UTF8')),'hex'))
				FROM operation op JOIN river_job delivery ON `+operationDiagnosticDeliveryMatch+`
				WHERE delivery.id=? AND `+providerExecutionArgs+` AND op.provider_configuration_identity=?
				AND op.state IN ('queued','running') AND op.provider_delivery_claimed_at>=clock_timestamp()-interval '5 minutes'
				AND NOT (op.provider_result_kind IS NOT DISTINCT FROM 'response' AND op.provider_result_epoch IS NOT DISTINCT FROM op.provider_execution_epoch
					AND (op.input_snapshot->>'catalog_match_refresh' IS NOT NULL OR op.input_snapshot->>'catalog_match_release_id' IS NOT NULL))
				FOR UPDATE OF op`, j.ID, identity).Scan(ctx, &owner.id, &owner.attempt, &owner.epoch, &owner.mandatory, &key)
			if activity, ok := provideractivity.DeliveryFromContext(ctx); ok && activity.OperationID != uuid.Nil &&
				(activity.OperationID != owner.id || activity.ExecutionEpoch != owner.epoch) && err == nil {
				return ErrMusicBrainzDeliveryJournal
			}
		default:
			return ErrMusicBrainzDeliveryJournal
		}
	}
	if err != nil {
		return err
	}
	owner.scope = musicBrainzScope(j.Kind, digest, identity, key)
	if isPublished && prior != "" && prior != owner.scope {
		return ErrIncomingMatchConflict
	}
	if isPublished && admission {
		// After a lost ACK, replay of the failed fingerprint is valid. A
		// different request (e.g. after cache changes) cannot spend the same
		// physical reservation once the provider has settled a refusal.
		input, _ := ctx.Value(publishedInputsKey{}).(publishedInputs)
		var failed []string
		if err := tx.NewRaw(`SELECT CASE WHEN reason='not_found' AND status=404 THEN fingerprint ELSE '' END
			FROM provider_musicbrainz_delivery WHERE obligation=? AND state='failed'`, owner.scope).Scan(ctx, &failed); err != nil {
			return err
		}
		for _, fingerprint := range failed {
			if !input.releaseMisses[fingerprint] {
				return ErrIncomingMatchConflict
			}
		}
	}
	if prior != "" && prior != owner.scope || d.owner.scope != "" && d.owner != owner {
		return ErrMusicBrainzDeliveryJournal
	}
	if prior == "" {
		if _, err := tx.ExecContext(ctx, `UPDATE river_job SET metadata=metadata || jsonb_build_object('mb_scope',?::text,'mb_application_attempt',?::int) WHERE id=?`, owner.scope, owner.attempt, j.ID); err != nil {
			return err
		}
	}
	d.owner = owner
	return nil
}

func musicBrainzScope(kind, digest, identity, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(kind+"\x00"+digest+"\x00"+identity+"\x00"+key)))
}

func lockMusicBrainzSource(ctx context.Context, tx bun.Tx, id uuid.UUID, identity, expected string) error {
	if id == uuid.Nil || identity == "" || identity != expected {
		return ErrMusicBrainzDeliveryJournal
	}
	var current uuid.UUID
	return tx.NewRaw(`SELECT id FROM provider_source WHERE id=? AND configuration_identity=?
		AND provider_id=(SELECT id FROM provider WHERE code='musicbrainz') FOR SHARE`, id, identity).Scan(ctx, &current)
}

// Check eligibility before the worker can acquire a five-minute operation lease.
// A retry of the same River row does not create a new logical obligation.
func AdmitMusicBrainzDelivery(ctx context.Context, db *bun.DB, job *rivertype.JobRow) error {
	var moved, due bool
	var terminal string
	err := db.NewRaw(`SELECT jsonb_exists(j.metadata,'mb_successor'),
		NOT EXISTS (SELECT 1 FROM provider_musicbrainz_delivery d
			WHERE d.obligation=j.metadata->>'mb_scope' AND d.job_id=j.id AND d.state='pending'
			AND d.scheduled_at>clock_timestamp()),
		COALESCE(j.metadata->>'mb_terminal','')
		FROM river_job j WHERE j.id=? AND j.kind=? AND j.queue=? AND j.state='running'
			AND j.attempt=? AND j.attempted_at=? AND j.args=?::jsonb`,
		job.ID, job.Kind, job.Queue, job.Attempt, job.AttemptedAt, string(job.EncodedArgs)).Scan(ctx, &moved, &due, &terminal)
	if errors.Is(err, sql.ErrNoRows) || moved {
		return musicbrainz.ErrDeliveryDeferred
	}
	if err != nil {
		return deliveryJournalError{err}
	}
	if !due {
		return deliveryJournalError{ErrMandatoryArtistSearchTooEarly}
	}
	if terminal == "" {
		return nil
	}
	// The application can explicitly reuse a River ID for a newer attempt.
	result, err := db.ExecContext(ctx, `UPDATE river_job j SET metadata=j.metadata-'mb_scope'-'mb_root'-'mb_application_attempt'-'mb_terminal'-'mb_replay_only'
		FROM operation op WHERE j.id=? AND j.state='running' AND j.attempt=? AND j.attempted_at=?
		AND op.river_job_id=j.id AND op.id::text=j.args->>'operation_id' AND op.state IN ('queued','running')
		AND op.attempt>(j.metadata->>'mb_application_attempt')::integer`, job.ID, job.Attempt, job.AttemptedAt)
	if err != nil {
		return deliveryJournalError{err}
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	if terminal == "completed" {
		return musicbrainz.ErrDeliveryDeferred
	}
	return river.JobCancel(errors.New("MusicBrainz request already settled"))
}

// An ACK for an intermediate job can arrive after its successor has started.
// Only the final owner may compact its private pages into a terminal marker.
const CompactMusicBrainzDeliverySQL = `WITH closed AS (
	UPDATE river_job j SET metadata=jsonb_set(j.metadata,'{mb_terminal}',to_jsonb(j.state::text))
	WHERE j.id=$1 AND j.attempt=$2 AND j.attempted_at=$3 AND j.state IN ('completed','cancelled','discarded')
	AND jsonb_exists(j.metadata,'mb_scope') AND NOT jsonb_exists(j.metadata,'mb_successor')
	AND NOT EXISTS (SELECT FROM operation op WHERE op.id::text=j.args->>'operation_id'
		AND op.kind IN ('provider_artist_lookup','provider_release_lookup')
		AND (op.river_job_id<>j.id OR op.state IN ('queued','running')))
	RETURNING j.metadata->>'mb_scope' AS obligation
), cleared AS (
	DELETE FROM provider_musicbrainz_delivery d USING closed WHERE d.obligation=closed.obligation
	RETURNING d.authority->>'Discography' AS checkpoint
) DELETE FROM artist_discography_checkpoint c USING cleared
	WHERE c.owner_kind='inline' AND c.owner_id=cleared.checkpoint::uuid`
