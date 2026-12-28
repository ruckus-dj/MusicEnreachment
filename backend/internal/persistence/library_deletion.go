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
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

const LibraryDeletionOperationKind = "delete_library_v1"

var ErrLibraryDeletionConflict = errors.New("library deletion scope changed")
var ErrLibraryDeletionBlocked = errors.New("library deletion has retained publication authority")
var libraryDeletionOperationNamespace = uuid.MustParse("4c8d707f-1aa0-4b68-b6d8-1a9c9af23137")

type LibraryDeletionScope struct {
	Kind                      string      `json:"kind"`
	ReleaseID                 uuid.UUID   `json:"release_id,omitzero"`
	ArtistID                  uuid.UUID   `json:"artist_id,omitzero"`
	ArtistReleaseIDs          []uuid.UUID `json:"artist_release_ids,omitzero"`
	ArtistReferenceReleaseIDs []uuid.UUID `json:"artist_reference_release_ids,omitzero"`
	WarningReleaseIDs         []uuid.UUID `json:"warning_release_ids,omitzero"`
	PublicationIDs            []uuid.UUID `json:"publication_ids"`
	ManualReceiptRequestIDs   []uuid.UUID `json:"manual_receipt_request_ids"`
	DependencyDigest          string      `json:"dependency_digest"`
}

type LibraryDeletionPreview struct {
	Scope            LibraryDeletionScope
	ScopeDigest      string
	Title            string
	ArtistReleases   []LibraryDeletionArtistRelease
	CoartistWarnings []LibraryDeletionCoartistWarning
	PositionIDs      []uuid.UUID
	RecordingCount   int         `json:"recording_count"`
	RecordingIDs     []uuid.UUID `json:"recording_ids"`
	Publications     []TrackPublication
	Blockers         []string
	orphanTrackIDs   []uuid.UUID
	dependencies     libraryDeletionDependencies
}

// LibraryDeletionArtistRelease is presentation-only context for an artist
// preview. It is intentionally excluded from the deletion authority digest.
type LibraryDeletionArtistRelease struct {
	Title string
}

// LibraryDeletionCoartistWarning identifies human-readable coartist context
// without exposing release or artist identities to the preview consumer.
type LibraryDeletionCoartistWarning struct {
	ReleaseTitle string
	ArtistNames  []string
}

type LibraryDeletionOperationSnapshot struct {
	SchemaVersion          int                         `json:"schema_version"`
	Scope                  LibraryDeletionScope        `json:"scope"`
	ScopeDigest            string                      `json:"scope_digest"`
	ConfirmationDigest     string                      `json:"confirmation_digest"`
	Dependencies           libraryDeletionDependencies `json:"dependencies"`
	OwnershipWitnesses     []json.RawMessage           `json:"ownership_witnesses"`
	ResidualPublicationIDs []uuid.UUID                 `json:"residual_publication_ids"`
}

// LibraryDeletionOperationID derives one stable operation identity from an
// explicit, nonce-bearing preview confirmation digest.
func LibraryDeletionOperationID(confirmationDigest string) (uuid.UUID, error) {
	if !validSHA256(confirmationDigest) {
		return uuid.Nil, errors.New("library deletion confirmation digest is invalid")
	}
	return uuid.NewSHA1(libraryDeletionOperationNamespace, []byte(confirmationDigest)), nil
}

type libraryDeletionDependencies struct {
	ArtistReleaseProofs     []json.RawMessage `json:"artist_release_proofs"`
	ArtistReferenceProofs   []json.RawMessage `json:"artist_reference_proofs"`
	PositionIDs             []uuid.UUID       `json:"position_ids"`
	PositionTrackLinks      []json.RawMessage `json:"position_track_links"`
	SurvivingTrackLinks     []json.RawMessage `json:"surviving_track_links"`
	SurvivingRecordingLinks []json.RawMessage `json:"surviving_recording_links"`
	CandidateTrackIDs       []uuid.UUID       `json:"candidate_track_ids"`
	OrphanTrackIDs          []uuid.UUID       `json:"orphan_track_ids"`
	CandidateRecordingIDs   []uuid.UUID       `json:"candidate_recording_ids"`
	OrphanRecordingIDs      []uuid.UUID       `json:"orphan_recording_ids"`
	TrackMappings           []json.RawMessage `json:"track_mappings"`
	TrackCredits            []json.RawMessage `json:"track_credits"`
	TrackSources            []json.RawMessage `json:"track_sources"`
	RecordingMappings       []json.RawMessage `json:"recording_mappings"`
	RecordingCredits        []json.RawMessage `json:"recording_credits"`
	MediumIDs               []uuid.UUID       `json:"medium_ids"`
	ReleaseCredits          []json.RawMessage `json:"release_credits"`
	MetadataEditions        json.RawMessage   `json:"metadata_editions,omitempty"`
	ProviderLinks           []json.RawMessage `json:"provider_links"`
	CoverRevision           *int64            `json:"cover_revision,omitempty"`
}

type libraryDeletionPosition struct {
	ID uuid.UUID `bun:"id"`
}

type libraryDeletionMedium struct {
	ID uuid.UUID `bun:"id"`
}

type libraryDeletionCredit struct {
	Position   int       `bun:"position"`
	ArtistID   uuid.UUID `bun:"artist_id"`
	Name       string    `bun:"name"`
	JoinPhrase string    `bun:"join_phrase"`
	Role       string    `bun:"role"`
}

type libraryDeletionProviderLink struct {
	ProviderID        uuid.UUID `bun:"provider_id"`
	ProviderReleaseID uuid.UUID `bun:"provider_release_id"`
}

type libraryDeletionPositionTrackLink struct {
	PositionID  uuid.UUID  `bun:"position_id" json:"position_id"`
	ReleaseID   uuid.UUID  `bun:"release_id" json:"release_id"`
	TrackID     uuid.UUID  `bun:"track_id" json:"track_id"`
	RecordingID *uuid.UUID `bun:"recording_id" json:"recording_id"`
}

type libraryDeletionTrackMapping struct {
	ProviderID      uuid.UUID `bun:"provider_id" json:"provider_id"`
	ProviderTrackID uuid.UUID `bun:"provider_track_id" json:"provider_track_id"`
	LocalTrackID    uuid.UUID `bun:"local_track_id" json:"local_track_id"`
}

type libraryDeletionRecordingMapping struct {
	ProviderID          uuid.UUID `bun:"provider_id" json:"provider_id"`
	ProviderRecordingID uuid.UUID `bun:"provider_recording_id" json:"provider_recording_id"`
	LocalRecordingID    uuid.UUID `bun:"local_recording_id" json:"local_recording_id"`
}

type libraryDeletionTrackSource struct {
	ID             uuid.UUID             `bun:"id" json:"id"`
	TrackID        uuid.UUID             `bun:"track_id" json:"track_id"`
	MediaVariantID domain.MediaVariantID `bun:"media_variant_id" json:"media_variant_id"`
}

type libraryDeletionTrackCredit struct {
	TrackID    uuid.UUID `bun:"track_id" json:"track_id"`
	Position   int       `bun:"position" json:"position"`
	ArtistID   uuid.UUID `bun:"artist_id" json:"artist_id"`
	Name       string    `bun:"name" json:"name"`
	JoinPhrase string    `bun:"join_phrase" json:"join_phrase"`
}

type libraryDeletionRecordingCredit struct {
	RecordingID uuid.UUID `bun:"recording_id" json:"recording_id"`
	Position    int       `bun:"position" json:"position"`
	ArtistID    uuid.UUID `bun:"artist_id" json:"artist_id"`
	Name        string    `bun:"name" json:"name"`
	JoinPhrase  string    `bun:"join_phrase" json:"join_phrase"`
}

// LibraryDeletionDeliveryGuard fences one River delivery of a deletion operation.
type LibraryDeletionDeliveryGuard struct {
	OperationID        uuid.UUID
	ApplicationAttempt int
	RiverJobID         int64
	RiverAttempt       int
	ClaimUUID          uuid.UUID
	BootUUID           uuid.UUID
	DeliveryToken      string
}

type LibraryDeletionDeliveryClaimOutcome string

const (
	LibraryDeletionDeliveryAcquired         LibraryDeletionDeliveryClaimOutcome = "acquired"
	LibraryDeletionDeliveryInterrupted      LibraryDeletionDeliveryClaimOutcome = "interrupted"
	LibraryDeletionDeliveryAlreadyOwned     LibraryDeletionDeliveryClaimOutcome = "already_owned"
	LibraryDeletionDeliveryBlocked          LibraryDeletionDeliveryClaimOutcome = "blocked"
	LibraryDeletionDeliveryRecoveryRequired LibraryDeletionDeliveryClaimOutcome = "recovery_required"
	LibraryDeletionDeliveryAlreadyTerminal  LibraryDeletionDeliveryClaimOutcome = "already_terminal"
	LibraryDeletionDeliveryStale            LibraryDeletionDeliveryClaimOutcome = "stale"
)

// LibraryDeletionPublicationWitness is caller-captured filesystem authority
// for exactly one current publication; its JSON is stored without modification.
type LibraryDeletionPublicationWitness struct {
	PositionID   uuid.UUID `json:"position_id"`
	Epoch        uuid.UUID `json:"epoch"`
	Generation   uuid.UUID `json:"generation"`
	RelativePath string    `json:"relative_path"`
	OutputRoot   string    `json:"output_root"`
	NativePath   string    `json:"native_path"`
	FileSize     *int64    `json:"file_size"`
	ModifiedAt   *int64    `json:"modified_at_unix_micro"`
}

func DecodeLibraryDeletionPublicationWitness(raw json.RawMessage) (LibraryDeletionPublicationWitness, error) {
	var witness LibraryDeletionPublicationWitness
	if err := decodeStrictJSON(raw, &witness); err != nil {
		return witness, err
	}
	if witness.PositionID == uuid.Nil || witness.Epoch == uuid.Nil || witness.Generation == uuid.Nil ||
		!frozenPublicationRelativePath(witness.RelativePath) || strings.ContainsRune(witness.RelativePath, ':') || !filepath.IsAbs(witness.OutputRoot) ||
		filepath.Clean(witness.OutputRoot) != witness.OutputRoot ||
		witness.NativePath != filepath.Join(witness.OutputRoot, filepath.FromSlash(witness.RelativePath)) ||
		witness.FileSize == nil || *witness.FileSize < 0 || witness.ModifiedAt == nil {
		return witness, errors.New("library deletion output authority is incomplete or inconsistent")
	}
	return witness, nil
}

func (witness LibraryDeletionPublicationWitness) matchesCurrent(current TrackPublication) bool {
	if current.PositionID != witness.PositionID || current.Epoch != witness.Epoch ||
		current.Generation != witness.Generation || current.RelativePath != witness.RelativePath {
		return false
	}
	return matchesRegisteredPublicationVersion(current.Ownership, PublicationFileIdentity{SizeBytes: witness.FileSize, MTime: witness.ModifiedAt})
}

type libraryDeletionReceipt struct {
	RequestID      uuid.UUID  `bun:"request_id"`
	OriginalID     uuid.UUID  `bun:"original_local_release_id"`
	LocalReleaseID *uuid.UUID `bun:"local_release_id,type:uuid,nullzero"`
	RetiredBy      *uuid.UUID `bun:"retired_by_operation_id,type:uuid,nullzero"`
}

// LibraryDeletionOperationArgs is the durable worker payload. It carries no
// mutable deletion scope; workers reload the frozen operation snapshot.
type LibraryDeletionOperationArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (LibraryDeletionOperationArgs) Kind() string { return LibraryDeletionOperationKind }

// InsertOpts routes deletion deliveries to the maintenance pool so filesystem
// removal does not compete with ordinary operation work.
func (LibraryDeletionOperationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MaintenanceQueue}
}

type libraryDeletionRiverArgs = LibraryDeletionOperationArgs

// PreviewLibraryDeletion resolves a stable release/publication scope and hashes
// the exact dependency identities which final settlement is permitted to remove.
func (repository *SetupManagerRepository) PreviewLibraryDeletion(ctx context.Context, kind string, releaseID, positionID uuid.UUID) (LibraryDeletionPreview, error) {
	if kind != "publication" && kind != "release" && kind != "artist" || releaseID == uuid.Nil || (kind == "publication" && positionID == uuid.Nil) || (kind != "publication" && positionID != uuid.Nil) {
		return LibraryDeletionPreview{}, errors.New("library deletion selector is invalid")
	}
	var preview LibraryDeletionPreview
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		preview, err = readLibraryDeletionPreview(ctx, tx, kind, releaseID, positionID)
		if err == nil && kind == "publication" && len(preview.Publications) != 1 {
			return ErrLibraryDeletionConflict
		}
		return err
	})
	return preview, err
}

