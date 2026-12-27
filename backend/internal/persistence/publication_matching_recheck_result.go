package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// publicationMatchingRecheckMember is one durable publication receipt for a
// Local-to-MusicBrainz recheck. The row is an ownership witness: it binds one
// exact publication operation to the predecessor it may replace.
type publicationMatchingRecheckMember struct {
	RecheckID              uuid.UUID       `bun:"recheck_id"`
	OperationID            uuid.UUID       `bun:"operation_id"`
	OutputEpoch            uuid.UUID       `bun:"output_epoch"`
	PositionID             uuid.UUID       `bun:"position_id"`
	CandidateGeneration    uuid.UUID       `bun:"candidate_generation"`
	PredecessorPositionID  *uuid.UUID      `bun:"predecessor_position_id"`
	PredecessorGeneration  *uuid.UUID      `bun:"predecessor_generation"`
	PredecessorClaimID     *uuid.UUID      `bun:"predecessor_claim_id"`
	SamePath               bool            `bun:"same_path"`
	PredecessorSnapshot    json.RawMessage `bun:"predecessor_snapshot"`
	CommittedAt            *time.Time      `bun:"committed_at"`
	CandidatePayloadSHA256 *string         `bun:"candidate_payload_sha256"`
}

const exactMatchingRecheckMember = `recheck_id=? AND operation_id=? AND output_epoch=? AND position_id=?
	AND candidate_generation=? AND predecessor_position_id=? AND predecessor_generation=? AND predecessor_claim_id=?
	AND same_path=? AND predecessor_snapshot=?::jsonb AND committed_at IS NOT DISTINCT FROM ?
	AND candidate_payload_sha256 IS NOT DISTINCT FROM ?`

func (member publicationMatchingRecheckMember) exactArgs() []any {
	return []any{member.RecheckID, member.OperationID, member.OutputEpoch, member.PositionID, member.CandidateGeneration,
		member.PredecessorPositionID, member.PredecessorGeneration, member.PredecessorClaimID,
		member.SamePath, string(member.PredecessorSnapshot), member.CommittedAt, member.CandidatePayloadSHA256}
}

// Collect changed positions until all CURRENT writes in this transaction are
// complete. Opposite moves must then update schedules in the same release order.
type publicationSearchChanges []uuid.UUID

func (positions publicationSearchChanges) resetReviewedArtists(ctx context.Context, tx bun.Tx) error {
	if len(positions) == 0 {
		return nil
	}
	var releases []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT release_id FROM release_track
		WHERE id IN (?) ORDER BY release_id`, bun.List(positions)).Scan(ctx, &releases); err != nil {
		return fmt.Errorf("read changed publication releases: %w", err)
	}
	for _, release := range releases {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET reviewed_artist_keys=DEFAULT
			WHERE release_id=? AND code='musicbrainz' AND cardinality(reviewed_artist_keys)>0`, release); err != nil {
			return fmt.Errorf("reset reviewed MusicBrainz artists: %w", err)
		}
	}
	return nil
}

// removeMatchingRecheckPredecessorCurrentTx removes only the generation named
// by the publishing recheck. Selection and assignment retirement is a
// separate operation: the publication projection is not source authority.
func (positions *publicationSearchChanges) removeMatchingRecheckPredecessorCurrentTx(ctx context.Context, tx bun.Tx, current TrackPublication) error {
	result, err := tx.NewRaw(`DELETE FROM track_publication WHERE position_id=? AND epoch=? AND generation=?
		AND relative_path=? AND ownership=?::jsonb
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=track_publication.position_id)
		AND `+publicationCurrentWithoutInstall,
		current.PositionID, current.Epoch, current.Generation, current.RelativePath, string(current.Ownership)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("retire matching predecessor current: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count matching predecessor current retirement: %w", err)
	}
	if count != 1 {
		return ErrPublicationAdmissionConflict
	}
	if _, err := tx.NewRaw(`DELETE FROM position_source_authority
		WHERE position_id=? AND publication_epoch=? AND publication_generation=? AND mode='automatic'`,
		current.PositionID, current.Epoch, current.Generation).Exec(ctx); err != nil {
		return fmt.Errorf("retire matching predecessor source authority: %w", err)
	}
	if err := advancePublicationCurrent(ctx, tx, current.PositionID); err != nil {
		return err
	}
	*positions = append(*positions, current.PositionID)
	return nil
}

