package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// validateAndLockPublicationSource takes the exact source rows after the
// caller joins source-mutation coordination.
func validateAndLockPublicationSource(ctx context.Context, tx bun.IDB, position uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput) error {
	if err := validateAndLockPublicationSourceIdentity(ctx, tx, source, frozen); err != nil {
		return err
	}
	if err := validateSelectedPublicationSource(ctx, tx, position, source.WorkID, frozen.MediaVariantID); err != nil {
		return err
	}
	return validateSelectedPublicationMetadata(ctx, tx, position, source.WorkID, frozen)
}

// validateAndLockReceiptPublicationSource is the receipt-scoped variant used by a
// version-2 audio upgrade that froze the exact track_source association recorded
// by a matching confirmation. It applies the ordinary root, work, path, cleanup,
// canonical-variant and probe evidence, then pins that exact association instead
// of requiring the global selection bit. This path never updates track_source.
func validateAndLockReceiptPublicationSource(ctx context.Context, tx bun.IDB, position uuid.UUID, source PublicationSourceSelection, frozen PublicationAudioInput, trackSourceID uuid.UUID) error {
	if err := validateAndLockPublicationSourceIdentity(ctx, tx, source, frozen); err != nil {
		return err
	}
	if err := validateReceiptPublicationSource(ctx, tx, position, source.WorkID, frozen.MediaVariantID, trackSourceID); err != nil {
		return err
	}
	return validateReceiptPublicationMetadata(ctx, tx, position, source.WorkID, frozen, trackSourceID)
}

func validateAndLockPublicationSourceIdentity(ctx context.Context, tx bun.IDB, source PublicationSourceSelection, frozen PublicationAudioInput) error {
	var root SourceRoot
	// This validation never changes the root. Keep a configuration/unmount
	// update out without serializing independent source files under one root.
	if err := tx.NewSelect().Model(&root).Where("id=?", source.RootID).For("SHARE").Scan(ctx); err != nil {
		return fmt.Errorf("admit publication: lock source root: %w", err)
	}
	if root.Status != SourceRootStatusAvailable || root.ConfiguredPath != frozen.ConfiguredRootPath || root.InventoryPath == nil || *root.InventoryPath != frozen.InventoryRootPath {
		return fmt.Errorf("admit publication: source root changed")
	}
	var location SourceLocation
	if err := tx.NewSelect().Model(&location).Where("id=? AND source_root_id=?", source.LocationID, source.RootID).For("UPDATE").Scan(ctx); err != nil {
		return fmt.Errorf("admit publication: lock source location: %w", err)
	}
	if location.RelativePath != frozen.RelativePath ||
		!fileversion.Same(location.SizeBytes, location.Mtime, frozen.SizeBytes, frozen.MTime) ||
		location.MediaVariantID == nil || *location.MediaVariantID != frozen.MediaVariantID {
		return fmt.Errorf("admit publication: source location changed: %w", ErrPublicationAdmissionConflict)
	}
	var work SourceAnalysisWork
	if err := tx.NewSelect().Model(&work).Where("id=?", source.WorkID).For("UPDATE").Scan(ctx); err != nil {
		return fmt.Errorf("admit publication: lock source work: %w", err)
	}
	if work.InvalidatedAt != nil || work.CurrentLocationID == nil || *work.CurrentLocationID != source.LocationID ||
		work.LocationID != source.LocationID || work.SourceRootID != source.RootID ||
		work.ConfiguredPath != frozen.ConfiguredRootPath || work.InventoryPath != frozen.InventoryRootPath ||
		work.RelativePath != frozen.RelativePath ||
		!fileversion.Same(work.SizeBytes, work.Mtime, frozen.SizeBytes, frozen.MTime) {
		return fmt.Errorf("admit publication: source work changed")
	}
	// Cleanup writers hold both of these exact identities before inserting an
	// owner. Check after both locks so the absence is stable even when the
	// cleanup writer and publication reader share the compatibility gate.
	var cleanupOwned bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_owner WHERE work_id=? OR source_location_id=?)`, source.WorkID, source.LocationID).Scan(ctx, &cleanupOwned); err != nil {
		return fmt.Errorf("admit publication: check source cleanup owner: %w", err)
	}
	if cleanupOwned {
		return fmt.Errorf("admit publication: source is owned by cleanup: %w", ErrPublicationAdmissionConflict)
	}
	var canonical uuid.UUID
	if err := tx.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=? FOR SHARE`, source.WorkID).Scan(ctx, &canonical); err != nil {
		return fmt.Errorf("admit publication: lock canonical source variant: %w", err)
	}
	if canonical != frozen.MediaVariantID {
		return fmt.Errorf("admit publication: canonical source variant changed")
	}
	return validateSelectedPublicationProbe(ctx, tx, source, frozen)
}

