package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type MetadataSourceConfirmation struct {
	RequestID uuid.UUID      `json:"request_id"`
	ReleaseID uuid.UUID      `json:"release_id"`
	Token     string         `json:"token"`
	Source    MetadataSource `json:"source"`
	Queued    int            `json:"queued"`
}

// ReadMetadataSourceReceipt returns the committed snapshot even if a later
// decision changed the album. A request on another album is indistinguishable
// from a missing request.
func (repository *SetupManagerRepository) ReadMetadataSourceReceipt(ctx context.Context, releaseID, requestID uuid.UUID) (MetadataSourceConfirmation, error) {
	var result MetadataSourceConfirmation
	var data []byte
	if err := repository.db.NewRaw(`SELECT result FROM metadata_source_receipt WHERE release_id=? AND request_id=?`,
		releaseID, requestID).Scan(ctx, &data); err != nil {
		return result, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return MetadataSourceConfirmation{}, err
	}
	return result, nil
}

func (repository *SetupManagerRepository) ConfirmMetadataSource(ctx context.Context, requestID uuid.UUID,
	intent MetadataSourceIntent, token string, allowFullProjection bool,
) (MetadataSourceConfirmation, error) {
	var result MetadataSourceConfirmation
	if requestID == uuid.Nil || token == "" || intent.ReleaseID == uuid.Nil {
		return result, ErrPublicationAdmissionConflict
	}
	digest, err := metadataDigest(intent, token, allowFullProjection)
	if err != nil {
		return result, err
	}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "metadata-source:"+requestID.String()); err != nil {
			return err
		}
		var saved, savedToken string
		var data []byte
		err := tx.NewRaw(`SELECT intent_digest,token,result FROM metadata_source_receipt WHERE request_id=?`,
			requestID).Scan(ctx, &saved, &savedToken, &data)
		if err == nil {
			if saved != digest || savedToken != token {
				return ErrPublicationAdmissionConflict
			}
			return json.Unmarshal(data, &result)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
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
		if !preview.accepts(token, allowFullProjection) {
			return ErrPublicationAdmissionConflict
		}
		if preview.changesDecision() {
			if err := setMetadataEditionTx(ctx, tx, intent.ReleaseID, intent.PositionID, intent.ProviderReleaseID); err != nil {
				return err
			}
		}
		var actual metadataSourceSnapshot
		result.Source, err = actual.read(ctx, tx, intent.ReleaseID)
		if err != nil {
			return err
		}
		if !actual.matches(preview, result.Source.Tracks) {
			return ErrPublicationAdmissionConflict
		}
		for _, step := range plan {
			if err := step.replaceGuard(ctx, tx, requestID); err != nil {
				return err
			}
			if step.scope != "" || step.delta != nil {
				result.Queued++
			}
		}
		result.RequestID, result.ReleaseID, result.Token = requestID, intent.ReleaseID, token
		data, err = json.Marshal(result)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_source_receipt(request_id,release_id,intent_digest,token,result)
			VALUES (?,?,?,?,?::jsonb)`, requestID, intent.ReleaseID, digest, token, string(data)); err != nil {
			return err
		}
		return fence.verify(ctx, tx)
	})
	if catalogConfirmationBusy(err) {
		return MetadataSourceConfirmation{}, ErrCatalogPriorityBusy
	}
	if err != nil {
		return MetadataSourceConfirmation{}, fmt.Errorf("confirm metadata source: %w", err)
	}
	return result, nil
}

// Inspect the underlying database error before treating a wrapped conflict as
// stale. A lost connection or a client deadline cannot prove rollback.
func catalogConfirmationBusy(err error) bool {
	return errors.Is(err, ErrMatchingLocalCatalogLocked) ||
		deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err))
}

func (preview MetadataSourcePreview) accepts(token string, allowFullProjection bool) bool {
	for _, diff := range preview.FileDiff {
		if diff.Lyrics.Effect == "pending" {
			return false
		}
	}
	return token != "" && preview.Token == token && len(preview.Blockers) == 0 &&
		(!preview.RequiresFullProjection || allowFullProjection)
}

func (snapshot metadataSourceSnapshot) matches(preview MetadataSourcePreview, tracks []MetadataSourceTrack) bool {
	pins := make(map[uuid.UUID]*uuid.UUID, len(tracks)+1)
	pins[uuid.Nil] = snapshot.album.AlbumPin
	for _, track := range tracks {
		pins[track.ID] = track.Pinned
		if preview.replaceAlbum && !sameMetadataKey(snapshot.accepted(track.ID, nil), snapshot.candidate(track.ID, snapshot.album.Selected)) {
			return false
		}
	}
	for _, change := range preview.HiddenAlbumChanges {
		if pins[change.PositionID] == nil || !sameMetadataKey(snapshot.accepted(change.PositionID, nil), change.After.Effective) {
			return false
		}
	}
	for _, change := range append(preview.Affected, preview.Selection) {
		pin, found := pins[change.PositionID]
		got := snapshot.state(change.PositionID, pin)
		if !found || got.Pinned != change.After.Pinned || !sameMetadataKey(got.Saved, change.After.Saved) ||
			!sameMetadataKey(got.Effective, change.After.Effective) {
			return false
		}
	}
	return true
}

func lockMetadataSource(ctx context.Context, tx bun.Tx, release uuid.UUID, fence *catalogCardFence, extraEditions ...uuid.UUID) (catalogdb.Source, error) {
	return lockMetadataSourceAlbums(ctx, tx, []uuid.UUID{release}, fence, true, extraEditions...)
}

func lockMetadataSourceAlbums(ctx context.Context, tx bun.Tx, ids []uuid.UUID, fence *catalogCardFence, requireEdition bool, extraEditions ...uuid.UUID) (catalogdb.Source, error) {
	var source catalogdb.Source
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return source, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return source, err
	}
	// Missing settings and artist links also affect rendered paths and manual
	// credits. Fail fast if their writers already hold a conflicting lock.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE app_setting,local_artist,provider_local_artist,provider_artist,
		publication_namespace_claim IN SHARE MODE NOWAIT`); err != nil {
		return source, err
	}
	var providerID uuid.UUID
	err := tx.NewRaw(`SELECT id FROM provider WHERE code='musicbrainz'`).Scan(ctx, &providerID)
	if err == nil {
		if err := tryLockProviderProjectionMembership(ctx, tx, providerID); err != nil {
			return source, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return source, err
	}
	source, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return source, err
	}
	if err := lockCatalogAlbums(ctx, tx, ids, source.ID, requireEdition, extraEditions...); err != nil {
		return source, err
	}
	// lockCatalogAlbums holds FOR UPDATE on the releases, positions and
	// their local tracks and recordings. Immediate parent FKs therefore close
	// first inserts and moves into the set. Separate READ COMMITTED statements
	// also see credits committed before the parents were locked. Protect every
	// existing credit against edits, moves out and deletes until commit.
	for _, query := range []string{
		`SELECT release_id FROM release_artist WHERE release_id IN (?) ORDER BY release_id,position FOR SHARE NOWAIT`,
		`SELECT track_id FROM track_artist WHERE track_id IN (SELECT track_id FROM release_track WHERE release_id IN (?))
			ORDER BY track_id,position FOR SHARE NOWAIT`,
		`SELECT recording_id FROM recording_artist WHERE recording_id IN (SELECT recording_id FROM release_track WHERE release_id IN (?))
			ORDER BY recording_id,position FOR SHARE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(ids)); err != nil {
			return source, err
		}
	}
	if available {
		*fence = catalogCardFence{sourceID: source.ID, missing: make(map[graphIdentity]bool)}
		err = fence.lock(ctx, tx, source, ids)
	}
	return source, err
}

// A return to the installed projection can supersede an earlier switch.
// Retire a request only when its latest generation was ours and no other
// outstanding scope remains. Never remove the generation counter.
func cancelMetadataSourceWork(ctx context.Context, tx bun.Tx, step catalogSelectionStep, scopes ...string) error {
	var removed []int64
	if err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope IN (?) RETURNING generation`,
		step.epoch, step.position, bun.List(scopes)).Scan(ctx, &removed); err != nil || len(removed) == 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE publication_reconciliation_request q SET reconciled_generation=requested_generation
		WHERE output_epoch=? AND position_id=? AND requested_generation IN (?) AND NOT EXISTS (
			SELECT 1 FROM publication_reconciliation_dirty_scope d WHERE d.output_epoch=q.output_epoch
			AND d.position_id=q.position_id AND d.generation>q.reconciled_generation)`, step.epoch, step.position, bun.List(removed))
	return err
}
