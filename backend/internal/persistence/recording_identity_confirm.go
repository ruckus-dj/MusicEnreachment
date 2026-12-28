package persistence

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

func (repository *LibraryRepository) ReadRecordingIdentityReceipt(ctx context.Context, releaseID, requestID uuid.UUID) (RecordingIdentityReceipt, error) {
	var r RecordingIdentityReceipt
	err := repository.db.NewRaw(`SELECT request_id,release_id,recording_id,provider,current_id,target_id,
		affected_positions,affected_releases FROM recording_identity_receipt WHERE release_id=? AND request_id=?`,
		releaseID, requestID).Scan(ctx, &r)
	return r, err
}

func (repository *LibraryRepository) ConfirmRecordingIdentity(ctx context.Context, c RecordingIdentityConfirmation, proofs RecordingIdentityProofs) (RecordingIdentityReceipt, error) {
	if !c.valid() || c.RequestID == uuid.Nil || !validSHA256(c.Token) {
		return RecordingIdentityReceipt{}, ErrRecordingIdentityInvalid
	}
	digest, err := metadataDigest(recordingIdentityDomain, c)
	if err != nil {
		return RecordingIdentityReceipt{}, err
	}
	r := RecordingIdentityReceipt{RecordingIdentityIntent: c.RecordingIdentityIntent, RequestID: c.RequestID}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// A waiter needs a new statement snapshot after acquiring the lock.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?,0))`,
			"recording-identity:"+c.RequestID.String()); err != nil {
			return err
		}
		var saved string
		err := tx.NewRaw(`SELECT intent_digest,affected_positions,affected_releases FROM recording_identity_receipt
			WHERE request_id=?`, c.RequestID).Scan(ctx, &saved, &r.AffectedPositions, &r.AffectedReleases)
		if err == nil {
			if saved != digest {
				return ErrRecordingIdentityRequest
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if proofs == nil {
			return ErrRecordingIdentityInvalid
		}
		plan := recordingIdentityPlan{planner: repository.catalogMatchPath}
		var fence catalogCardFence
		if err := plan.lock(ctx, tx, c.RecordingIdentityIntent, &fence, proofs); err != nil {
			return err
		}
		v := plan.preview
		switch {
		case !v.Complete || len(v.Blockers) != 0:
			return ErrRecordingIdentityBlocked
		case v.Token != c.Token:
			return ErrRecordingIdentityStale
		case v.NeedsApproval && !c.AcceptManual:
			return ErrRecordingIdentityApproval
		}
		if err := plan.move(ctx, tx, proofs); err != nil {
			return err
		}
		s := plan.scope
		r.AffectedPositions, r.AffectedReleases = v.AffectedPositions, v.AffectedReleases
		if _, err := tx.ExecContext(ctx, `INSERT INTO recording_identity_receipt
			(request_id,intent_digest,token,release_id,recording_id,provider,provider_id,current_id,target_id,
			 old_provider_entity_id,target_provider_entity_id,affected_positions,affected_releases)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.RequestID, digest, c.Token, c.ReleaseID, c.RecordingID, c.Provider,
			s.ProviderID, c.CurrentID, c.TargetID, s.OldEntityID, s.TargetEntityID, r.AffectedPositions, r.AffectedReleases); err != nil {
			return err
		}
		if err := plan.proof.confirm(ctx, tx, nil); err != nil {
			return err
		}
		if err := notifyProviderLocalBindings(ctx, tx, "recording", c.RecordingID); err != nil {
			return err
		}
		if c.Provider == "musicbrainz" {
			if err := notifyMusicBrainzLookupIssueChange(ctx, tx, s.ProviderID, "recording", s.TargetKey); err != nil {
				return err
			}
		}
		if err := fence.verify(ctx, tx); err != nil {
			return err
		}
		cards, err := proofs.recordingIdentityCards(ctx, tx, s)
		if err != nil {
			return err
		}
		if cards != plan.cards {
			return ErrRecordingIdentityStale
		}
		return nil
	})
	if err != nil {
		state := deliverydiagnostic.SQLStateOf(err)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationAdmissionConflict) ||
			errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingLocalCatalogLocked) ||
			errors.Is(musicBrainzMergeLockError(err), errMusicBrainzMergeStale) ||
			deliverydiagnostic.IsContentionSQLState(state) || state == "23505" || state == "23503" {
			err = errors.Join(ErrRecordingIdentityStale, err)
		}
		return RecordingIdentityReceipt{}, err
	}
	return r, nil
}

func (plan *recordingIdentityPlan) lock(ctx context.Context, tx bun.Tx, i RecordingIdentityIntent, fence *catalogCardFence, proofs RecordingIdentityProofs) error {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return err
	}
	initial, err := readRecordingIdentityOwners(ctx, tx, i)
	if err != nil {
		return err
	}
	entities := []uuid.UUID{initial.OldEntityID, initial.TargetEntityID}
	slices.SortFunc(entities, compareMatchingUUIDs)
	for _, id := range entities {
		if id == uuid.Nil {
			return ErrRecordingIdentityStale
		}
		if err := lockAutomaticBinding(ctx, tx, "recording", initial.ProviderID, id); err != nil {
			return err
		}
	}
	releases, err := recordingIdentityReleases(ctx, tx, i)
	if err != nil {
		return err
	}
	source, err := lockMetadataSourceAlbums(ctx, tx, releases, fence, false)
	if err != nil {
		return err
	}
	if err := lockCatalogMatchPublications(ctx, tx, releases); err != nil {
		return err
	}
	// The parent locks cover new positions, CURRENT, guards and requests.
	// Predecessors and batch jobs can refer to positions without a direct FK.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE musicbrainz_accepted_alias,musicbrainz_lookup_issue,
		publication_prepared_install_permit,publication_ordinary_install_permit,
		publication_automatic_album_position,publication_automatic_album,
		matching_local_recheck_publication IN SHARE MODE NOWAIT`); err != nil {
		return err
	}
	if err := lockCatalogMatchWrites(ctx, tx, []string{"provider_local_recording"}); err != nil {
		return err
	}
	for _, query := range []string{
		`SELECT id FROM provider_recording WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`,
		`SELECT provider_recording_id FROM provider_local_recording WHERE provider_recording_id IN (?)
			ORDER BY provider_recording_id FOR UPDATE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(entities)); err != nil {
			return err
		}
	}
	if source.ID != uuid.Nil {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_source WHERE id=? FOR SHARE NOWAIT`, source.ID); err != nil {
			return err
		}
	}
	locked, err := recordingIdentityReleases(ctx, tx, i)
	if err != nil {
		return err
	}
	if !slices.Equal(releases, locked) {
		return ErrRecordingIdentityStale
	}
	plan.scope = recordingIdentityScope{RecordingIdentityIntent: i, Source: source, Locked: true}
	if err := plan.read(ctx, tx, locked, proofs); err != nil {
		return err
	}
	if initial != plan.owners {
		return ErrRecordingIdentityStale
	}
	return nil
}

