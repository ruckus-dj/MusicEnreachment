package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// MatchingLocalRecheckTarget is the incumbent for comparison, even after its
// incoming group has ceased to exist. Policy flags are revalidated on settlement.
type MatchingLocalRecheckTarget struct {
	ID           uuid.UUID
	Next         time.Time
	Local        catalogdb.MatchingRelease
	LocalDigest  string
	generation   int64
	publications []struct {
		PositionID uuid.UUID
		Generation uuid.UUID
	}
	Published            bool
	MusicBrainzPreferred bool
	HasFailedComparisons bool
	// CaptureDigest covers the current analysis inputs of the exact held sources.
	CaptureDigest string
	Assignments   []MatchingLayoutDecisionAssignment
	Captures      []IncomingGroupingCapture
	Threshold     float64
	// ProviderConfigurationIdentity fences postponement by a provider delivery.
	// An empty value is only current while no MusicBrainz configuration is saved.
	ProviderConfigurationIdentity string
	HandoffID                     uuid.UUID
	// ReviewCandidate is only a proposal for a published album. It grants no admission.
	ReviewCandidate *MatchingLayoutDecision `json:"-"`
}

func (repository *IncomingMatchCandidateRepository) ReadDueMatchingLocalRecheck(ctx context.Context, id uuid.UUID) (*MatchingLocalRecheckTarget, error) {
	var target *MatchingLocalRecheckTarget
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		target, _, err = readMatchingLocalRecheckTarget(ctx, tx, id, false)
		if err == nil && target != nil && !target.MusicBrainzPreferred {
			// A policy-only retain may need to defer before provider dispatch.
			err = tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting
				WHERE setting_name='musicbrainz_config_identity'),'')`).Scan(ctx, &target.ProviderConfigurationIdentity)
		}
		return err
	})
	return target, err
}

// RetireExactSupersededMatchingLocalRecheck fences retirement to one due version.
func (repository *IncomingMatchCandidateRepository) RetireExactSupersededMatchingLocalRecheck(ctx context.Context, id uuid.UUID, due time.Time) (bool, error) {
	// Most due rows still own their incumbent. Prove that in a snapshot without
	// taking any write fences. A candidate for retirement is checked again
	// under the mutation gate before we can release its source veto.
	var candidate bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		incumbent, err := readMatchingLocalRecheckRetirement(ctx, tx, id, due, false)
		if err != nil || incumbent == nil {
			return err
		}
		candidate, err = matchingLocalRecheckCanRetire(ctx, tx, *incumbent)
		return err
	})
	if err != nil || !candidate {
		return false, err
	}
	var retired bool
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRecheckSources(ctx, tx, id, false); err != nil {
			return err
		}
		incumbent, err := readMatchingLocalRecheckRetirement(ctx, tx, id, due, true)
		if err != nil || incumbent == nil {
			return err
		}
		if err := matchingLocalRecheckValidateHeldSourcesTx(ctx, tx, id, *incumbent); err != nil {
			return err
		}
		retired, err = matchingLocalRecheckCanRetire(ctx, tx, *incumbent)
		if err != nil || !retired {
			return err
		}
		if err := lockMatchingAlbumRows(ctx, tx, []uuid.UUID{incumbent.LocalReleaseID}); err != nil {
			return err
		}
		if err := guardLocalRecheckAttempts(ctx, tx, incumbent.LocalReleaseID, uuid.Nil); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				retired = false
				return nil
			}
			return err
		}
		return retireMatchingLocalRecheckTx(ctx, tx, id, incumbent.LocalApplyOperationID)
	})
	return retired && err == nil, err
}

func readMatchingLocalRecheckRetirement(ctx context.Context, tx bun.Tx, id uuid.UUID, due time.Time, lock bool) (*matchingLocalRecheckSnapshot, error) {
	query := `SELECT incumbent_snapshot::text FROM matching_local_recheck
			WHERE id=? AND state='waiting' AND next_recheck_at<=now()
			AND next_recheck_at=?::timestamptz`
	if lock {
		query += ` FOR UPDATE`
	}
	var snapshot string
	if err := tx.NewRaw(query, id, due).Scan(ctx, &snapshot); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read waiting Local recheck before retirement: %w", err)
	}
	var incumbent matchingLocalRecheckSnapshot
	if err := json.Unmarshal([]byte(snapshot), &incumbent); err != nil || incumbent.Version != 1 ||
		incumbent.LocalApplyOperationID == uuid.Nil || len(incumbent.Sources) == 0 {
		return nil, errors.New("invalid Local recheck incumbent for retirement")
	}
	return &incumbent, nil
}

func matchingLocalRecheckCanRetire(ctx context.Context, tx bun.Tx, incumbent matchingLocalRecheckSnapshot) (bool, error) {
	err := lockMatchingRecheckManualAuthority(ctx, tx, incumbent)
	if errors.Is(err, ErrMatchingManualProtection) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return matchingLocalRecheckAssignmentSuperseded(ctx, tx, incumbent)
}

func retireMatchingLocalRecheckTx(ctx context.Context, tx bun.Tx, id, applyID uuid.UUID) error {
	if err := deleteLocalAutomaticAlbumGrantTx(ctx, tx, applyID); err != nil {
		return err
	}
	if _, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck WHERE id=? AND state='waiting'`, id); err != nil {
		return fmt.Errorf("retire superseded Local matching assignment: %w", err)
	}
	return nil
}

