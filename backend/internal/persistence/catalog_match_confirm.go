package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func (repository *LibraryRepository) ReadCatalogMatchReceipt(ctx context.Context, releaseID, requestID uuid.UUID) (CatalogMatchReceipt, error) {
	var receipt CatalogMatchReceipt
	err := repository.db.NewRaw(`SELECT request_id,release_id,token,changed,new_manual FROM catalog_match_receipt
		WHERE release_id=? AND request_id=?`, releaseID, requestID).Scan(ctx, &receipt)
	return receipt, err
}

func (repository *LibraryRepository) ConfirmCatalogMatch(ctx context.Context, command CatalogMatchConfirmation, score CatalogMatchScorer) (CatalogMatchReceipt, error) {
	command.CatalogMatchIntent = command.ordered()
	digest, err := metadataDigest(command)
	if err != nil {
		return CatalogMatchReceipt{}, err
	}
	var result CatalogMatchReceipt
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Take the request lock before consulting mutable configuration, lookup
		// evidence or even the existence of the release. Waiters see the commit.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?,0))`, "catalog-match:"+command.RequestID.String()); err != nil {
			return err
		}
		var saved string
		err := tx.NewRaw(`SELECT intent_digest,changed,new_manual FROM catalog_match_receipt WHERE request_id=?`, command.RequestID).
			Scan(ctx, &saved, &result.Changed, &result.NewManual)
		result.RequestID, result.ReleaseID, result.Token = command.RequestID, command.ReleaseID, command.Token
		if err == nil {
			if saved != digest {
				return ErrCatalogMatchRequest
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if command.RequestID == uuid.Nil || !validSHA256(command.Token) {
			return ErrCatalogMatchInvalid
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var fence catalogCardFence
		source, err := lockCatalogMatch(ctx, tx, command.CatalogMatchIntent, &fence)
		if err != nil {
			return err
		}
		plan := catalogMatchPlan{planner: repository.catalogMatchPath}
		if err := plan.read(ctx, tx, command.CatalogMatchIntent, source, score, false, true); err != nil {
			return err
		}
		switch {
		case plan.preview.Token != command.Token:
			return ErrCatalogMatchStale
		case len(plan.preview.Blockers) != 0:
			return ErrCatalogMatchBlocked
		case plan.preview.NeedsApproval && !command.AcceptManual:
			return ErrCatalogMatchApproval
		}
		if err := plan.apply(ctx, tx); err != nil {
			return err
		}
		if err := fence.verify(ctx, tx); err != nil {
			return err
		}
		if command.Provider == "musicbrainz" {
			if _, _, err := plan.releaseProof(ctx, tx, source); err != nil {
				return err
			}
		}
		result.Changed, result.NewManual = plan.changed, plan.newManual
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_match_receipt(request_id,release_id,token,intent_digest,changed,new_manual)
			VALUES (?,?,?,?,?,?)`, result.RequestID, result.ReleaseID, result.Token, digest, result.Changed, result.NewManual)
		return err
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationAdmissionConflict) ||
			errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, errMusicBrainzMergeStale) ||
			errors.Is(err, ErrLibraryReleaseRematchConflict) || errors.Is(err, ErrMatchingLocalCatalogLocked) ||
			deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)) ||
			deliverydiagnostic.SQLStateOf(err) == "23505" || deliverydiagnostic.SQLStateOf(err) == "23503" {
			return CatalogMatchReceipt{}, errors.Join(ErrCatalogMatchStale, err)
		}
		return CatalogMatchReceipt{}, err
	}
	return result, nil
}

// Lock the accepted graph in metadata-source order. The new edition can be
// unrelated to existing decisions, so include it in the initial scope.
func lockCatalogMatch(ctx context.Context, tx bun.Tx, intent CatalogMatchIntent, fence *catalogCardFence) (catalogdb.Source, error) {
	var provider uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM provider WHERE code=?`, intent.Provider).Scan(ctx, &provider); err != nil {
		return catalogdb.Source{}, err
	}
	if err := lockAutomaticBinding(ctx, tx, "release", provider, intent.EditionID); err != nil {
		return catalogdb.Source{}, err
	}
	source, err := lockMetadataSource(ctx, tx, intent.ReleaseID, fence, intent.EditionID)
	if err != nil {
		return source, err
	}
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, []uuid.UUID{intent.EditionID}, false); err != nil {
		return source, err
	}
	// Absent aliases and issues are evidence too. Keep this window entirely
	// local. A refresh already writing an input wins without waiting on us.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE musicbrainz_accepted_alias,musicbrainz_lookup_issue
		IN SHARE MODE NOWAIT`); err != nil {
		return source, err
	}
	for _, query := range []string{
		`SELECT id FROM provider_release WHERE id=? FOR UPDATE NOWAIT`,
		`SELECT id FROM provider_release_track WHERE release_id=? ORDER BY id FOR UPDATE NOWAIT`,
		`SELECT track_id FROM provider_source_release_track WHERE release_id=? ORDER BY provider_source_id,track_id FOR SHARE NOWAIT`,
		`SELECT provider_track_id FROM provider_local_track WHERE binding_release_id=? ORDER BY provider_track_id FOR UPDATE NOWAIT`,
		`SELECT decision_id FROM metadata_edition WHERE provider_release_id=? ORDER BY decision_id FOR SHARE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, intent.EditionID); err != nil {
			return source, err
		}
	}
	if err := lockCatalogMatchPublications(ctx, tx, []uuid.UUID{intent.ReleaseID}); err != nil {
		return source, err
	}
	if intent.Provider == "musicbrainz" {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_source WHERE id=? FOR SHARE NOWAIT`, source.ID); err != nil {
			return source, err
		}
		if _, err := tx.ExecContext(ctx, `SELECT e.provider_key FROM provider_source_entity e
			JOIN provider_release r ON r.provider_id=e.provider_id AND r.provider_key=e.provider_key
			JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.cache_key='release-lookup:'||e.provider_key
			WHERE r.id=? AND e.provider_source_id=? AND e.entity_kind='release' FOR SHARE OF e,c NOWAIT`, intent.EditionID, source.ID); err != nil {
			return source, err
		}
	}
	return source, nil
}

func lockCatalogMatchPublications(ctx context.Context, tx bun.Tx, ids []uuid.UUID) error {
	for _, query := range []string{
		`SELECT x.position_id FROM track_publication x JOIN release_track r ON r.id=x.position_id
			WHERE r.release_id IN (?) ORDER BY r.id FOR UPDATE OF x NOWAIT`,
		`SELECT t.id FROM provider_release_track t JOIN track_publication x ON x.metadata_track_id=t.id
			JOIN release_track r ON r.id=x.position_id WHERE r.release_id IN (?) ORDER BY t.id FOR SHARE OF t NOWAIT`,
		`SELECT x.position_id FROM publication_owner_revision x JOIN release_track r ON r.id=x.position_id
			WHERE r.release_id IN (?) ORDER BY r.id FOR UPDATE OF x NOWAIT`,
		`SELECT x.position_id FROM publication_reconciliation_dirty_scope x JOIN release_track r ON r.id=x.position_id
			WHERE r.release_id IN (?) ORDER BY r.id,x.scope FOR SHARE OF x NOWAIT`,
		`SELECT x.track_id FROM manual_track_revision x JOIN release_track r ON r.track_id=x.track_id
			WHERE r.release_id IN (?) ORDER BY x.track_id FOR UPDATE OF x NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(ids)); err != nil {
			return err
		}
	}
	return nil
}

