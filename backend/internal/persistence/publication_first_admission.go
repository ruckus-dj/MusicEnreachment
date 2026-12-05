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
	"github.com/uptrace/bun"
)

// FirstPublicationAdmissionSnapshot is the authoritative database view supplied
// to the service planner while the admission transaction holds its read guards.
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

// ErrPublicationAlbumDiscographyChanged tells the automatic album worker to
// replan when the current provider configuration no longer has the receipt it read.
var ErrPublicationAlbumDiscographyChanged = errors.New("automatic album artist discography is no longer ready")

// PublicationSourceAssociation is the transactionally observed decision row
// needed to authorize a manual first-publication source change.
type PublicationSourceAssociation struct {
	ID                     uuid.UUID
	TrackID                uuid.UUID
	MediaVariantID         uuid.UUID
	SourceMetadataResultID *uuid.UUID
	Selected               bool
	Compatible             bool
	DecisionMethod         string
	PolicyVersion          *string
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
	DiscographyArtistMBID  string
	AutomaticAlbum         *PublicationAutoAlbumRequest
	AutomaticAlbumPosition *AutomaticAlbumPositionAdmission
	// AutomaticAlbumEditionMBID is the exact MusicBrainz edition the service
	// prepared for the grant; uuid.Nil means the release was unlinked. Admission
	// re-reads the binding under its locks and rejects a relink instead of
	// admitting a differently shaped grant.
	AutomaticAlbumEditionMBID uuid.UUID
	// Receipt optionally binds an explicit ordinary first publication to the
	// exact association recorded by a saved matching confirmation. When present,
	// the receipt and live association are re-proven inside the admission
	// transaction before namespace planning or source selection.
	Receipt *MatchingReceiptPublicationSource
}

type AutomaticAlbumPositionAdmission struct {
	Execution   AutomaticAlbumJobExecution
	Fingerprint string
	Lyrics      PublicationPreparedLyrics
}

type firstPublicationAdmissionHook struct {
	digest                 string
	prepare                PrepareFirstPublicationAdmission
	sourceSelection        *FirstPublicationSourceSelection
	coverInput             *PublicationAttemptCoverInput
	discographyArtistMBID  string
	automaticAlbum         *PublicationAutoAlbumRequest
	automaticAlbumEdition  uuid.UUID
	automaticAlbumPosition *AutomaticAlbumPositionAdmission
	receipt                *MatchingReceiptPublicationSource
}

// AdmitFirstPublicationFromPreview binds native namespace planning to this same
// transaction's first-publication snapshot and existing admission/reservation path.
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
	var albumPosition *AutomaticAlbumPositionAdmission
	if first.AutomaticAlbumPosition != nil {
		position := *first.AutomaticAlbumPosition
		if first.AutomaticAlbum == nil || position.Execution.ID <= 0 || position.Execution.Attempt <= 0 || position.Fingerprint == "" || position.Lyrics.Validate() != nil {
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
	request.firstAdmission = &firstPublicationAdmissionHook{digest: first.PreviewDigest, prepare: first.PrepareFirst, sourceSelection: selection, discographyArtistMBID: first.DiscographyArtistMBID, automaticAlbum: first.AutomaticAlbum, automaticAlbumEdition: first.AutomaticAlbumEditionMBID, automaticAlbumPosition: albumPosition, receipt: receipt}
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
		if association.PolicyVersion != nil {
			policy := *association.PolicyVersion
			result.Associations[i].PolicyVersion = &policy
		}
	}
	return result
}

