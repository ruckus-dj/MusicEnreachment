package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationPreparedCandidate describes the private audio candidate handed to
// the installer. Filesystem identity is its configured output
// path, staging leaf, and size/mtime from Result.InstalledOwnership. The result
// also carries the content evidence produced during preparation.
type PublicationPreparedCandidate struct {
	OutputPath    string            `json:"output_path"`
	DirectoryName string            `json:"directory_name"`
	FileName      string            `json:"file_name"`
	Result        PublicationResult `json:"result"`
	InputsDigest  string            `json:"inputs_digest"`
}

// Validate enforces the exact candidate contract before it becomes durable or
// is used to authorize a native install. It never opens the filesystem.
func (candidate PublicationPreparedCandidate) Validate() error {
	if !filepath.IsAbs(candidate.OutputPath) || filepath.Clean(candidate.OutputPath) != candidate.OutputPath ||
		strings.ContainsRune(candidate.OutputPath, '\x00') {
		return errors.New("prepared candidate output path must be a clean absolute path")
	}
	parsed, err := uuid.Parse(candidate.DirectoryName)
	if err != nil || parsed == uuid.Nil || parsed.String() != candidate.DirectoryName {
		return errors.New("prepared candidate directory name must be one canonical UUID leaf")
	}
	if !validPublicationCandidateLeaf(candidate.FileName) {
		return errors.New("prepared candidate file name must be one simple leaf")
	}
	if !validSHA256(candidate.InputsDigest) {
		return errors.New("prepared candidate inputs digest must be canonical SHA-256")
	}
	observation := candidate.Result.Observation
	if !validPublicationStageObservation(observation) || !validSHA256(observation.PayloadSHA256) || observation.Ownership.ExpectedSize == nil {
		return errors.New("prepared candidate observation must carry a complete payload digest and size")
	}
	if candidate.Result.PreservedAudioSHA256 != "" && !validSHA256(candidate.Result.PreservedAudioSHA256) {
		return errors.New("prepared candidate preserved audio proof is invalid")
	}
	if !validInstalledPublicationOwnership(candidate.Result.InstalledOwnership) {
		return errors.New("prepared candidate installed ownership is invalid")
	}
	identity := candidate.Result.InstalledOwnership.Identity
	if *identity.SizeBytes != *observation.Ownership.ExpectedSize || identity.SHA256 != observation.PayloadSHA256 {
		return errors.New("prepared candidate installed ownership does not describe the observation")
	}
	return nil
}

func validPublicationCandidateLeaf(name string) bool {
	return name != "" && len(name) <= 255 && name != "." && name != ".." &&
		path.Base(name) == name && !strings.ContainsAny(name, "/\\\x00")
}

