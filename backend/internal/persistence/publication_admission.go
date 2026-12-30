package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// ErrPublicationAdmissionConflict reports that authoritative publication state
// changed or refuses the requested admission.
var (
	ErrPublicationAdmissionConflict = errors.New("publication admission conflicts with current state")

	// Refine the diagnostic without changing the admission contract or retry policy.
	ErrPublicationAdmissionInputsChanged = fmt.Errorf("%w", ErrPublicationAdmissionConflict)
	ErrPublicationAdmissionBusy          = fmt.Errorf("%w", ErrPublicationAdmissionConflict)
	ErrAutomaticAlbumInvalidLookup       = fmt.Errorf("%w", ErrPublicationAdmissionConflict)
)

// PublicationAdmissionConflictReason reports only a fixed diagnostic code
// for a recognized witness failure, never the underlying error text.
func PublicationAdmissionConflictReason(err error) string {
	var conflict publicationNamespaceConflict
	if errors.As(err, &conflict) {
		return conflict.reason
	}
	switch {
	case errors.Is(err, errPublicationSourceSelectionChanged),
		errors.Is(err, ErrAutomaticAlbumCurrentSourceChanged):
		return "source_association_changed"
	case errors.Is(err, ErrPublicationSlotClaimLost):
		// The slot write checks both ownership and the planning witness.
		// It does not expose which predicate failed.
		return "position_slot_witness_changed"
	case errors.Is(err, ErrPublicationNamespaceChanged):
		return "namespace_changed"
	default:
		return ""
	}
}

// PublicationNamespaceNode is a caller-planned namespace reservation. CanonicalKey
// must use the caller's probed filesystem-equivalence rules; no path policy is
// inferred here.
type PublicationNamespaceNode struct {
	CanonicalKey   string `json:"canonical_key"`
	RelativePath   string `json:"relative_path"`
	NodeKind       string `json:"node_kind"`
	DirectoryScope string `json:"directory_scope,omitempty"`
}

type PublicationAdmission struct {
	PositionID                    uuid.UUID
	ExpectedReleaseID             uuid.UUID
	ExpectedEpoch                 uuid.UUID
	ExpectedGeneration            *uuid.UUID
	CandidateGeneration           uuid.UUID
	IntentKind                    string
	ToolsReadRequired             bool
	Tools                         []SourceAnalysisToolSelection
	Source                        *PublicationSourceSelection
	FrozenInputs                  json.RawMessage
	NamespaceManifest             []PublicationNamespaceNode
	NamespacePlan                 *PublicationNamespacePlan
	manualLyrics                  *PublicationManualLyricsInput
	validatedManualLyrics         bool
	validatedManualCover          bool
	validatedAutomaticLyricsRetry bool
	validatedAudioUpgrade         bool
	audioUpgradeAdmission         *audioUpgradeAdmissionSnapshot
	planningWitness               string
	metadataRevision              int64
	firstAdmission                *firstPublicationAdmissionHook
	sourceRepublishAdmission      *sourceRepublishAdmissionHook
	reconciliationGuard           *PendingPublicationUpdate
	validatedProviderTags         bool
	// namespaceAdoption is the private cross-position same-path grant set only
	// by the matching-recheck bridge. Generic admission cannot populate it.
	namespaceAdoption *matchingRecheckNamespaceAdoption
	// namespacePredecessor records the exact predecessor claim a cross-position
	// member consumes. A different-path member carries this without an adoption:
	// it only blocks a competing predecessor consumer.
	namespacePredecessor *matchingRecheckNamespaceAdoption
	// matchingRecheckCoverInput freezes the destination cover receipt for a
	// matching-recheck install. Generic admission cannot set it.
	matchingRecheckCoverInput *PublicationAttemptCoverInput
	// matchingReceiptAudioUpgrade is the private capability for a version-2 audio
	// upgrade bound to one saved matching confirmation. Only the typed entrypoint
	// can set it; generic and automatic admission reject a receipt marker without
	// this capability.
	matchingReceiptAudioUpgrade *matchingReceiptAudioUpgradeHook
}

// PublicationSourceSelection is the caller's exact inventory selector. The
// persisted hold is derived from the strict frozen contract, never these fields.
type PublicationSourceSelection struct {
	RootID         uuid.UUID
	LocationID     uuid.UUID
	WorkID         uuid.UUID
	MediaVariantID domain.MediaVariantID
	ConfiguredPath string
	InventoryPath  string
	RelativePath   string
	SizeBytes      int64
	MTime          time.Time
	HoldUUID       uuid.UUID
}

// AdmitPublication atomically inserts the source-free operation snapshot, attempt,
// namespace reservations, and its River delivery.
func (repository *SetupManagerRepository) AdmitPublication(ctx context.Context, request PublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	input, err := request.prepareAdmission(client)
	if err != nil {
		return uuid.Nil, err
	}
	return repository.admitPreparedPublication(ctx, request, input, client)
}

