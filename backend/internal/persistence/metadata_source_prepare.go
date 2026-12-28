package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

const metadataLyricsFreshSQL = "updated_at > statement_timestamp() - interval '30 minutes'"

func (repository *SetupManagerRepository) PrepareMetadataSourceLyrics(ctx context.Context, intent MetadataSourceIntent, token string, retry bool) (int, error) {
	queued := 0
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var fence catalogCardFence
		source, err := lockMetadataSource(ctx, tx, intent.ReleaseID, &fence)
		if err != nil {
			return err
		}
		preview, plan, err := repository.previewMetadataSource(ctx, tx, intent, source, true, uuid.Nil)
		if err != nil {
			return err
		}
		if token == "" || token != preview.Token || len(preview.Blockers) != 0 {
			return ErrPublicationAdmissionConflict
		}
		for _, step := range plan {
			p := step.lyrics
			if p.state != "needsPreparation" && (!retry || p.state != "failed" || p.version == uuid.Nil) {
				continue
			}
			if err := repository.enqueueMetadataLyrics(ctx, tx, intent, step); err != nil {
				return err
			}
			queued++
		}
		if queued == 0 {
			return ErrPublicationAdmissionConflict
		}
		return fence.verify(ctx, tx)
	})
	if deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)) || errors.Is(err, ErrMatchingLocalCatalogLocked) {
		return 0, ErrCatalogPriorityBusy
	}
	if err != nil {
		return 0, err
	}
	return queued, nil
}

func (repository *SetupManagerRepository) enqueueMetadataLyrics(ctx context.Context, tx bun.Tx, intent MetadataSourceIntent, step metadataSourceStep) error {
	if repository.riverInserter == nil {
		return errors.New("metadata lyrics delivery unavailable")
	}
	// The catalog locks serialize decisions for this position. Revoke a
	// different in-flight intent before replacing its single scratch row.
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='failed',stage='lyrics_preparation_failed',
		safe_error='lyrics_input_changed',finished_at=now(),updated_at=now()
		WHERE kind=? AND state IN ('queued','running') AND id IN (
			SELECT operation_id FROM publication_lyrics_lookup WHERE metadata_intent IS NOT NULL AND position_id=? AND lookup_key<>?)`),
		publication.LyricsPreparationOperationKind, step.position, step.lyrics.key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_lyrics_lookup WHERE metadata_intent IS NOT NULL
		AND position_id=? AND (lookup_key<>? OR state IN ('ready','failed'))`, step.position, step.lyrics.key); err != nil {
		return err
	}
	op := &Operation{ID: uuid.New(), Kind: publication.LyricsPreparationOperationKind, State: "queued", Stage: "queued",
		InputSnapshot: mustPublicationLyricsLookupSnapshot(step.lyrics.key)}
	result, err := tx.ExecContext(ctx, `INSERT INTO publication_lyrics_lookup
		(id,lookup_key,release_id,position_id,current_generation,metadata_intent,state,operation_id)
		VALUES (?,?,?,?,?,?::jsonb,'queued',?) ON CONFLICT DO NOTHING`,
		uuid.New(), step.lyrics.key, intent.ReleaseID, step.position, step.approval.Generation, string(mustPublicationJSON(intent)), op.ID)
	if err != nil {
		return err
	}
	if err := requireRowsAffected(result, 1, "enqueue metadata lyrics"); err != nil {
		return ErrPublicationAdmissionConflict
	}
	args := publication.LyricsPreparationArgs{OperationID: op.ID}
	options := args.InsertOpts()
	return repository.createOperationAndEnqueueTx(ctx, tx, op, repository.riverInserter, args, &options)
}

// Cleanup never waits for a confirming transaction. Once committed, the
// guard and the attempt can both be recovered without this row.
func cleanupMetadataLyrics(ctx context.Context, db bun.IDB) error {
	_, err := db.ExecContext(ctx, `DELETE FROM publication_lyrics_lookup WHERE id IN (
		SELECT id FROM publication_lyrics_lookup WHERE metadata_intent IS NOT NULL
		AND state IN ('ready','failed') AND NOT (`+metadataLyricsFreshSQL+`) FOR UPDATE SKIP LOCKED)`)
	return err
}

type MetadataLyricsRequest struct {
	Current  PublicationAssetCurrentInput
	Rewrite  PublicationRewriteInput
	Root     string
	CanReuse bool
}