func (repository *SetupManagerRepository) applyFirstPublicationSourceSelection(ctx context.Context, tx bun.Tx, position, epoch, pipelineParent uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput, selection FirstPublicationSourceSelection) error {
	trackID, changed, err := applyTrackSourceSelection(ctx, tx, position, source, frozen, selection, "admit first publication")
	if err != nil || !changed {
		return err
	}
	var positions []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM release_track WHERE track_id=? ORDER BY id`, trackID).Scan(ctx, &positions); err != nil {
		return fmt.Errorf("admit first publication: list source-borrowing positions: %w", err)
	}
	if err := repository.RequestPublicationReconciliationWith(ctx, tx, epoch, positions, []string{"source_selection"}); err != nil {
		return fmt.Errorf("admit first publication: request source-selection reconciliation: %w", err)
	}
	if pipelineParent != uuid.Nil {
		return recordScanPipelinePublicationEvents(ctx, tx, pipelineParent, epoch, positions)
	}
	return nil
}

// applyTrackSourceSelection validates a complete association witness and changes
// only selection state. Callers own reconciliation fanout and its ordering.
func applyTrackSourceSelection(ctx context.Context, tx bun.Tx, position uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput, selection FirstPublicationSourceSelection, errorContext string) (uuid.UUID, bool, error) {
	var trackID uuid.UUID
	if err := tx.NewRaw(`SELECT track_id FROM release_track WHERE id=?`, position).Scan(ctx, &trackID); err != nil {
		return uuid.Nil, false, fmt.Errorf("%s: read selected track: %w", errorContext, err)
	}
	var current []TrackSource
	if err := tx.NewSelect().Model(&current).Where("track_id=?", trackID).Order("id ASC").For("UPDATE").Scan(ctx); err != nil && err != sql.ErrNoRows {
		return uuid.Nil, false, fmt.Errorf("%s: lock source associations: %w", errorContext, err)
	}
	if len(current) != len(selection.Associations) || selection.AssociationID == uuid.Nil {
		return uuid.Nil, false, fmt.Errorf("%s: source association witness changed: %w", errorContext, ErrPublicationAdmissionConflict)
	}
	selectedFound := false
	for i, actual := range current {
		witness := selection.Associations[i]
		if actual.ID != witness.ID || actual.TrackID != witness.TrackID || actual.MediaVariantID != witness.MediaVariantID || !sameOptionalUUID(actual.SourceMetadataResultID, witness.SourceMetadataResultID) || actual.Selected != witness.Selected || actual.Compatible != witness.Compatible || actual.DecisionMethod != witness.DecisionMethod || !sameOptionalString(actual.PolicyVersion, witness.PolicyVersion) || !bytes.Equal(actual.Metadata, witness.Metadata) || !actual.UpdatedAt.Equal(witness.UpdatedAt) {
			return uuid.Nil, false, fmt.Errorf("%s: source association witness changed: %w", errorContext, ErrPublicationAdmissionConflict)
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
	if _, err := tx.NewRaw(`UPDATE track_source SET selected=false, updated_at=now() WHERE track_id=? AND id<>? AND selected=true`, trackID, selection.AssociationID).Exec(ctx); err != nil {
		return uuid.Nil, false, fmt.Errorf("%s: deselect prior source associations: %w", errorContext, err)
	}
	if _, err := tx.NewRaw(`UPDATE track_source SET selected=true, updated_at=now() WHERE id=? AND selected=false`, selection.AssociationID).Exec(ctx); err != nil {
		return uuid.Nil, false, fmt.Errorf("%s: select source association: %w", errorContext, err)
	}
	return trackID, true, nil
}

func (repository *SetupManagerRepository) prepareFirstPublicationAdmission(ctx context.Context, tx bun.Tx, request PublicationAdmission) ([]PublicationNamespaceNode, error) {
	hook := request.firstAdmission
	if hook == nil || hook.prepare == nil {
		return nil, fmt.Errorf("admit first publication: missing planner")
	}
	if err := lockFirstPublicationAdmissionReadGuards(ctx, tx, hook.sourceSelection != nil, "admit first publication"); err != nil {
		return nil, err
	}
	if hook.receipt != nil {
		if request.Source == nil {
			return nil, fmt.Errorf("admit first publication: matching receipt requires an explicit source: %w", ErrPublicationAdmissionConflict)
		}
		if err := readMatchingReceiptPublicationSource(ctx, tx, request.ExpectedReleaseID, request.PositionID, request.Source.MediaVariantID, *hook.receipt); err != nil {
			return nil, err
		}
	}
	if hook.automaticAlbum != nil {
		if hook.automaticAlbumPosition != nil {
			// Admission consumes the position in this transaction. Acquire
			// the write lock before taking any shared reads of the grant.
			row, _, err := lockAutomaticAlbumPrerequisites(ctx, tx, hook.automaticAlbum.ApplyOperationID, hook.automaticAlbum.Delivery)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return nil, ErrPublicationAdmissionConflict
			}
		}
		if err := validatePublicationAutoAlbum(ctx, tx, request, hook.automaticAlbum); err != nil {
			return nil, err
		}
		// The service prepared one exact edition (or an unlinked Local grant).
		// Re-read the binding under the same transaction locks before allowing
		// the saved artwork to authorize installation.
		if err := validateAutomaticAlbumArtworkGrant(ctx, tx, request.ExpectedReleaseID, hook.automaticAlbumEdition); err != nil {
			return nil, err
		}
		if hook.automaticAlbumPosition != nil {
			expected := hook.automaticAlbumPosition
			ready, err := lockAutomaticAlbumReadyPosition(ctx, tx, AutomaticAlbumPositionArgs{
				ApplyOperationID: hook.automaticAlbum.ApplyOperationID,
				Delivery:         hook.automaticAlbum.Delivery,
				PositionID:       request.PositionID,
			}, expected.Execution)
			if err != nil {
				return nil, err
			}
			if ready == nil || ready.Input.PositionID != request.PositionID ||
				ready.Input.Fingerprint != expected.Fingerprint || ready.Lyrics != expected.Lyrics {
				return nil, fmt.Errorf("admit first publication: automatic album position changed: %w", ErrPublicationAdmissionConflict)
			}
		}
	}
	var snapshot FirstPublicationAdmissionSnapshot
	if err := readLibraryFirstPublicationContextTx(ctx, tx, request.ExpectedReleaseID, request.PositionID, &snapshot.Context); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("admit first publication: context changed: %w", ErrPublicationAdmissionConflict)
		}
		return nil, fmt.Errorf("admit first publication: read context: %w", err)
	}
	snapshot.Settings = make(map[string]string)
	var settings []AppSetting
	if err := tx.NewSelect().Model(&settings).Scan(ctx); err != nil {
		return nil, fmt.Errorf("admit first publication: read settings: %w", err)
	}
	for _, setting := range settings {
		snapshot.Settings[setting.Name] = setting.Value
	}
	if hook.discographyArtistMBID != "" {
		artist, err := canonicalArtistMBID(hook.discographyArtistMBID)
		if err != nil {
			return nil, ErrPublicationAdmissionConflict
		}
		var complete bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_artist_discography completion
			JOIN provider_source source ON source.id=completion.provider_source_id AND source.provider_id=completion.provider_id
			JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
			WHERE completion.artist_mbid=? AND completion.configuration_identity=?
			AND source.configuration_identity=completion.configuration_identity
			AND completion.release_mbids IS NOT NULL AND completion.content_revision IS NOT NULL
		)`, artist, snapshot.Settings["musicbrainz_config_identity"]).Scan(ctx, &complete); err != nil {
			return nil, fmt.Errorf("read first publication artist discography: %w", err)
		}
		if !complete {
			if hook.automaticAlbum != nil {
				return nil, ErrPublicationAlbumDiscographyChanged
			}
			return nil, ErrPublicationAdmissionConflict
		}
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
	snapshot.PreviewDigest = hook.digest
	authoritativeCoverInput, err := readEffectiveReleaseCoverInput(ctx, tx, request.ExpectedReleaseID, snapshot.Context.EffectiveCover)
	if err != nil {
		return nil, fmt.Errorf("admit first publication: read effective cover receipt: %w", err)
	}
	authoritativeCoverInput.PositionID = request.PositionID
	snapshot.CoverInput = clonePublicationAttemptCoverInput(authoritativeCoverInput)
	// Detach every mutable request component before handing it to service code.
	plannerRequest := request
	plannerRequest.firstAdmission = nil
	plannerRequest.reconciliationGuard = nil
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
	manifest, err := hook.prepare(ctx, snapshot, plannerRequest)
	if err != nil {
		return nil, fmt.Errorf("admit first publication: prepare native namespace: %w", err)
	}
	if err := validatePublicationManifest(manifest); err != nil {
		return nil, err
	}
	coverInput := authoritativeCoverInput
	hook.coverInput = &coverInput
	return manifest, nil
}