func validateSelectedPublicationSource(ctx context.Context, tx bun.IDB, position, workID, mediaVariantID uuid.UUID) error {
	var associationID uuid.UUID
	err := tx.NewRaw(`SELECT association.id FROM release_track position
		JOIN track_source association ON association.track_id=position.track_id
		JOIN source_work_variant_identity identity ON identity.media_variant_id=association.media_variant_id
		WHERE position.id=? AND identity.work_id=? AND association.media_variant_id=? AND association.selected=true
		FOR SHARE OF association`, position, workID, mediaVariantID).Scan(ctx, &associationID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("admit publication: source variant is not selected for this position")
	}
	if err != nil {
		return fmt.Errorf("admit publication: verify track source association: %w", err)
	}
	return nil
}

func validateReceiptPublicationSource(ctx context.Context, tx bun.IDB, position, workID, mediaVariantID, trackSourceID uuid.UUID) error {
	if trackSourceID == uuid.Nil {
		return fmt.Errorf("admit publication: receipt association is required: %w", ErrPublicationAdmissionConflict)
	}
	var associationID uuid.UUID
	err := tx.NewRaw(`SELECT association.id FROM release_track position
		JOIN track_source association ON association.track_id=position.track_id
		JOIN source_work_variant_identity identity ON identity.media_variant_id=association.media_variant_id
		WHERE position.id=? AND identity.work_id=? AND association.media_variant_id=? AND association.id=? AND association.compatible IS TRUE
		FOR SHARE OF association`, position, workID, mediaVariantID, trackSourceID).Scan(ctx, &associationID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("receipt source association is no longer compatible for this position: %w", ErrPublicationAdmissionConflict)
	}
	if err != nil {
		return fmt.Errorf("admit publication: verify receipt track source association: %w", err)
	}
	return nil
}

func validateSelectedPublicationMetadata(ctx context.Context, tx bun.IDB, position, workID uuid.UUID, frozen PublicationAudioInput) error {
	return validatePublicationAssociationMetadata(ctx, tx, position, workID, frozen, nil)
}

func validateReceiptPublicationMetadata(ctx context.Context, tx bun.IDB, position, workID uuid.UUID, frozen PublicationAudioInput, trackSourceID uuid.UUID) error {
	if trackSourceID == uuid.Nil {
		return fmt.Errorf("admit publication: receipt association is required: %w", ErrPublicationAdmissionConflict)
	}
	return validatePublicationAssociationMetadata(ctx, tx, position, workID, frozen, &trackSourceID)
}