// prepareAdmission applies every contract check that does not require a
// database transaction. It validates the reconciliation guard on the caller's
// request so the admission transaction observes the exact delivery it checked.
func (request *PublicationAdmission) prepareAdmission(client RiverInserter) (PublicationInputs, error) {
	if request.firstAdmission != nil && request.reconciliationGuard != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: first publication requires confirmed preview admission: %w", ErrPublicationAdmissionConflict)
	}
	if request.firstAdmission != nil && request.matchingRecheckCoverInput != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: first publication and matching recheck cover receipt conflict: %w", ErrPublicationAdmissionConflict)
	}
	// A receipt-bound upgrade is a typed single-transaction admission. It never
	// consumes or acknowledges a pending publication generation.
	if request.matchingReceiptAudioUpgrade != nil && request.reconciliationGuard != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: receipt audio upgrade and pending publication update conflict: %w", ErrPublicationAdmissionConflict)
	}
	if request.matchingReceiptAudioUpgrade != nil && (request.firstAdmission != nil || request.sourceRepublishAdmission != nil ||
		request.matchingRecheckCoverInput != nil || request.namespaceAdoption != nil || request.namespacePredecessor != nil) {
		return PublicationInputs{}, fmt.Errorf("admit publication: receipt audio upgrade conflicts with another admission capability: %w", ErrPublicationAdmissionConflict)
	}
	if request.reconciliationGuard != nil {
		guard := *request.reconciliationGuard
		request.reconciliationGuard = &guard
		matchesRequest := guard.OutputEpoch == request.ExpectedEpoch && guard.PositionID == request.PositionID
		if !matchesRequest || !guard.validPendingUpdate() {
			return PublicationInputs{}, fmt.Errorf("admit publication: reconciliation guard does not match admission: %w", ErrPublicationAdmissionConflict)
		}
	}
	if client == nil || request.PositionID == uuid.Nil || request.ExpectedEpoch == uuid.Nil || request.CandidateGeneration == uuid.Nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: invalid identity or missing River client")
	}
	if request.IntentKind != "audio" && request.IntentKind != "rewrite" {
		return PublicationInputs{}, fmt.Errorf("admit publication: unsupported intent")
	}
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: %w", err)
	}
	if input.MetadataSource != (PublicationMetadataSource{}) {
		return PublicationInputs{}, fmt.Errorf("admit publication: audio metadata source requires a planning snapshot: %w", ErrPublicationAdmissionConflict)
	}
	if input.Audio != nil && input.Audio.MatchingRecheckID != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: matching move requires internal admission: %w", ErrPublicationAdmissionConflict)
	}
	if input.Version == PublicationSourceRepublishInputsVersion {
		if request.sourceRepublishAdmission == nil {
			return PublicationInputs{}, fmt.Errorf("admit publication: source republish execution is not activated: %w", ErrPublicationAdmissionConflict)
		}
	}
	if input.IntentKind != request.IntentKind || !samePublicationTools(request.Tools, input.Tools) {
		return PublicationInputs{}, fmt.Errorf("admit publication: request conflicts with frozen publication inputs")
	}
	if input.Version == PublicationAudioUpgradeInputsVersion && !request.validatedAudioUpgrade {
		return PublicationInputs{}, fmt.Errorf("admit publication: audio upgrade requires typed admission: %w", ErrPublicationAdmissionConflict)
	}
	if input.Version == PublicationProviderTagInputsVersion && !request.validatedProviderTags {
		return PublicationInputs{}, fmt.Errorf("admit publication: provider tag rewrite requires typed admission: %w", ErrPublicationAdmissionConflict)
	}
	if request.validatedProviderTags && (input.Version != PublicationProviderTagInputsVersion || input.ProviderTags == nil || request.IntentKind != "rewrite") {
		return PublicationInputs{}, fmt.Errorf("admit publication: invalid typed provider tag rewrite: %w", ErrPublicationAdmissionConflict)
	}
	if request.validatedAudioUpgrade && (input.Version != PublicationAudioUpgradeInputsVersion || input.AudioUpgrade == nil || request.IntentKind != "audio") {
		return PublicationInputs{}, fmt.Errorf("admit publication: invalid typed audio upgrade: %w", ErrPublicationAdmissionConflict)
	}
	// A receipt-scoped audio upgrade is not creatable through generic or automatic
	// admission. Only the typed entrypoint sets the private capability together
	// with the exact receipt, expected authority, CURRENT claim, output root and
	// canonical source digest it proved outside this transaction.
	if request.matchingReceiptAudioUpgrade != nil {
		hook := request.matchingReceiptAudioUpgrade
		if !request.validatedAudioUpgrade || input.AudioUpgrade == nil || input.AudioUpgrade.ReceiptTrackSourceID == nil ||
			*input.AudioUpgrade.ReceiptTrackSourceID != hook.receipt.TrackSourceID ||
			!validMatchingReceiptPublicationSource(hook.receipt) || hook.currentClaimID == uuid.Nil ||
			hook.outputRoot == "" || hook.expectedAuthority.PositionID != request.PositionID ||
			hook.expectedAuthority.Revision == uuid.Nil || hook.expectedAuthority.PublicationEpoch != request.ExpectedEpoch {
			return PublicationInputs{}, fmt.Errorf("admit publication: invalid typed receipt audio upgrade: %w", ErrPublicationAdmissionConflict)
		}
	} else if input.AudioUpgrade != nil && input.AudioUpgrade.ReceiptTrackSourceID != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: receipt-scoped audio upgrade requires typed admission: %w", ErrPublicationAdmissionConflict)
	}
	if request.firstAdmission == nil && request.sourceRepublishAdmission == nil && !request.validatedAudioUpgrade && input.SourceAuthorityMode != "" &&
		!request.matchingRecheckInstall() {
		return PublicationInputs{}, fmt.Errorf("admit publication: source authority requires first-publication intent: %w", ErrPublicationAdmissionConflict)
	}
	if input.ManualLyrics != nil && (!request.validatedManualLyrics || request.manualLyrics == nil) || request.validatedManualLyrics && input.ManualLyrics == nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: manual lyrics inputs require validated admission")
	}
	if input.AutomaticLyricsRetry != nil && !request.validatedAutomaticLyricsRetry || request.validatedAutomaticLyricsRetry && input.AutomaticLyricsRetry == nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: automatic lyrics retry inputs require validated admission")
	}
	if input.ManualCover != nil && !request.validatedManualCover || request.validatedManualCover && input.ManualCover == nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: manual cover inputs require validated admission")
	}
	if request.IntentKind == "audio" {
		if request.Source == nil || !publicationSourceMatchesInput(*request.Source, *input.Audio) {
			return PublicationInputs{}, fmt.Errorf("admit publication: source selection must match frozen audio input")
		}
	} else if request.Source != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: rewrite cannot select an original source")
	}
	if request.IntentKind == "rewrite" && !sameOptionalUUID(request.ExpectedGeneration, &input.Rewrite.CurrentGeneration) {
		return PublicationInputs{}, fmt.Errorf("admit publication: rewrite generation does not match frozen input")
	}
	if request.validatedAudioUpgrade && !sameOptionalUUID(request.ExpectedGeneration, &input.AudioUpgrade.Current.Generation) {
		return PublicationInputs{}, fmt.Errorf("admit publication: audio upgrade generation does not match frozen current: %w", ErrPublicationAdmissionConflict)
	}
	// Automatic FIRST has no confirmed manifest. planAudioAdmission resolves
	// and validates it before opening the write transaction.
	first := request.firstAdmission
	if first == nil || first.automaticAlbumPosition == nil || !first.automaticAlbumPosition.CurrentData ||
		request.NamespaceManifest != nil {
		if err := validatePublicationManifest(request.NamespaceManifest); err != nil {
			return PublicationInputs{}, err
		}
	}
	return input, nil
}

// admitPreparedPublication runs one already validated admission in its own
// read-committed transaction. It is shared by the exported entry points and the
// same-transaction matching recheck bridge.
func (repository *SetupManagerRepository) admitPreparedPublication(ctx context.Context, request PublicationAdmission, input PublicationInputs, client RiverInserter) (uuid.UUID, error) {
	if request.validatedAudioUpgrade {
		snapshot, err := repository.prepareAudioUpgradeAdmission(ctx, request, input)
		if err != nil {
			return uuid.Nil, err
		}
		request.audioUpgradeAdmission = snapshot
	}
	if request.firstAdmission != nil || request.sourceRepublishAdmission != nil {
		manifest, err := repository.planAudioAdmission(ctx, &request, &input)
		if err != nil {
			return uuid.Nil, err
		}
		request.NamespaceManifest = manifest
	}
	operationID := uuid.New()
	var admittedOperationID uuid.UUID
	var err error
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		admittedOperationID, err = repository.admitPublicationTx(ctx, tx, request, input, operationID, client)
		if err != nil || request.reconciliationGuard == nil {
			return err
		}
		guard := *request.reconciliationGuard
		return linkScanPipelinePublicationReconciliation(ctx, tx, guard.OutputEpoch, guard.PositionID,
			guard.ObservedGeneration, admittedOperationID)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return admittedOperationID, nil
}