// CaptureLibraryDeletionPreview keeps the output-configuration gate held while
// the caller captures filesystem ownership for the exact CURRENT rows in the
// preview. The callback must not retain filesystem handles after returning.
func (repository *SetupManagerRepository) CaptureLibraryDeletionPreview(
	ctx context.Context,
	kind string,
	releaseID, positionID uuid.UUID,
	capture func(context.Context, string, LibraryDeletionPreview, map[uuid.UUID]uuid.UUID) ([]json.RawMessage, error),
) (LibraryDeletionPreview, []json.RawMessage, error) {
	if capture == nil {
		return LibraryDeletionPreview{}, nil, errors.New("capture library deletion preview: callback is required")
	}
	if kind != "publication" && kind != "release" && kind != "artist" || releaseID == uuid.Nil ||
		(kind == "publication" && positionID == uuid.Nil) || (kind != "publication" && positionID != uuid.Nil) {
		return LibraryDeletionPreview{}, nil, errors.New("capture library deletion preview: selector is invalid")
	}
	var preview LibraryDeletionPreview
	var witnesses []json.RawMessage
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("capture library deletion preview: lock output configuration: %w", err)
		}
		var err error
		preview, err = readLibraryDeletionPreview(ctx, tx, kind, releaseID, positionID)
		if err != nil {
			return err
		}
		if kind == "publication" && len(preview.Publications) != 1 {
			return ErrLibraryDeletionConflict
		}
		var outputDirectory string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='output_directory'`).Scan(ctx, &outputDirectory); err != nil {
			return fmt.Errorf("capture library deletion preview: read output directory: %w", err)
		}
		claimIDs := make(map[uuid.UUID]uuid.UUID, len(preview.Publications))
		for _, current := range preview.Publications {
			var claimID uuid.UUID
			if err := tx.NewRaw(`SELECT c.id FROM publication_namespace_claim c
				JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
				WHERE c.epoch=? AND c.relative_path=? AND c.node_kind='file' AND c.owner_position_id=?
				AND r.position_id=? AND r.generation=? ORDER BY c.id`,
				current.Epoch, current.RelativePath, current.PositionID, current.PositionID, current.Generation).Scan(ctx, &claimID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					preview.Blockers = append(preview.Blockers, current.PositionID.String())
					continue
				}
				return fmt.Errorf("capture library deletion preview: read file namespace claim: %w", err)
			}
			claimIDs[current.PositionID] = claimID
		}
		witnesses, err = capture(ctx, outputDirectory, preview, claimIDs)
		return err
	})
	return preview, witnesses, err
}

// FindLibraryDeletionConfirmation resolves a prior confirmation result without
// reading the release or acquiring the output-configuration gate.
func (repository *SetupManagerRepository) FindLibraryDeletionConfirmation(
	ctx context.Context,
	operationID uuid.UUID,
	confirmationDigest string,
) (*Operation, error) {
	expectedID, err := LibraryDeletionOperationID(confirmationDigest)
	if err != nil || operationID == uuid.Nil || operationID != expectedID {
		return nil, errors.New("find library deletion confirmation: identity is invalid")
	}
	var existing *Operation
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockLibraryDeletionConfirmation(ctx, tx, operationID); err != nil {
			return err
		}
		operation, err := findLibraryDeletionConfirmationTx(ctx, tx, operationID, confirmationDigest)
		if err != nil {
			return err
		}
		existing = operation
		return nil
	})
	if err != nil {
		return nil, err
	}
	return existing, nil
}

// A row lock cannot protect the absence of an operation while its original
// confirmation is settling. Fence lookup and insertion by confirmation ID.
func lockLibraryDeletionConfirmation(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, "library-deletion-confirmation:"+id.String()); err != nil {
		return fmt.Errorf("lock library deletion confirmation: %w", err)
	}
	return nil
}

func findLibraryDeletionConfirmationTx(ctx context.Context, tx bun.Tx, operationID uuid.UUID, confirmationDigest string) (*Operation, error) {
	operation := new(Operation)
	err := tx.NewSelect().Model(operation).Where("id=?", operationID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock confirmed library deletion operation: %w", err)
	}
	var snapshot LibraryDeletionOperationSnapshot
	if operation.Kind != LibraryDeletionOperationKind || decodeStrictJSON(operation.InputSnapshot, &snapshot) != nil ||
		validateLibraryDeletionSnapshot(snapshot) != nil || snapshot.ConfirmationDigest != confirmationDigest {
		return nil, ErrLibraryDeletionConflict
	}
	return operation, nil
}

func readLibraryDeletionPreview(ctx context.Context, tx bun.IDB, kind string, releaseID, positionID uuid.UUID) (LibraryDeletionPreview, error) {
	if kind == "artist" {
		return readLibraryArtistDeletionPreview(ctx, tx, releaseID)
	}
	var preview LibraryDeletionPreview
	var releaseExists bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM local_release WHERE id=?)`, releaseID).Scan(ctx, &releaseExists); err != nil {
		return preview, fmt.Errorf("preview library deletion: read release: %w", err)
	}
	if !releaseExists {
		return preview, ErrLibraryReleaseNotFound
	}
	var title string
	if err := tx.NewRaw(`SELECT title FROM local_release WHERE id=?`, releaseID).Scan(ctx, &title); err != nil {
		return preview, fmt.Errorf("preview library deletion: read release title: %w", err)
	}
	var currentEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &currentEpoch); err != nil {
		return preview, fmt.Errorf("preview library deletion: read publication epoch: %w", err)
	}
	positions := make([]libraryDeletionPosition, 0)
	if kind == "publication" {
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? AND release_id=?`, positionID, releaseID).Scan(ctx, &positions); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return preview, ErrLibraryReleaseNotFound
			}
			return preview, fmt.Errorf("preview library deletion: read position: %w", err)
		}
		if len(positions) != 1 {
			return preview, ErrLibraryReleaseNotFound
		}
	} else if err := tx.NewRaw(`SELECT id FROM release_track WHERE release_id=? ORDER BY id`, releaseID).Scan(ctx, &positions); err != nil {
		return preview, fmt.Errorf("preview library deletion: read release positions: %w", err)
	}
	positionIDs := make([]uuid.UUID, 0, len(positions))
	for _, position := range positions {
		positionIDs = append(positionIDs, position.ID)
	}
	publications := make([]TrackPublication, 0)
	if len(positionIDs) > 0 {
		if err := tx.NewSelect().Model((*TrackPublication)(nil)).Where("position_id IN (?)", bun.List(positionIDs)).Order("position_id").Scan(ctx, &publications); err != nil {
			return preview, fmt.Errorf("preview library deletion: read current publications: %w", err)
		}
	}
	publicationByPosition := make(map[uuid.UUID]TrackPublication, len(publications))
	blockers := make([]string, 0)
	for _, publication := range publications {
		publicationByPosition[publication.PositionID] = publication
	}
	for _, id := range positionIDs {
		publication := publicationByPosition[id]
		generation := publication.Generation
		if publication.PositionID != uuid.Nil && publication.Epoch != currentEpoch {
			blockers = append(blockers, id.String())
		}
		blocked, err := libraryDeletionPositionBlocked(ctx, tx, id, currentEpoch, generation)
		if err != nil {
			return preview, err
		}
		if blocked {
			blockers = append(blockers, id.String())
		}
	}
	dependency := libraryDeletionDependencies{
		PositionIDs: positionIDs, PositionTrackLinks: []json.RawMessage{}, SurvivingTrackLinks: []json.RawMessage{},
		SurvivingRecordingLinks: []json.RawMessage{}, OrphanTrackIDs: []uuid.UUID{}, OrphanRecordingIDs: []uuid.UUID{},
		CandidateTrackIDs: []uuid.UUID{}, CandidateRecordingIDs: []uuid.UUID{},
		TrackMappings: []json.RawMessage{}, TrackCredits: []json.RawMessage{}, TrackSources: []json.RawMessage{},
		RecordingMappings: []json.RawMessage{}, RecordingCredits: []json.RawMessage{}, MediumIDs: []uuid.UUID{},
		ReleaseCredits: []json.RawMessage{}, ProviderLinks: []json.RawMessage{},
	}
	if kind == "release" {
		links := make([]libraryDeletionPositionTrackLink, 0)
		if err := tx.NewRaw(`SELECT id AS position_id,release_id,track_id,recording_id FROM release_track WHERE release_id=? ORDER BY id`, releaseID).Scan(ctx, &links); err != nil {
			return preview, fmt.Errorf("preview library deletion: read position track links: %w", err)
		}
		trackSet := make(map[uuid.UUID]struct{}, len(links))
		recordingSet := make(map[uuid.UUID]struct{}, len(links))
		for _, link := range links {
			raw, err := json.Marshal(link)
			if err != nil {
				return preview, fmt.Errorf("preview library deletion: encode position track link: %w", err)
			}
			dependency.PositionTrackLinks = append(dependency.PositionTrackLinks, raw)
			trackSet[link.TrackID] = struct{}{}
			if link.RecordingID != nil {
				recordingSet[*link.RecordingID] = struct{}{}
			}
		}
		trackIDs := sortedUUIDSet(trackSet)
		recordingIDs := sortedUUIDSet(recordingSet)
		dependency.CandidateTrackIDs = trackIDs
		dependency.CandidateRecordingIDs = recordingIDs
		trackSurvivors := make([]libraryDeletionPositionTrackLink, 0)
		if len(trackIDs) > 0 {
			if err := tx.NewRaw(`SELECT id AS position_id,release_id,track_id,recording_id FROM release_track WHERE track_id IN (?) AND release_id<>? ORDER BY id`, bun.List(trackIDs), releaseID).Scan(ctx, &trackSurvivors); err != nil {
				return preview, fmt.Errorf("preview library deletion: read surviving track links: %w", err)
			}
		}
		for _, link := range trackSurvivors {
			raw, err := json.Marshal(link)
			if err != nil {
				return preview, fmt.Errorf("preview library deletion: encode surviving track link: %w", err)
			}
			dependency.SurvivingTrackLinks = append(dependency.SurvivingTrackLinks, raw)
		}
		recordingSurvivors := make([]libraryDeletionPositionTrackLink, 0)
		if len(recordingIDs) > 0 {
			if err := tx.NewRaw(`SELECT id AS position_id,release_id,track_id,recording_id FROM release_track WHERE recording_id IN (?) AND release_id<>? ORDER BY id`, bun.List(recordingIDs), releaseID).Scan(ctx, &recordingSurvivors); err != nil {
				return preview, fmt.Errorf("preview library deletion: read surviving recording links: %w", err)
			}
		}
		for _, link := range recordingSurvivors {
			raw, err := json.Marshal(link)
			if err != nil {
				return preview, fmt.Errorf("preview library deletion: encode surviving recording link: %w", err)
			}
			dependency.SurvivingRecordingLinks = append(dependency.SurvivingRecordingLinks, raw)
		}
		survivingTracks := make(map[uuid.UUID]struct{}, len(trackSurvivors))
		for _, link := range trackSurvivors {
			survivingTracks[link.TrackID] = struct{}{}
		}
		for _, id := range trackIDs {
			if _, survives := survivingTracks[id]; !survives {
				dependency.OrphanTrackIDs = append(dependency.OrphanTrackIDs, id)
			}
		}
		survivingRecordings := make(map[uuid.UUID]struct{}, len(recordingSurvivors))
		for _, link := range recordingSurvivors {
			survivingRecordings[*link.RecordingID] = struct{}{}
		}
		for _, id := range recordingIDs {
			if _, survives := survivingRecordings[id]; !survives {
				dependency.OrphanRecordingIDs = append(dependency.OrphanRecordingIDs, id)
			}
		}
		preview.RecordingIDs = slices.Clone(dependency.OrphanRecordingIDs)
		preview.RecordingCount = len(preview.RecordingIDs)
		preview.orphanTrackIDs = slices.Clone(dependency.OrphanTrackIDs)
		if err := readLibraryDeletionOrphanIdentities(ctx, tx, &dependency); err != nil {
			return preview, err
		}
		media := make([]libraryDeletionMedium, 0)
		if err := tx.NewRaw(`SELECT id FROM release_medium WHERE release_id=? ORDER BY id`, releaseID).Scan(ctx, &media); err != nil {
			return preview, fmt.Errorf("preview library deletion: read release media: %w", err)
		}
		for _, item := range media {
			dependency.MediumIDs = append(dependency.MediumIDs, item.ID)
		}
		credits := make([]libraryDeletionCredit, 0)
		if err := tx.NewRaw(`SELECT position,artist_id,name,name_join_phrase AS join_phrase,role FROM release_artist WHERE release_id=? ORDER BY position`, releaseID).Scan(ctx, &credits); err != nil {
			return preview, fmt.Errorf("preview library deletion: read release credits: %w", err)
		}
		for _, item := range credits {
			raw, err := json.Marshal(item)
			if err != nil {
				return preview, fmt.Errorf("preview library deletion: encode release credit: %w", err)
			}
			dependency.ReleaseCredits = append(dependency.ReleaseCredits, raw)
		}
		var metadataEditions string
		if err := tx.NewRaw(`SELECT (`+matchingEditionWitnessSQL+`)::text FROM (VALUES (?::uuid)) d(release_id)`, releaseID).Scan(ctx, &metadataEditions); err != nil {
			return preview, fmt.Errorf("preview library deletion: read metadata editions: %w", err)
		}
		dependency.MetadataEditions = json.RawMessage(metadataEditions)
		providerLinks := make([]libraryDeletionProviderLink, 0)
		if err := tx.NewRaw(`SELECT provider_id,provider_release_id FROM provider_local_release WHERE local_release_id=? ORDER BY provider_id,provider_release_id`, releaseID).Scan(ctx, &providerLinks); err != nil {
			return preview, fmt.Errorf("preview library deletion: read provider release links: %w", err)
		}
		for _, item := range providerLinks {
			raw, err := json.Marshal(item)
			if err != nil {
				return preview, fmt.Errorf("preview library deletion: encode provider link: %w", err)
			}
			dependency.ProviderLinks = append(dependency.ProviderLinks, raw)
		}
		var coverRevision int64
		err := tx.NewRaw(`SELECT revision FROM release_publication_cover WHERE release_id=?`, releaseID).Scan(ctx, &coverRevision)
		if err == nil {
			dependency.CoverRevision = &coverRevision
		} else if !errors.Is(err, sql.ErrNoRows) {
			return preview, fmt.Errorf("preview library deletion: read release cover: %w", err)
		}
		var retiredReceipt bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM manual_matching_receipt WHERE original_local_release_id=? AND (local_release_id IS NULL OR retired_by_operation_id IS NOT NULL))`, releaseID).Scan(ctx, &retiredReceipt); err != nil {
			return preview, fmt.Errorf("preview library deletion: inspect retired manual receipts: %w", err)
		}
		if retiredReceipt {
			blockers = append(blockers, releaseID.String())
		}
	}
	receiptIDs := make([]uuid.UUID, 0)
	if kind == "release" {
		if err := tx.NewRaw(`SELECT request_id FROM manual_matching_receipt WHERE original_local_release_id=? ORDER BY request_id`, releaseID).Scan(ctx, &receiptIDs); err != nil {
			return preview, fmt.Errorf("preview library deletion: read manual matching receipts: %w", err)
		}
	}
	dependencyDigest, err := libraryDeletionDependencyDigest(dependency)
	if err != nil {
		return preview, fmt.Errorf("preview library deletion: encode dependency witness: %w", err)
	}
	scope := LibraryDeletionScope{
		Kind: kind, ReleaseID: releaseID, PublicationIDs: slices.Clone(positionIDs),
		ManualReceiptRequestIDs: receiptIDs, DependencyDigest: dependencyDigest,
	}
	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		return preview, fmt.Errorf("preview library deletion: encode scope: %w", err)
	}
	scopeHash := sha256.Sum256(scopeJSON)
	return LibraryDeletionPreview{
		Scope: scope, ScopeDigest: hex.EncodeToString(scopeHash[:]), Title: title,
		PositionIDs: positionIDs, Publications: publications, Blockers: blockers,
		RecordingIDs: slices.Clone(dependency.OrphanRecordingIDs), RecordingCount: len(dependency.OrphanRecordingIDs),
		orphanTrackIDs: slices.Clone(dependency.OrphanTrackIDs), dependencies: dependency,
	}, nil
}

