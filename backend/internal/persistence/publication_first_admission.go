package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// FirstPublicationAdmissionSnapshot is the authoritative database view supplied
// to the service planner after releasing the read transaction.
type FirstPublicationAdmissionSnapshot struct {
	Context       *LibraryFirstPublicationContext
	Settings      map[string]string
	Installations []ToolInstallation
	Claims        []PublicationNamespaceClaim
	PreviewDigest string
	CoverInput    PublicationAttemptCoverInput
}

// PrepareFirstPublicationAdmission plans the final native namespace from the
// transactionally consistent snapshot. It must reject stale or mismatched
// preview/frozen inputs rather than silently replanning them.
type PrepareFirstPublicationAdmission func(context.Context, FirstPublicationAdmissionSnapshot, PublicationAdmission) ([]PublicationNamespaceNode, error)

// PublicationSourceAssociation is the transactionally observed decision row
// needed to authorize a manual first-publication source change.
type PublicationSourceAssociation struct {
	ID                     uuid.UUID
	TrackID                uuid.UUID
	MediaVariantID         domain.MediaVariantID
	SourceMetadataResultID *uuid.UUID
	Selected               bool
	Compatible             bool
	DecisionMethod         string
	DecisionOrigin         *string
	Metadata               json.RawMessage
	UpdatedAt              time.Time
}

// FirstPublicationSourceSelection is a complete witness for the current
// association set, not a selector that can be detached from its preview.
type FirstPublicationSourceSelection struct {
	AssociationID uuid.UUID
	Associations  []PublicationSourceAssociation
}

type FirstPublicationAdmission struct {
	PublicationAdmission
	PreviewDigest          string
	PrepareFirst           PrepareFirstPublicationAdmission
	SourceSelection        *FirstPublicationSourceSelection
	AutomaticAlbum         *PublicationAutoAlbumRequest
	AutomaticAlbumPosition *AutomaticAlbumPositionAdmission
	// ConfirmedOutputRoot keeps the explicit first-publication destination
	// fixed while execution refreshes derived inputs.
	ConfirmedOutputRoot string
	// Receipt optionally binds an explicit ordinary first publication to the
	// exact association recorded by a saved matching confirmation. When present,
	// the receipt and live association are re-proven inside the admission
	// transaction before namespace planning or source selection.
	Receipt *MatchingReceiptPublicationSource
}

type AutomaticAlbumPositionAdmission struct {
	Execution   AutomaticAlbumJobExecution
	Lyrics      PublicationPreparedLyrics
	CurrentData bool
	Namespace   *CurrentFirstPublicationNamespace
}

type firstPublicationAdmissionHook struct {
	metadataReleaseID        uuid.UUID
	digest                   string
	prepare                  PrepareFirstPublicationAdmission
	sourceSelection          *FirstPublicationSourceSelection
	coverInput               *PublicationAttemptCoverInput
	automaticAlbum           *PublicationAutoAlbumRequest
	automaticAlbumPosition   *AutomaticAlbumPositionAdmission
	selectCurrentAlbumSource bool
	receipt                  *MatchingReceiptPublicationSource
	confirmedOutputRoot      string
}

// AdmitFirstPublicationFromPreview plans from one snapshot, then reserves
// the concrete namespace and delivery in the admission transaction.
func (repository *SetupManagerRepository) AdmitFirstPublicationFromPreview(ctx context.Context, first FirstPublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	return repository.admitFirstPublicationFromPreview(ctx, first, client, false)
}

// AdmitDefaultFirstPublicationFromPreview authorizes service-planned automatic
// source selection for a confirmed default preview, without a reconciliation
// delivery guard. Generic first-publication admissions cannot request this mode.
func (repository *SetupManagerRepository) AdmitDefaultFirstPublicationFromPreview(ctx context.Context, first FirstPublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	return repository.admitFirstPublicationFromPreview(ctx, first, client, true)
}