// transferMatchingRecheckFileClaimTx does not touch directory scope claims.
// It is called only by result settlement, never by preparation or native
// install. The destination reservation was written while the old owner was
// still CURRENT and survives this transaction.
func transferMatchingRecheckFileClaimTx(
	ctx context.Context, tx bun.Tx, member publicationMatchingRecheckMember, previous TrackPublication,
) error {
	if !member.SamePath || member.PredecessorClaimID == nil || member.PositionID == previous.PositionID ||
		member.OutputEpoch != previous.Epoch {
		return ErrPublicationAdmissionConflict
	}
	result, err := tx.NewRaw(`UPDATE publication_namespace_claim c SET owner_position_id=?
		WHERE c.id=? AND c.epoch=? AND c.owner_position_id=? AND c.node_kind='file' AND c.relative_path=?
		AND EXISTS (
			SELECT 1 FROM publication_namespace_reservation r
			WHERE r.namespace_claim_id=c.id AND r.position_id=? AND r.generation=?
		) AND EXISTS (
			SELECT 1 FROM publication_namespace_reservation r
			WHERE r.namespace_claim_id=c.id AND r.position_id=? AND r.generation=?
		) AND EXISTS (
			SELECT 1 FROM track_publication_attempt a
			CROSS JOIN LATERAL jsonb_array_elements(a.namespace_manifest->'nodes') node
			WHERE a.operation_id=? AND a.epoch=c.epoch AND node->>'node_kind'='file'
				AND node->>'relative_path'=c.relative_path AND node->>'canonical_key'=c.canonical_key
		) AND NOT EXISTS (
			SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id
				AND (r.position_id,r.generation) NOT IN ((?,?),(?,?))
		) AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
		  AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))`,
		member.PositionID, *member.PredecessorClaimID, previous.Epoch, previous.PositionID,
		previous.RelativePath, member.PositionID, member.CandidateGeneration, previous.PositionID, previous.Generation,
		member.OperationID, member.PositionID, member.CandidateGeneration, previous.PositionID, previous.Generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("transfer matching predecessor file claim: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count matching predecessor file claim transfer: %w", err)
	}
	if count != 1 {
		return ErrPublicationAdmissionConflict
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_namespace_reservation r
		USING publication_namespace_claim c
		WHERE c.id=r.namespace_claim_id AND c.epoch=? AND r.position_id=? AND r.generation=?
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o
				WHERE o.epoch=c.epoch AND o.position_id=r.position_id AND o.generation=r.generation
				AND o.namespace_claim_id=r.namespace_claim_id)
			AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a
				WHERE a.epoch=c.epoch AND a.position_id=r.position_id AND c.id=ANY(a.namespace_claim_ids))`,
		previous.Epoch, previous.PositionID, previous.Generation).Exec(ctx); err != nil {
		return fmt.Errorf("release matching predecessor reservations: %w", err)
	}
	return nil
}

// lockPublicationMatchingRecheckMemberTx reads the exact durable receipt that
// owns this publication operation. An ordinary publication has no receipt and
// returns nil. Authority is checked on the actual receipt write.
func lockPublicationMatchingRecheckMemberTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt) (*publicationMatchingRecheckMember, error) {
	if attempt == nil || attempt.OperationID == uuid.Nil {
		return nil, errors.New("read matching recheck publication receipt: attempt is missing")
	}
	members := make([]publicationMatchingRecheckMember, 0, 1)
	if err := tx.NewRaw(`SELECT recheck_id,operation_id,output_epoch,position_id,candidate_generation,
			predecessor_position_id,predecessor_generation,predecessor_claim_id,same_path,predecessor_snapshot,committed_at,candidate_payload_sha256
		FROM matching_local_recheck_publication WHERE operation_id=?`,
		attempt.OperationID).Scan(ctx, &members); err != nil {
		return nil, fmt.Errorf("read matching recheck publication receipt: %w", err)
	}
	switch len(members) {
	case 0:
		return nil, nil
	case 1:
		return &members[0], nil
	default:
		return nil, fmt.Errorf("read matching recheck publication receipt: operation has %d receipts: %w", len(members), ErrPublicationAdmissionConflict)
	}
}

func (member *publicationMatchingRecheckMember) validateSettlement(
	ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs,
) error {
	if member.OperationID != attempt.OperationID || member.OutputEpoch != attempt.Epoch ||
		member.PositionID != attempt.PositionID || member.CandidateGeneration != attempt.CandidateGeneration ||
		member.CommittedAt != nil {
		return fmt.Errorf("matching recheck publication receipt does not match the delivery: %w", ErrPublicationAdmissionConflict)
	}
	if !validProviderTagRewrite(input) {
		return errors.New("commit publication result: matching recheck receipt requires a provider-tag rewrite")
	}
	if member.PredecessorPositionID == nil || member.PredecessorGeneration == nil || member.PredecessorClaimID == nil ||
		*member.PredecessorPositionID == uuid.Nil || *member.PredecessorGeneration == uuid.Nil || *member.PredecessorClaimID == uuid.Nil ||
		attempt.ExpectedGeneration == nil || *member.PredecessorGeneration != *attempt.ExpectedGeneration {
		return fmt.Errorf("matching recheck publication receipt has no exact predecessor: %w", ErrPublicationAdmissionConflict)
	}
	if *member.PredecessorPositionID != member.PositionID {
		return fmt.Errorf("matching recheck cross-position publication result settlement is not authorized: %w", ErrPublicationAdmissionConflict)
	}
	if !member.SamePath {
		return fmt.Errorf("matching recheck publication result would install at a different path without an authorized install grant: %w", ErrPublicationAdmissionConflict)
	}
	var predecessor matchingRecheckPublicationPredecessorWitness
	if err := decodeStrictJSON(member.PredecessorSnapshot, &predecessor); err != nil ||
		predecessor.Version != 1 || predecessor.PositionID != member.PositionID ||
		predecessor.OutputEpoch != member.OutputEpoch || predecessor.Generation != *member.PredecessorGeneration ||
		predecessor.NamespaceClaimID != *member.PredecessorClaimID ||
		predecessor.RelativePath != input.ProviderTags.Current.RelativePath ||
		!reflect.DeepEqual(predecessor.Current, input.ProviderTags.Current) {
		return fmt.Errorf("matching recheck publication predecessor changed: %w", ErrPublicationAdmissionConflict)
	}
	if predecessor.ProviderTagContractDigest != "" && matchingRecheckProviderTagMarker(input) == nil {
		return fmt.Errorf("matching recheck provider-tag receipt has no corresponding attempt marker: %w", ErrPublicationAdmissionConflict)
	}
	var claim uuid.UUID
	if err := tx.NewRaw(`SELECT c.id FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.id=? AND c.epoch=? AND c.owner_position_id=? AND c.node_kind='file'
			AND c.relative_path=? AND r.position_id=? AND r.generation=?`,
		predecessor.NamespaceClaimID, predecessor.OutputEpoch, predecessor.PositionID,
		predecessor.RelativePath, predecessor.PositionID, predecessor.Generation).Scan(ctx, &claim); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAdmissionConflict
		}
		return fmt.Errorf("read matching recheck publication predecessor claim: %w", err)
	}
	return nil
}

// lockMatchingRecheckMovedCurrentTx re-reads an exact cross-position
// predecessor and its still-owned file claim. The legacy name is retained for
// callers; physical custody and conditional writes provide authority.
func lockMatchingRecheckMovedCurrentTx(
	ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember,
) (TrackPublication, matchingRecheckPublicationPredecessorWitness, error) {
	return lockMatchingRecheckMovedCurrentWith(ctx, tx, member, publicationCurrentMatchesWitness)
}

func lockMatchingRecheckMovedCurrentWith(
	ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember,
	matchesCurrent func(TrackPublication, PublicationCurrentWitness, uuid.UUID) bool,
) (TrackPublication, matchingRecheckPublicationPredecessorWitness, error) {
	return checkMatchingRecheckMovedCurrent(ctx, tx, member, matchesCurrent, false)
}

func checkMatchingRecheckMovedCurrent(
	ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember,
	matchesCurrent func(TrackPublication, PublicationCurrentWitness, uuid.UUID) bool, _ bool,
) (TrackPublication, matchingRecheckPublicationPredecessorWitness, error) {
	var current TrackPublication
	var witness matchingRecheckPublicationPredecessorWitness
	if member.PredecessorPositionID == nil || member.PredecessorGeneration == nil || member.PredecessorClaimID == nil ||
		*member.PredecessorPositionID == member.PositionID ||
		decodeStrictJSON(member.PredecessorSnapshot, &witness) != nil || witness.Version != 1 ||
		witness.PositionID != *member.PredecessorPositionID || witness.Generation != *member.PredecessorGeneration ||
		witness.OutputEpoch != member.OutputEpoch || witness.NamespaceClaimID != *member.PredecessorClaimID ||
		witness.Current.RelativePath != witness.RelativePath || witness.Current.Generation != witness.Generation {
		return current, witness, ErrPublicationAdmissionConflict
	}
	if err := tx.NewSelect().Model(&current).Where("position_id=?", witness.PositionID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return current, witness, ErrPublicationAdmissionConflict
		}
		return current, witness, fmt.Errorf("read matching predecessor current: %w", err)
	}
	if !matchesCurrent(current, witness.Current, witness.OutputEpoch) {
		return current, witness, ErrPublicationAdmissionConflict
	}
	var claim uuid.UUID
	claimQuery := `SELECT c.id FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.id=? AND c.epoch=? AND c.owner_position_id=? AND c.relative_path=?
		AND c.node_kind='file' AND r.position_id=? AND r.generation=?
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=c.owner_position_id)
		AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))
		AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)`
	if err := tx.NewRaw(claimQuery, witness.NamespaceClaimID, witness.OutputEpoch, witness.PositionID,
		witness.RelativePath, witness.PositionID, witness.Generation).Scan(ctx, &claim); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return current, witness, ErrPublicationAdmissionConflict
		}
		return current, witness, fmt.Errorf("read matching predecessor file claim: %w", err)
	}
	return current, witness, nil
}

func validateMatchingRecheckMovedResult(
	attempt *TrackPublicationAttempt, input PublicationInputs, member *publicationMatchingRecheckMember,
	previous TrackPublication, witness matchingRecheckPublicationPredecessorWitness, observation PublicationStageObservation,
) error {
	if member.OperationID != attempt.OperationID || member.OutputEpoch != attempt.Epoch || member.PositionID != attempt.PositionID ||
		member.CandidateGeneration != attempt.CandidateGeneration || member.CommittedAt != nil ||
		attempt.ExpectedGeneration != nil || attempt.IntentKind != "audio" || input.Version != PublicationInputsVersion ||
		input.SourceAuthorityMode != "automatic" || input.Audio == nil ||
		member.SamePath != (previous.RelativePath == observation.RelativePath) || !validSHA256(observation.PayloadSHA256) {
		return ErrPublicationAdmissionConflict
	}
	if matchingRecheckMoveCandidateDigest(attempt, member) != observation.PayloadSHA256 {
		return fmt.Errorf("matching move has no exact prepared destination proof: %w", ErrPublicationAdmissionConflict)
	}
	return (MatchingRecheckPublicationMoveInput{Current: witness.Current}).ValidateQuality(observation)
}

func matchingRecheckMoveCandidateDigest(attempt *TrackPublicationAttempt, member *publicationMatchingRecheckMember) string {
	if start := attempt.ExecutionStart; start != nil {
		if start.NativeResult != nil {
			return start.NativeResult.InstalledOwnership.Identity.SHA256
		}
	} else if member.CandidatePayloadSHA256 != nil {
		return *member.CandidatePayloadSHA256
	}
	return ""
}

// matchingRecheckPredecessorCanRetireTx recognizes only the exact automatic
// Local association owned by this recheck. An existing association, shared
// track, manual authority or draft is not erased to make room for a move.
// Read-only preflight may evaluate this in a snapshot. The retirement DELETE
// also checks the exact associations it is allowed to remove.
func matchingRecheckPredecessorCanRetireTx(
	ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember, previous TrackPublication,
) (bool, error) {
	snapshot, incumbent, err := readMatchingRecheckRetirementIncumbent(ctx, tx, member.RecheckID)
	if err != nil {
		return false, fmt.Errorf("read predecessor matching incumbent: %w", err)
	}
	if err := lockMatchingRecheckManualAuthority(ctx, tx, incumbent); err != nil {
		if errors.Is(err, ErrMatchingManualProtection) {
			return false, nil
		}
		return false, err
	}
	allowed := make([]uuid.UUID, 0, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		if source.ReleaseTrackID == previous.PositionID && source.TrackSourceInserted {
			allowed = append(allowed, source.TrackSourceID)
		}
	}
	if len(allowed) == 0 {
		return false, nil
	}
	// A receipt-scoped publication retains its exact association in the source
	// hold. Never erase that association to make room for a Local move; the
	// composite pin foreign key would reject the delete anyway, but a definitive
	// no-retirement is the intended admission outcome.
	var pinned bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_source_hold
		WHERE receipt_track_source_id IN (?))`, bun.List(allowed)).Scan(ctx, &pinned); err != nil {
		return false, fmt.Errorf("check matching predecessor receipt pin: %w", err)
	}
	if pinned {
		return false, nil
	}
	for _, id := range allowed {
		shared, err := matchingLocalRecheckTransferAssociationSharedTx(ctx, tx, member.RecheckID, id)
		if err != nil || shared {
			return false, err
		}
	}
	var protected bool
	if err := tx.NewRaw(`WITH owned AS (
		SELECT entry.track_source_id,entry.local_track_id,decode(entry.media_variant_id,'hex') AS media_variant_id
		FROM jsonb_to_recordset(?::jsonb->'sources') AS entry(
			release_track_id uuid,track_source_id uuid,local_track_id uuid,media_variant_id text,track_source_inserted boolean)
		WHERE entry.release_track_id=? AND entry.track_source_inserted
	) SELECT EXISTS (
		SELECT 1 FROM position_source_authority WHERE position_id=? AND mode='manual'
		UNION ALL SELECT 1 FROM release_track position
			JOIN track_source source ON source.track_id=position.track_id
			WHERE position.id=? AND (source.decision_method<>'automatic' OR source.decision_origin IS DISTINCT FROM ?
				OR NOT EXISTS (SELECT 1 FROM owned WHERE owned.track_source_id=source.id
					AND owned.local_track_id=source.track_id AND owned.media_variant_id=source.media_variant_id))
		UNION ALL SELECT 1 FROM release_track position JOIN release_track shared ON shared.track_id=position.track_id
			WHERE position.id=? AND shared.id<>position.id
		UNION ALL SELECT 1 WHERE NOT EXISTS (
			SELECT 1 FROM release_track position JOIN track_source source ON source.track_id=position.track_id
			JOIN owned ON owned.track_source_id=source.id AND owned.local_track_id=source.track_id AND owned.media_variant_id=source.media_variant_id
			WHERE position.id=?)
	)`, snapshot, previous.PositionID, previous.PositionID, previous.PositionID,
		DecisionOriginLocalFallback, previous.PositionID, previous.PositionID).Scan(ctx, &protected); err != nil {
		return false, fmt.Errorf("check matching predecessor protection: %w", err)
	}
	return !protected, nil
}