// Callers supply fixed table names in lock order. Confirm maps contention
// to stale, while response writers retry the rolled-back transaction.
func lockCatalogMatchWrites(ctx context.Context, tx bun.Tx, tables []string) error {
	_, err := tx.ExecContext(ctx, "LOCK TABLE "+strings.Join(tables, ",")+" IN ROW EXCLUSIVE MODE NOWAIT")
	return err
}

func (plan *catalogMatchPlan) apply(ctx context.Context, tx bun.Tx) error {
	preview := &plan.preview
	// The token covers both methods and the binding rows are locked. Promote
	// unchanged keys in place without consuming freshness or advancing
	// identity revisions. A permutation may also include such fixed pairs.
	var owners, tracks []uuid.UUID
	protect := false
	for i, p := range preview.Positions {
		if p.AssignmentAfter == nil || *p.AssignmentAfter != "manual" {
			continue
		}
		protect = true
		if sameMetadataKey(p.Before, p.After) && !plan.rows[i].Manual {
			owners = append(owners, plan.rows[i].TrackID)
			tracks = append(tracks, p.After.ProviderTrackID)
		}
	}
	if !protect {
		return nil
	}
	// A response can already hold SHARE while acquiring the edition fence
	// or card locks held here. Reserve only the writes this plan will make,
	// including the pair INSERT when no fresh positions remain.
	move := preview.BeforeEdition == nil || *preview.BeforeEdition != preview.EditionID
	var tables []string
	if move || !plan.manual {
		tables = append(tables, "provider_local_release")
	}
	if plan.changed != 0 || len(owners) != 0 {
		tables = append(tables, "provider_local_track")
	}
	if plan.changed != 0 {
		tables = append(tables, "metadata_edition_track")
	}
	if len(tables) == 0 {
		return nil
	}
	if err := lockCatalogMatchWrites(ctx, tx, tables); err != nil {
		return err
	}
	if len(owners) != 0 {
		n, err := writeCatalogBinding(ctx, tx, "track", `UPDATE provider_local_track b SET method='manual',decision_origin=NULL
			FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::uuid[]) AS expected(owner_id,track_id)
			WHERE b.provider_id=? AND b.binding_release_id=? AND b.method='automatic'
			AND (b.local_track_id,b.provider_track_id)=(expected.owner_id,expected.track_id)`,
			bun.List(owners), bun.List(tracks), plan.provider, preview.EditionID)
		if err != nil || n != int64(len(owners)) {
			return errors.Join(ErrCatalogMatchStale, err)
		}
	}
	if plan.changed != 0 {
		if err := bindingidentity.ProvisionEntity(ctx, tx, "release", plan.provider, preview.EditionID); err != nil {
			return err
		}
	}
	if move {
		var n int64
		var err error
		if preview.BeforeEdition == nil {
			n, err = writeCatalogBinding(ctx, tx, "release", bindingidentity.InsertProvisionedSQL("release",
				`SELECT ?::uuid,?::uuid,?::uuid,'manual',NULL::text`, ""), plan.provider, preview.EditionID, preview.ReleaseID)
		} else {
			n, err = writeCatalogBinding(ctx, tx, "release", bindingidentity.MoveProvisionedSQL("release",
				`,method='manual',decision_origin=NULL`, `provider_id=? AND local_release_id=? AND provider_release_id=?`),
				preview.EditionID, plan.provider, preview.ReleaseID, *preview.BeforeEdition)
		}
		if err != nil || n != 1 {
			return errors.Join(ErrCatalogMatchStale, err)
		}
	} else if !plan.manual {
		n, err := writeCatalogBinding(ctx, tx, "release", `UPDATE provider_local_release SET method='manual',decision_origin=NULL
			WHERE provider_id=? AND local_release_id=? AND provider_release_id=? AND method='automatic'`,
			plan.provider, preview.ReleaseID, preview.EditionID)
		if err != nil || n != 1 {
			return errors.Join(ErrCatalogMatchStale, err)
		}
	}
	if plan.changed == 0 {
		return nil
	}
	return plan.replacePairs(ctx, tx)
}