// PublicationPreparedCandidateInputsDigest derives the deterministic binding
// between one prepared candidate and the exact contract used to build it.
// Legacy attempts bind admission inputs and the prepared lyrics receipt;
// scoped current FIRST instead binds worker-start inputs, lyrics and cover.
// Both bind the admitted namespace. PostgreSQL jsonb normalizes key order and
// whitespace on read-back, so raw JSON values are canonicalized before hashing.
func PublicationPreparedCandidateInputsDigest(attempt *TrackPublicationAttempt) string {
	if attempt == nil {
		return ""
	}
	frozen, ok := canonicalPublicationJSON(attempt.FrozenInputs)
	if !ok {
		return ""
	}
	namespace, ok := canonicalPublicationJSONOrNull(attempt.NamespaceManifest)
	if !ok {
		return ""
	}
	prepared := json.RawMessage("null")
	if attempt.PreparedLyrics != nil {
		raw, err := json.Marshal(attempt.PreparedLyrics)
		if err != nil {
			return ""
		}
		prepared, ok = canonicalPublicationJSON(raw)
		if !ok {
			return ""
		}
	}
	envelope := struct {
		Version             int                               `json:"version"`
		OperationID         uuid.UUID                         `json:"operation_id"`
		PositionID          uuid.UUID                         `json:"position_id"`
		Epoch               uuid.UUID                         `json:"epoch"`
		ExpectedGeneration  *uuid.UUID                        `json:"expected_generation"`
		CandidateGeneration uuid.UUID                         `json:"candidate_generation"`
		FrozenInputs        json.RawMessage                   `json:"frozen_inputs"`
		NamespaceManifest   json.RawMessage                   `json:"namespace_manifest"`
		PreparedLyrics      json.RawMessage                   `json:"prepared_lyrics"`
		CurrentFirstStart   *CurrentFirstPublicationStart     `json:"current_first_start,omitempty"`
		CurrentFirstScope   *CurrentFirstPublicationScope     `json:"current_first_scope,omitempty"`
		ExecutionStart      *CurrentPublicationExecutionStart `json:"execution_start,omitempty"`
	}{
		Version: 1, OperationID: attempt.OperationID, PositionID: attempt.PositionID,
		Epoch: attempt.Epoch, ExpectedGeneration: attempt.ExpectedGeneration,
		CandidateGeneration: attempt.CandidateGeneration, FrozenInputs: frozen,
		NamespaceManifest: namespace, PreparedLyrics: prepared,
	}
	if attempt.CurrentFirstScope != nil {
		start := attempt.CurrentFirstStart
		if start == nil || start.Version != 1 {
			return ""
		}
		envelope.Version = 2
		envelope.FrozenInputs = json.RawMessage("null")
		envelope.PreparedLyrics = json.RawMessage("null")
		envelope.CurrentFirstStart = start
		envelope.CurrentFirstScope = attempt.CurrentFirstScope
	}
	if attempt.ExecutionStart != nil {
		envelope.ExecutionStart = attempt.ExecutionStart
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func canonicalPublicationJSON(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, false
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	return canonical, true
}

func canonicalPublicationJSONOrNull(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return json.RawMessage("null"), true
	}
	return canonicalPublicationJSON(raw)
}

// HasPublicationPreparedCandidate answers whether any live attempt owns the
// exact staging directory. The filesystem orphan sweep uses a JSON key lookup
// so a stale on-disk directory is never removed while a delivery may still
// write to it.
func (repository *SetupManagerRepository) HasPublicationPreparedCandidate(ctx context.Context, directoryName string) (bool, error) {
	if repository == nil || repository.db == nil {
		return false, errors.New("has publication prepared candidate: repository is unavailable")
	}
	if directoryName == "" {
		return false, errors.New("has publication prepared candidate: directory name is required")
	}
	var exists bool
	if err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM track_publication_attempt WHERE prepared_candidate->>'directory_name' = ?
	)`, directoryName).Scan(ctx, &exists); err != nil {
		return false, fmt.Errorf("has publication prepared candidate: %w", err)
	}
	return exists, nil
}

// CommitPublicationPreparedCandidate atomically records one prepared private
// candidate and hands the same operation to the single-slot installation
// delivery. It returns false without changing anything when the preparation
// delivery is stale, already handed off, or no longer matches an eligible audio
// contract. The old claim and source-hold river identity are removed and
// the hold is reinserted against the new job. Prepared lyrics are retained.
func (repository *SetupManagerRepository) CommitPublicationPreparedCandidate(
	ctx context.Context,
	client RiverInserter,
	guard PublicationDeliveryGuard,
	candidate PublicationPreparedCandidate,
) (bool, error) {
	if repository == nil || repository.db == nil || client == nil {
		return false, errors.New("commit publication prepared candidate: repository and River client are required")
	}
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	if err := candidate.Validate(); err != nil {
		return false, fmt.Errorf("commit publication prepared candidate: %w", err)
	}
	encoded, err := json.Marshal(candidate)
	if err != nil {
		return false, fmt.Errorf("commit publication prepared candidate: encode candidate: %w", err)
	}
	changed := false
	err = repository.db.RunInTx(ctx, firstCandidateTransactionOptions(guard), func(ctx context.Context, tx bun.Tx) error {
		// Match the prepared install's lock order. Current first publication
		// guards its held source and reserved namespace without taking the
		// exclusive epoch and source fences needed by older admission paths.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("commit publication prepared candidate: acquire output admission: %w", err)
		}
		currentFirst := guard.PlanCurrentFirst != nil
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("commit publication prepared candidate: lock source mutations: %w", err)
		}
		if err := lockProviderTagDeliveryAuthority(ctx, tx, guard); err != nil {
			return err
		}
		attempt, _, claim, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "commit publication prepared candidate")
		if err != nil || !live {
			return err
		}
		if claim.State != "executing" || attempt.Phase != "preparing" || attempt.PreparedCandidate != nil {
			return nil
		}
		if currentFirst != (attempt.CurrentFirstScope != nil) {
			return ErrPublicationAdmissionConflict
		}
		input, err := publicationExecutionInputs(attempt)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: %w", err)
		}
		if !publicationPreparedCandidateInput(attempt, input) {
			return nil
		}
		if err := validateUpgradeCandidateResult(input, candidate.Result); err != nil {
			return err
		}
		if input.AudioUpgrade != nil && !audioUpgradeObservationEligible(input, candidate.Result.Observation) {
			return fmt.Errorf("commit publication prepared candidate: ineligible audio upgrade observation: %w", ErrPublicationAdmissionConflict)
		}
		if candidate.InputsDigest != PublicationPreparedCandidateInputsDigest(attempt) {
			return fmt.Errorf("commit publication prepared candidate: inputs digest does not match the live attempt: %w", ErrPublicationAdmissionConflict)
		}
		target, err := firstPublicationManifestFileNode(attempt)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: %w", err)
		}
		if candidate.Result.Observation.RelativePath != target.RelativePath ||
			candidate.Result.Observation.QualityPolicyVersion != input.QualityPolicyVersion {
			return fmt.Errorf("commit publication prepared candidate: candidate observation does not match the frozen namespace or policy: %w", ErrPublicationAdmissionConflict)
		}
		if input.ProviderTags != nil && input.ProviderTags.Refresh != nil &&
			(target.RelativePath != input.ProviderTags.Refresh.TargetRelativePath ||
				candidate.Result.PreservedAudioSHA256 != input.ProviderTags.AudioPayloadSHA256 ||
				candidate.Result.InitialLyrics != nil || candidate.Result.CoverEmbedding != nil ||
				candidate.Result.SourceRepublishOptionalResult != nil || candidate.Result.ObsoleteOutputCleanup != nil || candidate.Result.ObsoleteOutputAbsent != nil) {
			return fmt.Errorf("commit publication prepared candidate: invalid provider refresh evidence: %w", ErrPublicationAdmissionConflict)
		}
		current, err := checkPreparedPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, false, false)
		if err != nil {
			return err
		}
		if !current {
			return nil
		}
		if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
			var publication TrackPublication
			if err := tx.NewSelect().Model(&publication).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
				return err
			}
			if !providerTagResultCurrent(publication, candidate.Result.Observation, input) {
				return fmt.Errorf("commit publication prepared candidate: provider refresh changed preserved content: %w", ErrPublicationAdmissionConflict)
			}
		}
		var hold *PublicationSourceHold
		if input.Audio != nil {
			hold = new(PublicationSourceHold)
			holdErr := tx.NewSelect().Model(hold).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx)
			if errors.Is(holdErr, sql.ErrNoRows) {
				return nil
			}
			if holdErr != nil {
				return fmt.Errorf("commit publication prepared candidate: lock source hold: %w", holdErr)
			}
			if hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
				hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio) {
				return nil
			}
		}
		workspace := PublicationWorkspace{
			ID:           uuid.MustParse(candidate.DirectoryName),
			RootPath:     candidate.OutputPath,
			RelativePath: path.Join("analysis", ".publication-staging", candidate.DirectoryName),
		}
		if err := retainPublicationWorkspacePayload(ctx, tx, guard, PublicationWorkspacePrepared, workspace,
			candidate.FileName, candidate.Result.InstalledOwnership.Identity); err != nil {
			return err
		}
		inserted, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: guard.OperationID}, nil)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: insert River job: %w", err)
		}
		if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
			return errors.New("commit publication prepared candidate: insert River job returned no job")
		}
		// The old claim and hold reference the preparation job. Remove them
		// before changing the operation's river identity, then reinsert the hold
		// against the installation job after the operation update.
		deleted, err := tx.NewRaw(`DELETE FROM publication_execution_claim
			WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND claim_uuid=?`,
			guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.ClaimUUID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: remove preparation claim: %w", err)
		}
		if affected, err := deleted.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("commit publication prepared candidate: remove preparation claim: rows=%d err=%v", affected, err)
		}
		if _, err := tx.NewRaw(releasePublicationHoldSQL, guard.OperationID).Exec(ctx); err != nil {
			return fmt.Errorf("commit publication prepared candidate: release preparation source hold: %w", err)
		}
		updated, err := tx.NewRaw(operationWriteSQL(`UPDATE operation
			SET river_job_id=?, state='queued', stage='queued', updated_at=now()
			WHERE id=? AND kind='publish_track_v1' AND state='running' AND attempt=? AND river_job_id=?`),
			inserted.Job.ID, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: update operation: %w", err)
		}
		if affected, err := updated.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("commit publication prepared candidate: update operation: rows=%d err=%v", affected, err)
		}
		frozen, err := tx.NewRaw(`UPDATE track_publication_attempt
			SET prepared_candidate=?::jsonb, phase='queued'
			WHERE operation_id=? AND phase='preparing' AND prepared_candidate IS NULL AND `+publicationAttemptWithoutInstall,
			string(encoded), guard.OperationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("commit publication prepared candidate: store prepared candidate: %w", err)
		}
		if affected, err := frozen.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("commit publication prepared candidate: store prepared candidate: rows=%d err=%v", affected, err)
		}
		if hold != nil {
			hold.RiverJobID = inserted.Job.ID
			if _, err := tx.NewInsert().Model(hold).Exec(ctx); err != nil {
				return fmt.Errorf("commit publication prepared candidate: transfer source hold identity: %w", err)
			}
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// CheckFirstPublicationCandidateCurrent verifies that a claimed first-audio
// delivery may still install. It re-reads the exact selected source, source
// metadata, cover selection, initial-lyrics authority, and namespace
// reservation under the same guards used by first-publication admission.
func (repository *SetupManagerRepository) CheckFirstPublicationCandidateCurrent(
	ctx context.Context,
	guard PublicationDeliveryGuard,
) (bool, error) {
	if repository == nil || repository.db == nil {
		return false, errors.New("check first publication candidate: repository is unavailable")
	}
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	current := false
	err := repository.db.RunInTx(ctx, firstCandidateTransactionOptions(guard), func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("check first publication candidate: acquire output admission: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("check first publication candidate: lock source mutations: %w", err)
		}
		attempt, _, claim, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "check first publication candidate")
		if err != nil || !live {
			return err
		}
		if claim.State != "executing" || attempt.Phase != "preparing" {
			return nil
		}
		input, err := publicationExecutionInputs(attempt)
		if err != nil || !publicationFirstAudioCandidateInput(attempt, input) {
			return nil
		}
		current, err = checkFirstPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, false, false)
		return err
	})
	return current, err
}

// CheckProjectedPublicationCandidateCurrent checks an already prepared provider
// rewrite or audio upgrade before a new native mutation. An already moved file
// takes the separate receipt settlement route without this freshness check.
func (repository *SetupManagerRepository) CheckProjectedPublicationCandidateCurrent(ctx context.Context, guard PublicationDeliveryGuard) (bool, error) {
	current := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		if err := lockProviderTagDeliveryAuthority(ctx, tx, guard); err != nil {
			if errors.Is(err, ErrPublicationAdmissionConflict) {
				return nil
			}
			return err
		}
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "check projected publication candidate")
		if err != nil || !live || attempt.PreparedCandidate == nil || attempt.ExecutionStart == nil {
			return err
		}
		input := attempt.ExecutionStart.Inputs
		if input.AudioUpgrade != nil {
			var format string
			if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_format'`).Scan(ctx, &format); err != nil {
				return err
			}
			if format != string(input.Format) {
				return nil
			}
		}
		current, err = checkPreparedPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, false, false)
		return err
	})
	return current && err == nil, err
}

