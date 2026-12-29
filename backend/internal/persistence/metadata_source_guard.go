package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// A dirty scope schedules a comparison. Only this independent decision
// authorizes the reviewed projection against this generation of CURRENT.
type MetadataSourceGuard struct {
	PositionID      uuid.UUID
	OutputEpoch     uuid.UUID
	Generation      uuid.UUID
	Scope           string
	RequestID       uuid.UUID
	ProviderID      uuid.UUID
	EditionID       uuid.UUID
	ProviderTrackID uuid.UUID
	PlanDigest      string
	TargetPath      string
	Lyrics          PublicationPreparedLyrics `bun:"lyrics,type:jsonb"`
}

func (g MetadataSourceGuard) metadataSource() PublicationMetadataSource {
	return PublicationMetadataSource{g.ProviderID, g.EditionID, g.ProviderTrackID}
}

type metadataSourceStep struct {
	catalogSelectionStep
	approval MetadataSourceGuard
	lyrics   metadataLyricsPlan
}

func (step metadataSourceStep) replaceGuard(ctx context.Context, tx bun.Tx, request uuid.UUID) error {
	g := step.approval
	if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_source_guard
		WHERE position_id=? AND output_epoch=? AND generation=?`, step.position, step.epoch, g.Generation); err != nil {
		return err
	}
	if step.scope == "" && step.delta == nil {
		return cancelMetadataSourceWork(ctx, tx, step.catalogSelectionStep, localReviewScope, musicbrainzMetadataReconciliationScope)
	}
	source := g.metadataSource()
	if !source.complete() || !source.matches(step.choice) {
		return ErrPublicationAdmissionConflict
	}
	if err := source.checkSelection(ctx, tx, step.lyrics.intent.ReleaseID, step.position); err != nil {
		return err
	}
	// The installed pin must resolve to the same M23 inputs as the simulated
	// edition before it may grant any durable write authority.
	attempt := &TrackPublicationAttempt{Epoch: step.epoch, PositionID: step.position, ExpectedGeneration: &g.Generation}
	current, err := readPublicationAssetCurrentInput(ctx, tx, attempt, step.lyrics.input)
	if err != nil {
		return err
	}
	if !g.acceptsLyrics(current, step.lyrics.input.ProviderTags.Current) {
		return ErrPublicationAdmissionConflict
	}
	if err := step.apply(ctx, tx); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO metadata_source_guard
		(position_id,output_epoch,generation,scope,request_id,provider_id,edition_id,provider_track_id,plan_digest,target_path,lyrics)
		SELECT p.position_id,p.epoch,p.generation,?,?,?,?,?,?,?,?::jsonb FROM track_publication p
		JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=p.epoch AND d.position_id=p.position_id
		WHERE p.position_id=? AND p.epoch=? AND p.generation=? AND d.scope=?`,
		g.Scope, request, g.ProviderID, g.EditionID, g.ProviderTrackID, g.PlanDigest, g.TargetPath,
		string(mustPublicationJSON(g.Lyrics)), step.position, step.epoch, g.Generation, g.Scope)
	if err != nil {
		return err
	}
	return requireRowsAffected(res, 1, "bind metadata source to CURRENT")
}