// validatePublicationAssociationMetadata binds the frozen metadata witness to one
// track_source row. The selected scope preserves the ordinary and automatic
// contract; a receipt scope pins the exact frozen association regardless of the
// global selection bit.
func validatePublicationAssociationMetadata(ctx context.Context, tx bun.IDB, position, workID uuid.UUID, frozen PublicationAudioInput, receiptTrackSourceID *uuid.UUID) error {
	if frozen.AnalysedMetadata != nil {
		scope, label := "association.selected=true", "selected"
		args := []any{position, workID, frozen.MediaVariantID}
		if receiptTrackSourceID != nil {
			scope = "association.id=? AND association.compatible IS TRUE"
			label = "receipt"
			args = append(args, *receiptTrackSourceID)
		}
		var observed struct {
			ID              uuid.UUID       `bun:"id,type:uuid"`
			Tags            json.RawMessage `bun:"observed_tags,type:jsonb"`
			Properties      json.RawMessage `bun:"properties,type:jsonb"`
			WinningResultID uuid.UUID       `bun:"winning_result_id,type:uuid"`
		}
		if err := tx.NewRaw(`SELECT result.id,result.observed_tags,result.properties,result.winning_result_id
			FROM release_track position JOIN track_source association ON association.track_id=position.track_id
			JOIN source_work_variant_identity identity ON identity.media_variant_id=association.media_variant_id
			JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
			WHERE position.id=? AND identity.work_id=? AND association.media_variant_id=? AND `+scope+`
			FOR SHARE OF association,result`, args...).Scan(ctx, &observed); err != nil {
			return fmt.Errorf("admit publication: lock %s source metadata: %w", label, err)
		}
		var tags map[string][]string
		if json.Unmarshal(observed.Tags, &tags) != nil || tags == nil || observed.ID != frozen.AnalysedMetadata.MetadataResultID || observed.WinningResultID != frozen.AnalysedMetadata.WinningResultID || !reflect.DeepEqual(tags, frozen.AnalysedMetadata.Tags) {
			return fmt.Errorf("admit publication: %s source metadata changed: %w", label, ErrPublicationAdmissionConflict)
		}
		var probeJSON string
		if err := tx.NewRaw(`SELECT variant.ffprobe_json::text FROM source_analysis_step step JOIN media_variant variant ON variant.id=step.success_probe_variant_id WHERE step.work_id=? AND step.step='probe' AND step.state='succeeded' AND step.success_probe_variant_id=?`, workID, frozen.ProbeResultID).Scan(ctx, &probeJSON); err != nil {
			return fmt.Errorf("admit publication: read %s probe duration: %w", label, err)
		}
		duration, err := exactStoredMetadataDuration(json.RawMessage(probeJSON))
		if err != nil || !reflect.DeepEqual(duration, frozen.AnalysedMetadata.DurationSeconds) {
			return fmt.Errorf("admit publication: %s source metadata duration changed: %w", label, ErrPublicationAdmissionConflict)
		}
	}
	return nil
}

func validateSelectedPublicationProbe(ctx context.Context, tx bun.IDB, source PublicationSourceSelection, frozen PublicationAudioInput) error {
	var selectedProbe *uuid.UUID
	if err := tx.NewRaw(`SELECT success_probe_variant_id FROM source_analysis_step WHERE work_id=? AND step='probe' AND state='succeeded'`, source.WorkID).Scan(ctx, &selectedProbe); err != nil {
		return fmt.Errorf("admit publication: read selected successful probe: %w", err)
	}
	if selectedProbe == nil || *selectedProbe != frozen.ProbeResultID {
		return fmt.Errorf("admit publication: probe result is not the selected successful probe")
	}
	var probe SourceMediaVariant
	if err := tx.NewRaw(`SELECT result.* FROM source_analysis_step step JOIN media_variant result ON result.id=step.success_probe_variant_id
		WHERE step.work_id=? AND step.step='probe' AND step.state='succeeded' AND step.success_probe_variant_id=? FOR SHARE OF step,result`, source.WorkID, *selectedProbe).Scan(ctx, &probe); err != nil {
		return fmt.Errorf("admit publication: lock selected probe result: %w", err)
	}
	if probe.SizeBytes != frozen.SizeBytes || probe.AnalysisPolicyVersion == nil || *probe.AnalysisPolicyVersion != frozen.AnalysisPolicyVersion || probe.FFProbeVersion == nil || *probe.FFProbeVersion != frozen.FFProbeVersion {
		return fmt.Errorf("admit publication: selected probe provenance does not match frozen analysis")
	}
	actual, err := publicationAudioFactsFromProbe(probe, frozen.AudioFacts.StreamIndex)
	if err != nil {
		return fmt.Errorf("admit publication: verify selected probe result: %w", err)
	}
	if !reflect.DeepEqual(actual, frozen.AudioFacts) {
		return fmt.Errorf("admit publication: frozen audio facts do not match selected probe result")
	}
	return nil
}