// AdmitPublicationWithProviderTags is the private-capability admission path for
// a source-free provider metadata rewrite. Generic admission cannot confer this
// capability without re-reading accepted evidence and local field protection.
func (repository *SetupManagerRepository) AdmitPublicationWithProviderTags(ctx context.Context, request PublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	input, err := request.prepareProviderTagAdmission(client)
	if err != nil {
		return uuid.Nil, err
	}
	if request.ExpectedReleaseID == uuid.Nil || request.ExpectedGeneration == nil {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	// Local is projected under the album and reconciliation locks below.
	if input.ProviderTags.localReview() {
		return repository.admitPreparedPublication(ctx, request, input, client)
	}
	// Read binding, projection and manual protection at one point in time.
	// The admission write still proves CURRENT, path and pending generation.
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return checkPublicationProviderTagAuthority(ctx, tx, request.ExpectedReleaseID, request.PositionID, input)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return repository.admitPreparedPublication(ctx, request, input, client)
}

// prepareProviderTagAdmission grants the private provider-tag capability only to
// an exact source-free rewrite and then applies the complete generic admission
// contract. Generic admission deliberately cannot set this capability.
func (request *PublicationAdmission) prepareProviderTagAdmission(client RiverInserter) (PublicationInputs, error) {
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil || input.Version != PublicationProviderTagInputsVersion || input.ProviderTags == nil ||
		input.ProviderTags.MatchingRecheckID != nil || request.IntentKind != "rewrite" || request.Source != nil ||
		!request.ToolsReadRequired || len(request.Tools) != 2 {
		return PublicationInputs{}, fmt.Errorf("admit provider tag publication: invalid frozen request: %w", ErrPublicationAdmissionConflict)
	}
	if refresh := input.ProviderTags.Refresh; refresh != nil {
		if request.reconciliationGuard == nil || !matchesMusicBrainzRefreshDestination(request.NamespaceManifest, refresh.TargetRelativePath) {
			return PublicationInputs{}, fmt.Errorf("admit provider tag publication: refresh requires its guarded destination: %w", ErrPublicationAdmissionConflict)
		}
		if input.ProviderTags.localReview() {
			if refresh.ObservedGeneration != 0 && refresh.ObservedGeneration != request.reconciliationGuard.ObservedGeneration {
				return PublicationInputs{}, ErrPublicationAdmissionConflict
			}
			if refresh.TargetRelativePath != input.Rewrite.RelativePath && request.NamespacePlan == nil {
				return PublicationInputs{}, fmt.Errorf("admit Local review: move requires a namespace plan: %w", ErrPublicationAdmissionConflict)
			}
		}
	}
	request.validatedProviderTags = true
	return request.prepareAdmission(client)
}

// requireMatchingRecheckCoverInput freezes the destination cover authority for
// one matching-recheck audio admission. The bridge reads the effective release
// cover in its own transaction; generic admission cannot set this private field.
func (request *PublicationAdmission) requireMatchingRecheckCoverInput(input PublicationAttemptCoverInput) error {
	if request == nil {
		return errors.New("require matching recheck cover input: admission is missing")
	}
	// matchingRecheckInstall is the private marker used by prepareAdmission to
	// permit automatic source authority for this install. Validate it here so a
	// mismatched release cannot widen that permission.
	if request.IntentKind != "audio" || request.firstAdmission != nil || request.matchingRecheckCoverInput != nil ||
		request.ExpectedReleaseID == uuid.Nil || input.ReleaseID != request.ExpectedReleaseID ||
		input.Revision < 1 || (input.Mode != "automatic" && input.Mode != "manual") ||
		(input.State != "absent" && input.State != "value") {
		return fmt.Errorf("require matching recheck cover input: invalid destination receipt: %w", ErrPublicationAdmissionConflict)
	}
	clone := clonePublicationAttemptCoverInput(input)
	clone.OperationID = uuid.Nil
	clone.PositionID = uuid.Nil
	request.matchingRecheckCoverInput = &clone
	return nil
}

// matchingRecheckInstall identifies the private matching-recheck first-install
// admission. It is the only matching-recheck shape allowed to carry automatic
// source authority without a first-publication preview hook.
func (request *PublicationAdmission) matchingRecheckInstall() bool {
	return request != nil && request.matchingRecheckCoverInput != nil &&
		request.ExpectedReleaseID != uuid.Nil && request.ExpectedGeneration == nil &&
		request.IntentKind == "audio" &&
		request.matchingRecheckCoverInput.ReleaseID == request.ExpectedReleaseID
}

func (repository *SetupManagerRepository) AdmitPublicationProviderTagsFromReconciliation(ctx context.Context, request PublicationAdmission, guard PendingPublicationUpdate, client RiverInserter) (uuid.UUID, error) {
	if guard.PositionID != request.PositionID || guard.OutputEpoch != request.ExpectedEpoch {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	request.reconciliationGuard = &guard
	return repository.AdmitPublicationWithProviderTags(ctx, request, client)
}

// AdmitAutomaticAudioUpgrade is the only admission path allowed to create a
// version-2 audio-upgrade attempt. Ordinary generic admission deliberately has
// no way to set the private capability bit.
func (repository *SetupManagerRepository) AdmitAutomaticAudioUpgrade(ctx context.Context, request PublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil || input.Version != PublicationAudioUpgradeInputsVersion || input.AudioUpgrade == nil || input.SourceAuthorityMode != "automatic" ||
		request.IntentKind != "audio" || request.ExpectedGeneration == nil || *request.ExpectedGeneration != input.AudioUpgrade.Current.Generation || request.Source == nil {
		return uuid.Nil, fmt.Errorf("admit automatic audio upgrade: invalid frozen request: %w", ErrPublicationAdmissionConflict)
	}
	request.validatedAudioUpgrade = true
	return repository.AdmitPublication(ctx, request, client)
}

func (repository *SetupManagerRepository) AdmitAutomaticAudioUpgradeFromReconciliation(ctx context.Context, request PublicationAdmission, guard PendingPublicationUpdate, client RiverInserter) (uuid.UUID, error) {
	if guard.PositionID != request.PositionID || guard.OutputEpoch != request.ExpectedEpoch {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	request.reconciliationGuard = &guard
	return repository.AdmitAutomaticAudioUpgrade(ctx, request, client)
}

func (repository *SetupManagerRepository) admitPublicationTx(ctx context.Context, tx bun.Tx, request PublicationAdmission, input PublicationInputs, operationID uuid.UUID, client RiverInserter) (uuid.UUID, error) {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: lock output gate: %w", err)
	}
	var pinnedInstallation *ToolInstallation
	var sourceSelectionTrackID uuid.UUID
	var sourceSelectionChanged bool
	first := request.firstAdmission
	currentAlbum := first != nil && first.automaticAlbumPosition != nil && first.automaticAlbumPosition.CurrentData
	var localLayout *publicationAutoAlbumLocalLayout
	var localSource *publicationAutoAlbumLocalSource
	if currentAlbum && first.selectCurrentAlbumSource && input.SourceAuthorityMode == "automatic" {
		localLayout, localSource = localFirstSelectionCandidate(first.automaticAlbum, request.PositionID, first.sourceSelection.AssociationID, *request.Source)
	}
	if localLayout != nil {
		if err := lockLocalFirstSelection(ctx, tx, *request.Source, first.automaticAlbum.ApplyOperationID); err != nil {
			return uuid.Nil, localFirstAdmissionError(err)
		}
	}
	if request.validatedProviderTags {
		if request.ExpectedReleaseID == uuid.Nil || request.ExpectedGeneration == nil || input.ProviderTags == nil {
			return uuid.Nil, fmt.Errorf("admit provider tag publication: missing current identity: %w", ErrPublicationAdmissionConflict)
		}
		// Matching admissions use the bridge transaction's own projection,
		// which is not yet visible to a standalone snapshot.
		if input.ProviderTags.MatchingRecheckID != nil {
			if err := checkPublicationProviderTagAuthority(ctx, tx, request.ExpectedReleaseID, request.PositionID, input); err != nil {
				return uuid.Nil, err
			}
		}
		if !input.ProviderTags.localReview() {
			if err := validateMusicBrainzRefreshPathTemplateTx(ctx, tx, input); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if request.ToolsReadRequired {
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: lock tools-root readers: %w", err)
		}
		moving, err := activeToolsMoveExists(ctx, tx)
		if err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: check active tools-root move: %w", err)
		}
		if moving {
			return uuid.Nil, ErrToolsRootMoveActive
		}
		if err := validatePublicationToolSelections(request.Tools); err != nil {
			return uuid.Nil, err
		}
	} else if len(request.Tools) != 0 {
		return uuid.Nil, fmt.Errorf("admit publication: tool selections require tools-read admission")
	}
	if request.Source != nil {
		if err := validatePublicationSourceIdentity(ctx, tx, *request.Source, *input.Audio); err != nil {
			return uuid.Nil, err
		}
	}
	if request.ToolsReadRequired {
		installationID := request.Tools[0].InstallationID
		pinnedInstallation = new(ToolInstallation)
		if err := tx.NewSelect().Model(pinnedInstallation).Where("id = ?", installationID).Scan(ctx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: read pinned ffmpeg installation: %w", err)
		}
		if err := validatePublicationInstallation(pinnedInstallation, request.Tools); err != nil {
			return uuid.Nil, err
		}
	}
	// Reset is excluded by the output gate. The epoch is only a witness;
	// admission owns the exact position, source facts and namespace below.
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: read output epoch: %w", err)
	}
	if epoch != request.ExpectedEpoch {
		if currentAlbum {
			return uuid.Nil, ErrAutomaticAlbumPositionSuperseded
		}
		return uuid.Nil, fmt.Errorf("admit publication: output epoch changed: %w",
			deliverydiagnostic.InputChange(ctx, ErrPublicationAdmissionInputsChanged, "output_epoch", true, true, true))
	}
	// Observe the slot before checking CURRENT and any matching bridge.
	// Its revision is independent of producer demand and catalog writes.
	var position, releaseID, positionTrackID uuid.UUID
	var ownerRevision int64
	if err := tx.NewRaw(`SELECT p.id,p.release_id,p.track_id,COALESCE(r.revision,0)
		FROM release_track p LEFT JOIN publication_owner_revision r ON r.position_id=p.id
		WHERE p.id=?`, request.PositionID).Scan(ctx, &position, &releaseID, &positionTrackID, &ownerRevision); err != nil {
		if err == sql.ErrNoRows {
			if currentAlbum {
				return uuid.Nil, ErrPublicationPositionNotFound
			}
			return uuid.Nil, fmt.Errorf("admit publication: position no longer exists: %w", ErrPublicationAdmissionConflict)
		}
		return uuid.Nil, fmt.Errorf("admit publication: read position: %w", err)
	}
	if request.ExpectedReleaseID != uuid.Nil && releaseID != request.ExpectedReleaseID {
		if currentAlbum {
			return uuid.Nil, ErrAutomaticAlbumPositionSuperseded
		}
		return uuid.Nil, fmt.Errorf("admit publication: position does not belong to expected release: %w", ErrPublicationAdmissionConflict)
	}
	blocked, err := matchingRecheckPublicationUsesPosition(ctx, tx, epoch, position)
	if err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: check unsettled matching recheck: %w", errors.Join(err, ErrPublicationAdmissionConflict))
	}
	if blocked {
		return uuid.Nil, fmt.Errorf("admit publication: check unsettled matching recheck: %w", ErrPublicationAdmissionBusy)
	}
	// Automatic and explicit first selection prove the resulting association
	// after their conditional selection update below.
	if request.Source != nil {
		switch marker := publicationReceiptTrackSourceID(input); {
		case marker != nil:
			if err := validateReceiptPublicationSource(ctx, tx, position, request.Source.WorkID, input.Audio.MediaVariantID, *marker); err != nil {
				return uuid.Nil, err
			}
			if err := validateReceiptPublicationMetadata(ctx, tx, position, request.Source.WorkID, *input.Audio, *marker); err != nil {
				return uuid.Nil, err
			}
		case !request.validatedAudioUpgrade && (request.firstAdmission == nil || request.firstAdmission.sourceSelection == nil):
			if err := validateSelectedPublicationSource(ctx, tx, position, request.Source.WorkID, input.Audio.MediaVariantID); err != nil {
				return uuid.Nil, err
			}
			if err := validateSelectedPublicationMetadata(ctx, tx, position, request.Source.WorkID, *input.Audio); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if request.firstAdmission != nil {
		if err := validateFirstAdmissionGrant(ctx, tx, request); err != nil {
			return uuid.Nil, err
		}
		if request.firstAdmission.sourceSelection != nil {
			if albumPosition := request.firstAdmission.automaticAlbumPosition; albumPosition == nil || !albumPosition.CurrentData || request.firstAdmission.selectCurrentAlbumSource {
				pipelineParent := uuid.Nil
				if request.firstAdmission.automaticAlbum != nil {
					pipelineParent = operationID
				}
				if err := repository.applyFirstPublicationSourceSelection(ctx, tx, request.PositionID, epoch, pipelineParent, *request.Source, *input.Audio, *request.firstAdmission.sourceSelection); err != nil {
					if currentAlbum && errors.Is(err, errPublicationSourceSelectionChanged) {
						return uuid.Nil, fmt.Errorf("%w: %w", ErrAutomaticAlbumCurrentInputsChanged, err)
					}
					return uuid.Nil, err
				}
			}
			if err := validatePublicationSource(ctx, tx, request.PositionID, *request.Source, *input.Audio); err != nil {
				return uuid.Nil, err
			}
		}
	}
	var generation *uuid.UUID
	err = tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, request.PositionID).Scan(ctx, &generation)
	if err != nil && err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("admit publication: read current generation: %w", err)
	}
	if !sameOptionalUUID(generation, request.ExpectedGeneration) {
		if currentAlbum {
			return uuid.Nil, ErrAutomaticAlbumPositionSuperseded
		}
		return uuid.Nil, fmt.Errorf("admit publication: current generation changed: %w", ErrPublicationAdmissionConflict)
	}
	if request.validatedAudioUpgrade {
		if err := repository.validateAudioUpgradeAdmission(ctx, tx, request, input, epoch); err != nil {
			return uuid.Nil, err
		}
	}
	if request.sourceRepublishAdmission != nil {
		currentClaim, err := readSourceRepublishCurrentNamespaceClaim(ctx, tx, request, input)
		if err != nil {
			return uuid.Nil, err
		}
		if err := validateSourceRepublishNamespacePlan(ctx, tx, request, input, request.NamespaceManifest, currentClaim, nil); err != nil {
			return uuid.Nil, err
		}
		if err := validateSourceRepublishAdmissionTx(ctx, tx, request, input, epoch); err != nil {
			return uuid.Nil, err
		}
	}
	if input.Rewrite != nil {
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", request.PositionID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return uuid.Nil, fmt.Errorf("admit publication: current publication changed: %w", ErrPublicationAdmissionConflict)
			}
			return uuid.Nil, fmt.Errorf("admit publication: read current publication: %w", err)
		}
		if !publicationRewriteMatchesCurrent(current, epoch, *input.Rewrite) {
			return uuid.Nil, fmt.Errorf("admit publication: frozen rewrite facts do not match current publication: %w", ErrPublicationAdmissionConflict)
		}
		if request.validatedProviderTags && !providerTagCurrent(current, input, epoch) {
			return uuid.Nil, fmt.Errorf("admit provider-tag publication: CURRENT witness changed: %w", ErrPublicationAdmissionConflict)
		}
		if request.manualLyrics != nil {
			if err := validateManualLyricsAdmission(ctx, tx, request, &input, current); err != nil {
				return uuid.Nil, err
			}
		}
		if request.validatedAutomaticLyricsRetry {
			if err := validateAutomaticLyricsRetryAdmission(ctx, tx, request, &input, current); err != nil {
				return uuid.Nil, err
			}
		}
	}
	var active uuid.UUID
	if err := tx.NewRaw(`SELECT operation_id FROM track_publication_attempt WHERE position_id=?`, request.PositionID).Scan(ctx, &active); err == nil {
		if currentAlbum {
			return uuid.Nil, AutomaticAlbumPositionBusy{OwnerOperationID: active}
		}
		return uuid.Nil, fmt.Errorf("admit publication: position already has an unfinished attempt: %w", ErrPublicationAdmissionBusy)
	} else if err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("admit publication: check active attempt: %w", err)
	}
	// Admission commits a concrete attempt, not the result of that attempt.
	// Keep the pending generation intact; the retained attempt excludes it from
	// scheduling until the result is committed or the attempt is removed.
	if guard := request.reconciliationGuard; guard != nil {
		current, err := pendingPublicationUpdateCurrent(ctx, tx, *guard)
		if err != nil {
			return uuid.Nil, err
		}
		if !current {
			return uuid.Nil, fmt.Errorf("admit publication: pending update is stale: %w", ErrPublicationAdmissionConflict)
		}
		if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
			input.ProviderTags.Refresh.ObservedGeneration = guard.ObservedGeneration
			if err := checkMetadataGuard(ctx, tx, epoch, position, releaseID, input, false); err != nil {
				return uuid.Nil, err
			}
			if input.ProviderTags.localReview() {
				if err := checkLocalReviewAuthority(ctx, tx, releaseID, position, epoch, input, true); err != nil {
					return uuid.Nil, err
				}
			} else if err := validateMusicBrainzDeltaAdmissionTx(ctx, tx, *guard, input); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if request.validatedAudioUpgrade && request.matchingReceiptAudioUpgrade == nil {
		sourceSelectionTrackID, sourceSelectionChanged, err = repository.applyAutomaticAudioUpgradeSourceSelection(ctx, tx, request, input)
		if err != nil {
			return uuid.Nil, err
		}
	}
	matchingConfidence, err := repository.calculatePublicationMatchingConfidence(ctx, tx, releaseID, request.PositionID, input)
	if err != nil {
		return uuid.Nil, err
	}
	if err := claimAdmissionSlots(ctx, tx, request, releaseID, positionTrackID, ownerRevision); err != nil {
		if currentAlbum && errors.Is(err, ErrPublicationSlotClaimLost) {
			return uuid.Nil, fmt.Errorf("%w: %w", ErrAutomaticAlbumCurrentInputsChanged, err)
		}
		return uuid.Nil, fmt.Errorf("admit publication: position ownership changed: %w", err)
	}
	if err := reservePublicationNamespace(ctx, tx, request); err != nil {
		return uuid.Nil, err
	}
	snapshot, _ := json.Marshal(map[string]any{"version": 1, "position_id": request.PositionID.String(), "output_epoch": epoch.String(), "intent_kind": request.IntentKind})
	frozenInputs := append(json.RawMessage(nil), request.FrozenInputs...)
	if first != nil || request.sourceRepublishAdmission != nil || request.manualLyrics != nil || request.validatedAutomaticLyricsRetry || request.validatedManualCover ||
		input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		frozenInputs, err = json.Marshal(input)
		if err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: encode frozen input: %w", err)
		}
	}
	var jobArgs river.JobArgs = publication.TrackArgs{OperationID: operationID}
	var insertOpts *river.InsertOpts
	var preparedLyrics *PublicationPreparedLyrics
	if request.firstAdmission != nil && request.firstAdmission.automaticAlbumPosition != nil {
		lyrics := request.firstAdmission.automaticAlbumPosition.Lyrics
		preparedLyrics = &lyrics
	}
	if publicationInputsRequireAssetPreparation(input) && preparedLyrics == nil {
		jobArgs = publication.AssetsArgs{OperationID: operationID}
	} else if publicationUsesPreparationQueue(input, request.ExpectedGeneration, request.matchingRecheckInstall()) {
		insertOpts = publication.TrackInsertOpts(publication.PreparationQueue)
	}
	result, err := client.InsertTx(ctx, tx.Tx, jobArgs, insertOpts)
	if err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: insert River job: %w", err)
	}
	if result == nil || result.Job == nil {
		return uuid.Nil, fmt.Errorf("admit publication: insert River job returned no job")
	}
	op := &Operation{ID: operationID, Kind: "publish_track_v1", State: "queued", Stage: "queued", InputSnapshot: snapshot, ToolsReadRequired: request.ToolsReadRequired, Attempt: 1, RiverJobID: &result.Job.ID}
	if err := repository.insertOperationWith(ctx, tx, op); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: create operation: %w", err)
	}
	if request.firstAdmission != nil && request.firstAdmission.automaticAlbum != nil {
		if err := recordScanPipelinePublication(ctx, tx, request.firstAdmission.automaticAlbum.ApplyOperationID, operationID); err != nil {
			return uuid.Nil, err
		}
	}
	manifest, _ := json.Marshal(struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}{Version: 1, Nodes: request.NamespaceManifest})
	attempt := &TrackPublicationAttempt{OperationID: operationID, PositionID: request.PositionID, Epoch: epoch, ExpectedGeneration: request.ExpectedGeneration, CandidateGeneration: request.CandidateGeneration, IntentKind: request.IntentKind, Phase: "queued", ResumeMode: PublicationResumeModePrepare, MatchingConfidence: matchingConfidence, FrozenInputs: frozenInputs, NamespaceManifest: manifest, PreparedLyrics: preparedLyrics}
	if hook := request.firstAdmission; hook != nil && hook.automaticAlbumPosition != nil && hook.automaticAlbumPosition.CurrentData {
		if hook.automaticAlbumPosition.Namespace == nil {
			return uuid.Nil, errors.New("admit current first publication: namespace witness is missing")
		}
		attempt.CurrentFirstScope = &CurrentFirstPublicationScope{
			Version: 1, Album: *hook.automaticAlbum, PositionID: request.PositionID,
			AssociationID: hook.sourceSelection.AssociationID, Namespace: *hook.automaticAlbumPosition.Namespace,
		}
		if localLayout != nil {
			selection, err := observeLocalFirstSelection(ctx, tx, attempt, *request.Source, ownerRevision+1, localLayout, localSource)
			if err != nil {
				return uuid.Nil, localFirstAdmissionError(err)
			}
			attempt.CurrentFirstScope.LocalSelection = selection
		}
	} else if hook != nil && hook.confirmedOutputRoot != "" {
		if hook.sourceSelection == nil || hook.sourceSelection.AssociationID == uuid.Nil {
			return uuid.Nil, ErrPublicationAdmissionConflict
		}
		attempt.CurrentFirstScope = &CurrentFirstPublicationScope{
			Version: 1, ExplicitReleaseID: request.ExpectedReleaseID, PositionID: request.PositionID,
			AssociationID: hook.sourceSelection.AssociationID, Receipt: hook.receipt,
			Namespace: CurrentFirstPublicationNamespace{OutputRoot: hook.confirmedOutputRoot},
		}
	}
	created, err := tx.NewInsert().Model(attempt).On("CONFLICT (position_id) DO NOTHING").Exec(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: create attempt: %w", err)
	}
	if n, err := created.RowsAffected(); err != nil || n != 1 {
		return uuid.Nil, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	var admissionCoverInput *PublicationAttemptCoverInput
	if request.firstAdmission != nil {
		if request.firstAdmission.coverInput == nil {
			return uuid.Nil, fmt.Errorf("admit publication: first publication cover receipt is unavailable")
		}
		coverInput := clonePublicationAttemptCoverInput(*request.firstAdmission.coverInput)
		admissionCoverInput = &coverInput
	} else if request.matchingRecheckCoverInput != nil {
		coverInput := clonePublicationAttemptCoverInput(*request.matchingRecheckCoverInput)
		if request.ExpectedReleaseID != uuid.Nil && coverInput.ReleaseID != request.ExpectedReleaseID {
			return uuid.Nil, fmt.Errorf("admit publication: matching recheck cover receipt release differs from admission: %w", ErrPublicationAdmissionConflict)
		}
		admissionCoverInput = &coverInput
	}
	if admissionCoverInput != nil {
		admissionCoverInput.OperationID = operationID
		admissionCoverInput.PositionID = request.PositionID
		if err := insertPublicationAttemptCoverInput(ctx, tx, *admissionCoverInput); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: create attempt cover receipt: %w", err)
		}
	}
	if tool := pinnedInstallation; tool != nil {
		held, err := tx.ExecContext(ctx, `INSERT INTO operation_tool_read_hold(operation_id, installation_id)
			SELECT ?,id FROM tool_installation WHERE id=? AND package_kind='ffmpeg' AND state='ready'
			AND platform_goos=? AND platform_goarch=? AND relative_path=? AND version=?
			AND verified_at=? AND executable_verification_output=?::jsonb
			ON CONFLICT DO NOTHING`, operationID, tool.ID, tool.PlatformGOOS, tool.PlatformGOARCH,
			tool.RelativePath, tool.Version, tool.VerifiedAt, string(tool.ExecutableVerificationOutput))
		if err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: hold pinned ffmpeg installation: %w", err)
		}
		if n, err := held.RowsAffected(); err != nil || n != 1 {
			return uuid.Nil, errors.Join(err, ErrPublicationAdmissionConflict)
		}
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: %w", err)
	}
	if request.Source != nil {
		hold := PublicationSourceHold{
			OperationID: operationID, ApplicationAttempt: 1, RiverJobID: result.Job.ID,
			Epoch: epoch, HoldUUID: request.Source.HoldUUID,
		}
		// Only a typed version-2 receipt marker carries the durable exact
		// association pin; ordinary automatic admission leaves both columns NULL.
		if marker := publicationReceiptTrackSourceID(input); marker != nil {
			hold.ReceiptTrackSourceID = marker
			hold.ReceiptTrackID = &positionTrackID
		}
		if err := insertPublicationSourceHold(ctx, tx, hold, request, positionTrackID, input); err != nil {
			return uuid.Nil, err
		}
	}
	if sourceSelectionChanged {
		var positions []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE track_id=? ORDER BY id`, sourceSelectionTrackID).Scan(ctx, &positions); err != nil {
			return uuid.Nil, fmt.Errorf("admit audio upgrade: list source-borrowing positions: %w", err)
		}
		requested, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, []string{"source_selection"})
		if err != nil {
			return uuid.Nil, fmt.Errorf("admit audio upgrade: request source-selection reconciliation: %w", err)
		}
		if request.reconciliationGuard != nil {
			if err := recordScanPipelinePublicationEvents(ctx, tx, operationID, epoch, requested); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if hook := request.firstAdmission; hook != nil && hook.automaticAlbumPosition != nil {
		if err := completeAutomaticAlbumReadyPositionTx(ctx, tx, AutomaticAlbumPositionArgs{
			ApplyOperationID: hook.automaticAlbum.ApplyOperationID,
			Delivery:         hook.automaticAlbum.Delivery,
			PositionID:       request.PositionID,
		}, hook.automaticAlbumPosition.Execution, "", &operationID); err != nil {
			return uuid.Nil, err
		}
	}
	if err := validatePublicationOperationOwnership(ctx, tx, operationID); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: %w", err)
	}
	// Recheck after the attempt and its dependencies are written. A stale
	// edition rolls back the entire admission including the River job.
	if request.firstAdmission != nil {
		if err := admitMetadataEdition(ctx, tx, request.ExpectedReleaseID, request.PositionID, input.MetadataSource.EditionID, input.MetadataSource.ProviderTrackID); err != nil {
			return uuid.Nil, err
		}
	}
	if first != nil || request.sourceRepublishAdmission != nil || request.validatedProviderTags && input.ProviderTags.MetadataSource.complete() {
		if err := input.metadataSource().checkSelection(ctx, tx, request.ExpectedReleaseID, request.PositionID); err != nil {
			return uuid.Nil, err
		}
	}
	return operationID, nil
}

func publicationRewriteMatchesCurrent(current TrackPublication, epoch uuid.UUID, rewrite PublicationRewriteInput) bool {
	if current.Epoch != epoch || current.Generation != rewrite.CurrentGeneration || current.RelativePath != rewrite.RelativePath {
		return false
	}
	var ownership PublicationCurrentOwnership
	if decodePublicationCurrentContract(current.Ownership, &ownership) != nil || ownership.Version != 1 || !reflect.DeepEqual(ownership.Identity, rewrite.Ownership) {
		return false
	}
	var audio PublicationCurrentAudio
	return decodePublicationCurrentContract(current.ActualAudio, &audio) == nil && audio.Version == 1 && audio.Facts.Validate() == nil && reflect.DeepEqual(audio.Facts, rewrite.AudioFacts)
}

func decodePublicationCurrentContract(raw json.RawMessage, destination any) error {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return fmt.Errorf("current publication contract is empty")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("current publication contract has trailing data")
	}
	switch contract := destination.(type) {
	case *PublicationCurrentAudio:
		if contract.Version != 1 {
			return fmt.Errorf("unsupported current publication audio version %d", contract.Version)
		}
		if err := contract.Facts.Validate(); err != nil {
			return fmt.Errorf("invalid current publication audio facts: %w", err)
		}
	case *PublicationCurrentOwnership:
		if contract.Version != 1 {
			return fmt.Errorf("unsupported current publication ownership version %d", contract.Version)
		}
		identity := contract.Identity
		if identity.SizeBytes == nil && identity.MTime == nil && identity.SHA256 == "" {
			return fmt.Errorf("current publication ownership identity is required")
		}
		if identity.SizeBytes != nil && *identity.SizeBytes < 0 {
			return fmt.Errorf("current publication ownership size is invalid")
		}
		if identity.SHA256 != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(identity.SHA256) {
			return fmt.Errorf("current publication ownership digest is invalid")
		}
	}
	return nil
}

func publicationSourceMatchesInput(source PublicationSourceSelection, input PublicationAudioInput) bool {
	return source.RootID == input.RootID && source.LocationID == input.LocationID && source.WorkID == input.WorkID &&
		source.MediaVariantID == input.MediaVariantID && source.ConfiguredPath == input.ConfiguredRootPath &&
		source.InventoryPath == input.InventoryRootPath && source.RelativePath == input.RelativePath &&
		fileversion.Same(source.SizeBytes, source.MTime, input.SizeBytes, input.MTime)
}

func validatePublicationToolSelections(selections []SourceAnalysisToolSelection) error {
	if len(selections) != 2 {
		return fmt.Errorf("admit publication: ffmpeg and ffprobe selections are required")
	}
	seen := map[string]bool{}
	var installationID uuid.UUID
	for _, selection := range selections {
		if selection.PackageKind != "ffmpeg" || selection.InstallationID == uuid.Nil || selection.RelativePath == "" || selection.Version == "" || selection.VersionBanner == "" {
			return fmt.Errorf("admit publication: invalid pinned ffmpeg executable selection")
		}
		if selection.Executable != "ffmpeg" && selection.Executable != "ffprobe" || seen[selection.Executable] {
			return fmt.Errorf("admit publication: ffmpeg and ffprobe selections must be unique")
		}
		if installationID != uuid.Nil && installationID != selection.InstallationID {
			return fmt.Errorf("admit publication: ffmpeg executables must use the same installation")
		}
		installationID = selection.InstallationID
		seen[selection.Executable] = true
	}
	if !seen["ffmpeg"] || !seen["ffprobe"] {
		return fmt.Errorf("admit publication: ffmpeg and ffprobe selections are required")
	}
	return nil
}

func validatePublicationInstallation(installation *ToolInstallation, selections []SourceAnalysisToolSelection) error {
	if installation == nil || installation.PackageKind != "ffmpeg" || installation.State != "ready" || installation.VerifiedAt == nil ||
		installation.PlatformGOOS != runtime.GOOS || installation.PlatformGOARCH != runtime.GOARCH ||
		!(tools.Platform{GOOS: installation.PlatformGOOS, GOARCH: installation.PlatformGOARCH}).Supported() || !validInstallationRelativePath(installation) {
		return fmt.Errorf("admit publication: pinned ffmpeg installation is not ready and verified for this platform")
	}
	var versions map[string]string
	if json.Unmarshal(installation.ExecutableVerificationOutput, &versions) != nil {
		return fmt.Errorf("admit publication: invalid verified executable versions")
	}
	version := installation.Version
	if version == "" {
		return fmt.Errorf("admit publication: pinned ffmpeg installation has invalid version")
	}
	for _, selection := range selections {
		banner, ok := tools.VerifiedExecutableVersion(versions, tools.PackageFFmpeg, selection.Executable, installation.PlatformGOOS)
		if !ok || filepath.ToSlash(selection.RelativePath) != filepath.ToSlash(installation.RelativePath) ||
			banner != strings.TrimSpace(selection.VersionBanner) || selection.Version != version {
			return fmt.Errorf("admit publication: pinned executable version does not match verified installation metadata")
		}
	}
	return nil
}

func samePublicationTools(left, right []SourceAnalysisToolSelection) bool {
	a, _ := json.Marshal(left)
	b, _ := json.Marshal(right)
	return string(a) == string(b)
}

func reservePublicationNamespace(ctx context.Context, tx bun.Tx, request PublicationAdmission) error {
	if err := fencePublicationNamespacePlan(ctx, tx, request); err != nil {
		return err
	}
	manifest := append([]PublicationNamespaceNode(nil), request.NamespaceManifest...)
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].CanonicalKey < manifest[j].CanonicalKey })
	adopted := 0
	for _, n := range manifest {
		usedPredecessor, err := reservePublicationNamespaceNode(ctx, tx, request, n)
		if err != nil {
			return err
		}
		if usedPredecessor {
			adopted++
		}
	}
	if request.namespaceAdoption != nil && adopted != 1 {
		return fmt.Errorf("admit publication: predecessor namespace adoption was not applied: %w", ErrPublicationAdmissionConflict)
	}
	if request.namespacePredecessor != nil && request.namespaceAdoption == nil {
		if err := validateMatchingRecheckNamespacePredecessorAvailabilityTx(ctx, tx, request); err != nil {
			return err
		}
	}
	return nil
}

func reservePublicationNamespaceNode(ctx context.Context, tx bun.Tx, request PublicationAdmission, n PublicationNamespaceNode) (bool, error) {
	// The second try is only for legacy manifests that specify deterministic
	// keys rather than reusing a claim chosen by a native plan.
	for range 2 {
		claim, err := readOrCreatePublicationNamespaceClaim(ctx, tx, request, n)
		if err != nil {
			return false, err
		}
		if claim.CanonicalKey != n.CanonicalKey {
			return false, publicationNamespaceConflict{fmt.Errorf("admit publication: namespace digest collision: %w", ErrPublicationNamespaceChanged), "namespace_digest_collision"}
		}
		if n.RelativePath != claim.RelativePath || n.NodeKind != claim.NodeKind ||
			n.NodeKind == "dir" && (claim.DirectoryScopeKey == nil || *claim.DirectoryScopeKey != n.DirectoryScope) {
			return false, publicationNamespaceConflict{fmt.Errorf("admit publication: namespace claim does not match manifest: %w", ErrPublicationNamespaceChanged), "namespace_claim_manifest_mismatch"}
		}
		adopted := false
		if n.NodeKind == "file" {
			if claim.OwnerPositionID == nil {
				return false, publicationNamespaceConflict{fmt.Errorf("admit publication: namespace owner is missing at %q: %w", n.RelativePath, ErrPublicationAdmissionConflict), "namespace_claim_owner_missing"}
			}
			if *claim.OwnerPositionID != request.PositionID {
				if err := validatePublicationNamespaceAdoptionTx(ctx, tx, request, claim, n); err != nil {
					if request.namespaceAdoption == nil {
						err = publicationNamespaceConflict{err, "namespace_claim_owner_mismatch"}
					}
					return false, err
				}
				adopted = true
			}
		}

		// The reservation FK protects the exact claim without serializing
		// independent reservations of an established directory. Native plans
		// must not resurrect or substitute a claim retired before the FK check.
		rows, claimRetired, err := execPublicationNamespaceClaimDML(ctx, tx, `INSERT INTO publication_namespace_reservation
			(namespace_claim_id,position_id,generation)
			SELECT c.id,?,? FROM publication_namespace_claim c
			WHERE c.id=? AND c.epoch=? AND c.key_digest=? AND c.canonical_key=?
				AND c.relative_path=? AND c.node_kind=?
				AND c.owner_position_id IS NOT DISTINCT FROM ?::uuid
				AND c.directory_scope_key IS NOT DISTINCT FROM ?::text
			ON CONFLICT (namespace_claim_id,position_id,generation) DO NOTHING`,
			request.PositionID, request.CandidateGeneration, claim.ID, claim.Epoch, claim.KeyDigest,
			n.CanonicalKey, n.RelativePath, n.NodeKind, claim.OwnerPositionID, claim.DirectoryScopeKey)
		if err != nil {
			return false, fmt.Errorf("admit publication: reserve generation: %w", err)
		}
		if claimRetired {
			if request.NamespacePlan != nil {
				return false, namespaceReservationChanged("namespace_claim_retired")
			}
			continue
		}
		if rows != 1 {
			if request.NamespacePlan != nil {
				return false, namespaceReservationChanged("namespace_reservation_witness_mismatch")
			}
			// Retirement can also commit before the INSERT sees its source.
			var stillPresent bool
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM publication_namespace_claim WHERE id=? AND epoch=?
			)`, claim.ID, claim.Epoch).Scan(ctx, &stillPresent); err != nil {
				return false, fmt.Errorf("admit publication: recheck claim after reservation miss: %w", err)
			}
			if !stillPresent {
				continue
			}
			return false, fmt.Errorf("admit publication: namespace reservation changed at %q: %w", n.RelativePath, ErrPublicationAdmissionConflict)
		}
		if n.NodeKind == "file" {
			if err := validateReservedPublicationFile(ctx, tx, claim); err != nil {
				return false, err
			}
			if adopted {
				consumer := matchingRecheckNamespaceConsumer{PositionID: request.PositionID, Generation: request.CandidateGeneration}
				if err := validateMatchingRecheckNamespacePredecessorStateTx(ctx, tx, claim, *request.namespaceAdoption, &n, &consumer); err != nil {
					return false, err
				}
			}
		}
		return adopted, nil
	}
	return false, namespaceReservationChanged("namespace_claim_retired")
}