// Only the winning CURRENT replacement can retire the decision. Its own
// installer settles the observed delta separately, preserving newer work.
// A foreign writer must also discard the guarded payload, even if a merge
// or requeue has advanced the dirty generation since confirmation.
func retireMetadataSourceGuard(ctx context.Context, tx bun.Tx, epoch, position, generation, request uuid.UUID) error {
	var scope string
	var owner uuid.UUID
	err := tx.NewRaw(`DELETE FROM metadata_source_guard
		WHERE position_id=? AND output_epoch=? AND generation=? RETURNING scope,request_id`,
		position, epoch, generation).Scan(ctx, &scope, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		if request != uuid.Nil {
			return ErrPublicationAdmissionConflict
		}
		return nil
	}
	if err != nil {
		return err
	}
	if request == uuid.Nil {
		return cancelMetadataSourceWork(ctx, tx, catalogSelectionStep{epoch: epoch, position: position}, scope)
	}
	if request != owner {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func readMetadataGuard(ctx context.Context, tx bun.Tx, position uuid.UUID) (*MetadataSourceGuard, error) {
	var g MetadataSourceGuard
	err := tx.NewRaw(`SELECT * FROM metadata_source_guard WHERE position_id=?`, position).Scan(ctx, &g)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &g, err
}

// Bind the refresh mode even when settlement no longer has a live delta.
// Local and full catalog projections retain their original digest.
func (g MetadataSourceGuard) planDigest(revision, delta string, changes map[string]MetadataTagChange, catalogSwitch bool) (string, error) {
	if g.Scope == musicbrainzMetadataReconciliationScope && !catalogSwitch {
		return metadataDigest("musicbrainz-refresh", revision, delta, changes, g.Lyrics)
	}
	return metadataDigest(revision, delta, changes, g.Lyrics)
}

func (g *MetadataSourceGuard) Matches(epoch, position uuid.UUID, provider *PublicationProviderTagInput, desired map[string][]string) bool {
	if provider == nil || provider.Refresh == nil {
		return false
	}
	r := provider.Refresh
	if g == nil {
		return r.MetadataRequestID == uuid.Nil
	}
	if !provider.MetadataSource.complete() || provider.MetadataSource != g.metadataSource() {
		return false
	}
	scope := musicbrainzMetadataReconciliationScope
	if !provider.localReview() && (r.DeltaDigest == "" || r.TrackKey != g.ProviderTrackID.String()) {
		return false
	}
	if provider.localReview() {
		scope = localReviewScope
		if g.EditionID != r.LocalEditionID {
			return false
		}
	}
	input := PublicationInputs{ProviderTags: provider, DesiredTags: desired}
	if !input.checkProviderLyrics() || !g.Lyrics.validProviderLyrics(provider.Current) {
		return false
	}
	output, _, err := input.ProviderOutput(&g.Lyrics)
	if err != nil {
		return false
	}
	digest, err := g.planDigest(provider.AuthorityRevision, r.DeltaDigest, metadataTagChanges(provider.Current.Tags, output), r.CatalogSwitch)
	return err == nil && g.RequestID != uuid.Nil && g.PlanDigest == digest && g.OutputEpoch == epoch && g.PositionID == position &&
		g.Generation == provider.Current.Generation && g.Scope == scope && g.RequestID == r.MetadataRequestID &&
		g.TargetPath == r.TargetRelativePath
}

// An already moved file can only settle the frozen decision. Queue changes
// after the native operation remain pending and confer no new write rights.
func checkMetadataGuard(ctx context.Context, tx bun.Tx, epoch, position, release uuid.UUID, input PublicationInputs, settling bool) error {
	return checkMetadataGuardForEdition(ctx, tx, epoch, position, release, input, settling, nil)
}

func checkMetadataGuardForEdition(ctx context.Context, tx bun.Tx, epoch, position, release uuid.UUID, input PublicationInputs, settling bool, choice *metadataEdition) error {
	provider := input.ProviderTags
	g, err := readMetadataGuard(ctx, tx, position)
	if err != nil {
		return err
	}
	if !g.Matches(epoch, position, provider, input.DesiredTags) {
		return ErrPublicationAdmissionConflict
	}
	if g == nil || settling {
		return nil
	}
	attempt := &TrackPublicationAttempt{Epoch: epoch, PositionID: position, ExpectedGeneration: &g.Generation}
	current, err := readAssetInputForEdition(ctx, tx, attempt, input, choice)
	if err != nil {
		return err
	}
	if !g.acceptsLyrics(current, provider.Current) {
		return ErrPublicationAdmissionConflict
	}
	if err := g.metadataSource().checkSelection(ctx, tx, release, position); err != nil {
		return err
	}
	var raw []byte
	err = tx.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, g.Scope).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	if !provider.localReview() {
		var delta PublicationMusicBrainzDelta
		if json.Unmarshal(raw, &delta) != nil || delta.CatalogSwitch != provider.Refresh.CatalogSwitch || delta.Digest() != provider.Refresh.DeltaDigest {
			return ErrPublicationAdmissionConflict
		}
	}
	return nil
}

func checkPreparedMetadataGuard(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs, settling bool) error {
	admitted, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || admitted.ProviderTags == nil || admitted.ProviderTags.Refresh == nil ||
		admitted.ProviderTags.MetadataSource != input.ProviderTags.MetadataSource ||
		admitted.ProviderTags.Refresh.MetadataRequestID != input.ProviderTags.Refresh.MetadataRequestID {
		return ErrPublicationAdmissionConflict
	}
	var release uuid.UUID
	if attempt.ExecutionStart != nil {
		release = attempt.ExecutionStart.ReleaseID
	}
	if input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil {
		if release == uuid.Nil {
			return ErrPublicationAdmissionConflict
		}
		g, err := readMetadataGuard(ctx, tx, attempt.PositionID)
		if err != nil {
			return err
		}
		if g == nil || attempt.PreparedLyrics == nil || *attempt.PreparedLyrics != g.Lyrics {
			return ErrPublicationAdmissionConflict
		}
	}
	return checkMetadataGuard(ctx, tx, attempt.Epoch, attempt.PositionID, release, input, settling)
}

var ErrMetadataSourceAlbumReview = errors.New("album review blocks metadata source installation")

// A fresh permit must still see the same decision and scope after waiting
// on the endpoint writes. Settlement never requires a live dirty scope.
func lockMetadataGuard(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) error {
	var request uuid.UUID
	err := tx.NewRaw(`SELECT g.request_id FROM metadata_source_guard g
		JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id,scope)
		WHERE g.position_id=? AND g.output_epoch=? AND g.generation=? FOR SHARE OF g,d`,
		attempt.PositionID, attempt.Epoch, attempt.ExpectedGeneration).Scan(ctx, &request)
	if errors.Is(err, sql.ErrNoRows) || err == nil && request != input.ProviderTags.Refresh.MetadataRequestID {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	release := attempt.ExecutionStart.ReleaseID
	if err := checkMetadataGuard(ctx, tx, attempt.Epoch, attempt.PositionID, release, input, false); err != nil {
		return err
	}
	if !input.ProviderTags.localReview() {
		// Begin already holds the album FOR SHARE. A separate READ COMMITTED
		// statement sees a review committed while the lock was waiting.
		var active bool
		if err := tx.NewRaw(`SELECT `+activeAlbumReviewSQL+` FROM local_release album WHERE album.id=?`, release).Scan(ctx, &active); err != nil {
			return err
		}
		if active {
			return ErrMetadataSourceAlbumReview
		}
	}
	return nil
}

// ReturnMetadataSourceCandidate releases a refused move only while the
// installer owns the verified private candidate and no permit survives.
// The decision remains attached to CURRENT for a new preview.
func (repository *SetupManagerRepository) ReturnMetadataSourceCandidate(ctx context.Context, guard PublicationDeliveryGuard, digest string, reviewBlocked bool) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readPublicationStartDelivery(ctx, tx, guard, "return metadata source candidate")
		if err != nil || delivery == nil {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		a := &delivery.Attempt
		if a.PreparedCandidate == nil || a.PreparedCandidate.InputsDigest != digest ||
			a.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory ||
			a.ExecutionStart == nil || a.ExecutionStart.NativeResult != nil || a.ExpectedGeneration == nil {
			return ErrPublicationAdmissionConflict
		}
		input := a.ExecutionStart.Inputs
		if input.ProviderTags == nil || input.ProviderTags.Refresh == nil || input.ProviderTags.Refresh.MetadataRequestID == uuid.Nil ||
			!publicationPreparedCandidateInput(a, input) || PublicationPreparedCandidateInputsDigest(a) != digest {
			return ErrPublicationAdmissionConflict
		}
		if err := checkPreparedMetadataGuard(ctx, tx, a, input, true); err != nil {
			return err
		}
		tools, err := readPublicationStartToolHold(ctx, tx, a.OperationID)
		if err != nil {
			return err
		}
		message := "The approved publication destination changed. Review the metadata source again."
		if reviewBlocked && !input.ProviderTags.localReview() {
			message = "Album review blocked the metadata source update. Complete the album review and try again."
		}
		if err := finishPublicationStart(ctx, tx, delivery, nil, tools, "failed", CurrentFirstPublicationReturnedStage, message); err != nil {
			return err
		}
		return releasePublicationStartNamespace(ctx, tx, a)
	})
}