func (plan *catalogMatchPlan) replacePairs(ctx context.Context, tx bun.Tx) error {
	preview := &plan.preview
	// Vacate the entire changed subset before inserting a permutation. Never
	// delete by destination: the only removable pairs are the reviewed owners.
	var old, locals, targets []uuid.UUID
	var revisions []musicBrainzManualReleaseTrackPlan
	for i, row := range plan.rows {
		position := preview.Positions[i]
		if sameMetadataKey(position.Before, position.After) {
			continue
		}
		if row.OldTrack != uuid.Nil {
			old = append(old, row.OldTrack)
		}
		locals = append(locals, row.TrackID)
		targets = append(targets, position.After.ProviderTrackID)
		revisions = append(revisions, musicBrainzManualReleaseTrackPlan{LocalTrackID: row.TrackID, InputRevision: row.InputRevision})
	}
	if len(old) != 0 {
		n, err := writeCatalogBinding(ctx, tx, "track", `DELETE FROM provider_local_track WHERE provider_id=?
			AND provider_track_id IN (?) AND local_track_id IN (?) AND binding_release_id=?`,
			plan.provider, bun.List(old), bun.List(locals), preview.BeforeEdition)
		if err != nil || n != int64(len(old)) {
			return errors.Join(ErrCatalogMatchStale, err)
		}
	}
	// Do not let the initial assignment fill an accepted gap, even
	// beneath a position pin. Track eligibility uses the release provision.
	if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_edition_fresh f USING metadata_edition e,release_track r
		WHERE f.decision_id=e.decision_id AND e.provider_id=? AND e.release_id=? AND r.id=f.position_id
		AND r.track_id IN (?)`, plan.provider, preview.ReleaseID, bun.List(locals)); err != nil {
		return err
	}
	n, err := writeCatalogBinding(ctx, tx, "track", bindingidentity.InsertProvisionedSQL("track",
		`SELECT ?::uuid,x.target,x.owner,'manual',NULL::text FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::uuid[])
			AS x(target,owner) ORDER BY x.target`, ""), plan.provider, bun.List(targets), bun.List(locals))
	if err != nil || n != int64(plan.changed) {
		return errors.Join(ErrCatalogMatchStale, err)
	}
	var saved string
	if err := tx.NewRaw(catalogMatchSavedSQL, preview.ReleaseID, preview.ReleaseID).Scan(ctx, &saved); err != nil {
		return err
	}
	if saved != plan.saved {
		return ErrCatalogMatchStale
	}
	if err := plan.proof.confirm(ctx, tx, revisions); err != nil {
		return err
	}
	return notifyProviderLocalBindings(ctx, tx, "release", preview.ReleaseID)
}