func namespaceReservationChanged(reason string) error {
	return publicationNamespaceConflict{fmt.Errorf("admit publication: namespace reservation changed: %w", ErrPublicationNamespaceChanged), reason}
}

func validateReservedPublicationFile(ctx context.Context, tx bun.Tx, claim PublicationNamespaceClaim) error {
	// Use a fresh snapshot after the FK check, which can wait for cleanup
	// admission or an owner transfer on the file claim. Every new descendant
	// must reserve this key as a directory; older descendants may remain after
	// their directory claim was retired.
	var conflict string
	if err := tx.NewRaw(`SELECT COALESCE((
		SELECT CASE
			WHEN c.owner_position_id IS DISTINCT FROM ?::uuid THEN 'namespace_claim_owner_mismatch'
			WHEN c.relative_path IS DISTINCT FROM ?::text OR c.node_kind IS DISTINCT FROM 'file' THEN 'namespace_claim_manifest_mismatch'
			WHEN EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)
				THEN 'namespace_file_cleanup_owns_claim'
			WHEN EXISTS (SELECT 1 FROM publication_namespace_claim d
				WHERE d.epoch=c.epoch AND starts_with(d.canonical_key,?)) THEN 'namespace_file_has_descendants'
			ELSE '' END
		FROM publication_namespace_claim c WHERE c.id=? AND c.epoch=?
	), 'namespace_claim_identity_changed')`,
		claim.OwnerPositionID, claim.RelativePath, claim.CanonicalKey+"/", claim.ID, claim.Epoch).Scan(ctx, &conflict); err != nil {
		return fmt.Errorf("admit publication: recheck file namespace: %w", err)
	}
	if conflict != "" {
		return publicationNamespaceConflict{fmt.Errorf("admit publication: file namespace changed or occupied at %q: %w", claim.RelativePath, ErrPublicationAdmissionConflict), conflict}
	}
	return nil
}