// AdmitAutomaticAlbumFirstPublication consumes a server-owned matching grant,
// not a confirmation supplied by a user.
func (repository *SetupManagerRepository) AdmitAutomaticAlbumFirstPublication(ctx context.Context, first FirstPublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	if first.AutomaticAlbum == nil {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	return repository.admitFirstPublicationFromPreview(ctx, first, client, true)
}

func (repository *SetupManagerRepository) admitFirstPublicationFromPreview(ctx context.Context, first FirstPublicationAdmission, client RiverInserter, automaticSelection bool) (uuid.UUID, error) {
	request := first.PublicationAdmission
	if client == nil || first.PrepareFirst == nil || !validFirstPublicationPreviewDigest(first.PreviewDigest) ||
		request.ExpectedReleaseID == uuid.Nil || request.PositionID == uuid.Nil || request.ExpectedEpoch == uuid.Nil ||
		request.CandidateGeneration == uuid.Nil || request.IntentKind != "audio" || request.ExpectedGeneration != nil {
		return uuid.Nil, fmt.Errorf("admit first publication: invalid preview admission")
	}
	frozen, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil {
		return uuid.Nil, fmt.Errorf("admit first publication: invalid frozen inputs: %w", err)
	}
	if automaticSelection && frozen.SourceAuthorityMode != "automatic" {
		return uuid.Nil, fmt.Errorf("admit first publication: automatic selection requires automatic source authority")
	}
	if !automaticSelection && first.SourceSelection != nil && frozen.SourceAuthorityMode != "manual" {
		return uuid.Nil, fmt.Errorf("admit first publication: explicit selection requires manual source authority")
	}
	if automaticSelection && first.SourceSelection == nil {
		return uuid.Nil, fmt.Errorf("admit first publication: automatic source selection witness is required")
	}
	if first.Receipt != nil {
		if automaticSelection || first.AutomaticAlbum != nil || first.SourceSelection == nil ||
			frozen.SourceAuthorityMode != "manual" || request.Source == nil ||
			!validMatchingReceiptPublicationSource(*first.Receipt) ||
			first.SourceSelection.AssociationID != first.Receipt.TrackSourceID {
			return uuid.Nil, fmt.Errorf("admit first publication: invalid matching receipt admission: %w", ErrPublicationAdmissionConflict)
		}
	}
	if (first.AutomaticAlbum != nil) != (first.AutomaticAlbumPosition != nil) {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	var albumPosition *AutomaticAlbumPositionAdmission
	if first.AutomaticAlbumPosition != nil {
		position := *first.AutomaticAlbumPosition
		if !position.CurrentData || position.Execution.ID <= 0 || position.Execution.Attempt <= 0 ||
			position.Lyrics.Validate() != nil {
			return uuid.Nil, fmt.Errorf("admit first publication: invalid automatic album position receipt: %w", ErrPublicationAdmissionConflict)
		}
		albumPosition = &position
	}
	var selection *FirstPublicationSourceSelection
	if first.SourceSelection != nil {
		copySelection := cloneFirstPublicationSourceSelection(*first.SourceSelection)
		selection = &copySelection
	}
	var receipt *MatchingReceiptPublicationSource
	if first.Receipt != nil {
		copyReceipt := *first.Receipt
		receipt = &copyReceipt
	}
	request.firstAdmission = &firstPublicationAdmissionHook{digest: first.PreviewDigest, prepare: first.PrepareFirst, sourceSelection: selection, automaticAlbum: first.AutomaticAlbum, automaticAlbumPosition: albumPosition, receipt: receipt, confirmedOutputRoot: first.ConfirmedOutputRoot}
	return repository.AdmitPublication(ctx, request, client)
}

func validMatchingReceiptPublicationSource(receipt MatchingReceiptPublicationSource) bool {
	return receipt.RequestID != uuid.Nil && receipt.TrackSourceID != uuid.Nil &&
		(receipt.Kind == MatchingReceiptKindManual || receipt.Kind == MatchingReceiptKindLocal)
}

func cloneFirstPublicationSourceSelection(selection FirstPublicationSourceSelection) FirstPublicationSourceSelection {
	result := FirstPublicationSourceSelection{AssociationID: selection.AssociationID, Associations: make([]PublicationSourceAssociation, len(selection.Associations))}
	for i, association := range selection.Associations {
		result.Associations[i] = association
		result.Associations[i].Metadata = append(json.RawMessage(nil), association.Metadata...)
		if association.SourceMetadataResultID != nil {
			id := *association.SourceMetadataResultID
			result.Associations[i].SourceMetadataResultID = &id
		}
		if association.DecisionOrigin != nil {
			origin := *association.DecisionOrigin
			result.Associations[i].DecisionOrigin = &origin
		}
	}
	return result
}

func (repository *SetupManagerRepository) applyFirstPublicationSourceSelection(ctx context.Context, tx bun.Tx, position, epoch, pipelineParent uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput, selection FirstPublicationSourceSelection) error {
	trackID, changed, err := applyTrackSourceSelection(ctx, tx, position, source, frozen, selection, "admit first publication")
	if err != nil || !changed {
		return err
	}
	// First publication is handled by explicit admission, not reconciliation.
	// Notify other positions that borrow the selected track, including any with
	// a retained first attempt.
	var positions []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM release_track WHERE track_id=? AND id<>? ORDER BY id`, trackID, position).
		Scan(ctx, &positions); err != nil {
		return fmt.Errorf("admit first publication: list source-borrowing positions: %w", err)
	}
	if len(positions) == 0 {
		return nil
	}
	requested, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, []string{"source_selection"})
	if err != nil {
		return fmt.Errorf("admit first publication: request source-selection reconciliation: %w", err)
	}
	return recordScanPipelinePublicationEvents(ctx, tx, pipelineParent, epoch, requested)
}

var errPublicationSourceSelectionChanged = fmt.Errorf("source association witness changed: %w", ErrPublicationAdmissionConflict)

// applyTrackSourceSelection validates a complete association witness and changes
// only selection state. Callers own reconciliation fanout and its ordering.
func applyTrackSourceSelection(ctx context.Context, tx bun.Tx, position uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput, selection FirstPublicationSourceSelection, errorContext string) (uuid.UUID, bool, error) {
	var trackID uuid.UUID
	if err := tx.NewRaw(`SELECT track_id FROM release_track WHERE id=?`, position).Scan(ctx, &trackID); err != nil {
		return uuid.Nil, false, fmt.Errorf("%s: read selected track: %w", errorContext, err)
	}
	var current []TrackSource
	if err := tx.NewSelect().Model(&current).Where("track_id=?", trackID).Order("id ASC").Scan(ctx); err != nil && err != sql.ErrNoRows {
		return uuid.Nil, false, fmt.Errorf("%s: read source associations: %w", errorContext, err)
	}
	if selection.AssociationID == uuid.Nil {
		return uuid.Nil, false, fmt.Errorf("%s: source association witness has no selection: %w", errorContext, ErrPublicationAdmissionConflict)
	}
	if len(current) != len(selection.Associations) {
		return uuid.Nil, false, fmt.Errorf("%s: %w", errorContext, errPublicationSourceSelectionChanged)
	}
	selectedFound := false
	for i, actual := range current {
		witness := selection.Associations[i]
		if actual.ID != witness.ID || actual.TrackID != witness.TrackID || actual.MediaVariantID != witness.MediaVariantID || !sameOptionalUUID(actual.SourceMetadataResultID, witness.SourceMetadataResultID) || actual.Selected != witness.Selected || actual.Compatible != witness.Compatible || actual.DecisionMethod != witness.DecisionMethod || !sameOptionalString(actual.DecisionOrigin, witness.DecisionOrigin) || !bytes.Equal(actual.Metadata, witness.Metadata) || !actual.UpdatedAt.Equal(witness.UpdatedAt) {
			return uuid.Nil, false, fmt.Errorf("%s: %w", errorContext, errPublicationSourceSelectionChanged)
		}
		if actual.ID == selection.AssociationID {
			if actual.TrackID != trackID || actual.MediaVariantID != frozen.MediaVariantID || !actual.Compatible {
				return uuid.Nil, false, fmt.Errorf("%s: selected source association is incompatible: %w", errorContext, ErrPublicationAdmissionConflict)
			}
			selectedFound = true
		}
	}
	if !selectedFound || source.MediaVariantID != frozen.MediaVariantID {
		return uuid.Nil, false, fmt.Errorf("%s: selected source association does not match source input: %w", errorContext, ErrPublicationAdmissionConflict)
	}
	changed := false
	for _, actual := range current {
		chosen := actual.ID == selection.AssociationID
		if actual.Selected == chosen {
			continue
		}
		changed = true
		if err := rejectCleanupOwnedSourceVariant(ctx, tx, actual.MediaVariantID); err != nil {
			if errors.Is(err, ErrSourceCleanupOwned) {
				return uuid.Nil, false, fmt.Errorf("%s: changed source association is cleanup-owned: %w: %w", errorContext, ErrPublicationAdmissionConflict, err)
			}
			return uuid.Nil, false, fmt.Errorf("%s: changed source association is cleanup-owned: %w", errorContext, err)
		}
		var held bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_source_hold WHERE media_variant_id=?)`, actual.MediaVariantID).Scan(ctx, &held); err != nil {
			return uuid.Nil, false, fmt.Errorf("%s: check changed source variant hold: %w", errorContext, err)
		}
		if held {
			return uuid.Nil, false, fmt.Errorf("%s: changed source association is held: %w", errorContext, ErrPublicationAdmissionConflict)
		}
		type sourceWorkIdentity struct {
			WorkID            uuid.UUID  `bun:"work_id"`
			SourceRootID      uuid.UUID  `bun:"source_root_id"`
			CurrentLocationID *uuid.UUID `bun:"current_location_id"`
		}
		var identities []sourceWorkIdentity
		if err := tx.NewRaw(`SELECT identity.work_id, work.source_root_id, work.current_location_id FROM source_work_variant_identity identity JOIN source_analysis_work work ON work.id=identity.work_id WHERE identity.media_variant_id=? ORDER BY identity.work_id`, actual.MediaVariantID).Scan(ctx, &identities); err != nil {
			return uuid.Nil, false, fmt.Errorf("%s: read changed source identities: %w", errorContext, err)
		}
		for _, identity := range identities {
			var locationID uuid.UUID
			if identity.CurrentLocationID != nil {
				locationID = *identity.CurrentLocationID
			}
			held, err := sourceHoldExists(ctx, tx, identity.SourceRootID, locationID, identity.WorkID)
			if err != nil {
				return uuid.Nil, false, fmt.Errorf("%s: check changed source hold: %w", errorContext, err)
			}
			if held {
				return uuid.Nil, false, fmt.Errorf("%s: changed source association is held: %w", errorContext, ErrPublicationAdmissionConflict)
			}
		}
	}
	if !changed {
		return trackID, false, nil
	}
	// Release only the observed selection, never a choice made by another
	// writer. The unique selected-track index arbitrates an absent predecessor.
	for _, selectNext := range []bool{false, true} {
		for _, row := range current {
			if (row.ID == selection.AssociationID) != selectNext || row.Selected == selectNext {
				continue
			}
			result, err := trackSourceWrite(tx, `UPDATE track_source SET selected=?,updated_at=now()
				WHERE id=? AND track_id=? AND media_variant_id=? AND selected=? AND updated_at=?
				AND source_metadata_result_id IS NOT DISTINCT FROM ? AND compatible=? AND decision_method=?
				AND decision_origin IS NOT DISTINCT FROM ? AND metadata=?::jsonb`,
				selectNext, row.ID, trackID, row.MediaVariantID, row.Selected, row.UpdatedAt,
				row.SourceMetadataResultID, row.Compatible, row.DecisionMethod, row.DecisionOrigin, row.Metadata).Exec(ctx)
			if err != nil {
				var pg *pgconn.PgError
				if errors.As(err, &pg) && pg.ConstraintName == "track_source_one_selected_idx" {
					return uuid.Nil, false, errors.Join(err, errPublicationSourceSelectionChanged)
				}
				return uuid.Nil, false, fmt.Errorf("%s: change selected source: %w", errorContext, err)
			}
			if n, err := result.RowsAffected(); err != nil {
				return uuid.Nil, false, fmt.Errorf("%s: count changed source associations: %w", errorContext, err)
			} else if n != 1 {
				return uuid.Nil, false, fmt.Errorf("%s: %w", errorContext, errPublicationSourceSelectionChanged)
			}
		}
	}
	return trackID, true, nil
}

