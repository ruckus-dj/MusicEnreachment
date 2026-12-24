package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// AutomaticLocalFallbackSettlement is one calculated negative automatic Local
// fallback decision. The layout target and Local catalog digests are the
// evidence that produced it; the settlement transaction rechecks them before it
// acknowledges the observed generation as manual review.
type AutomaticLocalFallbackSettlement struct {
	GroupID                   uuid.UUID
	OutageRunID               uuid.UUID
	ObservedRequestGeneration int64
	LayoutTarget              json.RawMessage
	HeaderDigest              string
	ReleaseIDs                []uuid.UUID
	LayoutDigest              string
}

func (settlement AutomaticLocalFallbackSettlement) validate() error {
	if settlement.GroupID == uuid.Nil || settlement.OutageRunID == uuid.Nil ||
		settlement.ObservedRequestGeneration < 1 || len(settlement.LayoutTarget) == 0 ||
		settlement.HeaderDigest == "" {
		return errors.New("automatic Local fallback settlement is incomplete")
	}
	if len(settlement.ReleaseIDs) == 0 {
		if settlement.LayoutDigest != "" {
			return errors.New("automatic Local fallback settlement layout digest requires selected releases")
		}
	} else if settlement.LayoutDigest == "" {
		return errors.New("automatic Local fallback settlement layout digest is required")
	}
	return nil
}

// SettleAutomaticLocalFallbackManual acknowledges one negative automatic Local
// fallback decision only after rechecking the exact generation, the terminal
// MusicBrainz outage evidence, the frozen layout target and the Local catalog
// digests that produced the decision. The observed generation is settled as a
// manual scan disposition, never as an automatic admission.
func (repository *IncomingMatchCandidateRepository) SettleAutomaticLocalFallbackManual(
	ctx context.Context, settlement AutomaticLocalFallbackSettlement,
) error {
	if repository == nil || repository.db == nil {
		return errors.New("automatic Local fallback settlement is unavailable")
	}
	if err := settlement.validate(); err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := lockAutomaticLocalFallbackEvidence(ctx, tx, "settle automatic Local fallback",
			settlement.GroupID, settlement.OutageRunID, settlement.ObservedRequestGeneration); err != nil {
			return err
		}
		captures, err := RecheckMatchingLayoutTargetTx(ctx, tx, settlement.GroupID, settlement.LayoutTarget)
		if err != nil {
			return fmt.Errorf("settle automatic Local fallback: recheck layout target: %w", err)
		}
		// RecheckMatchingLayoutTargetTx only re-reads the members the saved
		// target already selected. A negative settlement must also prove the
		// current active membership is exactly that captured set: a dormant
		// member, a new active member, or a new active-unready member all make
		// the calculated decision stale.
		activity, err := ReadIncomingMembershipActivity(ctx, tx, settlement.GroupID)
		if err != nil {
			return fmt.Errorf("settle automatic Local fallback: read active membership: %w", err)
		}
		if err := requireAutomaticLocalFallbackActiveMembers(activity, automaticLocalFallbackTargetMembers(captures)); err != nil {
			return fmt.Errorf("settle automatic Local fallback: %w", err)
		}
		if err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, settlement.HeaderDigest, settlement.ReleaseIDs, settlement.LayoutDigest); err != nil {
			return err
		}
		inventory := NewSourceInventoryRepository(repository.db)
		if err := inventory.AcknowledgeCurrentRequestWith(ctx, tx, settlement.GroupID, settlement.ObservedRequestGeneration); err != nil {
			return fmt.Errorf("settle automatic Local fallback: acknowledge observed request: %w", err)
		}
		return recordScanPipelineMatchingManualDisposition(ctx, tx, settlement.GroupID, settlement.ObservedRequestGeneration)
	})
}