func retireMatchingRecheckMovedAssociationTx(ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember, previous TrackPublication) error {
	canRetire, err := matchingRecheckPredecessorCanRetireTx(ctx, tx, member, previous)
	if err != nil {
		return err
	}
	if !canRetire {
		return ErrPublicationAdmissionConflict
	}
	raw, incumbent, err := readMatchingRecheckRetirementIncumbent(ctx, tx, member.RecheckID)
	if err != nil {
		return err
	}
	expected := make([]uuid.UUID, 0, len(incumbent.Sources))
	seen := make(map[uuid.UUID]bool, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		if source.ReleaseTrackID == previous.PositionID && source.TrackSourceInserted && !seen[source.TrackSourceID] {
			expected = append(expected, source.TrackSourceID)
			seen[source.TrackSourceID] = true
		}
	}
	if len(expected) == 0 {
		return ErrPublicationAdmissionConflict
	}
	var observed []struct {
		Witness string
	}
	if err := tx.NewRaw(`SELECT to_jsonb(source)::text AS witness FROM track_source source WHERE id IN (?)`,
		bun.List(expected)).Scan(ctx, &observed); err != nil {
		return fmt.Errorf("observe matching predecessor associations: %w", err)
	}
	if len(observed) != len(expected) {
		return ErrPublicationAdmissionConflict
	}
	witnesses := make([]string, 0, len(observed))
	for _, row := range observed {
		witnesses = append(witnesses, row.Witness)
	}
	removed, err := deleteTrackSources(ctx, tx, `DELETE FROM track_source source USING matching_local_recheck recheck, release_track position
		WHERE recheck.id=? AND recheck.state='publishing' AND recheck.incumbent_snapshot=?::jsonb
		AND position.id=? AND position.track_id=source.track_id
		AND source.decision_method='automatic' AND source.decision_origin=?
		AND to_jsonb(source)=ANY(ARRAY[?]::jsonb[])
		AND NOT EXISTS (SELECT 1 FROM position_source_authority WHERE position_id=position.id AND mode='manual')
		AND NOT EXISTS (SELECT 1 FROM release_track shared WHERE shared.track_id=source.track_id AND shared.id<>position.id)
		AND NOT EXISTS (SELECT 1 FROM publication_source_hold WHERE receipt_track_source_id=source.id)
		AND EXISTS (SELECT 1 FROM jsonb_array_elements(recheck.incumbent_snapshot->'sources') entry
			WHERE entry->>'release_track_id'=position.id::text AND entry->>'track_source_id'=source.id::text
			AND entry->>'local_track_id'=source.track_id::text
			AND entry->>'media_variant_id'=encode(source.media_variant_id,'hex') AND entry->'track_source_inserted'='true'::jsonb)`,
		member.RecheckID, raw, previous.PositionID, DecisionOriginLocalFallback, bun.List(witnesses))
	if err != nil {
		return fmt.Errorf("retire moved automatic matching association: %w", err)
	}
	if removed != len(expected) {
		return ErrPublicationAdmissionConflict
	}
	// A source-row write may have waited. Check surviving authorities in a
	// fresh snapshot rather than treating the earlier protection read as a lock.
	if err := lockMatchingRecheckManualAuthority(ctx, tx, incumbent); err != nil {
		if errors.Is(err, ErrMatchingManualProtection) {
			return ErrPublicationAdmissionConflict
		}
		return err
	}
	var protected bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM position_source_authority WHERE position_id=? AND mode='manual'
		UNION ALL SELECT 1 FROM release_track p JOIN track_source source ON source.track_id=p.track_id WHERE p.id=?
		UNION ALL SELECT 1 FROM release_track p JOIN release_track shared ON shared.track_id=p.track_id
			WHERE p.id=? AND shared.id<>p.id
	)`, previous.PositionID, previous.PositionID, previous.PositionID).Scan(ctx, &protected); err != nil {
		return fmt.Errorf("recheck retirement protection: %w", err)
	}
	if protected {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// settlePublicationMatchingRecheckResultTx marks the exact receipt committed and
// closes the recheck only once every publication receipt has committed. Closing
// the recheck releases the durable source veto in the same transaction.
func (repository *SetupManagerRepository) settlePublicationMatchingRecheckResultTx(ctx context.Context, tx bun.Tx, member *publicationMatchingRecheckMember) error {
	result, err := tx.NewRaw(`UPDATE matching_local_recheck_publication SET committed_at=now()
		WHERE committed_at IS NULL AND `+exactMatchingRecheckMember+` AND `+publicationMemberWithoutInstall,
		member.exactArgs()...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("commit publication result: mark matching recheck receipt: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("commit publication result: count matching recheck receipt: %w", err)
	}
	if rows != 1 {
		return fmt.Errorf("commit publication result: matching recheck receipt changed: %w", ErrPublicationAdmissionConflict)
	}
	// Advance actual set progress before taking a fresh snapshot of the other
	// receipts. Two concurrent settlements cannot both see the other pending.
	if err := advanceMatchingRecheckPublicationProgress(ctx, tx, member.RecheckID, member.OutputEpoch); err != nil {
		return err
	}
	var pending, moved bool
	if err := tx.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM matching_local_recheck_publication WHERE recheck_id=? AND committed_at IS NULL),
		EXISTS (SELECT 1 FROM matching_local_recheck_publication WHERE recheck_id=? AND NOT same_path)`,
		member.RecheckID, member.RecheckID).Scan(ctx, &pending, &moved); err != nil {
		return fmt.Errorf("commit publication result: read matching recheck receipts: %w", err)
	}
	if pending {
		return nil
	}
	if !moved {
		return closeMatchingRecheckAfterPublicationReceiptsTx(ctx, tx, member.RecheckID)
	}
	if repository.riverInserter == nil {
		return errors.New("commit publication result: matching recheck finalizer inserter is unavailable")
	}
	args := MatchingRecheckMovedFinalizeArgs{RecheckID: member.RecheckID, OutputEpoch: member.OutputEpoch}
	delivery, err := repository.riverInserter.InsertTx(ctx, tx.Tx, args, nil)
	if err != nil {
		return fmt.Errorf("commit publication result: enqueue matching recheck finalizer: %w", err)
	}
	if delivery == nil || delivery.Job == nil || delivery.Job.ID <= 0 {
		return errors.New("commit publication result: matching recheck finalizer job is missing")
	}
	return nil
}