func validateFirstAdmissionGrant(ctx context.Context, tx bun.Tx, request PublicationAdmission) error {
	hook := request.firstAdmission
	if hook.receipt != nil {
		if request.Source == nil {
			return fmt.Errorf("admit first publication: matching receipt requires an explicit source: %w", ErrPublicationAdmissionConflict)
		}
		if err := readMatchingReceiptPublicationSource(ctx, tx, request.ExpectedReleaseID, request.PositionID, request.Source.MediaVariantID, *hook.receipt); err != nil {
			return err
		}
	}
	if hook.automaticAlbum != nil {
		if err := validatePublicationAutoAlbum(ctx, tx, request, hook.automaticAlbum); err != nil {
			return err
		}
		if hook.automaticAlbumPosition != nil {
			expected := hook.automaticAlbumPosition
			ready, err := readAutomaticAlbumReadyPosition(ctx, tx, AutomaticAlbumPositionArgs{
				ApplyOperationID: hook.automaticAlbum.ApplyOperationID,
				Delivery:         hook.automaticAlbum.Delivery,
				PositionID:       request.PositionID,
			}, expected.Execution)
			if err != nil {
				return err
			}
			if ready == nil {
				return fmt.Errorf("admit first publication: automatic album position changed: %w: %w", ErrPublicationAlbumDeliveryStale, ErrPublicationAdmissionConflict)
			}
		}
	}
	return nil
}