func libraryDeletionDependencyDigest(dependency libraryDeletionDependencies) (string, error) {
	raw, err := json.Marshal(dependency)
	if err != nil {
		return "", err
	}
	raw, err = canonicalMatchingJSON(raw)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func sortedUUIDSet(values map[uuid.UUID]struct{}) []uuid.UUID {
	result := make([]uuid.UUID, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.SortFunc(result, func(left, right uuid.UUID) int { return strings.Compare(left.String(), right.String()) })
	return result
}

func appendDeletionIdentities[T any](destination *[]json.RawMessage, values []T) error {
	for _, value := range values {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		*destination = append(*destination, raw)
	}
	return nil
}

func readLibraryDeletionOrphanIdentities(ctx context.Context, tx bun.IDB, dependency *libraryDeletionDependencies) error {
	if len(dependency.OrphanTrackIDs) > 0 {
		mappings := make([]libraryDeletionTrackMapping, 0)
		if err := tx.NewRaw(`SELECT provider_id,provider_track_id,local_track_id FROM provider_local_track WHERE local_track_id IN (?) ORDER BY provider_id,provider_track_id`, bun.List(dependency.OrphanTrackIDs)).Scan(ctx, &mappings); err != nil {
			return fmt.Errorf("preview library deletion: read orphan track mappings: %w", err)
		}
		if err := appendDeletionIdentities(&dependency.TrackMappings, mappings); err != nil {
			return fmt.Errorf("preview library deletion: encode orphan track mapping: %w", err)
		}
		credits := make([]libraryDeletionTrackCredit, 0)
		if err := tx.NewRaw(`SELECT track_id,position,artist_id,name,name_join_phrase AS join_phrase FROM track_artist WHERE track_id IN (?) ORDER BY track_id,position`, bun.List(dependency.OrphanTrackIDs)).Scan(ctx, &credits); err != nil {
			return fmt.Errorf("preview library deletion: read orphan track credits: %w", err)
		}
		if err := appendDeletionIdentities(&dependency.TrackCredits, credits); err != nil {
			return fmt.Errorf("preview library deletion: encode orphan track credit: %w", err)
		}
		sources := make([]libraryDeletionTrackSource, 0)
		if err := tx.NewRaw(`SELECT id,track_id,media_variant_id FROM track_source WHERE track_id IN (?) ORDER BY id`, bun.List(dependency.OrphanTrackIDs)).Scan(ctx, &sources); err != nil {
			return fmt.Errorf("preview library deletion: read orphan track sources: %w", err)
		}
		if err := appendDeletionIdentities(&dependency.TrackSources, sources); err != nil {
			return fmt.Errorf("preview library deletion: encode orphan track source: %w", err)
		}
	}
	if len(dependency.OrphanRecordingIDs) > 0 {
		mappings := make([]libraryDeletionRecordingMapping, 0)
		if err := tx.NewRaw(`SELECT provider_id,provider_recording_id,local_recording_id FROM provider_local_recording WHERE local_recording_id IN (?) ORDER BY provider_id,provider_recording_id`, bun.List(dependency.OrphanRecordingIDs)).Scan(ctx, &mappings); err != nil {
			return fmt.Errorf("preview library deletion: read orphan recording mappings: %w", err)
		}
		if err := appendDeletionIdentities(&dependency.RecordingMappings, mappings); err != nil {
			return fmt.Errorf("preview library deletion: encode orphan recording mapping: %w", err)
		}
		credits := make([]libraryDeletionRecordingCredit, 0)
		if err := tx.NewRaw(`SELECT recording_id,position,artist_id,name,name_join_phrase AS join_phrase FROM recording_artist WHERE recording_id IN (?) ORDER BY recording_id,position`, bun.List(dependency.OrphanRecordingIDs)).Scan(ctx, &credits); err != nil {
			return fmt.Errorf("preview library deletion: read orphan recording credits: %w", err)
		}
		if err := appendDeletionIdentities(&dependency.RecordingCredits, credits); err != nil {
			return fmt.Errorf("preview library deletion: encode orphan recording credit: %w", err)
		}
	}
	return nil
}

// Lock release bindings, releases, the artist and shared recordings before positions,
// then guard the other child rows. In particular, two different releases
// sharing a recording must contend on the recording before either locks any of
// its positions (including survivors outside the deletion). Each set is ordered
// by its row key. The caller must then re-read and compare the confirmed scope;
// rows missing from these lock queries are not permission to widen the scope.
func lockLibraryDeletionCatalog(ctx context.Context, tx bun.Tx, scope LibraryDeletionScope, dependency libraryDeletionDependencies) error {
	targetReleases := scope.ArtistReleaseIDs
	releases := scope.ArtistReferenceReleaseIDs
	trackIDs, recordingIDs := dependency.CandidateTrackIDs, dependency.CandidateRecordingIDs
	artistScope := scope.Kind == "artist"
	if !artistScope {
		releases = []uuid.UUID{scope.ReleaseID}
		if scope.Kind == "release" {
			targetReleases = releases
		}
	} else {
		// A surviving credit also makes the credited owner's position links
		// part of the artist's reference-release proof.
		trackSet := make(map[uuid.UUID]struct{}, len(trackIDs))
		recordingSet := make(map[uuid.UUID]struct{}, len(recordingIDs))
		for _, id := range trackIDs {
			trackSet[id] = struct{}{}
		}
		for _, id := range recordingIDs {
			recordingSet[id] = struct{}{}
		}
		for _, raw := range dependency.ArtistReferenceProofs {
			var reference libraryArtistReference
			if err := decodeStrictJSON(raw, &reference); err != nil {
				return fmt.Errorf("decode library deletion artist reference: %w", err)
			}
			switch reference.Kind {
			case "track":
				trackSet[reference.OwnerID] = struct{}{}
			case "recording":
				recordingSet[reference.OwnerID] = struct{}{}
			}
		}
		trackIDs, recordingIDs = sortedUUIDSet(trackSet), sortedUUIDSet(recordingSet)
	}
	lock := func(label, query string, args ...any) error {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("lock library deletion %s: %w", label, err)
		}
		return nil
	}
	if len(targetReleases) > 0 {
		if err := lock("release bindings", `SELECT provider_release_id FROM provider_local_release
			WHERE local_release_id IN (?) ORDER BY provider_release_id,provider_id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
	}
	if len(releases) > 0 {
		query := `SELECT id FROM local_release WHERE id IN (?) ORDER BY id FOR UPDATE`
		if scope.Kind == "publication" {
			query = `SELECT id FROM local_release WHERE id IN (?) ORDER BY id FOR KEY SHARE`
		}
		if err := lock("releases", query, bun.List(releases)); err != nil {
			return err
		}
	}
	if artistScope {
		if err := lock("artist", `SELECT id FROM local_artist WHERE id=? FOR UPDATE`, scope.ArtistID); err != nil {
			return err
		}
	}
	if len(recordingIDs) > 0 {
		if err := lock("recordings", `SELECT id FROM local_recording WHERE id IN (?) ORDER BY id FOR UPDATE`, bun.List(recordingIDs)); err != nil {
			return err
		}
	}
	var positions []string
	var args []any
	add := func(condition string, arg any) {
		positions = append(positions, condition)
		args = append(args, arg)
	}
	if len(scope.PublicationIDs) > 0 {
		add(`id IN (?)`, bun.List(scope.PublicationIDs))
	}
	if len(trackIDs) > 0 {
		add(`track_id IN (?)`, bun.List(trackIDs))
	}
	if len(recordingIDs) > 0 {
		add(`recording_id IN (?)`, bun.List(recordingIDs))
	}
	if artistScope {
		add(`primary_artist_id=?`, scope.ArtistID)
	}
	if len(positions) > 0 {
		// FIRST can own a position while inserting a fence referencing
		// the album we hold. Do not wait back on that position.
		if err := lock("positions", `SELECT id FROM release_track WHERE `+strings.Join(positions, ` OR `)+` ORDER BY id FOR UPDATE NOWAIT`, args...); err != nil {
			return err
		}
	}
	if len(trackIDs) > 0 {
		if err := lock("tracks", `SELECT id FROM local_track WHERE id IN (?) ORDER BY id FOR UPDATE`, bun.List(trackIDs)); err != nil {
			return err
		}
	}
	// A parent's lock protects against new FK references, but in-place changes
	// and detachments of existing children also change the dependency proof.
	if len(targetReleases) > 0 {
		if err := lock("release media", `SELECT id FROM release_medium WHERE release_id IN (?) ORDER BY id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
		if err := lock("release covers", `SELECT release_id FROM release_publication_cover WHERE release_id IN (?) ORDER BY release_id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
		if err := lock("manual receipts", `SELECT request_id FROM manual_matching_receipt WHERE original_local_release_id IN (?) ORDER BY request_id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
	}
	// Use a single lock order per credit table, including an artist's surviving
	// credits, rather than locking those in a separate pass.
	for _, credit := range []struct {
		table, owner string
		ids          []uuid.UUID
	}{
		{"release_artist", "release_id", targetReleases},
		{"track_artist", "track_id", dependency.OrphanTrackIDs},
		{"recording_artist", "recording_id", dependency.OrphanRecordingIDs},
	} {
		var predicates []string
		var creditArgs []any
		if len(credit.ids) > 0 {
			predicates = append(predicates, credit.owner+` IN (?)`)
			creditArgs = append(creditArgs, bun.List(credit.ids))
		}
		if artistScope {
			predicates = append(predicates, `artist_id=?`)
			creditArgs = append(creditArgs, scope.ArtistID)
		}
		if len(predicates) > 0 {
			query := `SELECT position FROM ` + credit.table + ` WHERE ` + strings.Join(predicates, ` OR `) + ` ORDER BY ` + credit.owner + `,position FOR UPDATE`
			if err := lock(credit.table, query, creditArgs...); err != nil {
				return err
			}
		}
	}
	if len(dependency.OrphanTrackIDs) > 0 {
		if err := lock("track bindings", `SELECT provider_track_id FROM provider_local_track WHERE local_track_id IN (?) ORDER BY provider_track_id,provider_id FOR UPDATE NOWAIT`, bun.List(dependency.OrphanTrackIDs)); err != nil {
			return err
		}
		if err := lock("track sources", `SELECT id FROM track_source WHERE track_id IN (?) ORDER BY id FOR UPDATE`, bun.List(dependency.OrphanTrackIDs)); err != nil {
			return err
		}
	}
	if len(dependency.OrphanRecordingIDs) > 0 {
		if err := lock("recording bindings", `SELECT provider_recording_id FROM provider_local_recording WHERE local_recording_id IN (?) ORDER BY provider_id,provider_recording_id FOR UPDATE`, bun.List(dependency.OrphanRecordingIDs)); err != nil {
			return err
		}
	}
	if len(targetReleases) > 0 {
		// Deleting positions and albums cascades to the corresponding
		// decisions. Invalidate detached owners before any parent disappears.
		metadata, err := albumMetadataScope(ctx, tx, targetReleases, nil)
		if err != nil {
			return err
		}
		if err := lockMetadataEditionScope(ctx, tx, metadata); err != nil {
			return err
		}
		if err := lock("metadata editions", `SELECT decision_id FROM metadata_edition WHERE release_id IN (?) ORDER BY decision_id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
		if err := lock("metadata pairs", `SELECT position_id FROM metadata_edition_track WHERE release_id IN (?) ORDER BY decision_id,position_id FOR UPDATE`, bun.List(targetReleases)); err != nil {
			return err
		}
		if err := lock("metadata freshness", `SELECT f.position_id FROM metadata_edition_fresh f JOIN metadata_edition e USING (decision_id)
			WHERE e.release_id IN (?) ORDER BY f.position_id FOR UPDATE OF f`, bun.List(targetReleases)); err != nil {
			return err
		}
	}
	return nil
}

func libraryDeletionPositionBlocked(ctx context.Context, tx bun.IDB, positionID, epoch, generation uuid.UUID) (bool, error) {
	var blocked bool
	err := tx.NewRaw(`WITH target AS (SELECT ?::uuid AS position_id, ?::uuid AS epoch, ?::uuid AS generation)
		SELECT
			EXISTS(SELECT 1 FROM track_publication_attempt a, target t WHERE a.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM matching_local_recheck_publication m, target t
				WHERE m.output_epoch=t.epoch AND (m.position_id=t.position_id
				OR (m.predecessor_position_id=t.position_id AND (m.committed_at IS NULL OR NOT m.same_path))))
			OR EXISTS(SELECT 1 FROM publication_execution_claim c JOIN track_publication_attempt a USING (operation_id), target t WHERE a.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM position_source_authority a LEFT JOIN track_publication p ON p.position_id=a.position_id, target t
				WHERE a.position_id=t.position_id AND (p.position_id IS NULL OR a.publication_epoch<>p.epoch OR a.publication_generation<>p.generation))
			OR EXISTS(SELECT 1 FROM publication_namespace_reservation r JOIN publication_namespace_claim c ON c.id=r.namespace_claim_id, target t
				WHERE r.position_id=t.position_id AND NOT (r.generation=t.generation AND c.epoch=t.epoch AND (
					(c.node_kind='file' AND c.owner_position_id=t.position_id)
					OR (c.node_kind='dir' AND c.owner_position_id IS NULL))))
			OR EXISTS(SELECT 1 FROM publication_namespace_claim c, target t WHERE c.owner_position_id=t.position_id AND c.epoch=t.epoch
				AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id AND r.position_id=t.position_id AND r.generation=t.generation))
			OR EXISTS(SELECT 1 FROM publication_root_abandonment a, target t WHERE a.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM obsolete_publication_output_cleanup o, target t WHERE o.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM source_cleanup_item i, target t WHERE i.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM source_cleanup_owner o JOIN source_cleanup_item i ON i.id=o.item_id, target t WHERE i.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM source_cleanup_explicit_retry_item r JOIN source_cleanup_item i ON i.id=r.item_id, target t WHERE i.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM source_cleanup_recovery_item r JOIN source_cleanup_item i ON i.id=r.item_id, target t WHERE i.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM publication_source_cleanup_request r, target t WHERE r.position_id=t.position_id)
			OR EXISTS(SELECT 1 FROM publication_reconciliation_request r, target t
				WHERE r.position_id=t.position_id AND r.requested_generation>r.reconciled_generation
				AND `+publicationReconciliationCurrentSatisfied+`)
			OR EXISTS(SELECT 1 FROM target t JOIN publication_reconciliation_dirty_scope d ON d.position_id=t.position_id
				LEFT JOIN publication_reconciliation_request r ON r.output_epoch=d.output_epoch AND r.position_id=d.position_id
				WHERE r.position_id IS NULL OR `+publicationReconciliationCurrentSatisfied+`)`,
		positionID, epoch, generation).Scan(ctx, &blocked)
	if err != nil {
		return false, fmt.Errorf("check library deletion publication authority: %w", err)
	}
	return blocked, nil
}

// retireSettledLibraryDeletionReconciliation removes reconciled bookkeeping
// and latent-only demand without CURRENT. The caller has validated the
// exclusive deletion scope, including its epoch, releases, positions, and lack
// of CURRENT outputs, while holding the exclusive source-mutation gate. The
// shared output-admission gate alone does not serialize reconciliation producers.
func retireSettledLibraryDeletionReconciliation(ctx context.Context, tx bun.IDB, positionIDs []uuid.UUID) error {
	if len(positionIDs) == 0 {
		return nil
	}
	var outstanding bool
	if err := tx.NewRaw(`SELECT EXISTS(
		SELECT 1 FROM publication_reconciliation_request r WHERE r.position_id IN (?)
			AND `+publicationReconciliationCurrentSatisfied+` AND (
			r.requested_generation>r.reconciled_generation
			OR EXISTS(SELECT 1 FROM publication_reconciliation_dirty_scope d WHERE d.output_epoch=r.output_epoch AND d.position_id=r.position_id))
		)`, bun.List(positionIDs)).Scan(ctx, &outstanding); err != nil {
		return fmt.Errorf("finalize library deletion: verify reconciliation obligations: %w", err)
	}
	if outstanding {
		return ErrLibraryDeletionConflict
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_reconciliation_request WHERE position_id IN (?)`, bun.List(positionIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("finalize library deletion: retire reconciliation requests: %w", err)
	}
	return nil
}

// AdmitLibraryDeletionOperation confirms the exact preview and enqueues its
// ID-only worker atomically with the durable operation snapshot.
func (repository *SetupManagerRepository) AdmitLibraryDeletionOperation(
	ctx context.Context,
	operationID uuid.UUID,
	confirmationDigest string,
	expiresAt time.Time,
	preview LibraryDeletionPreview,
	ownershipWitnesses []json.RawMessage,
	client RiverInserter,
	options *river.InsertOpts,
) (*Operation, error) {
	expectedID, identityErr := LibraryDeletionOperationID(confirmationDigest)
	if client == nil || operationID == uuid.Nil || identityErr != nil || operationID != expectedID {
		return nil, errors.New("library deletion admission is incomplete")
	}
	operation := &Operation{
		ID: operationID, Kind: LibraryDeletionOperationKind, State: "queued", Stage: "queued",
	}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("admit library deletion: lock output admission gate: %w", err)
		}
		if err := lockLibraryDeletionConfirmation(ctx, tx, operationID); err != nil {
			return err
		}
		existing, err := findLibraryDeletionConfirmationTx(ctx, tx, operationID, confirmationDigest)
		if err != nil {
			return err
		}
		if existing != nil {
			operation = existing
			return nil
		}
		if expiresAt.IsZero() || preview.ScopeDigest == "" || len(preview.Blockers) != 0 {
			return errors.New("library deletion admission is incomplete")
		}
		if !expiresAt.After(time.Now()) {
			return errors.New("library deletion preview confirmation expired")
		}
		dependencyDigest, err := libraryDeletionDependencyDigest(preview.dependencies)
		if err != nil {
			return fmt.Errorf("admit library deletion: verify dependency witness: %w", err)
		}
		if dependencyDigest != preview.Scope.DependencyDigest {
			return ErrLibraryDeletionConflict
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("admit library deletion: lock source compatibility: %w", err)
		}
		if _, err := lockLibraryDeletionEpoch(ctx, tx); err != nil {
			return fmt.Errorf("admit library deletion: %w", err)
		}
		if err := lockLibraryDeletionCatalog(ctx, tx, preview.Scope, preview.dependencies); err != nil {
			return err
		}
		var positionID uuid.UUID
		if preview.Scope.Kind == "publication" && len(preview.Scope.PublicationIDs) == 1 {
			positionID = preview.Scope.PublicationIDs[0]
		}
		selectorID := preview.Scope.ReleaseID
		if preview.Scope.Kind == "artist" {
			selectorID = preview.Scope.ArtistID
		}
		current, err := readLibraryDeletionPreview(ctx, tx, preview.Scope.Kind, selectorID, positionID)
		if err != nil {
			return err
		}
		if current.ScopeDigest != preview.ScopeDigest || !sameLibraryDeletionScope(current.Scope, preview.Scope) || len(current.Blockers) != 0 {
			return ErrLibraryDeletionConflict
		}
		if len(current.Publications) != len(ownershipWitnesses) {
			return ErrLibraryDeletionConflict
		}
		if err := validateDeletionWitnessPositions(current.Publications, ownershipWitnesses); err != nil {
			return err
		}
		residual := make([]uuid.UUID, 0, len(current.Publications))
		for _, publication := range current.Publications {
			residual = append(residual, publication.PositionID)
		}
		snapshot := LibraryDeletionOperationSnapshot{
			SchemaVersion: 2, Scope: current.Scope, ScopeDigest: current.ScopeDigest,
			ConfirmationDigest: confirmationDigest,
			Dependencies:       current.dependencies,
			OwnershipWitnesses: cloneLibraryDeletionWitnesses(ownershipWitnesses), ResidualPublicationIDs: residual,
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return fmt.Errorf("admit library deletion: encode operation snapshot: %w", err)
		}
		operation.InputSnapshot = raw
		args := LibraryDeletionOperationArgs{OperationID: operation.ID}
		return repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, options)
	})
	if err != nil {
		return nil, err
	}
	return operation, nil
}

