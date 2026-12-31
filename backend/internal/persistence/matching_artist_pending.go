package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// ArtistCalculationPublication is transient. Rebuild only projects the
// supplied locked input and never calls the scorer or a provider.
type ArtistCalculationPublication struct {
	Client   RiverInserter
	Delivery CurrentArtistCalculationDelivery
	Rebuild  func(context.Context, CurrentArtistCalculationInput, int, ArtistScoreDecision) (CurrentArtistCalculationResult, string, error)
}

// ArtistScoreDecision exists only after a reserved calculation completed.
type ArtistScoreDecision struct {
	Key           string                      `json:"automatic_score_key"`
	Outcome       string                      `json:"outcome"`
	GroupDecision string                      `json:"group_decision"`
	Reason        string                      `json:"decision_reason"`
	ReleaseID     *uuid.UUID                  `json:"release_id,omitempty"`
	Assignments   []domain.MatchingAssignment `json:"assignments"`
}

type pendingArtistDecision struct {
	ArtistScoreDecision
	Version         int       `json:"version"`
	RunID           uuid.UUID `json:"run_id"`
	GroupID         uuid.UUID `json:"group_id"`
	Attempt         int       `json:"attempt"`
	Order           int64     `json:"calculation_order"`
	Authority       int64     `json:"authority_revision"`
	Generation      int64     `json:"generation"`
	Revision        int64     `json:"phase_revision"`
	RecoveryVersion int       `json:"recovery_version"`
	Fallback        bool      `json:"fallback,omitempty"`
	ReservationJob  int64     `json:"reservation_job_id,omitempty"`
}

func (d ArtistScoreDecision) valid() bool {
	if !validSHA256(d.Key) || d.Assignments == nil {
		return false
	}
	if d.Outcome == "infeasible" {
		return d.GroupDecision == "review" && d.Reason == "no qualifying edition" && d.ReleaseID == nil && len(d.Assignments) == 0
	}
	if d.Outcome != "unique" || d.GroupDecision != "selected" || d.Reason != "qualifying edition" ||
		d.ReleaseID == nil || *d.ReleaseID == uuid.Nil || len(d.Assignments) == 0 {
		return false
	}
	seen := make(map[domain.MediaVariantID]bool, len(d.Assignments))
	for _, a := range d.Assignments {
		if seen[a.FileMemberID] || a.ProviderTrackID == uuid.Nil || a.Medium < 1 || a.Position < 1 {
			return false
		}
		seen[a.FileMemberID] = true
	}
	return true
}

// Compare the compact result to both the scorer's original envelope and
// the reconstructed one. Track positions may be reused across copies.
func (d ArtistScoreDecision) matches(input CurrentArtistCalculationInput, result CurrentArtistCalculationResult) bool {
	if result.GroupID != input.GroupID || !slices.Equal(result.ReleaseIDs, input.Witness.ReleaseIDs) {
		return false
	}
	_, err := matchingLayoutDecisionCandidateScope(input.Projection.Releases)
	return err == nil && d.matchesEvidence(result.Evidence)
}

func (d ArtistScoreDecision) matchesEvidence(raw json.RawMessage) bool {
	var evidence struct {
		Key           string                    `json:"automatic_score_key"`
		GroupDecision string                    `json:"group_decision"`
		Reason        string                    `json:"decision_reason"`
		Decision      persistedMatchingDecision `json:"evaluation_decision"`
	}
	if json.Unmarshal(raw, &evidence) != nil || evidence.Key != d.Key ||
		evidence.GroupDecision != d.GroupDecision || evidence.Reason != d.Reason ||
		evidence.Decision.Outcome != d.Outcome || evidence.Decision.Assignments == nil ||
		!slices.Equal(evidence.Decision.Assignments, d.Assignments) {
		return false
	}
	selected := evidence.Decision.SelectedRelease
	if d.ReleaseID == nil {
		return selected == nil
	}
	return selected != nil && selected.ProviderReleaseID == *d.ReleaseID
}

