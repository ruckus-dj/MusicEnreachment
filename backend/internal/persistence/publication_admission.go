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
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// ErrPublicationAdmissionConflict reports that authoritative publication state
// changed or refuses the requested admission.
var ErrPublicationAdmissionConflict = errors.New("publication admission conflicts with current state")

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
	manualLyrics                  *PublicationManualLyricsInput
	validatedManualLyrics         bool
	validatedManualCover          bool
	validatedAutomaticLyricsRetry bool
	validatedAudioUpgrade         bool
	metadataRevision              int64
	firstAdmission                *firstPublicationAdmissionHook
	sourceRepublishAdmission      *sourceRepublishAdmissionHook
	reconciliationGuard           *PublicationReconciliationDeliveryGuard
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
	MediaVariantID uuid.UUID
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
	// consumes or acknowledges a reconciliation delivery.
	if request.matchingReceiptAudioUpgrade != nil && request.reconciliationGuard != nil {
		return PublicationInputs{}, fmt.Errorf("admit publication: receipt audio upgrade and reconciliation delivery conflict: %w", ErrPublicationAdmissionConflict)
	}
	if request.matchingReceiptAudioUpgrade != nil && (request.firstAdmission != nil || request.sourceRepublishAdmission != nil ||
		request.matchingRecheckCoverInput != nil || request.namespaceAdoption != nil || request.namespacePredecessor != nil) {
		return PublicationInputs{}, fmt.Errorf("admit publication: receipt audio upgrade conflicts with another admission capability: %w", ErrPublicationAdmissionConflict)
	}
	if request.reconciliationGuard != nil {
		guard := *request.reconciliationGuard
		request.reconciliationGuard = &guard
		if guard.OutputEpoch != request.ExpectedEpoch || guard.PositionID != request.PositionID || guard.OperationID == uuid.Nil || guard.ClaimToken == uuid.Nil {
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
	if err := validatePublicationManifest(request.NamespaceManifest); err != nil {
		return PublicationInputs{}, err
	}
	return input, nil
}

// admitPreparedPublication runs one already validated admission in its own
// read-committed transaction. It is shared by the exported entry points and the
// same-transaction matching recheck bridge.
func (repository *SetupManagerRepository) admitPreparedPublication(ctx context.Context, request PublicationAdmission, input PublicationInputs, client RiverInserter) (uuid.UUID, error) {
	operationID := uuid.New()
	var admittedOperationID uuid.UUID
	var err error
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		admittedOperationID, err = repository.admitPublicationTx(ctx, tx, request, input, operationID, client)
		if err != nil || request.reconciliationGuard == nil {
			return err
		}
		if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
			guard := *request.reconciliationGuard
			if err := validateMusicBrainzDeltaAdmissionTx(ctx, tx, guard, input); err != nil {
				return err
			}
		}
		if err := recordScanPipelinePublication(ctx, tx, request.reconciliationGuard.OperationID, admittedOperationID); err != nil {
			return err
		}
		if request.validatedAudioUpgrade || request.validatedProviderTags {
			if err := repository.continuePublicationReconciliationWith(ctx, tx, *request.reconciliationGuard); err != nil {
				return fmt.Errorf("admit publication: continue current-publication reconciliation: %w", err)
			}
		}
		acknowledged, err := repository.AcknowledgePublicationReconciliationDeliveryWith(ctx, tx, *request.reconciliationGuard)
		if err != nil {
			return fmt.Errorf("admit publication: acknowledge reconciliation delivery: %w", err)
		}
		if !acknowledged {
			return fmt.Errorf("admit publication: reconciliation delivery is stale: %w", ErrPublicationAdmissionConflict)
		}
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return admittedOperationID, nil
}