func validateDeletionWitnessPositions(publications []TrackPublication, witnesses []json.RawMessage) error {
	positions := make(map[uuid.UUID]TrackPublication, len(publications))
	for _, publication := range publications {
		positions[publication.PositionID] = publication
	}
	seen := make(map[uuid.UUID]struct{}, len(witnesses))
	for _, raw := range witnesses {
		witness, err := DecodeLibraryDeletionPublicationWitness(raw)
		if err != nil {
			return errors.New("library deletion ownership witness is invalid")
		}
		publication, ok := positions[witness.PositionID]
		if !ok || !witness.matchesCurrent(publication) {
			return ErrLibraryDeletionConflict
		}
		if _, duplicate := seen[witness.PositionID]; duplicate {
			return ErrLibraryDeletionConflict
		}
		seen[witness.PositionID] = struct{}{}
	}
	if len(seen) != len(positions) {
		return ErrLibraryDeletionConflict
	}
	return nil
}

func cloneLibraryDeletionWitnesses(witnesses []json.RawMessage) []json.RawMessage {
	cloned := make([]json.RawMessage, len(witnesses))
	for index, witness := range witnesses {
		cloned[index] = append(json.RawMessage(nil), witness...)
	}
	return cloned
}

// ClaimLibraryDeletionDelivery claims the queued operation or replaces an
// interrupted River delivery without changing its frozen scope or witnesses.
func (repository *SetupManagerRepository) ClaimLibraryDeletionDelivery(
	ctx context.Context,
	guard LibraryDeletionDeliveryGuard,
) (LibraryDeletionDeliveryClaimOutcome, error) {
	if err := validateLibraryDeletionDeliveryGuard(guard); err != nil {
		return LibraryDeletionDeliveryBlocked, err
	}
	outcome := LibraryDeletionDeliveryStale
	var terminalFacts deliverydiagnostic.Facts
	var diagnosticSaved bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		saveTerminalDiagnostic := func(facts deliverydiagnostic.Facts) error {
			terminalFacts = facts
			owner := OperationDiagnosticOwner{OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt}
			var err error
			diagnosticSaved, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, owner, guard.RiverJobID, facts)
			return err
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("claim library deletion delivery: acquire output gate: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("claim library deletion delivery: lock source compatibility: %w", err)
		}
		snapshot, operation, epoch, live, err := lockLibraryDeletionScope(ctx, tx, guard, "claim library deletion delivery")
		if err != nil || !live {
			return err
		}
		if operation.State == "succeeded" || operation.State == "failed" || operation.State == "dismissed" {
			outcome = LibraryDeletionDeliveryAlreadyTerminal
			return nil
		}
		if operation.State != "queued" && operation.State != "running" {
			outcome = LibraryDeletionDeliveryBlocked
			return nil
		}
		var riverKind, riverState string
		var riverAttempt int
		var riverArgs []byte
		if err := tx.NewRaw(`SELECT kind,state,attempt,args FROM river_job WHERE id=? FOR UPDATE`, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt, &riverArgs); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim library deletion delivery: lock River job: %w", err)
		}
		var args libraryDeletionRiverArgs
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("claim library deletion delivery: decode River args: %w", err)
		}
		if riverKind != LibraryDeletionOperationKind || riverState != "running" || riverAttempt != guard.RiverAttempt || args.OperationID != guard.OperationID {
			return nil
		}
		claims := make([]PublicationExecutionClaim, 0, 1)
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt").For("UPDATE").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim library deletion delivery: lock claims: %w", err)
		}
		if len(claims) > 1 {
			outcome = LibraryDeletionDeliveryBlocked
			return nil
		}
		if operation.State == "running" {
			if len(claims) == 1 {
				claim := claims[0]
				if claim.ApplicationAttempt != guard.ApplicationAttempt || claim.RiverJobID != guard.RiverJobID || claim.Epoch != epoch {
					outcome = LibraryDeletionDeliveryBlocked
					return nil
				}
				if claim.State == "executing" && claim.RiverAttempt >= guard.RiverAttempt {
					// A duplicate delivery cannot mark an active owner as
					// interrupted, even if it generated a new claim token.
					outcome = LibraryDeletionDeliveryAlreadyOwned
					return nil
				}
			}
			if err := lockAndValidateLibraryDeletionRiver(ctx, tx, guard); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("claim library deletion delivery: validate interrupted River delivery: %w", err)
			}
			if len(claims) == 1 && claims[0].State != "recovery_required" {
				result, err := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required'
					WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND state IN ('executing','quiescent')`,
					claims[0].OperationID, claims[0].ApplicationAttempt, claims[0].RiverJobID, claims[0].RiverAttempt,
					claims[0].ClaimUUID, claims[0].BootUUID, claims[0].DeliveryToken).Exec(ctx)
				if err != nil {
					return fmt.Errorf("claim library deletion delivery: mark interrupted claim: %w", err)
				}
				if err := requireRowsAffected(result, 1, "mark interrupted library deletion claim"); err != nil {
					return err
				}
			}
			const interruptedMessage = "deletion delivery was interrupted; explicitly retry to resume the retained deletion scope"
			result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed',stage='deletion_recovery_required',safe_error=?,finished_at=now(),updated_at=now()
				WHERE id=? AND kind=? AND state='running' AND attempt=? AND river_job_id=?`), interruptedMessage,
				guard.OperationID, LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
			if err != nil {
				return fmt.Errorf("claim library deletion delivery: record interrupted delivery: %w", err)
			}
			if err := requireRowsAffected(result, 1, "record interrupted library deletion delivery"); err != nil {
				return err
			}
			outcome = LibraryDeletionDeliveryInterrupted
			return saveTerminalDiagnostic(deliverydiagnostic.Facts{
				Reason: "reason_unknown", Stage: deliverydiagnostic.StageReadingState,
				Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleInstalledOutput,
				NextStep: deliverydiagnostic.NextInspectLogs,
			})
		}
		if len(claims) == 1 {
			claim := claims[0]
			if libraryDeletionClaimMatches(claim, guard) && claim.State == "executing" {
				outcome = LibraryDeletionDeliveryAlreadyOwned
				return nil
			}
			if claim.ApplicationAttempt != guard.ApplicationAttempt || claim.RiverJobID != guard.RiverJobID || claim.RiverAttempt > guard.RiverAttempt || claim.Epoch != epoch {
				return nil
			}
			if claim.RiverAttempt == guard.RiverAttempt && claim.BootUUID == guard.BootUUID {
				return nil
			}
			result, err := tx.NewRaw(`UPDATE publication_execution_claim SET river_attempt=?,claim_uuid=?,boot_uuid=?,delivery_token=?,state='executing'
				WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=?`,
				guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
				guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, claim.RiverAttempt, claim.ClaimUUID, claim.BootUUID, claim.DeliveryToken).Exec(ctx)
			if err != nil {
				return fmt.Errorf("claim library deletion delivery: replace claim: %w", err)
			}
			if err := requireRowsAffected(result, 1, "replace library deletion delivery claim"); err != nil {
				return err
			}
		} else {
			claim := PublicationExecutionClaim{
				OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
				RiverJobID: guard.RiverJobID, RiverAttempt: guard.RiverAttempt,
				ClaimUUID: guard.ClaimUUID, BootUUID: guard.BootUUID, DeliveryToken: guard.DeliveryToken,
				Epoch: epoch, State: "executing",
			}
			if _, err := tx.NewInsert().Model(&claim).Exec(ctx); err != nil {
				return fmt.Errorf("claim library deletion delivery: insert claim: %w", err)
			}
		}
		stage := "deleting_publications"
		if operation.State == "queued" {
			result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='running',stage=?,started_at=COALESCE(started_at,now()),updated_at=now()
				WHERE id=? AND kind=? AND state='queued' AND attempt=? AND river_job_id=?`), stage, guard.OperationID,
				LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
			if err != nil {
				return fmt.Errorf("claim library deletion delivery: start operation: %w", err)
			}
			if err := requireRowsAffected(result, 1, "start library deletion operation"); err != nil {
				return err
			}
		} else {
			result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET stage=?,updated_at=now() WHERE id=? AND kind=? AND state='running' AND attempt=? AND river_job_id=?`),
				stage, guard.OperationID, LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
			if err != nil {
				return fmt.Errorf("claim library deletion delivery: resume operation: %w", err)
			}
			if err := requireRowsAffected(result, 1, "resume library deletion operation"); err != nil {
				return err
			}
		}
		if operation.State == "queued" {
			if err := validateLibraryDeletionFrozenScope(ctx, tx, snapshot, epoch); err != nil {
				if !errors.Is(err, ErrLibraryDeletionConflict) && !errors.Is(err, ErrLibraryDeletionBlocked) {
					return fmt.Errorf("claim library deletion delivery: verify frozen scope: %w", err)
				}
				const safeError = "library deletion scope changed after confirmation; restore the retained scope before explicitly retrying"
				claimResult, updateErr := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required'
					WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND state='executing'`,
					guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
					guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken).Exec(ctx)
				if updateErr != nil {
					return fmt.Errorf("claim library deletion delivery: retain changed-scope claim: %w", updateErr)
				}
				if err := requireRowsAffected(claimResult, 1, "retain changed-scope library deletion claim"); err != nil {
					return err
				}
				operationResult, updateErr := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed',stage='deletion_recovery_required',safe_error=?,finished_at=now(),updated_at=now()
					WHERE id=? AND kind=? AND state='running' AND attempt=? AND river_job_id=?`), safeError,
					guard.OperationID, LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
				if updateErr != nil {
					return fmt.Errorf("claim library deletion delivery: record changed frozen scope: %w", updateErr)
				}
				if err := requireRowsAffected(operationResult, 1, "record changed library deletion scope"); err != nil {
					return err
				}
				outcome = LibraryDeletionDeliveryRecoveryRequired
				facts := deliverydiagnostic.Facts{
					Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState,
					Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleInstalledOutput,
					NextStep: deliverydiagnostic.NextCheckInputs,
				}
				if errors.Is(err, ErrLibraryDeletionBlocked) {
					facts.Reason = "resource_busy"
				}
				return saveTerminalDiagnostic(facts)
			}
		}
		outcome = LibraryDeletionDeliveryAcquired
		return nil
	})
	if err != nil {
		return LibraryDeletionDeliveryBlocked, err
	}
	if diagnosticSaved {
		deliverydiagnostic.ReportCommittedFailure(ctx, terminalFacts)
	}
	return outcome, nil
}