func (p currentArtistDeliveryPhase) pendingDecision(runID uuid.UUID, attempt int, selection currentArtistSelection) (*pendingArtistDecision, error) {
	if len(p.Pending) == 0 {
		return nil, nil
	}
	var d pendingArtistDecision
	if decodeStrictJSON(p.Pending, &d) != nil || d.Fallback || d.ReservationJob != 0 || d.Version != 1 || !d.valid() || d.Order < 1 ||
		d.Generation < 1 || d.Revision < 1 || d.Attempt < 1 || d.Authority < 0 ||
		d.RunID != runID || d.GroupID != p.GroupID || d.Attempt != attempt || d.Generation != p.Generation ||
		d.Authority != p.Authority || d.Revision != p.Revision || p.Name != MatchingAcquisitionCurrentArtistCalculation ||
		d.RecoveryVersion != selection.RecoveryVersion || len(selection.ReleaseIDs) == 0 {
		return nil, errors.New("invalid pending artist decision")
	}
	canonical, err := json.Marshal(d)
	if err != nil || !sameJSONValue(canonical, p.Pending) {
		return nil, errors.New("invalid pending artist decision format")
	}
	return &d, nil
}

// Generation is already locked, before River and the operation. An extra
// wake consumes the parked owner's reservation, never the wake's own ID.
func (o *currentArtistRoute) transferDecision(ctx context.Context, tx bun.Tx, next currentArtistTransition, jobID int64) (any, error) {
	d := *o.decision
	previous := o.owned.jobID
	if d.Fallback {
		// A provider continuation or extra wake can claim a parked run
		// without changing the last reservation owner.
		previous, d.ReservationJob = d.ReservationJob, jobID
	}
	if next.job == nil || next.discard {
		return nil, clearAutomaticScore(ctx, tx, d.GroupID, d.Key, previous)
	}
	if next.phase != nil || d.Fallback && next.advanceCursor != nil {
		d.Revision++
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var moved bool
	err = tx.NewRaw(`UPDATE incoming_matching_generation
		SET blocked_mb_scores=jsonb_set(blocked_mb_scores,ARRAY[?::text],to_jsonb(?::bigint),false)
		WHERE group_id=? AND blocked_mb_scores->?::text=to_jsonb(?::bigint) RETURNING true`,
		d.Key, jobID, d.GroupID, d.Key, previous).Scan(ctx, &moved)
	return string(raw), err
}

func artistInputReason(err error, live CurrentArtistCalculationInput) string {
	switch {
	case errors.Is(err, ErrMatchingTargetNeedsRefresh):
		return "target_dirty"
	case errors.Is(err, errArtistIdentificationChanged):
		return "identification_changed"
	case currentArtistTargetStale(err):
		return "target_conflict"
	case errors.Is(err, ErrMatchingRecordingCardsUnavailable):
		return "recording_unavailable"
	case errors.Is(err, ErrMatchingCanonicalGraphUnavailable):
		if live.Projection.Source.ID == uuid.Nil {
			return "source_unavailable"
		}
		return "graph_unavailable"
	default:
		return "superseded"
	}
}

type artistDecisionObservation struct {
	reason, decision string
}

func (o artistDecisionObservation) log(ctx context.Context) {
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok && stamp.Valid() && o.decision != "" {
		if o.reason == "inputs_changed" {
			deliverydiagnostic.ReportInputDifference(ctx, "automatic_score_projection", true, true, true)
		}
		slog.LogAttrs(ctx, slog.LevelInfo, "matching artist decision", slog.String("diagnostic_ref", stamp.Reference()),
			slog.String("reason", o.reason), slog.String("decision", o.decision))
	}
}

// A dirty target stops before authority and configuration. Recover just
// these fences before generation; missing cards cannot prove revocation.
func lockArtistDecisionAuthority(ctx context.Context, tx bun.Tx, live *CurrentArtistCalculationInput, inputErr error) error {
	if inputErr == nil || currentArtistTargetStale(inputErr) {
		return nil
	}
	if !currentArtistInputIncomplete(inputErr) {
		return inputErr
	}
	if live.AuthorityMode == "" {
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, live.GroupID)
		if err != nil {
			return err
		}
		live.AuthorityMode, live.AuthorityRevision = authority.Mode, authority.Revision
	}
	if errors.Is(inputErr, ErrMatchingTargetNeedsRefresh) {
		source, err := readCurrentArtistSource(ctx, tx, true)
		if err != nil && !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
			return err
		}
		live.Projection.Source = source
	}
	if live.Projection.Source.ID == uuid.Nil {
		// The configuration lock is held even when no source resolves.
		return tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting
			WHERE setting_name='musicbrainz_config_identity'),'')`).Scan(ctx, &live.Projection.Source.ConfigurationIdentity)
	}
	return nil
}

func (p currentArtistDeliveryPhase) authorized(ctx context.Context, tx bun.Tx, live CurrentArtistCalculationInput, inputErr error, selection currentArtistSelection, generation currentFallbackGeneration, order int64) (bool, error) {
	source := live.Projection.Source
	if generation.Superseded || p.Bound && (!generation.Owned || !generation.CurrentRequest) || order <= generation.Committed ||
		live.AuthorityMode != "automatic" || live.AuthorityRevision != p.Authority ||
		source.ID != uuid.Nil && source.ID != p.SourceID || source.ConfigurationIdentity != "" && source.ConfigurationIdentity != p.Identity {
		return false, nil
	}
	if selection.RecoveryVersion != 0 && (selection.RecoveryDependencies.Scope.ProviderSourceID != p.SourceID ||
		selection.RecoveryDependencies.Scope.ConfigurationIdentity != p.Identity ||
		live.GroupRevision != "" && selection.RecoveryGroupRevision != live.GroupRevision) {
		return false, nil
	}
	if inputErr != nil {
		return currentArtistInputIncomplete(inputErr), nil
	}
	if source.ID == uuid.Nil || source.ConfigurationIdentity == "" || !slices.Equal(selection.ReleaseIDs, live.Witness.ReleaseIDs) {
		return false, nil
	}
	if selection.RecoveryVersion != 0 {
		if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *selection.RecoveryDependencies); err != nil {
			if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

// finishArtistCalculation runs inside the publication transaction after the
// input locks. Only failures before commitCurrentMatchingResult can reroute.
func (repository *SetupManagerRepository) finishArtistCalculation(
	ctx context.Context, tx bun.Tx, edition *editionAttempt, runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim,
	start CurrentArtistCalculationStart, result CurrentArtistCalculationResult, live CurrentArtistCalculationInput, inputErr error,
	observation *artistDecisionObservation,
) (bool, error) {
	pub := start.Publication
	delivery := pub.Delivery
	if pub.Client == nil || pub.Rebuild == nil || delivery.Attempt != attempt || delivery.Claim != claim ||
		delivery.GroupID != start.GroupID || delivery.RecoveryVersion != result.RecoveryVersion ||
		!slices.Equal(delivery.ReleaseIDs, result.ReleaseIDs) {
		return false, errors.New("invalid artist calculation delivery")
	}
	if err := lockArtistDecisionAuthority(ctx, tx, &live, inputErr); err != nil {
		return false, err
	}
	generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, start.GroupID)
	if err != nil {
		return false, err
	}
	kind := (CurrentArtistCalculationJobArgs{}).Kind()
	op, err := repository.lockCurrentMatchingPublicationDelivery(ctx, tx, runID, attempt, jobID, claim, kind)
	if err != nil || op == nil {
		return false, err
	}
	route, err := observeCurrentArtistRoute(ctx, tx, runID, currentArtistDispatch{
		JobID: jobID, RiverAttempt: claim.RiverAttempt, Attempt: attempt, Claim: &claim,
	}, kind)
	if err != nil || route == nil {
		return false, err
	}
	phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
	if err != nil {
		return false, err
	}
	if phase.Name != MatchingAcquisitionCurrentArtistCalculation || phase.Revision != delivery.Revision ||
		phase.Generation != delivery.Generation || phase.GroupID != delivery.GroupID {
		return false, nil
	}
	selection, err := phase.selection(false)
	if err != nil {
		return false, err
	}
	if selection.RecoveryVersion != delivery.RecoveryVersion || !slices.Equal(selection.ReleaseIDs, delivery.ReleaseIDs) {
		return false, errors.New("artist calculation selection mismatch")
	}
	route.cursor = currentMatchingCursor{phase: phase.Name, revision: phase.Revision}
	route.retryWake = false
	route.decision, err = phase.pendingDecision(runID, attempt, selection)
	if err != nil {
		return false, err
	}
	resuming := route.decision != nil
	if resuming {
		if result.Scored != nil || delivery.PendingOrder != start.Order || route.decision.Order != start.Order {
			return false, errors.New("artist calculation resume mismatch")
		}
	} else if delivery.PendingOrder != 0 {
		return false, errors.New("missing pending artist decision")
	} else if result.Scored != nil {
		if !result.Scored.valid() || len(selection.ReleaseIDs) == 0 || !result.Scored.matches(start.CurrentArtistCalculationInput, result) {
			return false, errors.New("invalid artist score decision")
		}
		if _, err := artistPublication(start.CurrentArtistCalculationInput, start.Order, result); err != nil {
			return false, err
		}
		route.decision = &pendingArtistDecision{
			ArtistScoreDecision: *result.Scored, Version: 1, RunID: runID, GroupID: phase.GroupID,
			Attempt: attempt, Order: start.Order, Generation: phase.Generation, Revision: phase.Revision,
			Authority: start.AuthorityRevision, RecoveryVersion: selection.RecoveryVersion,
		}
	}
	authorized, err := phase.authorized(ctx, tx, live, inputErr, selection, generation, start.Order)
	if err != nil {
		return false, err
	}
	if !resuming && (start.AuthorityRevision != phase.Authority || start.Projection.Source.ID != phase.SourceID ||
		start.Projection.Source.ConfigurationIdentity != phase.Identity) {
		authorized = false
	}
	if authorized {
		if err := lockCurrentMatchingPublicationResult(ctx, tx, phase.GroupID, phase.Authority); err != nil {
			if !errors.Is(err, ErrIncomingMatchConflict) {
				return false, err
			}
			authorized = false
		}
	}
	if !authorized || currentArtistTargetStale(inputErr) {
		if generation.Owned && errors.Is(inputErr, errArtistIdentificationChanged) {
			if err := followUpObsoleteMatchingDelivery(ctx, tx, runID); err != nil {
				return false, err
			}
		}
		*observation = artistDecisionObservation{artistInputReason(inputErr, live), "stale"}
		err := route.transition(ctx, tx, pub.Client, currentArtistTransition{state: "succeeded"}, time.Now().UTC())
		return err == nil, err
	}
	wait, err := phase.calculationWait()
	if err != nil {
		return false, err
	}
	redirect := func(reason string, origin artistReconsideration, discard bool, cause error) (bool, error) {
		now := time.Now().UTC()
		next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, origin, cause)
		next.discard = discard
		*observation = artistDecisionObservation{reason, "park"}
		if discard {
			observation.decision = "redispatch"
		}
		if next.job == nil {
			observation.decision = "failed"
		}
		err := route.transition(ctx, tx, pub.Client, next, now)
		return err == nil, err
	}
	if inputErr != nil {
		origin := artistPreScore
		if route.decision == nil {
			origin = artistDispatch
		}
		return redirect(artistInputReason(inputErr, live), origin, false, inputErr)
	}
	d := route.decision
	*observation = artistDecisionObservation{"no_score", "publish"}
	if d != nil {
		rebuilt, key, err := pub.Rebuild(ctx, live, selection.RecoveryVersion, d.ArtistScoreDecision)
		if err != nil {
			return false, err
		}
		if key == "" {
			return redirect("indeterminate", artistDispatch, false, nil)
		}
		if !validSHA256(key) {
			return false, errors.New("invalid live artist score projection")
		}
		if key != d.Key {
			// Classify for the durable diagnostic now. Emit the comparison
			// with the execution stamp only after the transaction commits.
			cause := deliverydiagnostic.InputChange(context.Background(), ErrCurrentArtistCalculationInputsChanged,
				"automatic_score_projection", d.Key != "", key != "", d.Key != key)
			return redirect("inputs_changed", artistPostScore, true, cause)
		}
		if rebuilt.RecoveryVersion != selection.RecoveryVersion || !d.matches(live, rebuilt) {
			return false, errors.New("rebuilt artist decision mismatch")
		}
		result = rebuilt
		*observation = artistDecisionObservation{"score_current", "publish"}
		if resuming {
			observation.decision = "reuse"
		} else if start.Witness.TargetSHA256 != live.Witness.TargetSHA256 || start.Witness.EffectiveGraphSHA256 != live.Witness.EffectiveGraphSHA256 {
			observation.decision = "rematerialize"
		}
	} else if len(selection.ReleaseIDs) != 0 {
		return redirect("indeterminate", artistDispatch, false, nil)
	} else if !live.Witness.ConfirmedEmpty() || start.Witness.TargetSHA256 != live.Witness.TargetSHA256 || start.Witness.EffectiveGraphSHA256 != live.Witness.EffectiveGraphSHA256 {
		return redirect("projection_changed", artistDispatch, true, nil)
	}
	publication, err := artistPublication(live, start.Order, result)
	if err != nil {
		return false, err
	}
	if d != nil {
		publication.artistScoreKey, publication.artistResumed = d.Key, resuming
	}
	err = repository.commitCurrentMatchingResult(ctx, tx, edition, op, jobID, claim, publication)
	return err == nil, err
}