func matchingLocalRecheckAssignmentSuperseded(ctx context.Context, tx bun.Tx, incumbent matchingLocalRecheckSnapshot) (bool, error) {
	locations := make([]uuid.UUID, 0, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		var assigned bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM track_source source JOIN release_track position ON position.track_id=source.track_id
			WHERE source.id=? AND source.track_id=? AND source.media_variant_id=? AND position.id=?
		)`, source.TrackSourceID, source.LocalTrackID, source.MediaVariantID, source.ReleaseTrackID).Scan(ctx, &assigned); err != nil {
			return false, fmt.Errorf("check Local recheck incumbent association: %w", err)
		}
		if !assigned {
			return true, nil
		}
		locations = append(locations, source.SourceLocationID)
	}
	loaded, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locations)
	if err != nil {
		return false, err
	}
	frozen := make(map[uuid.UUID]*domain.MediaVariantID, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		frozen[source.SourceLocationID] = source.Capture.VariantID
	}
	for _, capture := range loaded {
		old := frozen[capture.LocationID]
		if old != nil && capture.VariantID != nil && *old != *capture.VariantID {
			return true, nil
		}
	}
	return false, nil
}

func readMatchingLocalRecheckTarget(ctx context.Context, tx bun.Tx, id uuid.UUID, lock bool) (*MatchingLocalRecheckTarget, matchingLocalRecheckSnapshot, error) {
	return readMatchingLocalRecheckTargetTx(ctx, tx, id, lock, lock)
}

func readMatchingLocalRecheckTargetTx(ctx context.Context, tx bun.Tx, id uuid.UUID, lockCatalog, lockSettings bool) (*MatchingLocalRecheckTarget, matchingLocalRecheckSnapshot, error) {
	var incumbent matchingLocalRecheckSnapshot
	var row struct {
		Failed    bool            `bun:"failed"`
		Snapshot  json.RawMessage `bun:"incumbent_snapshot"`
		Operation uuid.UUID       `bun:"local_apply_operation_id"`
		Next      time.Time       `bun:"next_recheck_at"`
	}
	err := tx.NewRaw(`SELECT incumbent_snapshot,local_apply_operation_id,next_recheck_at,failed_comparisons<>'{}'::jsonb AS failed
		FROM matching_local_recheck WHERE id=? AND state='waiting' AND next_recheck_at<=now()`, id).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, incumbent, nil
	}
	if err != nil {
		return nil, incumbent, err
	}
	if json.Unmarshal(row.Snapshot, &incumbent) != nil || incumbent.Version != 1 ||
		incumbent.LocalApplyOperationID != row.Operation ||
		incumbent.ProviderReleaseID == uuid.Nil || incumbent.LocalReleaseID == uuid.Nil || len(incumbent.Sources) == 0 {
		return nil, incumbent, errors.New("local matching recheck incumbent is invalid")
	}
	releaseIDs := []uuid.UUID{incumbent.ProviderReleaseID}
	if lockCatalog {
		if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, releaseIDs, false); err != nil {
			return nil, incumbent, err
		}
	}
	local, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, releaseIDs)
	if err != nil {
		return nil, incumbent, err
	}
	if len(local.Releases) != 1 || local.Releases[0].ID != incumbent.ProviderReleaseID {
		return nil, incumbent, ErrIncomingMatchConflict
	}
	thresholdText, err := readMatchingLayoutPairThreshold(ctx, tx, lockSettings)
	if err != nil {
		return nil, incumbent, err
	}
	threshold, err := parseMatchingLayoutPairThreshold(thresholdText)
	if err != nil {
		return nil, incumbent, err
	}
	target := &MatchingLocalRecheckTarget{
		HasFailedComparisons: row.Failed,
		ID:                   id, Next: row.Next, Local: local.Releases[0], LocalDigest: local.Digest,
		Threshold: threshold, Captures: make([]IncomingGroupingCapture, 0, len(incumbent.Sources)),
	}
	locations := make([]uuid.UUID, 0, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		locations = append(locations, source.SourceLocationID)
	}
	loaded, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locations)
	if err != nil {
		return nil, incumbent, err
	}
	live := make(map[uuid.UUID]IncomingGroupingCapture, len(loaded))
	for _, capture := range loaded {
		if _, exists := live[capture.LocationID]; exists {
			return nil, incumbent, fmt.Errorf("local matching recheck current capture is ambiguous: %w", ErrIncomingMatchConflict)
		}
		live[capture.LocationID] = capture
	}
	seen := make(map[domain.MediaVariantID]uuid.UUID)
	for _, source := range incumbent.Sources {
		identity, ok := matchingLocalRecheckCaptureIdentityOf(source.Capture)
		if !ok || identity.WorkID != source.WorkID || identity.RootID != source.SourceRootID ||
			identity.LocationID != source.SourceLocationID || identity.MediaVariantID != source.MediaVariantID {
			return nil, incumbent, errors.New("local matching recheck capture identity is invalid")
		}
		capture, exists := live[source.SourceLocationID]
		if !exists || !matchingLocalRecheckSameHeldFile(capture, source.Capture) {
			// A temporary loss of readiness is not proof of supersession.
			// Keep the durable obligation and never substitute another file.
			return nil, incumbent, nil
		}
		target.Captures = append(target.Captures, capture)
		if track := seen[*capture.VariantID]; track != uuid.Nil {
			if track != source.ProviderTrackID {
				return nil, incumbent, errors.New("local matching recheck has conflicting incumbent positions")
			}
			continue
		}
		seen[*capture.VariantID] = source.ProviderTrackID
		target.Assignments = append(target.Assignments, MatchingLayoutDecisionAssignment{
			FileMemberID: *capture.VariantID, ProviderTrackID: source.ProviderTrackID,
		})
	}
	if err := loadMatchingIdentification(ctx, tx, target.Captures, lockCatalog); err != nil {
		return nil, incumbent, err
	}
	target.CaptureDigest, err = matchingLocalRecheckCaptureDigest(target.Captures)
	if err != nil {
		return nil, incumbent, err
	}
	// Grouping can retire the original group. If it still exists, fence the
	// generation seen by this delivery, including a newer automatic winner.
	query := `SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`
	if lockCatalog {
		if _, err := lockIncomingGroupMatchingAuthority(ctx, tx, incumbent.ApplyDecision.GroupID); err != nil {
			return nil, incumbent, err
		}
		query += " FOR UPDATE"
	}
	err = tx.NewRaw(query, incumbent.ApplyDecision.GroupID).Scan(ctx, &target.generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, incumbent, err
	}
	if err := readMatchingAlbumPolicy(ctx, tx, incumbent.LocalReleaseID, target, lockSettings); err != nil {
		return nil, incumbent, err
	}
	return target, incumbent, nil
}

// Physical scope is assigned by the incumbent, not by the latest analysis.
// The same file version may have refreshed metadata, probe or fingerprint facts.
func matchingLocalRecheckSameHeldFile(current, incumbent IncomingGroupingCapture) bool {
	currentID, currentOK := matchingLocalRecheckCaptureIdentityOf(current)
	incumbentID, incumbentOK := matchingLocalRecheckCaptureIdentityOf(incumbent)
	return currentOK && incumbentOK && currentID == incumbentID &&
		current.ConfiguredPath == incumbent.ConfiguredPath && current.InventoryPath == incumbent.InventoryPath &&
		current.RelativePath == incumbent.RelativePath &&
		fileversion.Same(current.SizeBytes, current.Mtime, incumbent.SizeBytes, incumbent.Mtime) &&
		current.VariantID.Equal(incumbent.VariantID)
}

func matchingLocalRecheckCaptureDigest(captures []IncomingGroupingCapture) (string, error) {
	type input struct {
		Capture     IncomingGroupingCapture
		TagEncoding json.RawMessage
		IDs         domain.MusicBrainzIDs
		Scores      map[string]float64
	}
	inputs := make([]input, 0, len(captures))
	for _, capture := range captures {
		capture.Mtime = fileversion.NormalizeMTime(capture.Mtime)
		inputs = append(inputs, input{Capture: capture, TagEncoding: capture.TagEncoding,
			IDs: capture.Identification, Scores: capture.AcoustIDScores})
	}
	encoded, err := json.Marshal(inputs)
	if err != nil {
		return "", fmt.Errorf("encode local recheck comparison inputs: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// PostponeMatchingLocalRecheck leaves the exact source veto in place while
// MusicBrainz is unavailable or its result is indeterminate. An old delivery
// cannot postpone a newer obligation.
func (repository *IncomingMatchCandidateRepository) PostponeMatchingLocalRecheck(ctx context.Context, target MatchingLocalRecheckTarget, next time.Time) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("postpone Local matching recheck: lock provider configuration: %w", err)
		}
		if target.HandoffID != uuid.Nil {
			_, _, err := lockMatchingLocalRecheckTarget(ctx, tx, target)
			if errors.Is(err, ErrIncomingMatchConflict) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		var updated time.Time
		err := tx.NewRaw(`UPDATE matching_local_recheck SET next_recheck_at=?
			WHERE id=? AND next_recheck_at=? AND state='waiting' AND next_recheck_at<?
			AND COALESCE((SELECT setting_value FROM app_setting
				WHERE setting_name='musicbrainz_config_identity'),'')=?
			RETURNING next_recheck_at`,
			next, target.ID, target.Next, next, target.ProviderConfigurationIdentity).Scan(ctx, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM matching_local_recheck_handoff WHERE recheck_id=?`, target.ID); err != nil {
			return err
		}
		return enqueueMatchingLocalRecheckDueTx(ctx, tx, repository.riverInserter, target.ID, updated)
	})
}