func validateLibraryDeletionDeliveryGuard(guard LibraryDeletionDeliveryGuard) error {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 ||
		guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" {
		return errors.New("invalid library deletion delivery guard")
	}
	return nil
}

func libraryDeletionClaimMatches(claim PublicationExecutionClaim, guard LibraryDeletionDeliveryGuard) bool {
	return claim.OperationID == guard.OperationID && claim.ApplicationAttempt == guard.ApplicationAttempt &&
		claim.RiverJobID == guard.RiverJobID && claim.RiverAttempt == guard.RiverAttempt &&
		claim.ClaimUUID == guard.ClaimUUID && claim.BootUUID == guard.BootUUID &&
		claim.DeliveryToken == guard.DeliveryToken
}

// Keep compatibility with legacy namespace transitions taking an exclusive
// epoch lock before position locks, without serializing scoped deletions.
func lockLibraryDeletionEpoch(ctx context.Context, tx bun.Tx) (uuid.UUID, error) {
	var epoch uuid.UUID
	err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch)
	if err != nil {
		return uuid.Nil, fmt.Errorf("lock shared library deletion epoch: %w", err)
	}
	return epoch, nil
}

func lockLibraryDeletionScope(
	ctx context.Context,
	tx bun.Tx,
	guard LibraryDeletionDeliveryGuard,
	action string,
) (LibraryDeletionOperationSnapshot, *Operation, uuid.UUID, bool, error) {
	var empty LibraryDeletionOperationSnapshot
	var zeroEpoch uuid.UUID
	var riverID int64
	var raw []byte
	if err := tx.NewRaw(`SELECT river_job_id,input_snapshot FROM operation WHERE id=?`, guard.OperationID).Scan(ctx, &riverID, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return empty, nil, zeroEpoch, false, nil
		}
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: read operation scope: %w", action, err)
	}
	if riverID != guard.RiverJobID {
		return empty, nil, zeroEpoch, false, nil
	}
	var snapshot LibraryDeletionOperationSnapshot
	if err := decodeStrictJSON(raw, &snapshot); err != nil {
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: decode operation scope: %w", action, err)
	}
	if err := validateLibraryDeletionSnapshot(snapshot); err != nil {
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: validate operation scope: %w", action, err)
	}
	epoch, err := lockLibraryDeletionEpoch(ctx, tx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return empty, nil, zeroEpoch, false, nil
		}
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: %w", action, err)
	}
	if err := lockLibraryDeletionCatalog(ctx, tx, snapshot.Scope, snapshot.Dependencies); err != nil {
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: %w", action, err)
	}
	operation := new(Operation)
	if err := tx.NewSelect().Model(operation).Where("id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return empty, nil, zeroEpoch, false, nil
		}
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: lock operation: %w", action, err)
	}
	var latest LibraryDeletionOperationSnapshot
	if err := decodeStrictJSON(operation.InputSnapshot, &latest); err != nil {
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: decode locked operation scope: %w", action, err)
	}
	if operation.Kind != LibraryDeletionOperationKind || operation.Attempt != guard.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != guard.RiverJobID ||
		latest.ScopeDigest != snapshot.ScopeDigest || !sameLibraryDeletionScope(latest.Scope, snapshot.Scope) {
		return empty, nil, zeroEpoch, false, nil
	}
	if err := validateLibraryDeletionSnapshot(latest); err != nil {
		return empty, nil, zeroEpoch, false, fmt.Errorf("%s: validate locked operation scope: %w", action, err)
	}
	return latest, operation, epoch, true, nil
}