func (plan *recordingIdentityPlan) move(ctx context.Context, tx bun.Tx, proofs RecordingIdentityProofs) error {
	s := &plan.scope
	if err := bindingidentity.ProvisionEntity(ctx, tx, "recording", s.ProviderID, s.TargetEntityID); err != nil {
		return err
	}
	n, err := writeCatalogBinding(ctx, tx, "recording", bindingidentity.MoveProvisionedSQL("recording",
		`,method='manual',decision_origin=NULL`,
		`provider_id=? AND provider_recording_id=? AND local_recording_id=? AND method=?
			AND decision_origin IS NOT DISTINCT FROM NULLIF(?, '')`),
		s.TargetEntityID, s.ProviderID, s.OldEntityID, s.RecordingID, plan.owners.Method, plan.owners.Origin)
	if err != nil || n != 1 {
		return errors.Join(ErrRecordingIdentityStale, err)
	}
	moved, err := readRecordingIdentityOwners(ctx, tx, s.RecordingIdentityIntent)
	if err != nil {
		return err
	}
	if moved.OldOwner != uuid.Nil || moved.TargetOwner != s.RecordingID ||
		moved.OldEntityID != s.OldEntityID || moved.TargetEntityID != s.TargetEntityID {
		return ErrRecordingIdentityStale
	}
	s.AfterMove = true
	after := recordingIdentityPlan{scope: *s, planner: plan.planner}
	for _, album := range plan.albums {
		if err := after.readAlbum(ctx, tx, album.ReleaseID); err != nil {
			return err
		}
	}
	foreign, err := after.foreign(ctx, tx)
	if err != nil {
		return err
	}
	if foreign || !slices.Equal(plan.maps, after.maps) {
		return ErrRecordingIdentityStale
	}
	if err := after.project(ctx, tx, proofs); err != nil {
		return err
	}
	if len(after.preview.Blockers) != 0 || after.effects != plan.effects ||
		!reflect.DeepEqual(after.preview.Positions, plan.preview.Positions) {
		return ErrRecordingIdentityStale
	}
	return nil
}
