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
	"github.com/uptrace/bun"
)

// MatchingLayoutTarget is one frozen automatic layout target in calculator
// input form. It is evidence for calculation, not an apply authorization.
type MatchingLayoutTarget struct {
	Evidence  json.RawMessage
	Captures  []IncomingGroupingCapture
	Threshold float64
}

// CaptureMatchingLayoutTarget freezes one automatic group's current layout
// target in a short read-committed transaction. Calculation happens outside
// that transaction; the eventual apply rechecks this exact evidence.
func (repository *IncomingMatchCandidateRepository) CaptureMatchingLayoutTarget(ctx context.Context, groupID uuid.UUID) (MatchingLayoutTarget, error) {
	if repository == nil || repository.db == nil {
		return MatchingLayoutTarget{}, errors.New("matching layout target capture is unavailable")
	}
	var target MatchingLayoutTarget
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		target.Evidence, target.Captures, target.Threshold, err = CaptureMatchingLayoutTargetTx(ctx, tx, groupID)
		if errors.Is(err, ErrIncomingMatchingTargetInactive) {
			target, err = lateCatalogTarget(ctx, tx, groupID, uuid.Nil, "musicbrainz", true)
		}
		return err
	})
	if err != nil {
		return MatchingLayoutTarget{}, err
	}
	return target, nil
}

func applyAutomaticLocalFallbackTx(ctx context.Context, tx bun.Tx, operationID uuid.UUID, decision automaticLocalFallbackOperationSnapshot, preview MatchingLocalPreview, captures []IncomingGroupingCapture, bindings matchingBindingChanges) (uuid.UUID, uuid.UUID, matchingLocalRecheckSnapshot, error) {
	if operationID == uuid.Nil || len(captures) == 0 {
		return uuid.Nil, uuid.Nil, matchingLocalRecheckSnapshot{}, ErrIncomingMatchConflict
	}
	localReleaseID, sources, err := materializeAutomaticMatchingLocalTx(ctx, tx, preview, bindings)
	if err != nil {
		return uuid.Nil, uuid.Nil, matchingLocalRecheckSnapshot{}, err
	}
	incumbent, recheckID, err := captureAutomaticLocalSourcesTx(ctx, tx, matchingLocalRecheckAdmission{
		ApplyDecision: decision, OperationID: operationID, ProviderReleaseID: preview.ProviderReleaseID, LocalReleaseID: localReleaseID,
		Captures: captures, Sources: sources,
	})
	return localReleaseID, recheckID, incumbent, err
}

// AutomaticLocalFallbackCommit is one calculated Local layout and the
// exact outage/generation evidence observed before calculation. LayoutTarget is
// the frozen target used by the calculator; this transaction rechecks it against
// current sources, threshold, corrections and catalog evidence instead of
// trusting the caller's captures.
type AutomaticLocalFallbackCommit struct {
	Changes                   *LocalEditionChanges
	GroupID                   uuid.UUID
	OutageRunID               uuid.UUID
	ObservedRequestGeneration int64
	ProviderReleaseID         uuid.UUID
	Assignments               []MatchingLocalAssignment
	LayoutTarget              json.RawMessage
	HeaderDigest              string
	ReleaseIDs                []uuid.UUID
	LayoutDigest              string

	// Set only by catalog selection after proving the acknowledged outage miss.
	lateOutage bool
}

// AutomaticLocalFallbackResult distinguishes a first application from an exact
// replay of the same committed apply operation.
type AutomaticLocalFallbackResult struct {
	Applied        bool
	Replayed       bool
	LocalReleaseID uuid.UUID
	RecheckID      uuid.UUID
}

// ApplyAutomaticLocalFallback commits one automatic Local layout under
// output, source and catalog fences. It rechecks the frozen layout target, requires the exact
// pending generation to still belong to the classified MusicBrainz outage, and
// only then materializes assignments and the durable source veto. The observed
// generation and the source veto are committed atomically.
//
// A repeat delivery is accepted only when it exactly replays the same committed
// operation (same group, outage run, observed generation, provider release,
// assignments and layout target). Any other existing recheck for the group, any
// stale evidence, and any already-acknowledged non-replay generation return
// ErrIncomingMatchConflict without acknowledging anything.
//
// Assignments are per ready member, not per capture. A member backed by several
// captures still produces one preview source with all media variants, while
// captureAutomaticLocalSourcesTx expands every current capture into its own
// immutable source witness.
func (repository *IncomingMatchCandidateRepository) ApplyAutomaticLocalFallback(
	ctx context.Context, commit AutomaticLocalFallbackCommit,
) (AutomaticLocalFallbackResult, error) {
	if repository == nil || repository.db == nil {
		return AutomaticLocalFallbackResult{}, errors.New("automatic Local fallback commit is unavailable")
	}
	if err := commit.validate(); err != nil {
		return AutomaticLocalFallbackResult{}, err
	}
	var result AutomaticLocalFallbackResult
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return repository.applyLocalCatalogTx(ctx, tx, commit, automaticLocalFallbackGeneration{}, &result)
	})
	if err != nil {
		return AutomaticLocalFallbackResult{}, err
	}
	return result, nil
}