// Snapshot the catalog without retaining a connection while the native planner
// runs. The write transaction separately validates the grant, source and slot.
func (repository *SetupManagerRepository) planAudioAdmission(ctx context.Context, request *PublicationAdmission, input PublicationInputs) ([]PublicationNamespaceNode, error) {
	var prepare PrepareFirstPublicationAdmission
	if request.firstAdmission != nil {
		prepare = request.firstAdmission.prepare
	} else {
		prepare = request.sourceRepublishAdmission.prepare
	}
	if prepare == nil {
		return nil, ErrPublicationAdmissionConflict
	}
	var snapshot *FirstPublicationAdmissionSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readAudioAdmissionSnapshot(ctx, tx, *request, input)
		if err != nil {
			return err
		}
		return tx.NewRaw(`SELECT `+audioPlanningWitnessSQL+`::text`, bun.List(publicationPlanningKeys), request.ExpectedReleaseID).Scan(ctx, &request.planningWitness)
	})
	if err != nil {
		return nil, err
	}
	if request.firstAdmission != nil {
		request.firstAdmission.metadataReleaseID = snapshot.Context.MetadataReleaseID
	}
	// Detach every mutable request component before handing it to service code.
	plannerRequest := *request
	plannerRequest.planningWitness = ""
	plannerRequest.firstAdmission = nil
	plannerRequest.sourceRepublishAdmission = nil
	plannerRequest.reconciliationGuard = nil
	plannerRequest.NamespacePlan = nil
	plannerRequest.FrozenInputs = append(json.RawMessage(nil), request.FrozenInputs...)
	plannerRequest.Tools = append([]SourceAnalysisToolSelection(nil), request.Tools...)
	plannerRequest.NamespaceManifest = append([]PublicationNamespaceNode(nil), request.NamespaceManifest...)
	if request.ExpectedGeneration != nil {
		generation := *request.ExpectedGeneration
		plannerRequest.ExpectedGeneration = &generation
	}
	if request.Source != nil {
		source := *request.Source
		plannerRequest.Source = &source
	}
	claims := append([]PublicationNamespaceClaim(nil), snapshot.Claims...)
	manifest, err := prepare(ctx, *snapshot, plannerRequest)
	if err != nil {
		return nil, fmt.Errorf("admit first publication: prepare native namespace: %w", err)
	}
	if err := validatePublicationManifest(manifest); err != nil {
		return nil, err
	}
	request.NamespacePlan = CapturePublicationNamespacePlan(manifest, claims)
	return manifest, nil
}