// The unique indexes arbitrate creation by both key and exact rendered path.
func readOrCreatePublicationNamespaceClaim(ctx context.Context, tx bun.Tx, request PublicationAdmission, node PublicationNamespaceNode) (PublicationNamespaceClaim, error) {
	digest := sha256.Sum256([]byte(node.CanonicalKey))
	read := func() (PublicationNamespaceClaim, error) {
		var claim PublicationNamespaceClaim
		err := tx.NewSelect().Model(&claim).Where("epoch=? AND key_digest=?", request.ExpectedEpoch, digest[:]).Scan(ctx)
		return claim, err
	}
	if plan := request.NamespacePlan; plan != nil {
		expected, planned := plan.claims[node]
		if !planned {
			return PublicationNamespaceClaim{}, publicationNamespaceConflict{fmt.Errorf("admit publication: missing namespace proof: %w", ErrPublicationNamespaceChanged), "namespace_claim_proof_missing"}
		}
		if expected != uuid.Nil {
			claim, err := read()
			switch {
			case err == nil && claim.ID == expected:
				return claim, nil
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return PublicationNamespaceClaim{}, fmt.Errorf("admit publication: read planned namespace claim: %w", err)
			default:
				return PublicationNamespaceClaim{}, publicationNamespaceConflict{fmt.Errorf("admit publication: planned namespace claim changed: %w", ErrPublicationNamespaceChanged), "namespace_claim_identity_changed"}
			}
		}
	}
	candidate := PublicationNamespaceClaim{
		ID: uuid.New(), Epoch: request.ExpectedEpoch, KeyDigest: digest[:],
		CanonicalKey: node.CanonicalKey, RelativePath: node.RelativePath, NodeKind: node.NodeKind,
	}
	if node.NodeKind == "dir" {
		candidate.DirectoryScopeKey = &node.DirectoryScope
		// Compatible shared directories need only the reservation FK. An
		// insertion probe could otherwise wait for an unrelated release's
		// revision update, even when the directory remains referenced.
		if request.NamespacePlan == nil {
			claim, err := read()
			if err == nil && claim.CanonicalKey == node.CanonicalKey && claim.RelativePath == node.RelativePath &&
				claim.NodeKind == node.NodeKind && claim.DirectoryScopeKey != nil && *claim.DirectoryScopeKey == node.DirectoryScope {
				return claim, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return PublicationNamespaceClaim{}, fmt.Errorf("admit publication: read directory namespace claim: %w", err)
			}
		}
	} else {
		candidate.OwnerPositionID = &request.PositionID
	}
	result, err := tx.NewRaw(`INSERT INTO publication_namespace_claim
		(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id,directory_scope_key)
		VALUES (?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		candidate.ID, candidate.Epoch, candidate.KeyDigest, candidate.CanonicalKey, candidate.RelativePath,
		candidate.NodeKind, candidate.OwnerPositionID, candidate.DirectoryScopeKey).Exec(ctx)
	if err != nil {
		return PublicationNamespaceClaim{}, fmt.Errorf("admit publication: create namespace claim: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return PublicationNamespaceClaim{}, fmt.Errorf("admit publication: check namespace claim creation: %w", err)
	}
	if rows == 1 {
		return candidate, nil
	}
	if request.NamespacePlan == nil {
		// Legacy deterministic manifests may share an exact key. Do not retry
		// a missed insertion if a different key won or the winner disappeared.
		claim, err := read()
		switch {
		case err == nil:
			return claim, nil
		case !errors.Is(err, sql.ErrNoRows):
			return PublicationNamespaceClaim{}, fmt.Errorf("admit publication: read namespace claim: %w", err)
		}
	}
	return PublicationNamespaceClaim{}, publicationNamespaceConflict{fmt.Errorf("admit publication: conflicting namespace claim: %w", ErrPublicationNamespaceChanged), "namespace_claim_create_conflict"}
}

// execPublicationNamespaceClaimDML lets the reservation FK arbitrate concurrent
// reservation creation and claim retirement without aborting the caller's work.
func execPublicationNamespaceClaimDML(ctx context.Context, tx bun.Tx, query string, args ...any) (int64, bool, error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT publication_namespace_claim_dml`); err != nil {
		return 0, false, err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		var pgErr *pgconn.PgError
		// Inserting after retirement can raise foreign_key_violation;
		// deleting after reuse can instead raise restrict_violation.
		if !errors.As(err, &pgErr) || (pgErr.Code != "23503" && pgErr.Code != "23001") ||
			pgErr.ConstraintName != "publication_namespace_reservation_claim_fkey" {
			return 0, false, err
		}
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT publication_namespace_claim_dml`); rollbackErr != nil {
			return 0, false, errors.Join(err, rollbackErr)
		}
		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT publication_namespace_claim_dml`); err != nil {
			return 0, false, err
		}
		return 0, true, nil
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT publication_namespace_claim_dml`); err != nil {
		return 0, false, err
	}
	rows, err := result.RowsAffected()
	return rows, false, err
}

func validatePublicationManifest(nodes []PublicationNamespaceNode) error {
	if len(nodes) == 0 {
		return fmt.Errorf("admit publication: namespace manifest is required")
	}
	ordered := append([]PublicationNamespaceNode(nil), nodes...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].CanonicalKey < ordered[j].CanonicalKey })
	seen := map[string]bool{}
	byKey := make(map[string]PublicationNamespaceNode, len(ordered))
	for _, n := range ordered {
		if !portableRelativePath(n.CanonicalKey) || !portableRelativePath(n.RelativePath) || (n.NodeKind != "file" && n.NodeKind != "dir") || seen[n.CanonicalKey] {
			return fmt.Errorf("admit publication: invalid or duplicate namespace entry")
		}
		if n.NodeKind == "dir" && n.DirectoryScope == "" {
			return fmt.Errorf("admit publication: directory scope is required")
		}
		seen[n.CanonicalKey] = true
		byKey[n.CanonicalKey] = n
	}
	for _, n := range ordered {
		for parent := parentPath(n.CanonicalKey); parent != ""; parent = parentPath(parent) {
			parentNode, ok := byKey[parent]
			if !ok || parentNode.NodeKind != "dir" {
				return fmt.Errorf("admit publication: parent directory %q missing from manifest", parent)
			}
		}
		canonicalParent, relativeParent := parentPath(n.CanonicalKey), parentPath(n.RelativePath)
		if canonicalParent != "" {
			parentNode := byKey[canonicalParent]
			if relativeParent == "" || parentNode.RelativePath != relativeParent {
				return fmt.Errorf("admit publication: namespace parent paths do not correspond")
			}
		} else if relativeParent != "" {
			return fmt.Errorf("admit publication: namespace parent paths do not correspond")
		}
	}
	return nil
}

func portableRelativePath(path string) bool {
	if path == "" || strings.ContainsAny(path, "\\:\x00") || strings.HasPrefix(path, "/") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func parentPath(s string) string {
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return ""
	}
	return s[:i]
}
func publicationJSONObject(raw json.RawMessage) bool {
	var value map[string]json.RawMessage
	return json.Unmarshal(raw, &value) == nil && value != nil
}