func validateLibraryDeletionSnapshot(snapshot LibraryDeletionOperationSnapshot) error {
	dependencyDigest, dependencyErr := libraryDeletionDependencyDigest(snapshot.Dependencies)
	scopeJSON, scopeErr := json.Marshal(snapshot.Scope)
	scopeDigest := sha256.Sum256(scopeJSON)
	if snapshot.SchemaVersion != 2 || snapshot.ScopeDigest == "" || !validSHA256(snapshot.ScopeDigest) ||
		snapshot.ConfirmationDigest == "" || !validSHA256(snapshot.ConfirmationDigest) ||
		(snapshot.Scope.Kind != "release" && snapshot.Scope.Kind != "publication" && snapshot.Scope.Kind != "artist") ||
		(snapshot.Scope.Kind == "artist" && snapshot.Scope.ArtistID == uuid.Nil) ||
		(snapshot.Scope.Kind != "artist" && snapshot.Scope.ReleaseID == uuid.Nil) ||
		snapshot.Scope.PublicationIDs == nil || snapshot.Scope.ManualReceiptRequestIDs == nil ||
		snapshot.ResidualPublicationIDs == nil || snapshot.OwnershipWitnesses == nil ||
		(snapshot.Scope.Kind == "publication" && len(snapshot.Scope.PublicationIDs) != 1) ||
		dependencyErr != nil || snapshot.Scope.DependencyDigest != dependencyDigest || scopeErr != nil ||
		snapshot.ScopeDigest != hex.EncodeToString(scopeDigest[:]) ||
		!slices.Equal(snapshot.Dependencies.PositionIDs, snapshot.Scope.PublicationIDs) ||
		!strictlySortedUniqueUUIDs(snapshot.Dependencies.CandidateTrackIDs) ||
		!strictlySortedUniqueUUIDs(snapshot.Dependencies.CandidateRecordingIDs) ||
		!strictlySortedUniqueUUIDs(snapshot.Dependencies.OrphanTrackIDs) ||
		!strictlySortedUniqueUUIDs(snapshot.Dependencies.OrphanRecordingIDs) {
		return ErrLibraryDeletionConflict
	}
	if snapshot.Scope.Kind == "artist" {
		if snapshot.Scope.ReleaseID != uuid.Nil || snapshot.Scope.ArtistReleaseIDs == nil ||
			snapshot.Scope.ArtistReferenceReleaseIDs == nil || snapshot.Scope.WarningReleaseIDs == nil ||
			!strictlySortedUniqueUUIDs(snapshot.Scope.ArtistReleaseIDs) ||
			!strictlySortedUniqueUUIDs(snapshot.Scope.ArtistReferenceReleaseIDs) ||
			!strictlySortedUniqueUUIDs(snapshot.Scope.WarningReleaseIDs) {
			return ErrLibraryDeletionConflict
		}
		if len(snapshot.Dependencies.ArtistReleaseProofs) != len(snapshot.Scope.ArtistReleaseIDs) ||
			len(snapshot.Dependencies.ArtistReferenceProofs) == 0 && len(snapshot.Scope.ArtistReleaseIDs) > 0 {
			return ErrLibraryDeletionConflict
		}
		if !uuidSubset(snapshot.Scope.WarningReleaseIDs, snapshot.Scope.ArtistReleaseIDs) ||
			!uuidSubset(snapshot.Scope.ArtistReleaseIDs, snapshot.Scope.ArtistReferenceReleaseIDs) {
			return ErrLibraryDeletionConflict
		}
		artistTracks, artistRecordings := make(map[uuid.UUID]struct{}), make(map[uuid.UUID]struct{})
		artistPositions := make([]uuid.UUID, 0, len(snapshot.Dependencies.PositionTrackLinks))
		for _, raw := range snapshot.Dependencies.PositionTrackLinks {
			var link libraryDeletionPositionTrackLink
			if !publicationJSONObject(raw) || json.Unmarshal(raw, &link) != nil || link.PositionID == uuid.Nil ||
				!slices.Contains(snapshot.Scope.ArtistReleaseIDs, link.ReleaseID) || link.TrackID == uuid.Nil {
				return ErrLibraryDeletionConflict
			}
			artistPositions = append(artistPositions, link.PositionID)
			artistTracks[link.TrackID] = struct{}{}
			if link.RecordingID != nil {
				artistRecordings[*link.RecordingID] = struct{}{}
			}
		}
		slices.SortFunc(artistPositions, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(artistPositions, snapshot.Scope.PublicationIDs) ||
			!slices.Equal(snapshot.Dependencies.CandidateTrackIDs, sortedUUIDSet(artistTracks)) ||
			!slices.Equal(snapshot.Dependencies.CandidateRecordingIDs, sortedUUIDSet(artistRecordings)) ||
			!uuidSubset(snapshot.Dependencies.OrphanTrackIDs, snapshot.Dependencies.CandidateTrackIDs) ||
			!uuidSubset(snapshot.Dependencies.OrphanRecordingIDs, snapshot.Dependencies.CandidateRecordingIDs) {
			return ErrLibraryDeletionConflict
		}
		for index, raw := range snapshot.Dependencies.ArtistReleaseProofs {
			var proof libraryArtistReleaseProof
			if !publicationJSONObject(raw) || json.Unmarshal(raw, &proof) != nil || proof.ReleaseID != snapshot.Scope.ArtistReleaseIDs[index] ||
				proof.Scope.Kind != "release" || proof.Scope.ReleaseID != proof.ReleaseID {
				return ErrLibraryDeletionConflict
			}
		}
	} else if snapshot.Scope.ArtistID != uuid.Nil || snapshot.Scope.ArtistReleaseIDs != nil ||
		snapshot.Scope.ArtistReferenceReleaseIDs != nil || snapshot.Scope.WarningReleaseIDs != nil {
		return ErrLibraryDeletionConflict
	} else if snapshot.Scope.Kind == "release" {
		triples := make([]libraryDeletionPositionTrackLink, 0, len(snapshot.Dependencies.PositionTrackLinks))
		for _, raw := range snapshot.Dependencies.PositionTrackLinks {
			var triple libraryDeletionPositionTrackLink
			if !publicationJSONObject(raw) || json.Unmarshal(raw, &triple) != nil || triple.PositionID == uuid.Nil ||
				triple.ReleaseID != snapshot.Scope.ReleaseID || triple.TrackID == uuid.Nil {
				return ErrLibraryDeletionConflict
			}
			triples = append(triples, triple)
		}
		if len(triples) != len(snapshot.Scope.PublicationIDs) {
			return ErrLibraryDeletionConflict
		}
		trackSet := make(map[uuid.UUID]struct{}, len(triples))
		recordingSet := make(map[uuid.UUID]struct{}, len(triples))
		for index, triple := range triples {
			if triple.PositionID != snapshot.Scope.PublicationIDs[index] {
				return ErrLibraryDeletionConflict
			}
			trackSet[triple.TrackID] = struct{}{}
			if triple.RecordingID != nil {
				recordingSet[*triple.RecordingID] = struct{}{}
			}
		}
		if !slices.Equal(snapshot.Dependencies.CandidateTrackIDs, sortedUUIDSet(trackSet)) ||
			!slices.Equal(snapshot.Dependencies.CandidateRecordingIDs, sortedUUIDSet(recordingSet)) ||
			!uuidSubset(snapshot.Dependencies.OrphanTrackIDs, snapshot.Dependencies.CandidateTrackIDs) ||
			!uuidSubset(snapshot.Dependencies.OrphanRecordingIDs, snapshot.Dependencies.CandidateRecordingIDs) {
			return ErrLibraryDeletionConflict
		}
	} else if len(snapshot.Dependencies.PositionTrackLinks) != 0 || len(snapshot.Dependencies.CandidateTrackIDs) != 0 ||
		len(snapshot.Dependencies.CandidateRecordingIDs) != 0 || len(snapshot.Dependencies.OrphanTrackIDs) != 0 ||
		len(snapshot.Dependencies.OrphanRecordingIDs) != 0 {
		return ErrLibraryDeletionConflict
	}
	if !strictlySortedUniqueUUIDs(snapshot.Scope.PublicationIDs) || !strictlySortedUniqueUUIDs(snapshot.Scope.ManualReceiptRequestIDs) ||
		!strictlySortedUniqueUUIDs(snapshot.ResidualPublicationIDs) {
		return ErrLibraryDeletionConflict
	}
	for _, id := range snapshot.ResidualPublicationIDs {
		if !slices.Contains(snapshot.Scope.PublicationIDs, id) {
			return ErrLibraryDeletionConflict
		}
	}
	if snapshot.Scope.Kind == "publication" && len(snapshot.Scope.ManualReceiptRequestIDs) != 0 {
		return ErrLibraryDeletionConflict
	}
	witnessed := make(map[uuid.UUID]struct{}, len(snapshot.OwnershipWitnesses))
	for _, raw := range snapshot.OwnershipWitnesses {
		witness, err := DecodeLibraryDeletionPublicationWitness(raw)
		if err != nil || !slices.Contains(snapshot.Scope.PublicationIDs, witness.PositionID) {
			return ErrLibraryDeletionConflict
		}
		if _, duplicate := witnessed[witness.PositionID]; duplicate {
			return ErrLibraryDeletionConflict
		}
		witnessed[witness.PositionID] = struct{}{}
	}
	for _, id := range snapshot.ResidualPublicationIDs {
		if _, ok := witnessed[id]; !ok {
			return ErrLibraryDeletionConflict
		}
	}
	return nil
}

func uuidSubset(subset, superset []uuid.UUID) bool {
	for _, value := range subset {
		if !slices.Contains(superset, value) {
			return false
		}
	}
	return true
}

func strictlySortedUniqueUUIDs(values []uuid.UUID) bool {
	for index, value := range values {
		if value == uuid.Nil || index > 0 && values[index-1].String() >= value.String() {
			return false
		}
	}
	return true
}

func sameLibraryDeletionScope(left, right LibraryDeletionScope) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

func validateLibraryDeletionFrozenScope(ctx context.Context, tx bun.IDB, snapshot LibraryDeletionOperationSnapshot, epoch uuid.UUID) error {
	selectorID := snapshot.Scope.ReleaseID
	if snapshot.Scope.Kind == "artist" {
		selectorID = snapshot.Scope.ArtistID
	}
	current, err := readLibraryDeletionPreview(ctx, tx, snapshot.Scope.Kind, selectorID, func() uuid.UUID {
		if snapshot.Scope.Kind == "publication" {
			return snapshot.Scope.PublicationIDs[0]
		}
		return uuid.Nil
	}())
	if errors.Is(err, ErrLibraryReleaseNotFound) {
		return ErrLibraryDeletionConflict
	}
	if err != nil {
		return err
	}
	if !sameLibraryDeletionScope(current.Scope, snapshot.Scope) || current.ScopeDigest != snapshot.ScopeDigest {
		return ErrLibraryDeletionConflict
	}
	if len(current.Blockers) != 0 {
		return ErrLibraryDeletionBlocked
	}
	for _, publication := range current.Publications {
		if publication.Epoch != epoch {
			return ErrLibraryDeletionBlocked
		}
	}
	return nil
}

// SettleLibraryDeletionPublication invokes the caller's idempotent filesystem
// removal callback with the original frozen witness, then removes exactly that
// CURRENT row and monotonically contracts the operation residual in one tx.
func (repository *SetupManagerRepository) SettleLibraryDeletionPublication(
	ctx context.Context,
	guard LibraryDeletionDeliveryGuard,
	positionID uuid.UUID,
	removeOriginal func(context.Context, json.RawMessage) error,
) (bool, error) {
	if err := validateLibraryDeletionDeliveryGuard(guard); err != nil {
		return false, err
	}
	if positionID == uuid.Nil || removeOriginal == nil {
		return false, errors.New("library deletion settlement requires position and removal callback")
	}
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("settle library deletion publication: acquire output gate: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("settle library deletion publication: lock source compatibility: %w", err)
		}
		snapshot, operation, epoch, live, err := lockLibraryDeletionScope(ctx, tx, guard, "settle library deletion publication")
		if err != nil || !live {
			return err
		}
		if operation.State != "running" {
			return nil
		}
		if err := lockAndValidateLibraryDeletionRiver(ctx, tx, guard); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := requireLibraryDeletionClaim(ctx, tx, guard); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		scopeErr := validateLibraryDeletionFrozenScope(ctx, tx, snapshot, epoch)
		if scopeErr != nil && !errors.Is(scopeErr, ErrLibraryDeletionBlocked) {
			return scopeErr
		}
		if !slices.Contains(snapshot.Scope.PublicationIDs, positionID) {
			return ErrLibraryDeletionConflict
		}
		witness, hasWitness := libraryDeletionWitness(snapshot, positionID)
		if !hasWitness {
			return scopeErr
		}
		residualIndex := slices.Index(snapshot.ResidualPublicationIDs, positionID)
		if residualIndex < 0 {
			if scopeErr != nil {
				return scopeErr
			}
			var exists bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)`, positionID).Scan(ctx, &exists); err != nil {
				return fmt.Errorf("settle library deletion publication: verify prior settlement: %w", err)
			}
			if exists {
				return ErrLibraryDeletionConflict
			}
			settled = true
			return nil
		}
		frozen, err := DecodeLibraryDeletionPublicationWitness(witness)
		if err != nil || frozen.PositionID != positionID {
			return ErrLibraryDeletionConflict
		}
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", positionID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLibraryDeletionConflict
			}
			return fmt.Errorf("settle library deletion publication: lock CURRENT: %w", err)
		}
		if current.Epoch != epoch || !frozen.matchesCurrent(current) {
			return ErrLibraryDeletionConflict
		}
		if err := validateLibraryDeletionPositionAuthority(ctx, tx, current); err != nil {
			return err
		}
		// Retirement can delete the last reservation and its claim. Take the
		// involved claims exclusively in the same canonical order as admission,
		// not file first and then ancestors (the reverse of admission).
		var claims []struct {
			ID           uuid.UUID
			NodeKind     string
			RelativePath string
			CanonicalKey string
		}
		if err := tx.NewRaw(`SELECT c.id,c.node_kind,c.relative_path,c.canonical_key FROM publication_namespace_claim c
			JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE r.position_id=? AND r.generation=? AND c.epoch=? AND (
				(c.node_kind='file' AND c.owner_position_id=?)
				OR (c.node_kind='dir' AND c.owner_position_id IS NULL))
			ORDER BY c.canonical_key COLLATE "C" FOR UPDATE OF c,r`, positionID, current.Generation, current.Epoch, positionID).Scan(ctx, &claims); err != nil {
			return fmt.Errorf("settle library deletion publication: lock namespace claims: %w", err)
		}
		targetClaimIDs := make([]uuid.UUID, 0, len(claims))
		var fileClaims int
		var canonicalKey string
		for _, claim := range claims {
			targetClaimIDs = append(targetClaimIDs, claim.ID)
			if claim.NodeKind == "file" && claim.RelativePath == current.RelativePath {
				fileClaims++
				canonicalKey = claim.CanonicalKey
			}
		}
		if fileClaims != 1 {
			return ErrLibraryDeletionConflict
		}
		// A durable installer can already have changed the bytes while CURRENT
		// still names the predecessor. Check custody before the native removal.
		endpoint := publicationInstallEndpoint{PositionID: positionID, CanonicalKey: canonicalKey, RelativePath: current.RelativePath}
		if err := readPublicationInstallEndpointConflictsTx(ctx, tx, epoch, uuid.Nil, endpoint); err != nil {
			return fmt.Errorf("settle library deletion publication: check native install custody: %w", err)
		}
		// If custody is the blocker, report it rather than the generic scope
		// blocker (for example, the installer's still-live publication attempt).
		if scopeErr != nil {
			return scopeErr
		}
		if err := reservePublicationRemovalEndpoint(ctx, tx, epoch, guard.OperationID, endpoint); err != nil {
			return fmt.Errorf("settle library deletion publication: reserve native removal: %w", err)
		}
		if err := removeOriginal(ctx, append(json.RawMessage(nil), witness...)); err != nil {
			return fmt.Errorf("settle library deletion publication: remove original output: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM position_source_authority WHERE position_id=? AND publication_epoch=? AND publication_generation=?`, positionID, current.Epoch, current.Generation).Exec(ctx); err != nil {
			return fmt.Errorf("settle library deletion publication: remove position source authority: %w", err)
		}
		_, err = tx.NewRaw(`DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
			WHERE c.id=r.namespace_claim_id AND r.position_id=? AND r.generation=? AND c.epoch=? AND (
				(c.node_kind='file' AND c.owner_position_id=?)
				OR (c.node_kind='dir' AND c.owner_position_id IS NULL))`,
			positionID, current.Generation, current.Epoch, positionID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("settle library deletion publication: release namespace reservations: %w", err)
		}
		if len(targetClaimIDs) > 0 {
			if _, err := tx.NewRaw(`DELETE FROM publication_namespace_claim c WHERE c.id IN (?) AND c.epoch=?
			AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)
			AND NOT EXISTS (SELECT 1 FROM publication_root_abandonment a WHERE a.epoch=c.epoch AND c.id=ANY(a.namespace_claim_ids))
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup o WHERE o.namespace_claim_id=c.id)`,
				bun.List(targetClaimIDs), current.Epoch).Exec(ctx); err != nil {
				return fmt.Errorf("settle library deletion publication: retire namespace claims: %w", err)
			}
		}
		result, err := tx.NewRaw(`DELETE FROM track_publication WHERE position_id=? AND epoch=? AND generation=? AND relative_path=? AND ownership=?::jsonb`,
			positionID, current.Epoch, current.Generation, current.RelativePath, current.Ownership).Exec(ctx)
		if err != nil {
			return fmt.Errorf("settle library deletion publication: delete CURRENT: %w", err)
		}
		if err := requireRowsAffected(result, 1, "settle library deletion CURRENT"); err != nil {
			return err
		}
		if err := advancePublicationCurrent(ctx, tx, positionID); err != nil {
			return err
		}
		if err := settleLibraryDeletionResidual(ctx, tx, guard, operation.InputSnapshot, residualIndex); err != nil {
			return err
		}
		if err := deletePublicationInstallEndpoints(ctx, tx, epoch, guard.OperationID, publicationRemovalEndpointKind); err != nil {
			return err
		}
		if err := (publicationSearchChanges{positionID}).resetReviewedArtists(ctx, tx); err != nil {
			return err
		}
		settled = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return settled, nil
}