func readAudioAdmissionSnapshot(ctx context.Context, tx bun.Tx, request PublicationAdmission, input PublicationInputs) (*FirstPublicationAdmissionSnapshot, error) {
	hook := request.firstAdmission
	currentAlbum := hook != nil && hook.automaticAlbumPosition != nil && hook.automaticAlbumPosition.CurrentData
	var snapshot FirstPublicationAdmissionSnapshot
	if err := readLibraryFirstPublicationContextTx(ctx, tx, request.ExpectedReleaseID, request.PositionID, &snapshot.Context); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("admit first publication: context changed: %w", ErrPublicationAdmissionConflict)
		}
		return nil, fmt.Errorf("admit first publication: read context: %w", err)
	}
	if currentAlbum {
		if snapshot.Context.Library.ActiveEpoch != request.ExpectedEpoch || snapshot.Context.Library.Current != nil {
			return nil, ErrAutomaticAlbumPositionSuperseded
		}
		if active := snapshot.Context.Library.ActiveAttempt; active != nil {
			return nil, AutomaticAlbumPositionBusy{OwnerOperationID: active.ID}
		}
		if hook.sourceSelection == nil || request.Source == nil {
			return nil, ErrPublicationAdmissionConflict
		}
		grant := hook.automaticAlbum
		method := grant.PositionSourceDecisionMethod(request.PositionID)
		eligible, selected := false, false
		for _, association := range snapshot.Context.SourceAssociations {
			if association.Selected && (association.DecisionMethod != method || association.ID != hook.sourceSelection.AssociationID) {
				return nil, ErrAutomaticAlbumCurrentSourceChanged
			}
			if association.ID == hook.sourceSelection.AssociationID && association.MediaVariantID == request.Source.MediaVariantID {
				eligible = association.Compatible && association.DecisionMethod == method &&
					grant.AllowsPositionSource(request.PositionID, *request.Source, association.ID)
				selected = association.Selected
			}
		}
		if !eligible {
			return nil, ErrAutomaticAlbumCurrentSourceChanged
		}
		if !selected {
			// A compatible automatic candidate may become selected in the
			// same transaction as admission, never over a competing choice.
			witness := cloneFirstPublicationSourceSelection(FirstPublicationSourceSelection{
				AssociationID: hook.sourceSelection.AssociationID,
				Associations:  snapshot.Context.SourceAssociations,
			})
			hook.sourceSelection = &witness
			hook.selectCurrentAlbumSource = true
		}
	}
	snapshot.Settings = make(map[string]string)
	var settings []AppSetting
	if err := tx.NewSelect().Model(&settings).Scan(ctx); err != nil {
		return nil, fmt.Errorf("admit first publication: read settings: %w", err)
	}
	for _, setting := range settings {
		snapshot.Settings[setting.Name] = setting.Value
	}
	snapshot.Installations = make([]ToolInstallation, 0)
	if err := tx.NewSelect().Model(&snapshot.Installations).Where("package_kind = ? AND state = ?", "ffmpeg", "ready").Scan(ctx); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("admit first publication: read ffmpeg installations: %w", err)
	}
	snapshot.Claims = make([]PublicationNamespaceClaim, 0)
	claims, err := readPublicationNamespaceClaims(ctx, tx, request.ExpectedEpoch)
	if err != nil {
		return nil, fmt.Errorf("admit first publication: read namespace claims: %w", err)
	}
	snapshot.Claims = claims
	if hook == nil {
		if err := validateSourceRepublishSnapshot(ctx, tx, request, input); err != nil {
			return nil, err
		}
		return &snapshot, nil
	}
	snapshot.PreviewDigest = hook.digest
	authoritativeCoverInput, err := readEffectiveReleaseCoverInput(ctx, tx, request.ExpectedReleaseID, snapshot.Context.EffectiveCover)
	if err != nil {
		return nil, fmt.Errorf("admit first publication: read effective cover receipt: %w", err)
	}
	authoritativeCoverInput.PositionID = request.PositionID
	snapshot.CoverInput = clonePublicationAttemptCoverInput(authoritativeCoverInput)
	if currentAlbum {
		ready, err := automaticAlbumSnapshotCover(ctx, tx, snapshot.Context)
		if err != nil {
			return nil, err
		}
		if !ready {
			return nil, ErrAutomaticAlbumCurrentCoverNotReady
		}
	}
	hook.coverInput = &authoritativeCoverInput
	return &snapshot, nil
}

func validFirstPublicationPreviewDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, char := range digest {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') && (char < 'A' || char > 'F') {
			return false
		}
	}
	return true
}