func firstCandidateTransactionOptions(guard PublicationDeliveryGuard) *sql.TxOptions {
	if guard.PlanCurrentFirst != nil {
		// Explicit plans need a coherent read of tags, settings and assets.
		// Source, authority and target leases are still checked separately.
		return &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	return &sql.TxOptions{Isolation: sql.LevelReadCommitted}
}

func publicationFirstAudioCandidateInput(attempt *TrackPublicationAttempt, input PublicationInputs) bool {
	return attempt != nil && attempt.ExpectedGeneration == nil && attempt.IntentKind == "audio" &&
		input.IntentKind == "audio" && input.Audio != nil && input.Rewrite == nil &&
		input.AudioUpgrade == nil && input.SourceRepublish == nil && input.ManualCover == nil &&
		input.ManualLyrics == nil && input.ProviderTags == nil && input.AutomaticLyricsRetry == nil &&
		(input.SourceAuthorityMode == "manual" || input.SourceAuthorityMode == "automatic") &&
		input.Validate() == nil
}

func publicationPreparedCandidateInput(attempt *TrackPublicationAttempt, input PublicationInputs) bool {
	return publicationFirstAudioCandidateInput(attempt, input) ||
		attempt != nil && attempt.ExpectedGeneration != nil && attempt.IntentKind == "rewrite" &&
			validProviderTagRewrite(input) && input.ProviderTags.Refresh != nil && *attempt.ExpectedGeneration == input.ProviderTags.Current.Generation ||
		attempt != nil && attempt.ExpectedGeneration != nil && attempt.IntentKind == "audio" &&
			validAudioUpgradeExecution(input) && *attempt.ExpectedGeneration == input.AudioUpgrade.Current.Generation
}

func validateUpgradeCandidateResult(input PublicationInputs, result PublicationResult) error {
	if input.AudioUpgrade != nil && (result.PreservedAudioSHA256 != "" || result.InitialLyrics != nil ||
		result.CoverEmbedding != nil || result.SourceRepublishOptionalResult != nil ||
		result.ObsoleteOutputCleanup != nil || result.ObsoleteOutputAbsent != nil) {
		return errors.New("prepared audio upgrade candidate contains installer-only or unrelated evidence")
	}
	return nil
}

func checkPreparedPublicationCandidateCurrentTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard, input PublicationInputs, settling, ordered bool) (bool, error) {
	if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		if !publicationPreparedCandidateInput(attempt, input) {
			return false, nil
		}
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !providerTagCurrent(current, input, attempt.Epoch) {
			return false, nil
		}
		var oldClaim PublicationNamespaceClaim
		if err := tx.NewSelect().Model(&oldClaim).Where("epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?", current.Epoch, current.RelativePath, current.PositionID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		var oldReservation PublicationNamespaceReservation
		if err := tx.NewSelect().Model(&oldReservation).Where("namespace_claim_id=? AND position_id=? AND generation=?", oldClaim.ID, current.PositionID, current.Generation).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		err := validatePublicationRewriteNamespace(ctx, tx, attempt, input.ProviderTags.Refresh.TargetRelativePath)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	if input.AudioUpgrade == nil {
		return checkFirstPublicationCandidateCurrentTx(ctx, tx, attempt, guard, input, settling, ordered)
	}
	if !publicationPreparedCandidateInput(attempt, input) {
		return false, nil
	}
	var matching bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=?)`, attempt.OperationID).Scan(ctx, &matching); err != nil || matching {
		return false, err
	}
	hold := new(PublicationSourceHold)
	if err := tx.NewSelect().Model(hold).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio) {
		return false, nil
	}
	// Settling an exact, already-installed candidate still requires the
	// matching delivery hold, but does not read or select its source again.
	if !settling {
		if current, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, *hold, false); err != nil || !current {
			return false, err
		}
	}
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var authority PositionSourceAuthority
	if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if !audioUpgradeCurrent(current, authority, input, attempt.Epoch) {
		return false, nil
	}
	var oldClaim PublicationNamespaceClaim
	if err := tx.NewSelect().Model(&oldClaim).
		Where("epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?", current.Epoch, current.RelativePath, current.PositionID).
		For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var oldReservation PublicationNamespaceReservation
	if err := tx.NewSelect().Model(&oldReservation).
		Where("namespace_claim_id=? AND position_id=? AND generation=?", oldClaim.ID, current.PositionID, current.Generation).
		For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err == nil {
		err = validatePublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, target.RelativePath)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func firstPublicationManifestFileNode(attempt *TrackPublicationAttempt) (*PublicationNamespaceNode, error) {
	var manifest struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}
	if decodeStrictJSON(attempt.NamespaceManifest, &manifest) != nil || manifest.Version != 1 ||
		validatePublicationManifest(manifest.Nodes) != nil {
		return nil, sql.ErrNoRows
	}
	var file *PublicationNamespaceNode
	for i := range manifest.Nodes {
		if manifest.Nodes[i].NodeKind != "file" {
			continue
		}
		if file != nil {
			return nil, sql.ErrNoRows
		}
		copy := manifest.Nodes[i]
		file = &copy
	}
	if file == nil {
		return nil, sql.ErrNoRows
	}
	return file, nil
}

// checkFirstPublicationCandidateCurrentTx validates one ordinary first-audio
// attempt. The caller must already hold the output and source compatibility
// gates before locking the attempt and its exact source/cover authorities.
func checkFirstPublicationCandidateCurrentTx(
	ctx context.Context,
	tx bun.Tx,
	attempt *TrackPublicationAttempt,
	guard PublicationDeliveryGuard,
	input PublicationInputs,
	settling, ordered bool,
) (bool, error) {
	if !publicationFirstAudioCandidateInput(attempt, input) {
		return false, nil
	}
	if attempt.CurrentFirstScope != nil {
		if settling {
			// A reclaimed installation has already renamed the exact file.
			// Keep the reservation and source authority fences, not a second
			// plan based on values that arrived after the native mutation.
			return currentFirstHeldAuthority(ctx, tx, attempt, guard, input, true)
		}
		current, err := loadCurrentFirstPlan(ctx, tx, attempt, guard)
		if errors.Is(err, ErrCurrentFirstPublicationManualTakeover) || errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation) {
			return false, nil
		}
		return sameCurrentFirstPlan(attempt.CurrentFirstStart, current), err
	}
	var matchingRecheck bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=?
	)`, attempt.OperationID).Scan(ctx, &matchingRecheck); err != nil {
		return false, fmt.Errorf("check first publication candidate: inspect matching recheck: %w", err)
	}
	if matchingRecheck {
		return false, nil
	}
	var receipt PublicationAttemptCoverInput
	if !ordered {
		var err error
		receipt, err = readFirstAudioCoverChoice(ctx, tx, attempt.OperationID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && receipt.ReleaseID == uuid.Nil {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check first publication candidate: read cover selection: %w", err)
		}
		if err := lockReleaseCoverBaseline(ctx, tx, receipt.ReleaseID); err != nil {
			return false, err
		}
		var settingsLocked bool
		if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(?,?)`, toolsCoordinationNamespace, toolsMoveGateKey).Scan(ctx, &settingsLocked); err != nil {
			return false, err
		}
		if !settingsLocked {
			return false, ErrPublicationAdmissionConflict
		}
		// The admitted namespace is frozen authority: a later path-template edit
		// must not retarget an attempt. Only the audio format participates.
		var configuredFormat string
		formatErr := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_format' FOR SHARE`).Scan(ctx, &configuredFormat)
		if formatErr != nil && !errors.Is(formatErr, sql.ErrNoRows) {
			return false, fmt.Errorf("check first publication candidate: read publication format: %w", formatErr)
		}
		if formatErr == nil && configuredFormat != string(input.Format) {
			return false, nil
		}
	}
	hold := new(PublicationSourceHold)
	holdErr := tx.NewSelect().Model(hold).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx)
	if errors.Is(holdErr, sql.ErrNoRows) {
		return false, nil
	}
	if holdErr != nil {
		return false, fmt.Errorf("check first publication candidate: lock source hold: %w", holdErr)
	}
	if hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio) {
		return false, nil
	}
	if current, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, *hold, settling); err != nil || !current {
		return false, err
	}
	if !ordered {
		coverCurrent, err := lockFirstAudioCoverSelection(ctx, tx, receipt)
		if err != nil {
			return false, fmt.Errorf("check first publication candidate: validate cover selection: %w", err)
		}
		if !coverCurrent {
			return false, nil
		}
		if input.InitialLyrics != nil {
			lyricsCurrent, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID,
				input.InitialLyrics.ExpectedMetadataRevision, input.InitialLyrics.Desired)
			if err != nil {
				return false, fmt.Errorf("check first publication candidate: validate initial lyrics authority: %w", err)
			}
			if !lyricsCurrent {
				return false, nil
			}
		}
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if err := validatePublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, target.RelativePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("check first publication candidate: validate namespace reservation: %w", err)
	}
	return true, nil
}