// Normal catalog selection supplies the locked generation. The dedicated
// outage continuation must prove its own generation before it can apply.
func (repository *IncomingMatchCandidateRepository) applyLocalCatalogTx(ctx context.Context, tx bun.Tx,
	commit AutomaticLocalFallbackCommit, generation automaticLocalFallbackGeneration, result *AutomaticLocalFallbackResult,
) error {
	if commit.lateOutage && commit.OutageRunID == uuid.Nil {
		return ErrIncomingMatchConflict
	}
	groupRevision, authorityRevision, err := automaticLocalFallbackTargetRevisions(commit.LayoutTarget)
	if err != nil {
		return err
	}
	intent, err := canonicalMatchingLocalIntent(MatchingLocalIntent{
		ProviderReleaseID:         commit.ProviderReleaseID,
		ExpectedGroupRevision:     groupRevision,
		ExpectedAuthorityRevision: authorityRevision,
		Assignments:               append([]MatchingLocalAssignment(nil), commit.Assignments...),
	})
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: intent is invalid: %w", err)
	}
	decisionDigest, err := automaticLocalFallbackDecisionDigest(commit.LayoutTarget, intent.ProviderReleaseID, intent.Assignments)
	if err != nil {
		return err
	}
	digest, err := digestCurrentArtistValues("matching:catalog:local", []string{commit.OutageRunID.String(), decisionDigest})
	if err != nil {
		return err
	}
	if commit.OutageRunID != uuid.Nil {
		// Exact replay remains possible after the recheck and operation history
		// are gone. A concurrent winner is checked again after taking the lock.
		replay := func() (bool, error) {
			receipt, err := readCatalogApplyReceipt(ctx, tx, commit.GroupID, commit.ObservedRequestGeneration)
			if err != nil || receipt.Generation == 0 {
				return false, err
			}
			if receipt.Code != "local" || receipt.Digest != digest || receipt.LocalReleaseID == uuid.Nil || receipt.RecheckID == uuid.Nil {
				return false, ErrIncomingMatchConflict
			}
			*result = AutomaticLocalFallbackResult{Replayed: true, LocalReleaseID: receipt.LocalReleaseID, RecheckID: receipt.RecheckID}
			return true, nil
		}
		if done, err := replay(); done || err != nil {
			return err
		}
		generation, err = lockAutomaticLocalFallbackEvidence(ctx, tx, "apply automatic Local fallback",
			commit.GroupID, commit.OutageRunID, commit.ObservedRequestGeneration)
		if err != nil {
			return err
		}
		if done, err := replay(); done || err != nil {
			return err
		}
	}
	var active bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_local_recheck
		WHERE state IN ('waiting','publishing') AND incumbent_snapshot->'apply_decision'->>'group_id'=?)`,
		commit.GroupID.String()).Scan(ctx, &active); err != nil {
		return err
	}
	if active {
		return ErrIncomingMatchConflict
	}
	if commit.OutageRunID != uuid.Nil {
		acknowledged := generation.ReconciledGeneration == commit.ObservedRequestGeneration
		if acknowledged != commit.lateOutage {
			return fmt.Errorf("apply automatic Local fallback: acknowledgement changed: %w", ErrIncomingMatchConflict)
		}
	}
	activity, err := ReadIncomingMembershipActivity(ctx, tx, commit.GroupID)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: read target activity: %w", err)
	}
	captures, err := RecheckMatchingLayoutTargetTx(ctx, tx, commit.GroupID, commit.LayoutTarget)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: recheck layout target: %w", err)
	}
	if err := requireAutomaticLocalFallbackActiveMembers(activity, matchingCaptureMembers(captures)); err != nil {
		return fmt.Errorf("apply automatic Local fallback: %w", err)
	}
	if err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, commit.HeaderDigest, commit.ReleaseIDs, commit.LayoutDigest); err != nil {
		return err
	}
	if commit.OutageRunID != uuid.Nil && !commit.lateOutage {
		if err := generation.consumeOutageChanges(ctx, tx, commit.GroupID, commit.Changes); err != nil {
			return err
		}
	}
	preview, err := previewMatchingLocalTx(ctx, tx, commit.GroupID, intent, false)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: validate layout preview: %w", err)
	}
	if preview.GroupRevision != groupRevision || preview.AuthorityRevision != authorityRevision ||
		preview.ProviderReleaseID != commit.ProviderReleaseID || preview.PreviewDigest == "" ||
		len(preview.Sources) != len(preview.Assignments)+len(preview.OmittedFileMemberIDs) {
		return fmt.Errorf("apply automatic Local fallback: preview evidence changed: %w", ErrIncomingMatchConflict)
	}
	// Freeze only assigned sources for recheck and publication. The full
	// target above remains the freshness witness and command identity.
	if len(preview.OmittedFileMemberIDs) > 0 {
		captures = assignedLocalCaptures(captures, intent.Assignments)
	}
	operationID := uuid.New()
	decision := automaticLocalFallbackOperationSnapshot{
		SchemaVersion:             1,
		GroupID:                   commit.GroupID,
		OutageRunID:               commit.OutageRunID,
		ObservedRequestGeneration: commit.ObservedRequestGeneration,
		ProviderReleaseID:         commit.ProviderReleaseID,
		DecisionDigest:            decisionDigest,
	}
	snapshot, err := json.Marshal(decision)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: encode operation snapshot: %w", err)
	}
	snapshot, err = canonicalMatchingJSON(snapshot)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: canonicalize operation snapshot: %w", err)
	}
	if _, err := tx.NewRaw(operationWriteSQL(`INSERT INTO operation (id,kind,state,stage,input_snapshot,finished_at) VALUES (?, 'matching_evaluation_v1','succeeded','local_fallback_applied',?::jsonb,now())`), operationID, string(snapshot)).Exec(ctx); err != nil {
		return fmt.Errorf("apply automatic Local fallback: create apply operation: %w", err)
	}
	bindings := make(matchingBindingChanges)
	localReleaseID, recheckID, incumbent, err := applyAutomaticLocalFallbackTx(ctx, tx, operationID, decision, preview, captures, bindings)
	if err != nil {
		return fmt.Errorf("apply automatic Local fallback: materialize layout and source veto: %w", err)
	}
	if len(preview.OmittedFileMemberIDs) > 0 {
		if err := reserveMatchingRemainder(ctx, tx, commit.GroupID, preview.OmittedFileMemberIDs); err != nil {
			return err
		}
	}
	if recheckID != uuid.Nil {
		var due time.Time
		if err := tx.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck WHERE id=?`, recheckID).Scan(ctx, &due); err != nil {
			return fmt.Errorf("read new Local recheck due: %w", err)
		}
		if err := enqueueMatchingLocalRecheckDueTx(ctx, tx, repository.riverInserter, recheckID, due); err != nil {
			return err
		}
	}
	if err := enqueueLibraryReleaseArtworkTx(ctx, tx, repository.riverInserter, localReleaseID); err != nil {
		return err
	}
	if err := repository.requestLocalAutoAlbumPublication(ctx, tx, operationID, commit, generation, incumbent, decisionDigest); err != nil {
		return fmt.Errorf("apply automatic Local fallback: request automatic album publication: %w", err)
	}
	positions := make([]uuid.UUID, 0, len(incumbent.Sources))
	var addedTracks []uuid.UUID
	for _, source := range incumbent.Sources {
		positions = append(positions, source.ReleaseTrackID)
		if source.TrackSourceInserted {
			addedTracks = append(addedTracks, source.LocalTrackID)
		}
	}
	if err := bindings.requestWithSources(ctx, tx, positions, addedTracks); err != nil {
		return err
	}
	// Keep the admitted MB run in the scan lineage even if its response
	// arrives after ACK. The Local publication then belongs to that run.
	var parent uuid.UUID
	if err := tx.NewRaw(`SELECT COALESCE((SELECT run_id FROM scan_pipeline_match_admission
		WHERE group_id=? AND generation=?),?::uuid)`, commit.GroupID, commit.ObservedRequestGeneration, uuid.Nil).Scan(ctx, &parent); err != nil {
		return err
	}
	// A manual N+1 ACK has no run of its own. Preserve its disposition and
	// attribute late publication to the original outage if still tracked.
	if commit.lateOutage && parent == uuid.Nil {
		parent = commit.OutageRunID
	}
	if parent != uuid.Nil && (commit.OutageRunID == uuid.Nil || commit.lateOutage) {
		if err := recordScanPipelinePublication(ctx, tx, parent, operationID); err != nil {
			return err
		}
	} else if err := recordScanPipelineMatchingAdmission(ctx, tx, commit.GroupID, commit.ObservedRequestGeneration, operationID); err != nil {
		return err
	}
	if commit.OutageRunID != uuid.Nil && !commit.lateOutage {
		if err := NewSourceInventoryRepository(repository.db).AcknowledgeCurrentRequestWith(ctx, tx, commit.GroupID, commit.ObservedRequestGeneration); err != nil {
			return fmt.Errorf("apply automatic Local fallback: acknowledge observed request: %w", err)
		}
	}
	if err := markCatalogApplied(ctx, tx, commit.GroupID, incumbent.catalogReceipt(recheckID, digest)); err != nil {
		return err
	}
	*result = AutomaticLocalFallbackResult{Applied: true, LocalReleaseID: localReleaseID, RecheckID: recheckID}
	return nil
}