func lockFirstPublicationAdmissionReadGuards(ctx context.Context, tx bun.Tx, sourceSelection bool, errorContext string) error {
	// Provider refresh writes accepted source evidence before updating the shared
	// provider graph. Acquire these guards before the provider/artist guards below
	// so admission and refresh use the same source-before-graph lock order.
	providerSourceTables := []string{
		"provider_source",
		"provider_source_entity",
		"provider_release",
		"provider_local_release",
	}
	for _, table := range providerSourceTables {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+table+" IN SHARE MODE"); err != nil {
			return fmt.Errorf("%s: guard %s: %w", errorContext, table, err)
		}
	}
	tables := []string{
		"app_setting", "local_artist", "local_recording", "local_release", "local_track", "media_variant", "release_publication_cover",
		"provider", "provider_artist", "provider_local_artist", "publication_namespace_claim", "publication_namespace_reservation", "release_artist", "release_track",
		"source_analysis_step", "source_analysis_work", "source_location", "source_root", "source_work_variant_identity",
		"tool_installation", "track_artist", "track_source",
	}
	for _, table := range tables {
		mode := "SHARE"
		if table == "track_source" && sourceSelection {
			mode = "SHARE ROW EXCLUSIVE"
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+table+" IN "+mode+" MODE"); err != nil {
			return fmt.Errorf("%s: guard %s: %w", errorContext, table, err)
		}
	}
	return nil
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