func libraryDeletionWitness(snapshot LibraryDeletionOperationSnapshot, positionID uuid.UUID) (json.RawMessage, bool) {
	for _, witness := range snapshot.OwnershipWitnesses {
		var candidate LibraryDeletionPublicationWitness
		if json.Unmarshal(witness, &candidate) == nil && candidate.PositionID == positionID {
			return witness, true
		}
	}
	return nil, false
}

func validateLibraryDeletionPositionAuthority(ctx context.Context, tx bun.IDB, current TrackPublication) error {
	var authority PositionSourceAuthority
	err := tx.NewSelect().Model(&authority).Where("position_id=?", current.PositionID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("validate library deletion position source authority: %w", err)
	}
	if authority.PublicationEpoch != current.Epoch || authority.PublicationGeneration != current.Generation {
		return ErrLibraryDeletionBlocked
	}
	return nil
}

func deleteLibraryDeletionOrphans(ctx context.Context, tx bun.Tx, dependency libraryDeletionDependencies) error {
	if len(dependency.OrphanTrackIDs) > 0 {
		if _, err := trackSourceWrite(tx, `DELETE FROM track_source WHERE track_id IN (?)`, bun.List(dependency.OrphanTrackIDs)).Exec(ctx); err != nil {
			return fmt.Errorf("delete orphan track links: %w", err)
		}
		if _, err := writeCatalogBinding(ctx, tx, "track", `DELETE FROM provider_local_track WHERE local_track_id IN (?)`, bun.List(dependency.OrphanTrackIDs)); err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan track provider mappings: %w", err)
		}
		if err := writeLocalLibraryCredit(ctx, tx, "track_id", `DELETE FROM track_artist WHERE track_id IN (?)`, bun.List(dependency.OrphanTrackIDs)); err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan track credits: %w", err)
		}
		if _, err := deleteLocalCatalogOwners(ctx, tx, "local_track", `DELETE FROM local_track WHERE id IN (?)`, bun.List(dependency.OrphanTrackIDs)); err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan tracks: %w", err)
		}
	}
	if len(dependency.OrphanRecordingIDs) > 0 {
		bindings, err := writeCatalogBinding(ctx, tx, "recording", `DELETE FROM provider_local_recording WHERE local_recording_id IN (?)`, bun.List(dependency.OrphanRecordingIDs))
		if err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan recording provider mappings: %w", err)
		}
		if bindings > 0 {
			// These recordings are proven orphans; there are no surviving
			// release positions to wake.
			if err := notifyProviderLocalBindings(ctx, tx, "recording", dependency.OrphanRecordingIDs...); err != nil {
				return err
			}
		}
		if err := writeLocalLibraryCredit(ctx, tx, "recording_id", `DELETE FROM recording_artist WHERE recording_id IN (?)`, bun.List(dependency.OrphanRecordingIDs)); err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan recording credits: %w", err)
		}
		deleted, err := deleteLocalCatalogOwners(ctx, tx, "local_recording", `DELETE FROM local_recording r WHERE r.id IN (?)
			AND NOT EXISTS (SELECT 1 FROM release_track p WHERE p.recording_id=r.id)`,
			bun.List(dependency.OrphanRecordingIDs))
		if err != nil {
			return fmt.Errorf("finalize library deletion: delete orphan recordings: %w", err)
		}
		if deleted != len(dependency.OrphanRecordingIDs) {
			return fmt.Errorf("delete frozen orphan recordings affected %d rows, expected %d: %w",
				deleted, len(dependency.OrphanRecordingIDs), ErrLibraryDeletionConflict)
		}
	}
	if len(dependency.CandidateRecordingIDs) > 0 {
		// Positions were removed in this transaction. Check the survivors
		// after retiring planned orphans, without writing the parent rows
		// of recordings that still belong to another edition.
		var orphan bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM local_recording r WHERE r.id IN (?)
			AND NOT EXISTS (SELECT 1 FROM release_track p WHERE p.recording_id=r.id))`,
			bun.List(dependency.CandidateRecordingIDs)).Scan(ctx, &orphan); err != nil {
			return fmt.Errorf("finalize library deletion: check retained recordings: %w", err)
		}
		if orphan {
			return ErrLibraryDeletionConflict
		}
	}
	return nil
}

func deleteLibraryDeletionArtistBindings(ctx context.Context, tx bun.Tx, artistID uuid.UUID) error {
	var bindings []struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		ArtistID   uuid.UUID `bun:"provider_artist_id"`
		Key        string    `bun:"binding_provider_key"`
	}
	if err := tx.NewRaw(`SELECT provider_id,provider_artist_id,binding_provider_key FROM provider_local_artist
		WHERE local_artist_id=? ORDER BY provider_id,provider_artist_id`, artistID).Scan(ctx, &bindings); err != nil {
		return fmt.Errorf("finalize library deletion: read artist provider bindings: %w", err)
	}
	var affected []uuid.UUID
	for _, binding := range bindings {
		graph := musicBrainzGraphCapture{providerID: binding.ProviderID}
		if err := graph.observe(ctx, tx, "artist", binding.Key); err != nil {
			return err
		}
		// Target releases and positions are already gone. Provider-only credits
		// on surviving positions may still resolve through this artist binding.
		positions, err := readPublicationBindingPositions(
			ctx,
			tx,
			"artist",
			binding.ProviderID,
			[]uuid.UUID{artistID},
			[]uuid.UUID{binding.ArtistID},
		)
		if err != nil {
			return fmt.Errorf("finalize library deletion: inspect artist binding dependencies: %w", err)
		}
		affected = append(affected, positions...)
		result, err := tx.ExecContext(ctx, `DELETE FROM provider_local_artist
			WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=? AND binding_provider_key=?`,
			binding.ProviderID, binding.ArtistID, artistID, binding.Key)
		if err != nil {
			return fmt.Errorf("finalize library deletion: remove artist provider binding: %w", err)
		}
		if err := requireRowsAffected(result, 1, "delete frozen artist provider binding"); err != nil {
			return err
		}
		if err := graph.advance(ctx, tx); err != nil {
			return err
		}
	}
	if len(bindings) > 0 {
		if err := notifyProviderLocalBindings(ctx, tx, "artist", artistID); err != nil {
			return err
		}
	}
	if err := requestPublicationBindingChanges(ctx, tx, affected, nil); err != nil {
		return fmt.Errorf("finalize library deletion: request artist binding reconciliation: %w", err)
	}
	return nil
}

func requireLibraryDeletionClaim(ctx context.Context, tx bun.IDB, guard LibraryDeletionDeliveryGuard) error {
	var claim PublicationExecutionClaim
	err := tx.NewSelect().Model(&claim).Where("operation_id=? AND application_attempt=?", guard.OperationID, guard.ApplicationAttempt).For("UPDATE").Scan(ctx)
	if err != nil {
		return err
	}
	if claim.State != "executing" || !libraryDeletionClaimMatches(claim, guard) {
		return sql.ErrNoRows
	}
	return nil
}

// Settle just the verified position in the exact snapshot read by settlement.
// No worker update may replace the frozen authority or re-add a residual.
func settleLibraryDeletionResidual(ctx context.Context, tx bun.Tx, guard LibraryDeletionDeliveryGuard, expected json.RawMessage, index int) error {
	if index < 0 {
		return ErrLibraryDeletionConflict
	}
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation
		SET input_snapshot=jsonb_set(input_snapshot,'{residual_publication_ids}',(input_snapshot->'residual_publication_ids') - ?::integer),updated_at=now()
		WHERE id=? AND kind=? AND state='running' AND attempt=? AND river_job_id=?
		AND input_snapshot=?::jsonb AND (input_snapshot->'residual_publication_ids')->?::integer IS NOT NULL`),
		index, guard.OperationID, LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID,
		string(expected), index).Exec(ctx)
	if err != nil {
		return fmt.Errorf("update library deletion residual: %w", err)
	}
	return requireRowsAffected(result, 1, "update library deletion residual")
}