func (incumbent matchingLocalRecheckSnapshot) catalogReceipt(recheckID uuid.UUID, digest string) catalogApplyReceipt {
	applied := make(map[domain.MediaVariantID]catalogPosition)
	for _, source := range incumbent.Sources {
		applied[*source.Capture.VariantID] = catalogPosition{source.ReleaseTrackID, source.ProviderTrackID}
	}
	return catalogApplyReceipt{
		Positions: applied, ProviderReleaseID: incumbent.ProviderReleaseID,
		OperationID: incumbent.LocalApplyOperationID, Generation: incumbent.ApplyDecision.ObservedRequestGeneration,
		Code: "local", Digest: digest, LocalReleaseID: incumbent.LocalReleaseID, RecheckID: recheckID,
	}
}

// Filter in place, retaining every location of each assigned member.
func assignedLocalCaptures(captures []IncomingGroupingCapture, assignments []MatchingLocalAssignment) []IncomingGroupingCapture {
	assigned := make(map[domain.MediaVariantID]bool, len(assignments))
	for _, assignment := range assignments {
		assigned[assignment.FileMemberID] = true
	}
	return slices.DeleteFunc(captures, func(c IncomingGroupingCapture) bool {
		return c.VariantID == nil || !assigned[*c.VariantID]
	})
}