// Recovery may settle a file already installed under the receipt, even when
// the source became unavailable. It still checks the held selection (or exact
// receipt pin) so this delivery cannot replace a newer authorized decision.
// The caller holds the output and source mutation gates and the durable hold.
func checkPreparedPublicationSourceTx(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, input PublicationInputs, hold PublicationSourceHold, settling bool) (bool, error) {
	receipt := publicationReceiptTrackSourceID(input)
	if settling {
		var association uuid.UUID
		var err error
		if receipt != nil {
			// Protect compatibility until the result commits, not just the
			// key columns already pinned by the source hold's foreign key.
			err = tx.NewRaw(`SELECT id FROM track_source WHERE id=? AND compatible FOR SHARE`, *receipt).Scan(ctx, &association)
			if err == nil {
				err = validateReceiptPublicationHoldPin(ctx, tx, guard, *input.Audio, *receipt)
			}
		} else {
			err = tx.NewRaw(`SELECT a.id FROM release_track p JOIN track_source a ON a.track_id=p.track_id
				WHERE p.id=? AND a.media_variant_id=? AND a.selected FOR SHARE OF a`,
				guard.ExpectedPositionID, input.Audio.MediaVariantID).Scan(ctx, &association)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	if err := validateReceiptPublicationDeliverySource(ctx, tx, guard, input); err != nil {
		return false, err
	}
	source := PublicationSourceSelection{
		RootID: hold.SourceRootID, LocationID: hold.SourceLocationID, WorkID: hold.WorkID,
		MediaVariantID: hold.MediaVariantID, ConfiguredPath: hold.ConfiguredPath,
		InventoryPath: hold.InventoryPath, RelativePath: hold.RelativePath,
		SizeBytes: hold.SizeBytes, MTime: hold.Mtime, HoldUUID: hold.HoldUUID,
	}
	var err error
	if receipt != nil {
		err = validateAndLockReceiptPublicationSource(ctx, tx, guard.ExpectedPositionID, source, *input.Audio, *receipt)
	} else {
		err = validateAndLockPublicationSource(ctx, tx, guard.ExpectedPositionID, source, *input.Audio)
	}
	if publicationCandidateAuthorityMismatch(err) {
		return false, nil
	}
	return err == nil, err
}

func publicationCandidateAuthorityMismatch(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return false
	}
	// The source validators return plain authority mismatches for most frozen
	// fields, and SQL errors are wrapped in *pgconn.PgError. Treat the remaining
	// validation failures as stale authority rather than a transport failure.
	return true
}

func validatePublicationPreparedCandidateForCommit(
	candidate *PublicationPreparedCandidate,
	attempt *TrackPublicationAttempt,
	input PublicationInputs,
	result PublicationResult,
) error {
	if candidate == nil {
		return errors.New("prepared candidate is missing")
	}
	if err := candidate.Validate(); err != nil {
		return err
	}
	if !publicationPreparedCandidateInput(attempt, input) {
		return errors.New("prepared candidate attempt is not eligible")
	}
	if err := validateUpgradeCandidateResult(input, candidate.Result); err != nil {
		return err
	}
	if candidate.InputsDigest != PublicationPreparedCandidateInputsDigest(attempt) {
		return fmt.Errorf("prepared candidate inputs digest does not match the attempt: %w", ErrPublicationAdmissionConflict)
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err != nil {
		return err
	}
	if candidate.Result.Observation.RelativePath != target.RelativePath ||
		candidate.Result.Observation.QualityPolicyVersion != input.QualityPolicyVersion {
		return fmt.Errorf("prepared candidate observation does not match the frozen namespace or policy: %w", ErrPublicationAdmissionConflict)
	}
	if input.ProviderTags != nil && input.ProviderTags.Refresh != nil && target.RelativePath != input.ProviderTags.Refresh.TargetRelativePath {
		return fmt.Errorf("prepared candidate target differs from provider refresh: %w", ErrPublicationAdmissionConflict)
	}
	if !samePreparedResultForInput(input, candidate.Result, result) {
		return fmt.Errorf("installed result does not match the prepared candidate receipt: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

func samePreparedResultForInput(input PublicationInputs, prepared, actual PublicationResult) bool {
	if input.AudioUpgrade != nil || input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		actual.ObsoleteOutputCleanup = nil
		actual.ObsoleteOutputAbsent = nil
	}
	return samePublicationPreparedResult(prepared, actual)
}

// lockPreparedUpgradeCleanupProofTx checks the old claim while it still belongs
// to CURRENT. Cleanup admission repeats these checks after CURRENT is replaced.
func lockPreparedUpgradeCleanupProofTx(ctx context.Context, tx bun.Tx, proof ObsoletePublicationOutputCleanupAdmission) error {
	if !frozenPublicationRelativePath(proof.RelativePath) || !filepath.IsAbs(proof.NativePath) ||
		filepath.Clean(proof.NativePath) != proof.NativePath || proof.FileSize < 0 || proof.ModifiedAt.IsZero() {
		return errors.New("invalid cleanup path or file version")
	}
	var claim PublicationNamespaceClaim
	if err := tx.NewSelect().Model(&claim).Where("id=? AND epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?",
		proof.NamespaceClaimID, proof.Epoch, proof.RelativePath, proof.PositionID).For("UPDATE").Scan(ctx); err != nil {
		return err
	}
	var reservation PublicationNamespaceReservation
	if err := tx.NewSelect().Model(&reservation).Where("namespace_claim_id=? AND position_id=? AND generation=?",
		proof.NamespaceClaimID, proof.PositionID, proof.Generation).For("UPDATE").Scan(ctx); err != nil {
		return err
	}
	var protected bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_namespace_reservation r
		WHERE r.namespace_claim_id=? AND NOT (r.position_id=? AND r.generation=?)
		UNION ALL SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=? AND ?=ANY(a.namespace_claim_ids)
		UNION ALL SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=?
	)`, proof.NamespaceClaimID, proof.PositionID, proof.Generation, proof.Epoch, proof.NamespaceClaimID, proof.NamespaceClaimID).Scan(ctx, &protected); err != nil {
		return err
	}
	if protected {
		return errors.New("old namespace claim has another consumer")
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch); err != nil {
		return err
	}
	if epoch != proof.Epoch {
		return errors.New("namespace epoch changed")
	}
	return nil
}

func samePublicationPreparedResult(prepared, actual PublicationResult) bool {
	if !sameJSONValue(mustPublicationJSON(prepared.Observation), mustPublicationJSON(actual.Observation)) {
		return false
	}
	if prepared.PreservedAudioSHA256 != actual.PreservedAudioSHA256 ||
		!sameJSONValue(mustPublicationJSON(prepared.InitialLyrics), mustPublicationJSON(actual.InitialLyrics)) ||
		!sameJSONValue(mustPublicationJSON(prepared.CoverEmbedding), mustPublicationJSON(actual.CoverEmbedding)) ||
		!sameJSONValue(mustPublicationJSON(prepared.SourceRepublishOptionalResult), mustPublicationJSON(actual.SourceRepublishOptionalResult)) ||
		!sameJSONValue(mustPublicationJSON(prepared.ObsoleteOutputCleanup), mustPublicationJSON(actual.ObsoleteOutputCleanup)) ||
		!sameJSONValue(mustPublicationJSON(prepared.ObsoleteOutputAbsent), mustPublicationJSON(actual.ObsoleteOutputAbsent)) {
		return false
	}
	return prepared.InstalledOwnership.Version == actual.InstalledOwnership.Version &&
		sameOptionalInt64(prepared.InstalledOwnership.Identity.SizeBytes, actual.InstalledOwnership.Identity.SizeBytes) &&
		sameOptionalInt64(prepared.InstalledOwnership.Identity.MTime, actual.InstalledOwnership.Identity.MTime) &&
		prepared.InstalledOwnership.Identity.SHA256 == actual.InstalledOwnership.Identity.SHA256
}