// RetainMatchingLocalAssignment settles a proved non-winning comparison.
// Provider, Local catalog and source facts are fenced before releasing the
// automatic cleanup veto.
func (repository *IncomingMatchCandidateRepository) RetainMatchingLocalAssignment(
	ctx context.Context, expected MatchingLocalRecheckTarget, provider []MatchingProviderLayoutEvidence, reviewReason string,
) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRecheckSources(ctx, tx, expected.ID, false); err != nil {
			return err
		}
		// A policy-only retain needs no provider result. The target lock
		// below must still prove that MusicBrainz cannot win.
		if len(provider) == 0 && !expected.MusicBrainzPreferred {
			if err := lockToolsMoveGateShared(ctx, tx); err != nil {
				return err
			}
		} else if err := lockMatchingLocalRecheckEvidence(ctx, tx, provider); err != nil {
			return err
		}
		// A retained proposal can still fill missing bindings. Claim both
		// endpoints before the target reader freezes the incumbent album.
		var reviewAlbum uuid.UUID
		if candidate := expected.ReviewCandidate; candidate != nil && expected.Published && reviewReason != "" {
			if len(provider) == 0 || candidate.ProviderReleaseID == nil {
				return ErrIncomingMatchConflict
			}
			before, err := readMatchingLocalRecheckRetirement(ctx, tx, expected.ID, expected.Next, true)
			if err != nil {
				return err
			}
			if before == nil || before.LocalReleaseID == uuid.Nil {
				return ErrIncomingMatchConflict
			}
			reviewAlbum = before.LocalReleaseID
			if err := lockPublishedDestination(ctx, tx, reviewAlbum, provider[len(provider)-1].ProviderID, *candidate.ProviderReleaseID); err != nil {
				return err
			}
		}
		target, incumbent, err := lockMatchingLocalRecheckTarget(ctx, tx, expected)
		if err != nil {
			return err
		}
		if reviewAlbum != uuid.Nil && incumbent.LocalReleaseID != reviewAlbum {
			return ErrIncomingMatchConflict
		}
		if err := guardLocalRecheckAttempts(ctx, tx, incumbent.LocalReleaseID, uuid.Nil); err != nil {
			return err
		}
		if err := matchingLocalRecheckValidateHeldSourcesTx(ctx, tx, expected.ID, incumbent); err != nil {
			return err
		}
		authorityErr := lockMatchingRecheckManualAuthority(ctx, tx, incumbent)
		if authorityErr != nil && !errors.Is(authorityErr, ErrMatchingManualProtection) {
			return authorityErr
		}
		if target.Published && reviewReason != "" {
			if err := recordAlbumReview(ctx, tx, incumbent.LocalReleaseID, reviewReason); err != nil {
				return err
			}
			if candidate := expected.ReviewCandidate; candidate != nil {
				if len(provider) == 0 || !target.MusicBrainzPreferred || candidate.Status != MatchingLayoutDecisionSelected {
					return ErrIncomingMatchConflict
				}
				if err := retainMatchingAlbumCandidate(ctx, tx, target, incumbent, provider[len(provider)-1], *candidate, authorityErr == nil); err != nil {
					return err
				}
			}
		}
		if authorityErr != nil {
			return retireMatchingLocalRecheckTx(ctx, tx, expected.ID, incumbent.LocalApplyOperationID)
		}
		if _, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck WHERE id=? AND state='waiting'`, expected.ID); err != nil {
			return fmt.Errorf("release Local matching recheck veto: %w", err)
		}
		return nil
	})
}

func lockMatchingLocalRecheckTarget(ctx context.Context, tx bun.Tx, expected MatchingLocalRecheckTarget) (*MatchingLocalRecheckTarget, matchingLocalRecheckSnapshot, error) {
	return lockMatchingLocalRecheckTargetTx(ctx, tx, expected, true)
}

func lockMatchingLocalRecheckTargetTx(ctx context.Context, tx bun.Tx, expected MatchingLocalRecheckTarget, lockSettings bool) (*MatchingLocalRecheckTarget, matchingLocalRecheckSnapshot, error) {
	var incumbent matchingLocalRecheckSnapshot
	var next time.Time
	err := tx.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck
		WHERE id=? AND state='waiting' AND next_recheck_at<=now() FOR UPDATE`, expected.ID).Scan(ctx, &next)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !next.Equal(expected.Next) {
		return nil, incumbent, ErrIncomingMatchConflict
	}
	if err != nil {
		return nil, incumbent, err
	}
	if expected.HandoffID != uuid.Nil {
		var owned bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_local_recheck_handoff WHERE recheck_id=? AND id=? AND due_at=?
		)`, expected.ID, expected.HandoffID, expected.Next).Scan(ctx, &owned); err != nil {
			return nil, incumbent, err
		}
		if !owned {
			return nil, incumbent, ErrIncomingMatchConflict
		}
	}
	current, incumbent, err := readMatchingLocalRecheckTargetTx(ctx, tx, expected.ID, true, lockSettings)
	if err != nil {
		return nil, incumbent, err
	}
	if current == nil || current.LocalDigest != expected.LocalDigest || current.Threshold != expected.Threshold || current.CaptureDigest != expected.CaptureDigest {
		return nil, incumbent, ErrIncomingMatchConflict
	}
	if current.generation != expected.generation || current.Published != expected.Published || current.MusicBrainzPreferred != expected.MusicBrainzPreferred || !slices.Equal(current.publications, expected.publications) {
		return nil, incumbent, ErrIncomingMatchConflict
	}
	if !slices.Equal(current.Assignments, expected.Assignments) ||
		!slices.EqualFunc(current.Captures, expected.Captures, matchingLocalRecheckCaptureEqual) {
		return nil, incumbent, ErrIncomingMatchConflict
	}
	return current, incumbent, nil
}