func (commit AutomaticLocalFallbackCommit) validate() error {
	if commit.GroupID == uuid.Nil || commit.OutageRunID == uuid.Nil || commit.ObservedRequestGeneration < 1 ||
		commit.ProviderReleaseID == uuid.Nil || len(commit.Assignments) == 0 || len(commit.LayoutTarget) == 0 ||
		commit.HeaderDigest == "" || !slices.Contains(commit.ReleaseIDs, commit.ProviderReleaseID) || commit.LayoutDigest == "" {
		return errors.New("automatic Local fallback commit is incomplete")
	}
	return nil
}

type automaticLocalFallbackGeneration struct {
	HasLocalChanges      bool       `bun:"has_local_changes"`
	HighWater            int64      `bun:"high_water"`
	RequestedGeneration  int64      `bun:"requested_generation"`
	ReconciledGeneration int64      `bun:"reconciled_generation"`
	CurrentRunID         *uuid.UUID `bun:"current_run_id"`
}

// lockAutomaticLocalFallbackGeneration requires the exact observed request to
// still be current. A concurrent later request is not silently absorbed.
func lockAutomaticLocalFallbackGeneration(ctx context.Context, tx bun.Tx, operation string, groupID uuid.UUID, observedGeneration int64) (automaticLocalFallbackGeneration, error) {
	var generation automaticLocalFallbackGeneration
	if err := tx.NewRaw(`SELECT high_water,requested_generation,reconciled_generation,current_run_id, pending_local_editions<>'{}'::jsonb AS has_local_changes
		FROM incoming_matching_generation WHERE group_id=? FOR UPDATE`, groupID).Scan(ctx, &generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return generation, fmt.Errorf("%s: request generation is missing: %w", operation, ErrIncomingMatchConflict)
		}
		return generation, fmt.Errorf("%s: read request generation: %w", operation, err)
	}
	if generation.RequestedGeneration != observedGeneration || generation.ReconciledGeneration > generation.RequestedGeneration {
		return generation, fmt.Errorf("%s: observed request generation changed: %w", operation, ErrIncomingMatchConflict)
	}
	return generation, nil
}

type automaticLocalFallbackOperationSnapshot struct {
	SchemaVersion             int       `json:"schema_version"`
	GroupID                   uuid.UUID `json:"group_id"`
	OutageRunID               uuid.UUID `json:"outage_run_id"`
	ObservedRequestGeneration int64     `json:"observed_request_generation"`
	ProviderReleaseID         uuid.UUID `json:"provider_release_id"`
	DecisionDigest            string    `json:"decision_digest"`
}

func automaticLocalFallbackTargetRevisions(layoutTarget json.RawMessage) (string, int64, error) {
	canonical, err := canonicalMatchingJSON(layoutTarget)
	if err != nil {
		return "", 0, fmt.Errorf("apply automatic Local fallback: canonicalize layout target: %w", err)
	}
	var evidence matchingLayoutTargetEvidence
	if err := json.Unmarshal(canonical, &evidence); err != nil ||
		evidence.SchemaVersion != matchingLayoutTargetEvidenceVersion ||
		evidence.Target.GroupRevision == "" || evidence.Target.AuthorityRevision < 0 {
		return "", 0, fmt.Errorf("apply automatic Local fallback: layout target is invalid: %w", ErrIncomingMatchConflict)
	}
	revision := evidence.Target.ActiveGroupRevision
	if revision == "" {
		revision = evidence.Target.GroupRevision
	}
	return revision, evidence.Target.AuthorityRevision, nil
}

