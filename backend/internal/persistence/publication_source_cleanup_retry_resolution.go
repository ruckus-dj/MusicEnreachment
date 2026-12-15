package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// PublicationSourceCleanupNativeOutcome is the persistence-owned subset of a
// native remover result needed to settle a durable retry item.
type PublicationSourceCleanupNativeOutcome string

const (
	PublicationSourceCleanupNativeRemoved     PublicationSourceCleanupNativeOutcome = "removed"
	PublicationSourceCleanupNativeMissingLeaf PublicationSourceCleanupNativeOutcome = "missing_leaf"
	PublicationSourceCleanupNativeNotRemoved  PublicationSourceCleanupNativeOutcome = "not_removed"
	PublicationSourceCleanupNativeUnresolved  PublicationSourceCleanupNativeOutcome = "unresolved"
)

type PublicationSourceCleanupRetryResolutionOutcome string

// ErrPublicationSourceCleanupRetryNoMutationUnrecorded means the owning
// delivery must not publish owner return: a known no-op would then be
// indistinguishable from an ambiguous native start to a replacement.
// If the owner dies before this evidence is durable, the retained claim
// remains fenced; this path provides no automatic operator recovery.
var ErrPublicationSourceCleanupRetryNoMutationUnrecorded = errors.New("explicit source cleanup retry no-mutation evidence was not recorded")

const (
	PublicationSourceCleanupRetryResolutionBlocked          PublicationSourceCleanupRetryResolutionOutcome = "blocked"
	PublicationSourceCleanupRetryResolutionCompleted        PublicationSourceCleanupRetryResolutionOutcome = "completed"
	PublicationSourceCleanupRetryResolutionAlreadyCompleted PublicationSourceCleanupRetryResolutionOutcome = "already_completed"
)

type publicationSourceCleanupRetryResolutionProof struct {
	grant             SourceCleanupExplicitRetry
	oldGuard          PublicationSourceCleanupDeliveryGuard
	itemBinding       publicationSourceCleanupRetryItemBinding
	originalDone      bool
	originalUncertain bool
	effectiveKind     string
	riverAttemptedAt  *time.Time
}