// FinalizeLibraryDeletion deletes only the frozen target rows after every
// publication residual has settled. Provider and recording entities are retained.
func (repository *SetupManagerRepository) FinalizeLibraryDeletion(ctx context.Context, guard LibraryDeletionDeliveryGuard) (bool, error) {
	if err := validateLibraryDeletionDeliveryGuard(guard); err != nil {
		return false, err
	}
	finalized := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("finalize library deletion: acquire output gate: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("finalize library deletion: lock source compatibility: %w", err)
		}
		snapshot, operation, epoch, live, err := lockLibraryDeletionScope(ctx, tx, guard, "finalize library deletion")
		if err != nil || !live {
			return err
		}
		if operation.State != "running" {
			return nil
		}
		if err := lockAndValidateLibraryDeletionRiver(ctx, tx, guard); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := requireLibraryDeletionClaim(ctx, tx, guard); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if len(snapshot.ResidualPublicationIDs) != 0 {
			return nil
		}
		if err := validateLibraryDeletionFrozenScope(ctx, tx, snapshot, epoch); err != nil {
			return err
		}
		var publications int
		if len(snapshot.Scope.PublicationIDs) > 0 {
			if err := tx.NewRaw(`SELECT count(*) FROM track_publication WHERE position_id IN (?)`, bun.List(snapshot.Scope.PublicationIDs)).Scan(ctx, &publications); err != nil {
				return fmt.Errorf("finalize library deletion: verify CURRENT rows: %w", err)
			}
		}
		if publications != 0 {
			return ErrLibraryDeletionConflict
		}
		targetReleaseIDs := []uuid.UUID{}
		switch snapshot.Scope.Kind {
		case "release":
			targetReleaseIDs = []uuid.UUID{snapshot.Scope.ReleaseID}
		case "artist":
			targetReleaseIDs = slices.Clone(snapshot.Scope.ArtistReleaseIDs)
		}
		receipts := make([]libraryDeletionReceipt, 0)
		if len(targetReleaseIDs) > 0 {
			if err := tx.NewRaw(`SELECT request_id,original_local_release_id,local_release_id,retired_by_operation_id FROM manual_matching_receipt
				WHERE original_local_release_id IN (?) ORDER BY request_id FOR UPDATE`, bun.List(targetReleaseIDs)).Scan(ctx, &receipts); err != nil {
				return fmt.Errorf("finalize library deletion: lock manual receipts: %w", err)
			}
		}
		if len(receipts) != len(snapshot.Scope.ManualReceiptRequestIDs) {
			return ErrLibraryDeletionConflict
		}
		receiptRelease := make(map[uuid.UUID]uuid.UUID, len(snapshot.Scope.ManualReceiptRequestIDs))
		switch snapshot.Scope.Kind {
		case "release":
			for _, id := range snapshot.Scope.ManualReceiptRequestIDs {
				receiptRelease[id] = snapshot.Scope.ReleaseID
			}
		case "artist":
			for _, raw := range snapshot.Dependencies.ArtistReleaseProofs {
				var proof libraryArtistReleaseProof
				if err := json.Unmarshal(raw, &proof); err != nil {
					return ErrLibraryDeletionConflict
				}
				for _, id := range proof.Scope.ManualReceiptRequestIDs {
					receiptRelease[id] = proof.ReleaseID
				}
			}
		}
		for index, receipt := range receipts {
			if receipt.RequestID != snapshot.Scope.ManualReceiptRequestIDs[index] || receipt.OriginalID != receiptRelease[receipt.RequestID] ||
				receipt.LocalReleaseID == nil || *receipt.LocalReleaseID != receipt.OriginalID || receipt.RetiredBy != nil {
				return ErrLibraryDeletionConflict
			}
		}
		if len(receipts) > 0 {
			// The locked running operation, its River delivery claim, and the
			// exact frozen receipt scope above authorize this one-way change.
			result, err := tx.NewRaw(`UPDATE manual_matching_receipt SET local_release_id=NULL,retired_by_operation_id=?
				WHERE original_local_release_id IN (?) AND local_release_id=original_local_release_id AND retired_by_operation_id IS NULL
				AND request_id IN (?)`, guard.OperationID, bun.List(targetReleaseIDs),
				bun.List(snapshot.Scope.ManualReceiptRequestIDs)).Exec(ctx)
			if err != nil {
				return fmt.Errorf("finalize library deletion: retire manual receipts: %w", err)
			}
			if err := requireRowsAffected(result, int64(len(receipts)), "retire library deletion manual receipts"); err != nil {
				return err
			}
		}
		if len(targetReleaseIDs) > 0 {
			if err := retireSettledLibraryDeletionReconciliation(ctx, tx, snapshot.Scope.PublicationIDs); err != nil {
				return err
			}
		}
		// Publication reads bind releases, tracks and recordings through the
		// position's own local IDs. The target releases and proven orphan
		// tracks/recordings have no surviving position using those bindings.
		for _, releaseID := range targetReleaseIDs {
			if _, err := tx.NewRaw(`DELETE FROM release_publication_cover WHERE release_id=?`, releaseID).Exec(ctx); err != nil {
				return fmt.Errorf("finalize library deletion: delete release cover: %w", err)
			}
			bindings, err := writeCatalogBinding(ctx, tx, "release", `DELETE FROM provider_local_release WHERE local_release_id=?`, releaseID)
			if err != nil {
				return fmt.Errorf("finalize library deletion: delete provider release links: %w", err)
			}
			if bindings > 0 {
				if err := notifyProviderLocalBindings(ctx, tx, "release", releaseID); err != nil {
					return err
				}
			}
			if err := writeLocalLibraryCredit(ctx, tx, "release_id", `DELETE FROM release_artist WHERE release_id=?`, releaseID); err != nil {
				return fmt.Errorf("finalize library deletion: delete release credits: %w", err)
			}
			if len(snapshot.Scope.PublicationIDs) > 0 {
				if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `DELETE FROM release_track WHERE release_id=? AND id IN (?)`, releaseID, bun.List(snapshot.Scope.PublicationIDs)); err != nil {
					return fmt.Errorf("finalize library deletion: delete frozen positions: %w", err)
				}
			}
		}
		if len(targetReleaseIDs) > 0 {
			if err := deleteLibraryDeletionOrphans(ctx, tx, snapshot.Dependencies); err != nil {
				return err
			}
		}
		for _, releaseID := range targetReleaseIDs {
			if err := writeLocalLibraryMedium(ctx, tx, `DELETE FROM release_medium WHERE release_id=?`, releaseID); err != nil {
				return fmt.Errorf("finalize library deletion: delete release media: %w", err)
			}
			deleted, err := deleteLocalCatalogOwners(ctx, tx, "local_release", `DELETE FROM local_release r WHERE r.id=?
				AND NOT EXISTS (SELECT 1 FROM release_artist a WHERE a.release_id=r.id)
				AND NOT EXISTS (SELECT 1 FROM release_track p WHERE p.release_id=r.id)`, releaseID)
			if err != nil {
				return fmt.Errorf("finalize library deletion: delete release: %w", err)
			}
			if deleted != 1 {
				return fmt.Errorf("delete frozen library release affected %d rows, expected 1: %w", deleted, ErrLibraryDeletionConflict)
			}
		}
		if snapshot.Scope.Kind == "artist" {
			var retainedReferences bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM release_artist WHERE artist_id=? UNION ALL
				SELECT 1 FROM local_release WHERE primary_artist_id=? UNION ALL SELECT 1 FROM release_track WHERE primary_artist_id=? UNION ALL
				SELECT 1 FROM track_artist WHERE artist_id=? UNION ALL SELECT 1 FROM recording_artist WHERE artist_id=?)`,
				snapshot.Scope.ArtistID, snapshot.Scope.ArtistID, snapshot.Scope.ArtistID, snapshot.Scope.ArtistID, snapshot.Scope.ArtistID).Scan(ctx, &retainedReferences); err != nil {
				return fmt.Errorf("finalize library deletion: inspect retained artist references: %w", err)
			}
			if retainedReferences {
				if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET catalog_visible=false,updated_at=now() WHERE id=? AND catalog_visible IS TRUE`, snapshot.Scope.ArtistID); err != nil {
					return fmt.Errorf("finalize library deletion: hide retained artist identity: %w", err)
				}
			} else {
				if err := deleteLibraryDeletionArtistBindings(ctx, tx, snapshot.Scope.ArtistID); err != nil {
					return err
				}
				result, err := tx.NewRaw(`DELETE FROM local_artist WHERE id=? AND catalog_visible IS TRUE`, snapshot.Scope.ArtistID).Exec(ctx)
				if err != nil {
					return fmt.Errorf("finalize library deletion: delete artist: %w", err)
				}
				if err := requireRowsAffected(result, 1, "delete frozen library artist"); err != nil {
					return err
				}
				if err := notifyLocalLibraryTargets(ctx, tx, "artist", snapshot.Scope.ArtistID); err != nil {
					return err
				}
			}
		}
		if _, err := tx.NewRaw(`DELETE FROM publication_execution_claim WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND state='executing'`,
			guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken).Exec(ctx); err != nil {
			return fmt.Errorf("finalize library deletion: delete delivery claim: %w", err)
		}
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='succeeded',stage='finished',finished_at=now(),updated_at=now(),safe_error=NULL
			WHERE id=? AND kind=? AND state='running' AND attempt=? AND river_job_id=?`), guard.OperationID,
			LibraryDeletionOperationKind, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("finalize library deletion: complete operation: %w", err)
		}
		if err := requireRowsAffected(result, 1, "complete library deletion operation"); err != nil {
			return err
		}
		if len(receipts) > 0 {
			// Retirement must commit with a completed deletion and no live
			// original release; none of these writes may commit separately.
			var settled int
			if err := tx.NewRaw(`SELECT count(*) FROM manual_matching_receipt receipt
				WHERE receipt.request_id IN (?) AND receipt.local_release_id IS NULL AND receipt.retired_by_operation_id=?
				  AND NOT EXISTS (SELECT 1 FROM local_release release WHERE release.id=receipt.original_local_release_id)`,
				bun.List(snapshot.Scope.ManualReceiptRequestIDs), guard.OperationID).Scan(ctx, &settled); err != nil {
				return fmt.Errorf("finalize library deletion: verify retired manual receipts: %w", err)
			}
			if settled != len(receipts) {
				return ErrLibraryDeletionConflict
			}
		}
		finalized = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return finalized, nil
}