func advanceMatchingRecheckPublicationProgress(ctx context.Context, tx bun.Tx, recheckID, epoch uuid.UUID) error {
	result, err := tx.NewRaw(`UPDATE matching_local_recheck SET publication_progress=publication_progress+1
		WHERE id=? AND state='publishing' AND `+matchingRecheckActiveEpoch, recheckID, epoch).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance matching recheck publication progress: %w", err)
	}
	if err := requireRowsAffected(result, 1, "advance matching recheck publication progress"); err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return nil
}

// closeMatchingRecheckAfterPublicationReceiptsTx is reached either after the
// last receipt advances the set or after the finalizer consumes its moved receipts.
func closeMatchingRecheckAfterPublicationReceiptsTx(ctx context.Context, tx bun.Tx, recheckID uuid.UUID) error {
	removed, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck
		WHERE id=? AND state='publishing' AND NOT EXISTS (
			SELECT 1 FROM matching_local_recheck_publication WHERE recheck_id=matching_local_recheck.id
				AND (committed_at IS NULL OR NOT same_path)
		) AND `+publicationRecheckWithoutInstall, recheckID)
	if err != nil {
		return fmt.Errorf("commit publication result: close matching recheck: %w", err)
	}
	if removed != 1 {
		return ErrPublicationAdmissionConflict
	}
	return nil
}