// ResolvePublicationSourceCleanupRetryItem durably starts a one-shot item
// resolution before synchronously invoking the caller's native-removal callback.
// A start is never replayed. A definitive no-op is recorded without settling
// the item or changing the authority a replacement retry inherits.
func (repository *SetupManagerRepository) ResolvePublicationSourceCleanupRetryItem(
	ctx context.Context,
	guard PublicationSourceCleanupDeliveryGuard,
	itemID uuid.UUID,
	remove func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error),
) (PublicationSourceCleanupRetryResolutionOutcome, error) {
	blocked := PublicationSourceCleanupRetryResolutionBlocked
	if itemID == uuid.Nil || guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil {
		return blocked, fmt.Errorf("resolve explicit publication source cleanup retry item: valid item and delivery guard are required")
	}

	noMutationProof := publicationSourceCleanupRetryNoMutationProof{guard: guard, itemID: itemID}
	var ackOnly, originalDone bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		proof, existing, valid, err := repository.readPublicationSourceCleanupRetryResolutionProof(ctx, tx, guard, itemID, publicationSourceCleanupExplicitRetryAcknowledgementPhase)
		if err != nil || !valid {
			return err
		}
		if existing != nil {
			if existing.CompletedAt == nil || existing.ResolutionKind == nil || proof.effectiveKind != "" && *existing.ResolutionKind != proof.effectiveKind || *existing.ResolutionKind == "original_native_completed" && !proof.originalDone || !publicationSourceCleanupRetryResolutionMatches(*existing, proof.grant.ID, itemID, guard) {
				return nil
			}
			var frozen publicationSourceCleanupSnapshot
			if err := decodeStrictJSON(proof.itemBinding.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("resolve explicit publication source cleanup retry item: decode acknowledged source: %w", err)
			}
			kind := *existing.ResolutionKind
			if kind == "original_native_completed" {
				kind = "native_removed"
			}
			if err := recordSourceCleanupCompletion(ctx, tx, frozen, kind); err != nil {
				return err
			}
			var stillOwned bool
			args := []any{proof.grant.ID, itemID, guard.OperationID, guard.ApplicationAttempt,
				guard.RiverJobID, guard.ClaimUUID, existing.StartedAt, existing.CompletedAt, existing.ResolutionKind}
			args = append(args, cleanupRetryOwnerArguments(ctx, guard, proof.grant.ID)...)
			args = append(args, cleanupRetryJobArguments(guard, proof.riverAttemptedAt)...)
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM source_cleanup_explicit_retry_resolution
				WHERE retry_id=? AND item_id=? AND recovery_operation_id=? AND application_attempt=?
				AND river_job_id=? AND claim_uuid=? AND started_at=? AND completed_at=?
				AND resolution_kind=? AND no_mutation_at IS NULL AND `+cleanupRetryExecutingOwner+`
				AND `+cleanupRetryRunningJob+`)`, args...).Scan(ctx, &stillOwned); err != nil {
				return fmt.Errorf("recheck acknowledged explicit retry resolution: %w", err)
			}
			if !stillOwned {
				return errPublicationSourceCleanupRetryChanged
			}
			ackOnly = true
			return nil
		}
		originalDone = proof.originalDone
		if !originalDone {
			if remove == nil {
				return nil
			}
			// Validate with permission enabled before persisting a native start.
			nativeProof, existing, valid, err := repository.readPublicationSourceCleanupRetryResolutionProof(ctx, tx, guard, itemID, publicationSourceCleanupExplicitRetryPhase)
			if err != nil || !valid || existing != nil || nativeProof.grant.ID != proof.grant.ID || nativeProof.originalDone {
				return err
			}
			proof = nativeProof
		}
		noMutationProof.retryID = proof.grant.ID
		noMutationProof.acknowledgementKind = proof.effectiveKind
		args := []any{proof.grant.ID, itemID, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.ClaimUUID}
		args = append(args, cleanupRetryOwnerArguments(ctx, guard, proof.grant.ID)...)
		args = append(args, cleanupRetryJobArguments(guard, proof.riverAttemptedAt)...)
		args = append(args, cleanupRetryGrantArguments(proof.grant)...)
		args = append(args, proof.grant.ID, itemID, proof.oldGuard.OperationID, proof.itemBinding.OwnerUUID)
		if err := tx.NewRaw(`INSERT INTO source_cleanup_explicit_retry_resolution
			(retry_id,item_id,recovery_operation_id,application_attempt,river_job_id,claim_uuid,started_at)
			SELECT ?::uuid,?::uuid,?::uuid,?,?,?::uuid,clock_timestamp()
			WHERE `+cleanupRetryExecutingOwner+` AND `+cleanupRetryRunningJob+`
			AND EXISTS (SELECT 1 FROM source_cleanup_explicit_retry g WHERE `+cleanupRetryGrantIdentity+`)
			AND EXISTS (SELECT 1 FROM source_cleanup_explicit_retry_item
				WHERE retry_id=? AND item_id=? AND original_operation_id=? AND owner_uuid=?)
			ON CONFLICT (retry_id,item_id) DO NOTHING RETURNING started_at`, args...).Scan(ctx, &noMutationProof.startedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("resolve explicit publication source cleanup retry item: record start: %w", err)
		}
		return nil
	})
	start := noMutationProof.startedAt
	finishWithoutMutation := func(cause error) (PublicationSourceCleanupRetryResolutionOutcome, error) {
		if journalErr := noMutationProof.record(ctx, repository.db); journalErr != nil {
			return blocked, errors.Join(ErrPublicationSourceCleanupRetryNoMutationUnrecorded, cause, journalErr)
		}
		return blocked, cause
	}
	if err != nil {
		if errors.Is(err, errPublicationSourceCleanupRetryChanged) && start.IsZero() {
			return blocked, nil
		}
		if !start.IsZero() {
			// A start commit can succeed even when its acknowledgement is lost.
			return finishWithoutMutation(err)
		}
		return blocked, err
	}
	if ackOnly {
		return PublicationSourceCleanupRetryResolutionAlreadyCompleted, nil
	}
	if start.IsZero() {
		return blocked, nil
	}
	if err := ctx.Err(); err != nil {
		return finishWithoutMutation(err)
	}

	var completed, invoked, noMutation bool
	// Revalidate just before native work without pinning mutable inputs. The
	// committed start is one-shot, and only its owner returns after the
	// synchronous callback stops. A completed native action is never replayed.
	err = repository.db.RunInTx(context.WithoutCancel(ctx), nil, func(_ context.Context, tx bun.Tx) error {
		phase := publicationSourceCleanupExplicitRetryPhase
		if originalDone {
			phase = publicationSourceCleanupExplicitRetryAcknowledgementPhase
		}
		proof, resolution, valid, err := repository.readPublicationSourceCleanupRetryResolutionProof(ctx, tx, guard, itemID, phase)
		if err != nil || !valid {
			return err
		}
		if proof.originalDone != originalDone || proof.effectiveKind != noMutationProof.acknowledgementKind ||
			resolution == nil || resolution.NoMutationAt != nil || resolution.CompletedAt != nil || resolution.ResolutionKind != nil || !publicationSourceCleanupRetryResolutionMatches(*resolution, noMutationProof.retryID, itemID, guard) || !resolution.StartedAt.Equal(start) {
			return nil
		}
		var kind string
		var frozen publicationSourceCleanupSnapshot
		if originalDone {
			kind = proof.effectiveKind
			if kind == "" {
				kind = "original_native_completed"
			}
			if err := decodeStrictJSON(proof.itemBinding.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("resolve explicit publication source cleanup retry item: decode completed source: %w", err)
			}
		} else {
			if err := decodeStrictJSON(proof.itemBinding.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("resolve explicit publication source cleanup retry item: decode frozen source: %w", err)
			}
			mtime, err := time.Parse(time.RFC3339Nano, frozen.Mtime)
			mtime = fileversion.NormalizeMTime(mtime)
			if err != nil || mtime.IsZero() || frozen.Version != 1 || !filepath.IsAbs(frozen.ConfiguredPath) || !fs.ValidPath(frozen.RelativePath) || frozen.RelativePath == "." || frozen.SizeBytes < 0 {
				return nil
			}
			request := PublicationSourceCleanupRemovalRequest{ConfiguredRootPath: frozen.ConfiguredPath, RelativePath: frozen.RelativePath, SizeBytes: frozen.SizeBytes, MTime: mtime}
			if remove == nil {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			invoked = true
			nativeOutcome, callbackErr := remove(ctx, request)
			switch {
			case nativeOutcome == PublicationSourceCleanupNativeRemoved && callbackErr == nil:
				kind = "native_removed"
			case nativeOutcome == PublicationSourceCleanupNativeMissingLeaf && errors.Is(callbackErr, fs.ErrNotExist) && proof.originalUncertain:
				kind = "absent_after_explicit_retry"
				// If authorized absence cannot be committed, the observation
				// still proves this delivery did not attempt a mutation.
				noMutation = true
				noMutationProof.acknowledgementKind = kind
			case nativeOutcome == PublicationSourceCleanupNativeNotRemoved,
				nativeOutcome == PublicationSourceCleanupNativeMissingLeaf && errors.Is(callbackErr, fs.ErrNotExist):
				noMutation = true
				return callbackErr
			case callbackErr != nil:
				return callbackErr
			default:
				return nil
			}
		}
		if err := completePublicationSourceCleanupRetryResolution(ctx, tx, guard, proof.grant.ID, itemID, start, kind); err != nil {
			return err
		}
		markerKind := kind
		if markerKind == "original_native_completed" {
			markerKind = "native_removed"
		}
		if err := recordSourceCleanupCompletion(ctx, tx, frozen, markerKind); err != nil {
			return err
		}
		completed = true
		return nil
	})
	if err == nil && completed {
		return PublicationSourceCleanupRetryResolutionCompleted, nil
	}
	if noMutation || !invoked {
		return finishWithoutMutation(err)
	}
	return blocked, err
}

func completePublicationSourceCleanupRetryResolution(ctx context.Context, tx bun.IDB, guard PublicationSourceCleanupDeliveryGuard, grantID, itemID uuid.UUID, start time.Time, kind string) error {
	args := []any{kind, grantID, itemID, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.ClaimUUID, start}
	args = append(args, cleanupRetryOwnerArguments(ctx, guard, grantID)...)
	result, err := tx.NewRaw(`UPDATE source_cleanup_explicit_retry_resolution
		SET completed_at=clock_timestamp(),resolution_kind=?
		WHERE retry_id=? AND item_id=? AND recovery_operation_id=? AND application_attempt=? AND river_job_id=? AND claim_uuid=?
		AND started_at=? AND completed_at IS NULL AND resolution_kind IS NULL AND no_mutation_at IS NULL
		AND `+cleanupRetryExecutingOwner, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("resolve explicit publication source cleanup retry item: record completion: %w", err)
	}
	return requireRowsAffected(result, 1, "complete explicit publication source cleanup retry item resolution")
}

// This proof is kept by the invocation that committed the start. It permits
// journaling only; mutable execution inputs are not revalidated to record that
// no native call ran when those same inputs blocked the second phase.
type publicationSourceCleanupRetryNoMutationProof struct {
	guard               PublicationSourceCleanupDeliveryGuard
	retryID             uuid.UUID
	itemID              uuid.UUID
	startedAt           time.Time
	acknowledgementKind string
}

func (proof publicationSourceCleanupRetryNoMutationProof) record(ctx context.Context, db *bun.DB) error {
	return recordPublicationSourceCleanupRetryNoMutation(ctx,
		func(ctx context.Context) error { return proof.mark(ctx, db) },
		func(ctx context.Context) (bool, error) { return proof.recorded(ctx, db) })
}

func (proof publicationSourceCleanupRetryNoMutationProof) mark(ctx context.Context, db *bun.DB) error {
	g := proof.guard
	// The exact journal and current consumed claim authorize this write,
	// even when mutable execution inputs or River have changed.
	args := []any{proof.retryID, proof.itemID, g.OperationID, g.ApplicationAttempt, g.RiverJobID, g.ClaimUUID, proof.startedAt}
	args = append(args, cleanupRetryOwnerArguments(ctx, g, proof.retryID)...)
	result, err := db.NewRaw(`UPDATE source_cleanup_explicit_retry_resolution r SET no_mutation_at=clock_timestamp()
	WHERE r.retry_id=? AND r.item_id=? AND r.recovery_operation_id=?
	  AND r.application_attempt=? AND r.river_job_id=? AND r.claim_uuid=? AND r.started_at=?
	  AND r.completed_at IS NULL AND r.resolution_kind IS NULL AND r.no_mutation_at IS NULL
	  AND `+cleanupRetryExecutingOwner, args...).Exec(ctx)
	if err != nil {
		return err
	}
	return requireRowsAffected(result, 1, "record explicit publication source cleanup retry item no mutation")
}

func (proof publicationSourceCleanupRetryNoMutationProof) recorded(ctx context.Context, db *bun.DB) (bool, error) {
	g := proof.guard
	var recorded bool
	// A committed acknowledgement of prior completion or authorized absence
	// also means there is no bare start to reclassify.
	err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_cleanup_explicit_retry_resolution
		WHERE retry_id=? AND item_id=? AND recovery_operation_id=? AND application_attempt=? AND river_job_id=? AND claim_uuid=?
		  AND started_at=? AND (no_mutation_at IS NOT NULL OR (completed_at IS NOT NULL AND resolution_kind=?))
	)`, proof.retryID, proof.itemID, g.OperationID, g.ApplicationAttempt, g.RiverJobID, g.ClaimUUID, proof.startedAt, proof.acknowledgementKind).
		Scan(ctx, &recorded)
	return recorded, err
}