// lockAutomaticLocalFallbackEvidence acquires the shared fences and proves the
// exact outage-specific generation is still current. Both the selected apply and
// the negative manual settlement use this identical prelude so neither path can
// observe a partially fenced generation.
func lockAutomaticLocalFallbackEvidence(
	ctx context.Context, tx bun.Tx, operation string, groupID, outageRunID uuid.UUID, observedGeneration int64,
) (automaticLocalFallbackGeneration, error) {
	var generation automaticLocalFallbackGeneration
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return generation, fmt.Errorf("%s: lock output admission gate: %w", operation, err)
	}
	if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
		return generation, fmt.Errorf("%s: lock source mutation gate: %w", operation, err)
	}
	if err := lockToolsMoveGateShared(ctx, tx); err != nil {
		return generation, fmt.Errorf("%s: lock settings gate: %w", operation, err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return generation, fmt.Errorf("%s: lock MusicBrainz configuration: %w", operation, err)
	}
	var sourceID uuid.UUID
	if err := tx.NewRaw(`SELECT source.id FROM matching_run run JOIN provider_source source ON source.id=run.provider_source_id
		WHERE run.id=? AND source.configuration_identity=run.provider_configuration_identity
		FOR SHARE OF source`, outageRunID).Scan(ctx, &sourceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return generation, ErrIncomingMatchConflict
		}
		return generation, fmt.Errorf("%s: lock outage provider source: %w", operation, err)
	}
	generation, err := lockAutomaticLocalFallbackGeneration(ctx, tx, operation, groupID, observedGeneration)
	if err != nil {
		return generation, err
	}
	if generation.CurrentRunID == nil || *generation.CurrentRunID != outageRunID {
		return generation, fmt.Errorf("%s: current run is not the observed outage: %w", operation, ErrIncomingMatchConflict)
	}
	// The pending generation must still be the dedicated generation written by
	// the outage failure, not a later independent request. The marker and the
	// original-admission-generation relation are both required.
	evidenceRunID, err := currentMatchingMusicBrainzOutageFallback(ctx, tx, groupID, observedGeneration)
	if err != nil {
		return generation, err
	}
	if evidenceRunID == uuid.Nil || evidenceRunID != outageRunID {
		return generation, fmt.Errorf("%s: MusicBrainz outage evidence changed: %w", operation, ErrIncomingMatchConflict)
	}
	return generation, nil
}

// automaticLocalFallbackTargetMembers returns the distinct members of the
// authenticated target captures. RecheckMatchingLayoutTargetTx returns one
// capture per selected location, so multiple locations of one member collapse
// to a single membership identity.
func automaticLocalFallbackTargetMembers(captures []IncomingGroupingCapture) []domain.MediaVariantID {
	members := make([]domain.MediaVariantID, 0, len(captures))
	seen := make(map[domain.MediaVariantID]struct{}, len(captures))
	for _, capture := range captures {
		if capture.VariantID == nil {
			continue
		}
		if _, duplicate := seen[*capture.VariantID]; duplicate {
			continue
		}
		seen[*capture.VariantID] = struct{}{}
		members = append(members, *capture.VariantID)
	}
	return members
}

// requireAutomaticLocalFallbackActiveMembers binds the negative decision to the
// exact current active membership. A target captured from active-ready members
// cannot be settled after a member becomes dormant or a new active member,
// ready or not, appears.
func requireAutomaticLocalFallbackActiveMembers(activity IncomingMembershipActivity, expected []domain.MediaVariantID) error {
	if len(activity.ActiveMembers) != len(activity.ActiveReady) ||
		len(activity.ActiveReady) != len(expected) {
		return fmt.Errorf("active membership changed: %w", ErrIncomingMatchConflict)
	}
	active := make(map[domain.MediaVariantID]struct{}, len(activity.ActiveReady))
	for _, memberID := range activity.ActiveReady {
		active[memberID] = struct{}{}
	}
	for _, memberID := range expected {
		if _, ok := active[memberID]; !ok {
			return fmt.Errorf("active membership changed: %w", ErrIncomingMatchConflict)
		}
		delete(active, memberID)
	}
	return nil
}