func (repository *SetupManagerRepository) ReadMetadataLyricsRequest(ctx context.Context, row *PublicationLyricsLookup) (*MetadataLyricsRequest, error) {
	var request *MetadataLyricsRequest
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		plan, err := repository.metadataLyricsDelivery(ctx, tx, row, false)
		if err == nil && plan != nil {
			request = &MetadataLyricsRequest{
				Current: plan.current, Rewrite: *plan.input.Rewrite, Root: plan.root,
				CanReuse: !plan.input.ProviderTags.Current.IncompatibleLyrics(plan.current.LyricsMode),
			}
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationPositionNotFound) {
		return nil, nil
	}
	return request, err
}

func (repository *SetupManagerRepository) metadataLyricsDelivery(ctx context.Context, tx bun.Tx, row *PublicationLyricsLookup, lock bool) (*metadataLyricsPlan, error) {
	if row == nil || row.MetadataIntent == nil || row.MetadataIntent.ReleaseID != row.ReleaseID ||
		(row.State != PublicationLyricsLookupRunning && row.State != PublicationLyricsLookupQueued) {
		return nil, ErrPublicationAdmissionConflict
	}
	var fence catalogCardFence
	var source catalogdb.Source
	var err error
	if lock {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return nil, err
		}
		source, err = lockMetadataSource(ctx, tx, row.ReleaseID, &fence)
	} else {
		source, _, err = CatalogMusicBrainzSource(ctx, tx)
	}
	if err != nil {
		return nil, err
	}
	preview, steps, err := repository.previewMetadataSource(ctx, tx, *row.MetadataIntent, source, lock, row.PositionID)
	if err != nil || len(preview.Blockers) != 0 {
		return nil, err
	}
	for _, step := range steps {
		p := step.lyrics
		if step.position == row.PositionID && step.approval.Generation == row.CurrentGeneration &&
			p.key == row.LookupKey && p.version == row.ID && p.state == "preparing" {
			if lock {
				return &p, fence.verify(ctx, tx)
			}
			return &p, nil
		}
	}
	return nil, nil
}

func discardMetadataLyrics(ctx context.Context, tx bun.Tx, row *PublicationLyricsLookup) error {
	result, err := tx.ExecContext(ctx, `DELETE FROM publication_lyrics_lookup WHERE metadata_intent IS NOT NULL
		AND id=? AND operation_id=? AND state IN ('queued','running')`, row.ID, row.OperationID)
	return checkPublicationLyricsLookupWrite("discard stale metadata lookup", result, err)
}

// Recheck the intended projection after HTTP in the same transaction as the
// River milestone. A stale delivery can settle but cannot publish an answer.
func (repository *SetupManagerRepository) CompleteMetadataLyrics(ctx context.Context, row *PublicationLyricsLookup, jobID int64, attempt int, reply *PublicationPreparedLyrics) error {
	if row == nil || row.OperationID == uuid.Nil || row.State != PublicationLyricsLookupRunning || jobID <= 0 || attempt <= 0 {
		return ErrPublicationAdmissionConflict
	}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := readPublicationLyricsExecution(ctx, tx, row.OperationID, jobID, attempt)
		if err != nil {
			return err
		}
		plan, err := repository.metadataLyricsDelivery(ctx, tx, row, true)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrPublicationPositionNotFound) {
			return err
		}
		state, stage, warning := "failed", "lyrics_preparation_failed", "lyrics_input_changed"
		if plan == nil {
			if err := discardMetadataLyrics(ctx, tx, row); err != nil {
				return err
			}
		} else {
			if reply == nil || !plan.validReply(*reply) {
				return ErrPublicationAdmissionConflict
			}
			state, stage, warning = "succeeded", "lyrics_ready", ""
			result, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET state='ready',operation_id=NULL,
				metadata_result=?::jsonb,updated_at=now() WHERE metadata_intent IS NOT NULL AND id=? AND operation_id=? AND state='running'`,
				string(mustPublicationJSON(reply)), row.ID, row.OperationID)
			if err := checkPublicationLyricsLookupWrite("settle metadata lyrics", result, err); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state=?, stage=?,safe_error=NULLIF(?, ''),
			finished_at=now(),updated_at=now() WHERE id=? AND kind=? AND state='running' AND river_job_id=?`),
			state, stage, warning, row.OperationID, publication.LyricsPreparationOperationKind, jobID)
		if err := checkPublicationLyricsLookupWrite("settle metadata operation", result, err); err != nil {
			return err
		}
		return job.writeMilestone(ctx, tx, row.OperationID, jobID, stage)
	})
	if errors.Is(err, errPublicationLyricsLookupChanged) || errors.Is(err, errPublicationLyricsExecutionStampChanged) {
		return nil
	}
	return err
}