func automaticLocalFallbackDecisionDigest(layoutTarget json.RawMessage, providerReleaseID uuid.UUID, assignments []MatchingLocalAssignment) (string, error) {
	canonicalTarget, err := canonicalMatchingJSON(layoutTarget)
	if err != nil {
		return "", fmt.Errorf("apply automatic Local fallback: canonicalize layout target: %w", err)
	}
	encodedAssignments, err := json.Marshal(assignments)
	if err != nil {
		return "", fmt.Errorf("apply automatic Local fallback: encode assignments: %w", err)
	}
	canonicalAssignments, err := canonicalMatchingJSON(encodedAssignments)
	if err != nil {
		return "", fmt.Errorf("apply automatic Local fallback: canonicalize assignments: %w", err)
	}
	payload, err := json.Marshal(struct {
		LayoutTarget      json.RawMessage `json:"layout_target"`
		ProviderReleaseID uuid.UUID       `json:"provider_release_id"`
		Assignments       json.RawMessage `json:"assignments"`
	}{canonicalTarget, providerReleaseID, canonicalAssignments})
	if err != nil {
		return "", fmt.Errorf("apply automatic Local fallback: encode decision identity: %w", err)
	}
	canonical, err := canonicalMatchingJSON(payload)
	if err != nil {
		return "", fmt.Errorf("apply automatic Local fallback: canonicalize decision identity: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

type matchingLocalRecheckAdmission struct {
	ApplyDecision     automaticLocalFallbackOperationSnapshot
	OperationID       uuid.UUID
	ProviderReleaseID uuid.UUID
	LocalReleaseID    uuid.UUID
	// Captures are the exact current incoming grouping captures that backed the
	// layout. They are re-read below and only the authoritative persisted values
	// are written to the snapshot.
	Captures []IncomingGroupingCapture
	// Sources identifies the exact materialized association and library
	// position for every (file member, media variant) pair.
	Sources []matchingLocalMaterializedSource
}

// matchingLocalRecheckSnapshot is the immutable version-1 incumbent evidence.
// It is a witness, not editable recheck progress: the migration guard rejects
// any later change to this column.
type matchingLocalRecheckSnapshot struct {
	ApplyDecision         automaticLocalFallbackOperationSnapshot `json:"apply_decision"`
	Version               int                                     `json:"version"`
	LocalApplyOperationID uuid.UUID                               `json:"local_apply_operation_id"`
	ProviderReleaseID     uuid.UUID                               `json:"provider_release_id"`
	LocalReleaseID        uuid.UUID                               `json:"local_release_id"`
	Sources               []matchingLocalRecheckSnapshotSource    `json:"sources"`
}

// matchingLocalRecheckSnapshotSource pins one exact physical capture to the
// association the automatic layout materialized. Several captures may share a
// media variant and therefore the same track_source row; each capture still
// gets its own immutable entry.
type matchingLocalRecheckSnapshotSource struct {
	WorkID              uuid.UUID               `json:"work_id"`
	SourceLocationID    uuid.UUID               `json:"source_location_id"`
	SourceRootID        uuid.UUID               `json:"source_root_id"`
	MediaVariantID      domain.MediaVariantID   `json:"media_variant_id"`
	ProviderTrackID     uuid.UUID               `json:"provider_track_id"`
	ReleaseTrackID      uuid.UUID               `json:"release_track_id"`
	LocalTrackID        uuid.UUID               `json:"local_track_id"`
	TrackSourceID       uuid.UUID               `json:"track_source_id"`
	TrackSourceSelected bool                    `json:"track_source_selected"`
	TrackSourceInserted bool                    `json:"track_source_inserted"`
	TrackSourceMetadata *uuid.UUID              `json:"track_source_metadata_result_id"`
	Capture             IncomingGroupingCapture `json:"capture"`
	TagEncoding         json.RawMessage         `json:"tag_encoding"`
}

type matchingLocalRecheckCaptureIdentity struct {
	VariantID      domain.MediaVariantID
	WorkID         uuid.UUID
	RootID         uuid.UUID
	LocationID     uuid.UUID
	MediaVariantID domain.MediaVariantID
}

type matchingLocalRecheckSourceIdentity struct {
	FileMemberID   domain.MediaVariantID
	MediaVariantID domain.MediaVariantID
}

type matchingLocalRecheckValidatedSource struct {
	providerTrackID uuid.UUID
	releaseTrackID  uuid.UUID
	localTrackID    uuid.UUID
	trackSourceID   uuid.UUID
	selected        bool
	inserted        bool
	metadataResult  *uuid.UUID
}

type matchingLocalRecheckChild struct {
	workID           uuid.UUID
	sourceLocationID uuid.UUID
	sourceRootID     uuid.UUID
	mediaVariantID   domain.MediaVariantID
	unlinkTarget     string
}

// Capture the same physical sources for every automatic Local publication.
// Only recovery from an outage needs durable source holds and a recheck job.
func captureAutomaticLocalSourcesTx(ctx context.Context, tx bun.Tx, input matchingLocalRecheckAdmission) (matchingLocalRecheckSnapshot, uuid.UUID, error) {
	if err := ctx.Err(); err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, err
	}
	if input.OperationID == uuid.Nil || input.ProviderReleaseID == uuid.Nil || input.LocalReleaseID == uuid.Nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, errors.New("create Local recheck: operation and release identities are required")
	}
	if len(input.Captures) == 0 || len(input.Sources) == 0 {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, errors.New("create Local recheck: sources and captures are required")
	}

	sourceByKey := make(map[matchingLocalRecheckSourceIdentity]matchingLocalMaterializedSource, len(input.Sources))
	var variantIDs []domain.MediaVariantID
	for _, source := range input.Sources {
		if source.ProviderTrackID == uuid.Nil ||
			source.LocalTrackID == uuid.Nil || source.ReleaseTrackID == uuid.Nil || source.TrackSourceID == uuid.Nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, errors.New("create Local recheck: materialized source identity is invalid")
		}
		key := matchingLocalRecheckSourceIdentity{FileMemberID: source.FileMemberID, MediaVariantID: source.MediaVariantID}
		if _, exists := sourceByKey[key]; exists {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, errors.New("create Local recheck: materialized sources are ambiguous")
		}
		sourceByKey[key] = source
		variantIDs = append(variantIDs, source.MediaVariantID)
	}
	if err := validateMatchingLocalRecheckHoldVariants(ctx, tx, variantIDs); err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, err
	}

	locationIDs := make([]uuid.UUID, 0, len(input.Captures))
	seenLocations := make(map[uuid.UUID]bool, len(input.Captures))
	requested := make(map[matchingLocalRecheckCaptureIdentity]IncomingGroupingCapture, len(input.Captures))
	for _, capture := range input.Captures {
		identity, ok := matchingLocalRecheckCaptureIdentityOf(capture)
		if !ok {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: capture identity is incomplete: %w", ErrIncomingMatchConflict)
		}
		if _, exists := requested[identity]; exists {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: capture scope is ambiguous: %w", ErrIncomingMatchConflict)
		}
		requested[identity] = capture
		if !seenLocations[capture.LocationID] {
			seenLocations[capture.LocationID] = true
			locationIDs = append(locationIDs, capture.LocationID)
		}
	}

	loaded, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locationIDs)
	if err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: read current captures: %w", err)
	}
	if len(loaded) == 0 {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: current capture scope is empty: %w", ErrIncomingMatchConflict)
	}
	authoritative := make(map[matchingLocalRecheckCaptureIdentity]IncomingGroupingCapture, len(loaded))
	for _, capture := range loaded {
		identity, ok := matchingLocalRecheckCaptureIdentityOf(capture)
		if !ok {
			continue
		}
		if _, exists := authoritative[identity]; exists {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: current capture scope is ambiguous: %w", ErrIncomingMatchConflict)
		}
		authoritative[identity] = capture
	}
	if err := validateMatchingLocalRecheckReleaseBinding(ctx, tx, input.ProviderReleaseID, input.LocalReleaseID); err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, err
	}
	validatedSources := make(map[matchingLocalRecheckSourceIdentity]matchingLocalRecheckValidatedSource, len(sourceByKey))
	for key, source := range sourceByKey {
		validated, err := validateMatchingLocalRecheckSourceBinding(ctx, tx, input.ProviderReleaseID, input.LocalReleaseID, source)
		if err != nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, err
		}
		validatedSources[key] = validated
	}

	usedSources := make(map[matchingLocalRecheckSourceIdentity]bool, len(sourceByKey))
	children := make([]matchingLocalRecheckChild, 0, len(input.Captures))
	snapshotSources := make([]matchingLocalRecheckSnapshotSource, 0, len(input.Captures))
	for _, expected := range input.Captures {
		identity, ok := matchingLocalRecheckCaptureIdentityOf(expected)
		if !ok {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: capture identity is incomplete: %w", ErrIncomingMatchConflict)
		}
		current, ok := authoritative[identity]
		if !ok || !matchingLocalRecheckCaptureEqual(expected, current) {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: current capture facts changed: %w", ErrIncomingMatchConflict)
		}
		sourceKey := matchingLocalRecheckSourceIdentity{
			FileMemberID:   *current.VariantID,
			MediaVariantID: *current.MediaVariantID,
		}
		validated, ok := validatedSources[sourceKey]
		if !ok {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: capture has no materialized source: %w", ErrIncomingMatchConflict)
		}
		usedSources[sourceKey] = true

		unlinkTarget, err := matchingLocalRecheckUnlinkTarget(current.ConfiguredPath, current.RelativePath)
		if err != nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: resolve unlink target: %w", err)
		}
		if unlinkTarget == "" {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, errors.New("create Local recheck: unlink target is empty")
		}
		owned, err := matchingLocalRecheckCleanupOwnerExists(ctx, tx, current.WorkID, current.LocationID, unlinkTarget)
		if err != nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: check cleanup owner: %w", err)
		}
		if owned {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: source is owned by cleanup: %w", ErrIncomingMatchConflict)
		}
		var completed bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM source_cleanup_completion
			WHERE work_id=? AND source_root_id=? AND source_location_id=? AND media_variant_id=?
		)`, current.WorkID, current.RootID, current.LocationID, *current.MediaVariantID).Scan(ctx, &completed); err != nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: check completed cleanup: %w", err)
		}
		if completed {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: source cleanup already completed: %w", ErrIncomingMatchConflict)
		}

		children = append(children, matchingLocalRecheckChild{
			workID:           current.WorkID,
			sourceLocationID: current.LocationID,
			sourceRootID:     current.RootID,
			mediaVariantID:   *current.MediaVariantID,
			unlinkTarget:     unlinkTarget,
		})
		snapshotSources = append(snapshotSources, matchingLocalRecheckSnapshotSource{
			WorkID:              current.WorkID,
			SourceLocationID:    current.LocationID,
			SourceRootID:        current.RootID,
			MediaVariantID:      *current.MediaVariantID,
			ProviderTrackID:     validated.providerTrackID,
			ReleaseTrackID:      validated.releaseTrackID,
			LocalTrackID:        validated.localTrackID,
			TrackSourceID:       validated.trackSourceID,
			TrackSourceSelected: validated.selected,
			TrackSourceInserted: validated.inserted,
			TrackSourceMetadata: validated.metadataResult,
			Capture:             current,
			TagEncoding:         append(json.RawMessage(nil), current.TagEncoding...),
		})
	}
	for key := range sourceByKey {
		if !usedSources[key] {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: materialized source has no current capture: %w", ErrIncomingMatchConflict)
		}
	}

	snapshot := matchingLocalRecheckSnapshot{
		ApplyDecision:         input.ApplyDecision,
		Version:               1,
		LocalApplyOperationID: input.OperationID,
		ProviderReleaseID:     input.ProviderReleaseID,
		LocalReleaseID:        input.LocalReleaseID,
		Sources:               snapshotSources,
	}
	if input.ApplyDecision.OutageRunID == uuid.Nil {
		return snapshot, uuid.Nil, nil
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: encode incumbent snapshot: %w", err)
	}
	recheckID := uuid.New()
	if _, err := tx.NewRaw(`INSERT INTO matching_local_recheck
		(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
		VALUES (?,?,'waiting',now(),?::jsonb)`, recheckID, input.OperationID, string(encoded)).Exec(ctx); err != nil {
		return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: insert incumbent: %w", err)
	}
	for _, child := range children {
		if _, err := tx.NewRaw(`INSERT INTO matching_local_recheck_source
			(recheck_id,work_id,source_location_id,source_root_id,media_variant_id,unlink_target)
			VALUES (?,?,?,?,?,?)`,
			recheckID, child.workID, child.sourceLocationID, child.sourceRootID, child.mediaVariantID, child.unlinkTarget).Exec(ctx); err != nil {
			return matchingLocalRecheckSnapshot{}, uuid.Nil, fmt.Errorf("create Local recheck: insert source hold: %w", err)
		}
	}
	return snapshot, recheckID, nil
}

// matching_local_recheck_source has no FK to media_variant. Check that the
// captured variants exist without adding a lock to the admission's source
// evidence and cleanup protections.
func validateMatchingLocalRecheckHoldVariants(ctx context.Context, tx bun.Tx, variantIDs []domain.MediaVariantID) error {
	distinct := make(map[domain.MediaVariantID]struct{}, len(variantIDs))
	for _, id := range variantIDs {
		distinct[id] = struct{}{}
	}
	var count int
	if err := tx.NewRaw(`SELECT count(*) FROM media_variant WHERE source_sha256 IN (?)`, bun.List(variantIDs)).Scan(ctx, &count); err != nil {
		return fmt.Errorf("create Local recheck: check hold variants: %w", err)
	}
	if count != len(distinct) {
		return fmt.Errorf("create Local recheck: hold variant disappeared: %w", ErrIncomingMatchConflict)
	}
	return nil
}

func validateMatchingLocalRecheckReleaseBinding(ctx context.Context, tx bun.Tx, providerReleaseID, localReleaseID uuid.UUID) error {
	var boundReleaseID uuid.UUID
	err := tx.NewRaw(`SELECT local_release_id FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`,
		localProviderID, providerReleaseID).Scan(ctx, &boundReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("create Local recheck: Local provider release binding is missing: %w", ErrIncomingMatchConflict)
	}
	if err != nil {
		return fmt.Errorf("create Local recheck: read Local provider release binding: %w", err)
	}
	if boundReleaseID != localReleaseID {
		return fmt.Errorf("create Local recheck: Local provider release binding changed: %w", ErrIncomingMatchConflict)
	}
	return nil
}

// validateMatchingLocalRecheckSourceBinding requires the exact Local provider
// tracks, library position and automatic association. It deliberately accepts a
// manual provider binding: manual Local edition creation must not hide the
// automatic association this recheck owns.
func validateMatchingLocalRecheckSourceBinding(ctx context.Context, tx bun.Tx, providerReleaseID, localReleaseID uuid.UUID, source matchingLocalMaterializedSource) (matchingLocalRecheckValidatedSource, error) {
	return readMatchingLocalRecheckSourceBinding(ctx, tx, providerReleaseID, localReleaseID, source, true)
}

func readMatchingLocalRecheckSourceBinding(ctx context.Context, tx bun.Tx, providerReleaseID, localReleaseID uuid.UUID, source matchingLocalMaterializedSource, locking bool) (matchingLocalRecheckValidatedSource, error) {
	result := matchingLocalRecheckValidatedSource{
		providerTrackID: source.ProviderTrackID,
		releaseTrackID:  source.ReleaseTrackID,
		localTrackID:    source.LocalTrackID,
		trackSourceID:   source.TrackSourceID,
		inserted:        source.Inserted,
	}
	var providerTrack struct {
		ReleaseID uuid.UUID `bun:"release_id"`
		Medium    int       `bun:"medium"`
		Position  int       `bun:"position"`
	}
	err := tx.NewRaw(`SELECT release_id,medium,position FROM provider_release_track
		WHERE provider_id=? AND id=? AND present IS TRUE`, localProviderID, source.ProviderTrackID).Scan(ctx, &providerTrack)
	if errors.Is(err, sql.ErrNoRows) {
		return result, fmt.Errorf("create Local recheck: chosen provider release track is missing: %w", ErrIncomingMatchConflict)
	}
	if err != nil {
		return result, fmt.Errorf("create Local recheck: read chosen provider release track: %w", err)
	}
	if providerTrack.ReleaseID != providerReleaseID {
		return result, fmt.Errorf("create Local recheck: chosen provider release track changed release: %w", ErrIncomingMatchConflict)
	}

	var boundTrackID uuid.UUID
	err = tx.NewRaw(`SELECT local_track_id FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`,
		localProviderID, source.ProviderTrackID).Scan(ctx, &boundTrackID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, fmt.Errorf("create Local recheck: Local provider track binding is missing: %w", ErrIncomingMatchConflict)
	}
	if err != nil {
		return result, fmt.Errorf("create Local recheck: read Local provider track binding: %w", err)
	}
	if boundTrackID != source.LocalTrackID {
		return result, fmt.Errorf("create Local recheck: Local provider track binding changed: %w", ErrIncomingMatchConflict)
	}

	var position struct {
		ReleaseID uuid.UUID `bun:"release_id"`
		TrackID   uuid.UUID `bun:"track_id"`
		Medium    int       `bun:"medium"`
		Position  int       `bun:"position"`
	}
	err = tx.NewRaw(`SELECT release_id,track_id,medium,position FROM release_track WHERE id=?`, source.ReleaseTrackID).Scan(ctx, &position)
	if errors.Is(err, sql.ErrNoRows) {
		return result, fmt.Errorf("create Local recheck: library position is missing: %w", ErrIncomingMatchConflict)
	}
	if err != nil {
		return result, fmt.Errorf("create Local recheck: read library position: %w", err)
	}
	if position.ReleaseID != localReleaseID || position.TrackID != source.LocalTrackID ||
		position.Medium != providerTrack.Medium || position.Position != providerTrack.Position {
		return result, fmt.Errorf("create Local recheck: library position changed: %w", ErrIncomingMatchConflict)
	}

	var association struct {
		TrackID                uuid.UUID             `bun:"track_id"`
		MediaVariantID         domain.MediaVariantID `bun:"media_variant_id"`
		Selected               bool                  `bun:"selected"`
		Compatible             bool                  `bun:"compatible"`
		DecisionMethod         string                `bun:"decision_method"`
		DecisionOrigin         *string               `bun:"decision_origin"`
		SourceMetadataResultID *uuid.UUID            `bun:"source_metadata_result_id"`
	}
	query := `SELECT track_id,media_variant_id,selected,compatible,decision_method,decision_origin,source_metadata_result_id
		FROM track_source WHERE id=?`
	if locking {
		query += ` FOR UPDATE`
	}
	err = tx.NewRaw(query, source.TrackSourceID).Scan(ctx, &association)
	if errors.Is(err, sql.ErrNoRows) {
		return result, fmt.Errorf("create Local recheck: track source association is missing: %w", ErrIncomingMatchConflict)
	}
	if err != nil {
		return result, fmt.Errorf("create Local recheck: read track source association: %w", err)
	}
	if association.TrackID != source.LocalTrackID || association.MediaVariantID != source.MediaVariantID ||
		!association.Compatible || association.DecisionMethod != "automatic" ||
		association.DecisionOrigin == nil || *association.DecisionOrigin != DecisionOriginLocalFallback {
		return result, fmt.Errorf("create Local recheck: track source association changed: %w", ErrIncomingMatchConflict)
	}
	result.selected = association.Selected
	if association.SourceMetadataResultID != nil {
		metadataResult := *association.SourceMetadataResultID
		result.metadataResult = &metadataResult
	}
	return result, nil
}

func matchingLocalRecheckCaptureIdentityOf(capture IncomingGroupingCapture) (matchingLocalRecheckCaptureIdentity, bool) {
	if !capture.Ready || capture.RootStale || capture.CaptureAnalysisID == nil ||
		*capture.CaptureAnalysisID == uuid.Nil || capture.VariantID == nil || capture.WorkID == uuid.Nil || capture.RootID == uuid.Nil ||
		capture.LocationID == uuid.Nil || capture.MediaVariantID == nil {
		return matchingLocalRecheckCaptureIdentity{}, false
	}
	return matchingLocalRecheckCaptureIdentity{
		VariantID:      *capture.VariantID,
		WorkID:         capture.WorkID,
		RootID:         capture.RootID,
		LocationID:     capture.LocationID,
		MediaVariantID: *capture.MediaVariantID,
	}, true
}

func matchingLocalRecheckCaptureEqual(left, right IncomingGroupingCapture) bool {
	if !fileversion.Same(left.SizeBytes, left.Mtime, right.SizeBytes, right.Mtime) {
		return false
	}
	left.Mtime = fileversion.NormalizeMTime(left.Mtime)
	right.Mtime = fileversion.NormalizeMTime(right.Mtime)
	leftJSON, err := json.Marshal(left)
	if err != nil {
		return false
	}
	rightJSON, err := json.Marshal(right)
	if err != nil {
		return false
	}
	return sameJSONValue(leftJSON, rightJSON) && matchingLocalRecheckJSONEqual(left.TagEncoding, right.TagEncoding)
}

func matchingLocalRecheckJSONEqual(left, right json.RawMessage) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == 0 && len(right) == 0
	}
	return sameJSONValue(left, right)
}