type publicationFFProbeDocument struct {
	Format struct {
		FormatName string `json:"format_name"`
	} `json:"format"`
	Streams []publicationFFProbeStream `json:"streams"`
}

type publicationFFProbeStream struct {
	Index         json.Number     `json:"index"`
	CodecType     string          `json:"codec_type"`
	CodecName     string          `json:"codec_name"`
	Channels      json.Number     `json:"channels"`
	ChannelLayout string          `json:"channel_layout"`
	Bitrate       json.Number     `json:"bit_rate"`
	RawSampleBits json.Number     `json:"bits_per_raw_sample"`
	SampleBits    json.Number     `json:"bits_per_sample"`
	SampleFormat  string          `json:"sample_fmt"`
	SampleRate    json.RawMessage `json:"sample_rate"`
}

var errPublicationUnusableProbeAudio = errors.New("successful probe has unusable audio facts")

func publicationAudioFactsFromProbe(probe SourceMediaVariant, selectedIndex int) (PersistedAudioFacts, error) {
	if probe.AnalysisPolicyVersion == nil || *probe.AnalysisPolicyVersion <= 0 || probe.FFProbeVersion == nil || strings.TrimSpace(*probe.FFProbeVersion) == "" || len(probe.FFProbeJSON) == 0 || probe.InspectedAt == nil || probe.InspectedAt.IsZero() || probe.AppliedOperationID == nil || *probe.AppliedOperationID == uuid.Nil || probe.AudioStreamCount == nil {
		return PersistedAudioFacts{}, fmt.Errorf("probe provenance is incomplete")
	}
	decoder := json.NewDecoder(strings.NewReader(string(probe.FFProbeJSON)))
	decoder.UseNumber()
	var document publicationFFProbeDocument
	if err := decoder.Decode(&document); err != nil {
		return PersistedAudioFacts{}, fmt.Errorf("decode ffprobe JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return PersistedAudioFacts{}, fmt.Errorf("ffprobe JSON has trailing data")
	}
	selectedStream := -1
	seen := make(map[int]bool)
	audioCount := 0
	for i := range document.Streams {
		stream := &document.Streams[i]
		index, ok := strictProbeNumber(stream.Index)
		if !ok || index > int64(^uint(0)>>1) || index < 0 {
			return PersistedAudioFacts{}, fmt.Errorf("ffprobe stream index is invalid")
		}
		if seen[int(index)] {
			return PersistedAudioFacts{}, fmt.Errorf("ffprobe stream indexes are not unique")
		}
		seen[int(index)] = true
		if stream.CodecType == "audio" {
			audioCount++
		}
		if stream.CodecType == "audio" && int(index) == selectedIndex {
			if selectedStream >= 0 {
				return PersistedAudioFacts{}, fmt.Errorf("ffprobe result has ambiguous selected audio stream")
			}
			selectedStream = i
		}
	}
	if audioCount != *probe.AudioStreamCount {
		return PersistedAudioFacts{}, fmt.Errorf("ffprobe audio stream count does not match persisted result")
	}
	if selectedStream < 0 {
		return PersistedAudioFacts{}, fmt.Errorf("ffprobe result has no unique selected audio stream")
	}
	selected := &document.Streams[selectedStream]
	facts, err := publicationAudioFactsFromStream(selected, document.Format.FormatName)
	if err != nil && strings.TrimSpace(selected.CodecName) != "" && strings.TrimSpace(document.Format.FormatName) != "" {
		return facts, fmt.Errorf("%w: %w", errPublicationUnusableProbeAudio, err)
	}
	return facts, err
}

func publicationAudioFactsFromStream(selected *publicationFFProbeStream, formatName string) (PersistedAudioFacts, error) {
	index, _ := strictProbeNumber(selected.Index)
	codec := strings.ToLower(strings.TrimSpace(selected.CodecName))
	lossless, ok := publicationCodecLossless(codec, selected.SampleFormat)
	if !ok {
		return PersistedAudioFacts{}, fmt.Errorf("ffprobe codec losslessness is ambiguous")
	}
	facts := PersistedAudioFacts{StreamIndex: int(index), Codec: codec, Lossless: &lossless, ChannelLayout: selected.ChannelLayout}
	facts.SampleRate = publicationProbeSampleRate(selected.SampleRate)
	if n, ok := strictProbeNumber(selected.Channels); ok && n > 0 && n <= int64(^uint(0)>>1) {
		v := int(n)
		facts.Channels = &v
	} else if selected.Channels != "" {
		return PersistedAudioFacts{}, fmt.Errorf("ffprobe channels are invalid")
	}
	if selected.Bitrate != "" {
		n, ok := strictProbeNumber(selected.Bitrate)
		if !ok || n < 0 || n > int64(^uint(0)>>1) {
			return PersistedAudioFacts{}, fmt.Errorf("ffprobe bitrate is invalid")
		}
		v := int(n)
		facts.Bitrate = &v
	}
	depth, err := publicationProbeBitDepth(selected.RawSampleBits, selected.SampleBits)
	if err != nil {
		return PersistedAudioFacts{}, err
	}
	facts.BitDepth = depth
	container, err := publicationContainerFromProbe(formatName)
	if err != nil {
		return PersistedAudioFacts{}, err
	}
	facts.Container = container
	facts.SupportedSourceContainer = publicationSourceCopySupported(container, codec)
	return facts, facts.Validate()
}

func publicationProbeSampleRate(raw json.RawMessage) *int {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	value := strings.TrimSpace(string(raw))
	if len(value) > 0 && value[0] == '"' {
		var decoded string
		if json.Unmarshal(raw, &decoded) != nil {
			return nil
		}
		value = strings.TrimSpace(decoded)
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 || n > int64(^uint(0)>>1) {
		return nil
	}
	converted := int(n)
	return &converted
}

func publicationProbeBitDepth(rawSampleBits, sampleBits json.Number) (*int, error) {
	parse := func(value json.Number) (int64, error) {
		n, ok := strictProbeNumber(value)
		if !ok || n < 0 || n > int64(^uint(0)>>1) {
			return 0, fmt.Errorf("ffprobe sample depth is invalid")
		}
		return n, nil
	}
	if rawSampleBits != "" {
		n, err := parse(rawSampleBits)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			depth := int(n)
			return &depth, nil
		}
	}
	if sampleBits == "" {
		return nil, nil
	}
	n, err := parse(sampleBits)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	depth := int(n)
	return &depth, nil
}

func strictProbeNumber(value json.Number) (int64, bool) {
	if value == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(string(value), 10, 64)
	return n, err == nil
}

func publicationContainerFromProbe(names string) (publication.AudioContainer, error) {
	for _, name := range strings.Split(strings.ToLower(names), ",") {
		switch strings.TrimSpace(name) {
		case "mp3":
			return publication.AudioContainerMP3, nil
		case "flac":
			return publication.AudioContainerFLAC, nil
		case "wav":
			return publication.AudioContainerWAV, nil
		case "ogg":
			return publication.AudioContainerOGG, nil
		case "opus":
			return publication.AudioContainerOpus, nil
		case "aac":
			return publication.AudioContainerAAC, nil
		case "mov":
			return publication.AudioContainerM4A, nil
		case "matroska":
			return publication.AudioContainerMKA, nil
		}
	}
	return "", fmt.Errorf("ffprobe container is unsupported or ambiguous")
}

func publicationSourceCopySupported(container publication.AudioContainer, codec string) bool {
	switch container {
	case publication.AudioContainerFLAC:
		return codec == "flac"
	case publication.AudioContainerMP3:
		return codec == "mp3"
	case publication.AudioContainerWAV:
		return strings.HasPrefix(codec, "pcm_") && (strings.HasSuffix(codec, "le") || strings.HasSuffix(codec, "be"))
	case publication.AudioContainerOGG:
		return codec == "vorbis"
	case publication.AudioContainerOpus:
		return codec == "opus"
	case publication.AudioContainerAAC:
		return codec == "aac"
	case publication.AudioContainerM4A:
		return codec == "aac" || codec == "alac"
	case publication.AudioContainerMKA:
		return codec == "flac" || codec == "opus" || codec == "vorbis" || codec == "aac" || codec == "mp3" || codec == "alac"
	default:
		return false
	}
}

func publicationCodecLossless(codec, sampleFormat string) (bool, bool) {
	switch codec {
	case "flac", "alac":
		return true, true
	case "mp3", "aac", "vorbis", "opus", "ac3", "eac3":
		return false, true
	case "pcm_s16le", "pcm_s24le", "pcm_s32le":
		return true, true
	default:
		return false, false
	}
}

// publicationReceiptTrackSourceID exposes the frozen exact-association marker of
// a receipt-scoped version-2 audio upgrade. Ordinary, automatic and non-upgrade
// inputs carry nil, so existing paths keep using the selected-association guards.
func publicationReceiptTrackSourceID(input PublicationInputs) *uuid.UUID {
	if input.Version != PublicationAudioUpgradeInputsVersion || input.AudioUpgrade == nil {
		return nil
	}
	return input.AudioUpgrade.ReceiptTrackSourceID
}

func validateReceiptPublicationDeliverySource(ctx context.Context, tx bun.IDB, guard PublicationDeliveryGuard, input PublicationInputs) error {
	trackSource := publicationReceiptTrackSourceID(input)
	if trackSource == nil {
		return nil
	}
	if input.Audio == nil {
		return ErrPublicationAdmissionConflict
	}
	if err := validateReceiptPublicationSource(ctx, tx, guard.ExpectedPositionID, input.Audio.WorkID, input.Audio.MediaVariantID, *trackSource); err != nil {
		return err
	}
	return validateReceiptPublicationHoldPin(ctx, tx, guard, *input.Audio, *trackSource)
}

// validateReceiptPublicationHoldPin proves that the operation still retains the
// exact compatible track_source association recorded in its source hold. The
// composite foreign key already binds the row to that association; this check
// additionally binds it to the operation and position the delivery is committing.
func validateReceiptPublicationHoldPin(ctx context.Context, tx bun.IDB, guard PublicationDeliveryGuard, audio PublicationAudioInput, trackSourceID uuid.UUID) error {
	var pinned bool
	if err := tx.NewRaw(`SELECT EXISTS(
		SELECT 1
		FROM publication_source_hold hold
		JOIN release_track position ON position.id=?
		JOIN track_source association ON association.id=hold.receipt_track_source_id
		WHERE hold.operation_id=?
		  AND hold.receipt_track_source_id=?
		  AND hold.application_attempt=? AND hold.river_job_id=? AND hold.epoch=?
		  AND hold.work_id=? AND hold.source_location_id=? AND hold.media_variant_id=?
		  AND hold.receipt_track_id=position.track_id
		  AND association.track_id=hold.receipt_track_id
		  AND association.media_variant_id=hold.media_variant_id
		  AND association.compatible IS TRUE
	)`, guard.ExpectedPositionID, guard.OperationID, trackSourceID, guard.ApplicationAttempt, guard.RiverJobID,
		guard.Epoch, audio.WorkID, audio.LocationID, audio.MediaVariantID).Scan(ctx, &pinned); err != nil {
		return fmt.Errorf("validate receipt publication hold pin: %w", err)
	}
	if !pinned {
		return fmt.Errorf("validate receipt publication hold pin: durable association pin changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

// CheckPublicationSourceHoldForDelivery validates a source hold before any
// epoch/output locks are taken. A false result means the delivery is stale.
func (repository *SetupManagerRepository) CheckPublicationSourceHoldForDelivery(ctx context.Context, guard PublicationDeliveryGuard, holdUUID uuid.UUID) (PublicationSourceHold, bool, error) {
	var result PublicationSourceHold
	valid := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("check publication source hold: acquire output admission: %w", err)
		}
		// The root, location, work, and selected probe row locks below fence
		// analysis for this exact input. Keep compatibility with wide source
		// association/cleanup writers until their authority is scoped too.
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("check publication source hold: lock source mutation compatibility: %w", err)
		}
		var hold PublicationSourceHold
		if err := tx.NewSelect().Model(&hold).Where("operation_id=? AND application_attempt=? AND river_job_id=? AND hold_uuid=?", guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, holdUUID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check publication source hold: read hold: %w", err)
		}
		var publicationAttempt TrackPublicationAttempt
		if err := tx.NewSelect().Model(&publicationAttempt).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check publication source hold: read attempt: %w", err)
		}
		input, err := publicationExecutionInputs(&publicationAttempt)
		if err != nil {
			return fmt.Errorf("check publication source hold: decode frozen inputs: %w", err)
		}
		if input.IntentKind != "audio" || input.Audio == nil {
			return nil
		}
		source := PublicationSourceSelection{
			RootID: hold.SourceRootID, LocationID: hold.SourceLocationID, WorkID: hold.WorkID,
			MediaVariantID: hold.MediaVariantID, ConfiguredPath: hold.ConfiguredPath,
			InventoryPath: hold.InventoryPath, RelativePath: hold.RelativePath,
			SizeBytes: hold.SizeBytes, MTime: hold.Mtime,
		}
		if hold.Epoch != guard.Epoch || publicationAttempt.Epoch != guard.Epoch || publicationAttempt.PositionID != guard.ExpectedPositionID || publicationAttempt.CandidateGeneration != guard.CandidateGeneration || !publicationSourceMatchesInput(source, *input.Audio) {
			return nil
		}
		if err := validateAndLockPublicationSourceIdentity(ctx, tx, source, *input.Audio); err != nil {
			return err
		}
		if trackSourceID := publicationReceiptTrackSourceID(input); trackSourceID != nil {
			// Delivery mirrors the selected path: re-prove the frozen source
			// identity and its live association, not the admission-time metadata
			// binding. A later canonical metadata refresh must not invalidate a
			// frozen delivery.
			if err := validateReceiptPublicationSource(ctx, tx, publicationAttempt.PositionID, source.WorkID, source.MediaVariantID, *trackSourceID); err != nil {
				return err
			}
			if err := validateReceiptPublicationHoldPin(ctx, tx, guard, *input.Audio, *trackSourceID); err != nil {
				return err
			}
		} else if err := validateSelectedPublicationSource(ctx, tx, publicationAttempt.PositionID, source.WorkID, source.MediaVariantID); err != nil {
			return err
		}
		_, _, _, guarded, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "check publication source hold")
		if err != nil {
			return err
		}
		if !guarded {
			return nil
		}
		result, valid = hold, true
		return nil
	})
	if err != nil {
		return PublicationSourceHold{}, false, err
	}
	return result, valid, nil
}