// continuePublicationReconciliationWith restamps observed work into a successor
// before acknowledging this delivery. Admission is not installation: the
// metadata delta must remain until a successor can compare it against CURRENT.
func (repository *SetupManagerRepository) continuePublicationReconciliationWith(ctx context.Context, tx bun.Tx, guard PublicationReconciliationDeliveryGuard) error {
	event, err := repository.lockPublicationReconciliationDelivery(ctx, tx, guard)
	if err != nil {
		return err
	}
	if event == nil {
		return fmt.Errorf("reconciliation delivery is stale: %w", ErrPublicationAdmissionConflict)
	}
	var scopes []string
	if err := tx.NewRaw(`SELECT scope FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation<=? ORDER BY scope`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Scan(ctx, &scopes); err != nil {
		return fmt.Errorf("read observed dirty scopes: %w", err)
	}
	if len(scopes) == 0 {
		return nil
	}
	if err := repository.RequestPublicationReconciliationWith(ctx, tx, guard.OutputEpoch, []uuid.UUID{guard.PositionID}, scopes); err != nil {
		return fmt.Errorf("request successor reconciliation: %w", err)
	}
	return recordScanPipelinePublicationEvents(ctx, tx, guard.OperationID, guard.OutputEpoch, []uuid.UUID{guard.PositionID})
}

// AdmitPublicationWithProviderTags is the private-capability admission path for
// a source-free provider metadata rewrite. Generic admission cannot confer this
// capability without re-reading accepted evidence and local field protection.
func (repository *SetupManagerRepository) AdmitPublicationWithProviderTags(ctx context.Context, request PublicationAdmission, client RiverInserter) (uuid.UUID, error) {
	input, err := request.prepareProviderTagAdmission(client)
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
	if err != nil || input.Version != PublicationProviderTagInputsVersion || input.ProviderTags == nil || request.IntentKind != "rewrite" || request.Source != nil || !request.ToolsReadRequired || len(request.Tools) != 2 {
		return PublicationInputs{}, fmt.Errorf("admit provider tag publication: invalid frozen request: %w", ErrPublicationAdmissionConflict)
	}
	if refresh := input.ProviderTags.Refresh; refresh != nil {
		if request.reconciliationGuard == nil || !matchesMusicBrainzRefreshDestination(request.NamespaceManifest, refresh.TargetRelativePath) {
			return PublicationInputs{}, fmt.Errorf("admit provider tag publication: refresh requires its guarded destination: %w", ErrPublicationAdmissionConflict)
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

func (repository *SetupManagerRepository) AdmitPublicationProviderTagsFromReconciliation(ctx context.Context, request PublicationAdmission, guard PublicationReconciliationDeliveryGuard, client RiverInserter) (uuid.UUID, error) {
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

func (repository *SetupManagerRepository) AdmitAutomaticAudioUpgradeFromReconciliation(ctx context.Context, request PublicationAdmission, guard PublicationReconciliationDeliveryGuard, client RiverInserter) (uuid.UUID, error) {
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
	if request.Source != nil || repository.publicationScorer != nil || request.validatedProviderTags {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: lock source mutation gate: %w", err)
		}
	}
	if request.validatedProviderTags {
		if request.ExpectedReleaseID == uuid.Nil || request.ExpectedGeneration == nil || input.ProviderTags == nil {
			return uuid.Nil, fmt.Errorf("admit provider tag publication: missing current identity: %w", ErrPublicationAdmissionConflict)
		}
		if err := validatePublicationProviderTagAuthorityTx(ctx, tx, request.ExpectedReleaseID, request.PositionID, input); err != nil {
			return uuid.Nil, err
		}
		if err := validateMusicBrainzRefreshPathTemplateTx(ctx, tx, input); err != nil {
			return uuid.Nil, err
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
		if err := lockPackageSelections(ctx, tx, []string{"ffmpeg"}); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: lock ffmpeg selection: %w", err)
		}
	} else if len(request.Tools) != 0 {
		return uuid.Nil, fmt.Errorf("admit publication: tool selections require tools-read admission")
	}
	// Take the provider configuration lock before planning can lock app_setting.
	if repository.publicationScorer != nil || request.firstAdmission != nil || request.sourceRepublishAdmission != nil {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: lock matching provider configuration: %w", err)
		}
	}
	if request.Source != nil {
		var err error
		if receiptTrackSourceID := publicationReceiptTrackSourceID(input); receiptTrackSourceID != nil {
			err = validateAndLockReceiptPublicationSource(ctx, tx, request.PositionID, *request.Source, *input.Audio, *receiptTrackSourceID)
		} else if request.validatedAudioUpgrade || request.firstAdmission != nil && request.firstAdmission.sourceSelection != nil {
			err = validateAndLockPublicationSourceIdentity(ctx, tx, *request.Source, *input.Audio)
		} else {
			err = validateAndLockPublicationSource(ctx, tx, request.PositionID, *request.Source, *input.Audio)
		}
		if err != nil {
			return uuid.Nil, err
		}
	}
	if request.ToolsReadRequired {
		installationID := request.Tools[0].InstallationID
		if err := lockCompatibleInstallations(ctx, tx, []uuid.UUID{installationID}); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: lock pinned ffmpeg installation: %w", err)
		}
		pinnedInstallation = new(ToolInstallation)
		if err := tx.NewSelect().Model(pinnedInstallation).Where("id = ?", installationID).Scan(ctx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: read pinned ffmpeg installation: %w", err)
		}
		if err := validatePublicationInstallation(pinnedInstallation, request.Tools); err != nil {
			return uuid.Nil, err
		}
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR UPDATE`).Scan(ctx, &epoch); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: lock output epoch: %w", err)
	}
	if epoch != request.ExpectedEpoch {
		return uuid.Nil, fmt.Errorf("admit publication: output epoch changed: %w", ErrPublicationAdmissionConflict)
	}
	blocked, err := matchingRecheckPublicationUsesPosition(ctx, tx, epoch, request.PositionID)
	if err != nil {
		return uuid.Nil, err
	}
	if blocked {
		return uuid.Nil, fmt.Errorf("admit publication: position belongs to an unsettled matching recheck: %w", ErrPublicationAdmissionConflict)
	}
	if request.sourceRepublishAdmission != nil {
		if err := repository.prepareSourceRepublishAdmission(ctx, tx, request); err != nil {
			return uuid.Nil, err
		}
	}
	if request.firstAdmission != nil {
		manifest, err := repository.prepareFirstPublicationAdmission(ctx, tx, request)
		if err != nil {
			return uuid.Nil, err
		}
		request.NamespaceManifest = manifest
		if request.firstAdmission.sourceSelection != nil {
			if albumPosition := request.firstAdmission.automaticAlbumPosition; albumPosition == nil || !albumPosition.CurrentData || request.firstAdmission.selectCurrentAlbumSource {
				pipelineParent := uuid.Nil
				if request.firstAdmission.automaticAlbum != nil {
					pipelineParent = operationID
				}
				if err := repository.applyFirstPublicationSourceSelection(ctx, tx, request.PositionID, epoch, pipelineParent, *request.Source, *input.Audio, *request.firstAdmission.sourceSelection); err != nil {
					return uuid.Nil, err
				}
			}
			if err := validateAndLockPublicationSource(ctx, tx, request.PositionID, *request.Source, *input.Audio); err != nil {
				return uuid.Nil, err
			}
		}
	}
	var position, releaseID, positionTrackID uuid.UUID
	if err := tx.NewRaw(`SELECT id,release_id,track_id FROM release_track WHERE id=? FOR UPDATE`, request.PositionID).Scan(ctx, &position, &releaseID, &positionTrackID); err != nil {
		if err == sql.ErrNoRows {
			return uuid.Nil, fmt.Errorf("admit publication: position no longer exists: %w", ErrPublicationAdmissionConflict)
		}
		return uuid.Nil, fmt.Errorf("admit publication: lock position: %w", err)
	}
	if request.ExpectedReleaseID != uuid.Nil && releaseID != request.ExpectedReleaseID {
		return uuid.Nil, fmt.Errorf("admit publication: position does not belong to expected release: %w", ErrPublicationAdmissionConflict)
	}
	var generation *uuid.UUID
	err = tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, request.PositionID).Scan(ctx, &generation)
	if err != nil && err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("admit publication: read current generation: %w", err)
	}
	if !sameOptionalUUID(generation, request.ExpectedGeneration) {
		return uuid.Nil, fmt.Errorf("admit publication: current generation changed: %w", ErrPublicationAdmissionConflict)
	}
	if request.validatedAudioUpgrade {
		if err := repository.validateAudioUpgradeAdmission(ctx, tx, request, input, epoch); err != nil {
			return uuid.Nil, err
		}
	}
	if request.sourceRepublishAdmission != nil {
		request.NamespaceManifest = append([]PublicationNamespaceNode(nil), request.sourceRepublishAdmission.manifest...)
		if err := validateSourceRepublishAdmissionTx(ctx, tx, request, input, epoch); err != nil {
			return uuid.Nil, err
		}
	}
	if input.Rewrite != nil {
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", request.PositionID).For("UPDATE").Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return uuid.Nil, fmt.Errorf("admit publication: current publication changed: %w", ErrPublicationAdmissionConflict)
			}
			return uuid.Nil, fmt.Errorf("admit publication: lock current publication: %w", err)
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
		return uuid.Nil, fmt.Errorf("admit publication: position already has an unfinished attempt: %w", ErrPublicationAdmissionConflict)
	} else if err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("admit publication: check active attempt: %w", err)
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
	if err := reservePublicationNamespace(ctx, tx, request); err != nil {
		return uuid.Nil, err
	}
	snapshot, _ := json.Marshal(map[string]any{"version": 1, "position_id": request.PositionID.String(), "output_epoch": epoch.String(), "intent_kind": request.IntentKind})
	frozenInputs := append(json.RawMessage(nil), request.FrozenInputs...)
	if request.manualLyrics != nil || request.validatedAutomaticLyricsRetry || request.validatedManualCover {
		frozenInputs, err = json.Marshal(input)
		if err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: encode frozen manual lyrics input: %w", err)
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
	if err := repository.CreateOperationWith(ctx, tx, op); err != nil {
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
	}
	if _, err := tx.NewInsert().Model(attempt).Exec(ctx); err != nil {
		return uuid.Nil, fmt.Errorf("admit publication: create attempt: %w", err)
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
	if pinnedInstallation != nil {
		if _, err := tx.NewRaw(`INSERT INTO operation_tool_read_hold(operation_id, installation_id) VALUES (?, ?)`, operationID, pinnedInstallation.ID).Exec(ctx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: hold pinned ffmpeg installation: %w", err)
		}
	}
	if request.Source != nil {
		source := request.Source
		if source.HoldUUID == uuid.Nil {
			return uuid.Nil, fmt.Errorf("admit publication: source hold UUID is required")
		}
		// Only a typed version-2 receipt marker carries the durable exact
		// association pin; ordinary automatic admission leaves both columns NULL.
		var receiptTrackSourceID, receiptTrackID *uuid.UUID
		if marker := publicationReceiptTrackSourceID(input); marker != nil {
			receiptTrackSourceID = marker
			receiptTrackID = &positionTrackID
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_source_hold(operation_id,application_attempt,river_job_id,epoch,hold_uuid,source_root_id,source_location_id,work_id,media_variant_id,configured_path,inventory_path,relative_path,size_bytes,mtime,receipt_track_source_id,receipt_track_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, operationID, 1, result.Job.ID, epoch, source.HoldUUID, source.RootID, source.LocationID, source.WorkID, source.MediaVariantID, source.ConfiguredPath, source.InventoryPath, source.RelativePath, source.SizeBytes, source.MTime, receiptTrackSourceID, receiptTrackID).Exec(ctx); err != nil {
			return uuid.Nil, fmt.Errorf("admit publication: create source hold: %w", err)
		}
	}
	if sourceSelectionChanged {
		var positions []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE track_id=? ORDER BY id`, sourceSelectionTrackID).Scan(ctx, &positions); err != nil {
			return uuid.Nil, fmt.Errorf("admit audio upgrade: list source-borrowing positions: %w", err)
		}
		if err := repository.RequestPublicationReconciliationWith(ctx, tx, epoch, positions, []string{"source_selection"}); err != nil {
			return uuid.Nil, fmt.Errorf("admit audio upgrade: request source-selection reconciliation: %w", err)
		}
		if request.reconciliationGuard != nil {
			if err := recordScanPipelinePublicationEvents(ctx, tx, operationID, epoch, positions); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if hook := request.firstAdmission; hook != nil && hook.automaticAlbumPosition != nil {
		if err := completeAutomaticAlbumReadyPositionTx(ctx, tx, AutomaticAlbumPositionArgs{
			ApplyOperationID: hook.automaticAlbum.ApplyOperationID,
			Delivery:         hook.automaticAlbum.Delivery,
			PositionID:       request.PositionID,
		}, hook.automaticAlbumPosition.Execution, false); err != nil {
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
		source.SizeBytes == input.SizeBytes && source.MTime.Equal(input.MTime)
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
	var existing []PublicationNamespaceClaim
	if err := tx.NewSelect().Model(&existing).Where("epoch=?", request.ExpectedEpoch).For("UPDATE").Scan(ctx); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("admit publication: inspect namespace: %w", err)
	}
	manifest := append([]PublicationNamespaceNode(nil), request.NamespaceManifest...)
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].CanonicalKey < manifest[j].CanonicalKey })
	adopted := 0
	for _, n := range manifest {
		digest := sha256.Sum256([]byte(n.CanonicalKey))
		var reusable *PublicationNamespaceClaim
		for _, old := range existing {
			if string(old.KeyDigest) == string(digest[:]) && old.CanonicalKey != n.CanonicalKey {
				return fmt.Errorf("admit publication: namespace digest collision")
			}
			if old.CanonicalKey == n.CanonicalKey {
				if n.NodeKind == "file" {
					var cleanupOwned bool
					if err := tx.NewRaw(`SELECT EXISTS (
							SELECT 1 FROM obsolete_publication_output_cleanup
							WHERE namespace_claim_id=?
						)`, old.ID).Scan(ctx, &cleanupOwned); err != nil {
						return fmt.Errorf("admit publication: inspect obsolete output cleanup authority: %w", err)
					}
					if cleanupOwned {
						return fmt.Errorf("admit publication: namespace is owned by obsolete output cleanup: %w", ErrPublicationAdmissionConflict)
					}
				}
				if n.NodeKind == "dir" && old.NodeKind == "dir" && old.DirectoryScopeKey != nil && *old.DirectoryScopeKey == n.DirectoryScope {
					reusable = &old
					continue
				}
				if n.NodeKind == "file" && old.NodeKind == "file" && old.OwnerPositionID != nil {
					if *old.OwnerPositionID == request.PositionID {
						reusable = &old
						continue
					}
					// A different position owns this exact native path. Only the
					// typed same-path adoption grant may take it over, and only
					// for the exact predecessor claim it froze.
					if request.namespaceAdoption != nil {
						if err := validatePublicationNamespaceAdoptionTx(ctx, tx, request, old, n); err != nil {
							return err
						}
						adopted++
						reusable = &old
						continue
					}
				}
				return fmt.Errorf("admit publication: namespace conflict at %q: %w", n.RelativePath, ErrPublicationAdmissionConflict)
			}
			if publicationPrefixConflict(old.CanonicalKey, old.NodeKind, n.CanonicalKey, n.NodeKind) {
				return fmt.Errorf("admit publication: file/directory namespace conflict: %w", ErrPublicationAdmissionConflict)
			}
		}
		var owner *uuid.UUID
		var scope *string
		if n.NodeKind == "file" {
			owner = &request.PositionID
		} else {
			scope = &n.DirectoryScope
		}
		claim := reusable
		if claim == nil {
			claim = &PublicationNamespaceClaim{ID: uuid.New(), Epoch: request.ExpectedEpoch, KeyDigest: digest[:], CanonicalKey: n.CanonicalKey, RelativePath: n.RelativePath, NodeKind: n.NodeKind, OwnerPositionID: owner, DirectoryScopeKey: scope}
			if _, err := tx.NewInsert().Model(claim).Exec(ctx); err != nil {
				return fmt.Errorf("admit publication: reserve namespace: %w", err)
			}
			existing = append(existing, *claim)
		}
		reservation := &PublicationNamespaceReservation{NamespaceClaimID: claim.ID, PositionID: request.PositionID, Generation: request.CandidateGeneration}
		if _, err := tx.NewInsert().Model(reservation).Exec(ctx); err != nil {
			return fmt.Errorf("admit publication: reserve generation: %w", err)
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

func publicationPrefixConflict(a, aKind, b, bKind string) bool {
	return aKind == "file" && strings.HasPrefix(b, a+"/") || bKind == "file" && strings.HasPrefix(a, b+"/")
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