func recordPublicationSourceCleanupRetryNoMutation(ctx context.Context, write func(context.Context) error, confirm func(context.Context) (bool, error)) error {
	ownerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var journalErr error
	for range 2 {
		err := write(ownerCtx)
		if err == nil {
			return nil
		}
		journalErr = errors.Join(journalErr, err)
		// A write error is not proof of rollback. Re-read the immutable,
		// exact journal tuple before trying the guarded CAS again.
		recorded, err := confirm(ownerCtx)
		if err == nil && recorded {
			return nil
		}
		journalErr = errors.Join(journalErr, err)
		if ownerCtx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("record explicit publication source cleanup retry no mutation: %w", journalErr)
}

func (repository *SetupManagerRepository) readPublicationSourceCleanupRetryResolutionProof(
	ctx context.Context,
	tx bun.Tx,
	guard PublicationSourceCleanupDeliveryGuard,
	itemID uuid.UUID,
	phase publicationSourceCleanupExecutionPhase,
) (publicationSourceCleanupRetryResolutionProof, *SourceCleanupExplicitRetryResolution, bool, error) {
	var proof publicationSourceCleanupRetryResolutionProof
	var discovered Operation
	if err := tx.NewSelect().Model(&discovered).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return proof, nil, false, nil
		}
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: discover retry operation: %w", err)
	}
	var retrySummary publicationSourceCleanupRetryOperationSnapshot
	if decodeStrictJSON(discovered.InputSnapshot, &retrySummary) != nil || discovered.Kind != "retry_publication_sources_v1" || discovered.Attempt != guard.ApplicationAttempt || discovered.RiverJobID == nil || *discovered.RiverJobID != guard.RiverJobID || retrySummary.Version != 1 || retrySummary.PositionID != guard.PositionID || retrySummary.OutputEpoch != guard.Epoch {
		return proof, nil, false, nil
	}
	var original Operation
	if err := tx.NewSelect().Model(&original).Where("id=?", retrySummary.OriginalOperationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return proof, nil, false, nil
		}
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: discover original operation: %w", err)
	}
	var originalSummary publicationSourceCleanupOperationSnapshot
	if decodeStrictJSON(original.InputSnapshot, &originalSummary) != nil || original.RiverJobID == nil {
		return proof, nil, false, nil
	}
	var oldClaim PublicationExecutionClaim
	if err := tx.NewSelect().Model(&oldClaim).Where("operation_id=?", original.ID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return proof, nil, false, nil
		}
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: discover original claim: %w", err)
	}
	proof.oldGuard = PublicationSourceCleanupDeliveryGuard{OperationID: original.ID, ApplicationAttempt: original.Attempt,
		RiverJobID: *original.RiverJobID, RiverAttempt: oldClaim.RiverAttempt, ClaimUUID: oldClaim.ClaimUUID,
		BootUUID: oldClaim.BootUUID, DeliveryToken: oldClaim.DeliveryToken, Epoch: originalSummary.OutputEpoch, PositionID: originalSummary.PositionID}
	if retrySummary.OriginalOperationID != original.ID || retrySummary.OriginalClaimUUID != proof.oldGuard.ClaimUUID || proof.oldGuard.ClaimUUID == guard.ClaimUUID || proof.oldGuard.Epoch != guard.Epoch || proof.oldGuard.PositionID != guard.PositionID {
		return proof, nil, false, nil
	}
	valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, proof.oldGuard, phase)
	if err != nil || !valid {
		return proof, nil, false, err
	}
	var retry Operation
	if err := tx.NewSelect().Model(&retry).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return proof, nil, false, nil
		}
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: read retry operation: %w", err)
	}
	if retry.State != "running" || retry.Stage != "cleanup_retry_running" || retry.Attempt != guard.ApplicationAttempt || retry.RiverJobID == nil || *retry.RiverJobID != guard.RiverJobID {
		return proof, nil, false, nil
	}
	var currentRetrySummary publicationSourceCleanupRetryOperationSnapshot
	if decodeStrictJSON(retry.InputSnapshot, &currentRetrySummary) != nil || currentRetrySummary != retrySummary {
		return proof, nil, false, nil
	}
	var claims []PublicationExecutionClaim
	if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: read new claims: %w", err)
	}
	if len(claims) != 1 || claims[0].State != "executing" || !cleanupRetryClaimMatchesContext(ctx, claims[0], guard) {
		return proof, nil, false, nil
	}
	var grants []SourceCleanupExplicitRetry
	if err := tx.NewSelect().Model(&grants).Where("recovery_operation_id=?", guard.OperationID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: read grant: %w", err)
	}
	if len(grants) != 1 {
		return proof, nil, false, nil
	}
	proof.grant = grants[0]
	grant := proof.grant
	if grant.OriginalOperationID != proof.oldGuard.OperationID || grant.OriginalApplicationAttempt != proof.oldGuard.ApplicationAttempt || grant.OriginalRiverJobID != proof.oldGuard.RiverJobID || grant.OriginalClaimUUID != proof.oldGuard.ClaimUUID || grant.PositionID != guard.PositionID || grant.Epoch != guard.Epoch || grant.ConsumedApplicationAttempt == nil || *grant.ConsumedApplicationAttempt != guard.ApplicationAttempt || grant.ConsumedRiverJobID == nil || *grant.ConsumedRiverJobID != guard.RiverJobID || grant.ConsumedClaimUUID == nil || *grant.ConsumedClaimUUID != guard.ClaimUUID {
		return proof, nil, false, nil
	}
	if exact, err := publicationSourceCleanupRetryOwnershipMatches(ctx, tx, guard.OperationID, proof.oldGuard.OperationID); err != nil || !exact {
		return proof, nil, false, err
	}
	freshBinding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, proof.oldGuard, oldClaim, originalSummary)
	if err != nil {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: reread retained binding: %w", err)
	}
	same, err := publicationSourceCleanupRetryBindingMatches(ctx, tx, freshBinding, grant)
	if err != nil {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: compare retained binding: %w", err)
	}
	if !same {
		return proof, nil, false, nil
	}
	referencesMatch, err := retryItemReferencesMatch(ctx, tx, freshBinding, grant.ID, proof.oldGuard.OperationID)
	if err != nil {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: verify item references: %w", err)
	}
	if !referencesMatch {
		return proof, nil, false, nil
	}
	for _, item := range freshBinding.Items {
		if item.ItemID != itemID {
			continue
		}
		proof.itemBinding = item
		proof.originalDone = item.State == "claimed" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == proof.oldGuard.ClaimUUID && item.MutationStartedAt != nil && item.MutationCompletedAt != nil
		proof.originalUncertain = item.State == "recovery_required" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == proof.oldGuard.ClaimUUID && item.MutationStartedAt != nil && item.MutationCompletedAt == nil
		break
	}
	if proof.itemBinding.ItemID != itemID {
		return proof, nil, false, nil
	}
	if grant.FrontierRevision != nil {
		var frontier SourceCleanupRecoveryItem
		if err := tx.NewSelect().Model(&frontier).Where("original_operation_id=? AND item_id=?", proof.oldGuard.OperationID, itemID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return proof, nil, false, nil
			}
			return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: read pinned frontier item: %w", err)
		}
		proof.originalDone = frontier.Kind == "native_removed" || frontier.Kind == "absent_after_explicit_retry" || frontier.Kind == "original_native_completed"
		proof.originalUncertain = frontier.Kind == "uncertain"
		if proof.originalDone {
			proof.effectiveKind = frontier.Kind
		}
	}
	if proof.originalDone && proof.effectiveKind == "" {
		proof.effectiveKind = "original_native_completed"
	}
	var resolution SourceCleanupExplicitRetryResolution
	err = tx.NewSelect().Model(&resolution).Where("retry_id=? AND item_id=?", grant.ID, itemID).Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return proof, nil, false, fmt.Errorf("resolve explicit publication source cleanup retry item: read resolution: %w", err)
	}
	found := err == nil
	attemptedAt, current, err := readCleanupRetryRunningJob(ctx, tx, guard)
	if err != nil || !current || !samePublicationExecutionTime(claims[0].RiverAttemptedAt, attemptedAt) {
		return proof, nil, false, err
	}
	proof.riverAttemptedAt = attemptedAt
	if !found {
		return proof, nil, true, nil
	}
	return proof, &resolution, true, nil
}

func publicationSourceCleanupRetryResolutionMatches(resolution SourceCleanupExplicitRetryResolution, retryID, itemID uuid.UUID, guard PublicationSourceCleanupDeliveryGuard) bool {
	return resolution.RetryID == retryID && resolution.ItemID == itemID && resolution.RecoveryOperationID == guard.OperationID && resolution.ApplicationAttempt == guard.ApplicationAttempt && resolution.RiverJobID == guard.RiverJobID && resolution.ClaimUUID == guard.ClaimUUID
}
