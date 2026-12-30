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
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// maxPublicationPreparedLyricsBytes bounds the preflight receipt. Publication
// metadata remains bounded by the same operational envelope as other assets.
const maxPublicationPreparedLyricsBytes = 1 << 20

// ErrPublicationAssetPreparationConflict reports that the exact live asset
// delivery no longer matches the authority frozen at admission. It is terminal
// for that delivery; callers cancel the River job so reconciliation can settle
// the operation instead of leaving it queued forever.
var ErrPublicationAssetPreparationConflict = errors.New("publication asset preparation conflicts with current state")

// ErrPublicationAssetInputsChanged tells the current delivery to reread the
// inputs. The command still authorizes the same publication.
var ErrPublicationAssetInputsChanged = errors.New("publication asset inputs changed")

// PublicationPreparedLyrics is the frozen optional-lyrics acquisition receipt.
// Source "none" settles absence; another source carries exact text
// and the digest of those exact bytes.
type PublicationPreparedLyrics struct {
	// Explicit retries and metadata previews can measure CURRENT.
	MeasuredDuration float64 `json:"measured_duration,omitempty"`

	KeepCurrent bool   `json:"keep_current,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Source      string `json:"source"`
	Lyrics      string `json:"lyrics"`
	SHA256      string `json:"sha256"`
	WarningCode string `json:"warning_code"`
	LookupKey   string `json:"lookup_key,omitempty"`
	InputDigest string `json:"input_digest,omitempty"`
}

// Validate enforces source provenance, the bounded LRC envelope, and an exact
// digest without normalizing lyric bytes.
func (prepared PublicationPreparedLyrics) Validate() error {
	if prepared.KeepCurrent && (prepared.Source != "none" || prepared.LookupKey != "") {
		return errors.New("retained lyrics cannot claim a new lookup")
	}
	if !validLyricsLookupKey(prepared.LookupKey, prepared.Source, prepared.WarningCode) {
		return errors.New("prepared lyrics lookup key is invalid")
	}
	if prepared.InputDigest != "" && !validSHA256(prepared.InputDigest) {
		return errors.New("prepared lyrics input digest is invalid")
	}
	switch prepared.Source {
	case "none":
		if prepared.Lyrics != "" || prepared.SHA256 != "" || !validInitialLyricsWarning(prepared.WarningCode) {
			return errors.New("absent prepared lyrics must have no text, digest, or unsupported warning")
		}
		return nil
	case "source", "lrclib", "manual":
		if prepared.WarningCode != "" {
			return errors.New("prepared lyrics with text must not carry a resolution warning")
		}
	default:
		return fmt.Errorf("unsupported prepared lyrics source %q", prepared.Source)
	}
	if prepared.Lyrics == "" || len(prepared.Lyrics) > maxPublicationPreparedLyricsBytes || !utf8.ValidString(prepared.Lyrics) {
		return errors.New("prepared lyrics must be bounded valid UTF-8")
	}
	format := lrclib.LyricsFormat(prepared.Lyrics)
	if prepared.Source == "manual" && format != "lrc" || prepared.Source != "manual" && !lrclib.AllowedFormat(prepared.Mode, format) {
		return errors.New("prepared lyrics must be exact text")
	}
	if !validSHA256(prepared.SHA256) {
		return errors.New("prepared lyrics require a canonical SHA-256 digest")
	}
	digest := sha256.Sum256([]byte(prepared.Lyrics))
	if hex.EncodeToString(digest[:]) != prepared.SHA256 {
		return errors.New("prepared lyrics digest does not match the exact bytes")
	}
	return nil
}

// PublicationAssetPreparation is the read-only preflight capture for one
// running asset job. It never retains database locks or transport state.
type PublicationAssetPreparation struct {
	ApprovedLyrics *PublicationPreparedLyrics
	MaxAttempts    int
	Input          PublicationInputs
	Guard          PublicationDeliveryGuard
	Current        PublicationAssetCurrentInput
}

type PublicationAssetCurrentInput struct {
	priorLyrics     json.RawMessage
	metadataPair    MetadataSourceKey
	KeepLyrics      bool
	LyricsLookupKey string
	LyricsRevision  int64
	InitialLyrics   *PublicationInitialLyricsInput
	Metadata        *PublicationAnalysedMetadata
	LyricsMatch     lrclib.Metadata
	LRCLIBEnabled   bool
	LyricsMode      string
}

// PublicationFirstLyricsInputDigest binds preflight to the resolver inputs.
// Source identity and the full publication revision are checked separately.
func PublicationFirstLyricsInputDigest(current PublicationAssetCurrentInput) string {
	audio := PublicationAudioInput{AnalysedMetadata: current.Metadata, LyricsMatch: current.LyricsMatch}
	input := struct {
		Pair      MetadataSourceKey `json:",omitzero"`
		Prior     json.RawMessage   `json:",omitempty"`
		Keep      bool              `json:",omitempty"`
		Key       string            `json:",omitempty"`
		Revision  int64             `json:",omitempty"`
		Initial   *PublicationInitialLyricsInput
		Lookup    lrclib.Metadata
		Enabled   bool
		Mode      string
		Embedded  string
		Ambiguous bool
	}{
		Pair: current.metadataPair, Prior: current.priorLyrics, Keep: current.KeepLyrics, Key: current.LyricsLookupKey, Revision: current.LyricsRevision,
		Lookup:  audio.LyricsLookupMetadata(),
		Enabled: current.LRCLIBEnabled,
		Mode:    current.LyricsMode,
	}
	if current.InitialLyrics != nil {
		input.Initial = &PublicationInitialLyricsInput{Desired: current.InitialLyrics.Desired}
	}
	if current.Metadata != nil {
		input.Embedded, input.Ambiguous = lrclib.SourceLyrics(current.Metadata.Tags, current.LyricsMode)
	}
	digest := sha256.Sum256(mustPublicationJSON(input))
	return hex.EncodeToString(digest[:])
}

// ReadPublicationAssetPreparation returns the current queued attempt only while
// its registered River job is the correct running asset delivery. A stale,
// superseded, already handed-off, or mismatched identity returns nil.
func (repository *SetupManagerRepository) ReadPublicationAssetPreparation(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int) (*PublicationAssetPreparation, error) {
	if repository == nil || repository.db == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 {
		return nil, errors.New("read publication asset preparation: invalid identity")
	}
	var capture *PublicationAssetPreparation
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		capture, err = readPublicationAssetPreparation(ctx, tx, operationID, jobID, riverAttempt)
		return err
	})
	return capture, err
}

func readPublicationAssetPreparation(ctx context.Context, tx bun.Tx, operationID uuid.UUID, jobID int64, riverAttempt int) (*PublicationAssetPreparation, error) {
	var expectedAttemptedAt *time.Time
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		if !stamp.Valid() || stamp.JobID != jobID || stamp.Attempt != riverAttempt {
			return nil, errors.New("publication asset execution stamp does not match the delivery")
		}
		expectedAttemptedAt = &stamp.AttemptedAt
	}
	attempt := new(TrackPublicationAttempt)
	if err := tx.NewSelect().Model(attempt).Where("operation_id=?", operationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication asset preparation: read attempt: %w", err)
	}
	if attempt.Phase != "queued" || attempt.PreparedLyrics != nil {
		return nil, nil
	}
	operation := new(Operation)
	if err := tx.NewSelect().Model(operation).Where("id=?", operationID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication asset preparation: read operation: %w", err)
	}
	if operation.Kind != "publish_track_v1" || operation.State != "queued" || operation.Attempt <= 0 ||
		operation.RiverJobID == nil || *operation.RiverJobID != jobID {
		return nil, nil
	}
	var kind, queue, state string
	var attemptNumber, maxAttempts int
	var attemptedAt *time.Time
	if err := tx.NewRaw(`SELECT kind,queue,state,attempt,attempted_at,max_attempts FROM river_job WHERE id=? AND args=jsonb_build_object('operation_id',?::text)`, jobID, operationID.String()).
		Scan(ctx, &kind, &queue, &state, &attemptNumber, &attemptedAt, &maxAttempts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication asset preparation: read River job: %w", err)
	}
	if kind != (publication.AssetsArgs{}).Kind() || queue != publication.AssetsQueue || state != "running" || attemptNumber != riverAttempt ||
		!samePublicationExecutionTime(attemptedAt, expectedAttemptedAt) {
		return nil, nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return nil, fmt.Errorf("read publication asset preparation: %w", err)
	}
	current, err := readPublicationAssetCurrentInput(ctx, tx, attempt, input)
	if err != nil {
		return nil, fmt.Errorf("read publication asset inputs: %w", err)
	}
	approved, err := approvedMetadataLyrics(ctx, tx, attempt, input, current)
	if err != nil {
		return nil, err
	}
	return &PublicationAssetPreparation{
		Input: input, Current: current, MaxAttempts: maxAttempts, ApprovedLyrics: approved,
		Guard: PublicationDeliveryGuard{
			OperationID: operationID, ApplicationAttempt: operation.Attempt,
			RiverJobID: jobID, RiverAttempt: riverAttempt, RiverAttemptedAt: expectedAttemptedAt,
			Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration,
			ExpectedPositionID: attempt.PositionID,
		},
	}, nil
}

func readPublicationAssetCurrentInput(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (PublicationAssetCurrentInput, error) {
	return readAssetInputForEdition(ctx, tx, attempt, input, nil)
}

// Preview projects a proposed edition before the pin is written. All authority,
// mode and prior-result checks are shared with the actual asset delivery.
func readAssetInputForEdition(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs, choice *metadataEdition) (PublicationAssetCurrentInput, error) {
	var current PublicationAssetCurrentInput
	var raw []byte
	var revision int64
	var generation, epoch *uuid.UUID
	var releaseID uuid.UUID
	if err := tx.NewRaw(`SELECT p.metadata,p.metadata_revision,c.generation,n.output_epoch,p.release_id
		FROM release_track p CROSS JOIN publication_namespace_state n
		LEFT JOIN track_publication c ON c.position_id=p.id
		WHERE p.id=? AND n.singleton`, attempt.PositionID).Scan(ctx, &raw, &revision, &generation, &epoch, &releaseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return current, ErrPublicationAssetPreparationConflict
		}
		return current, err
	}
	if epoch == nil || *epoch != attempt.Epoch || !sameOptionalUUID(generation, attempt.ExpectedGeneration) {
		return current, ErrPublicationAssetPreparationConflict
	}
	enabled, mode, err := readPublicationLyricsPolicy(ctx, tx)
	if err != nil {
		return current, err
	}
	current.LRCLIBEnabled, current.LyricsMode = enabled, mode
	desired, ok := decodePublicationLyricsAuthority(raw)
	if !ok {
		return current, ErrPublicationAssetPreparationConflict
	}
	if input.checkProviderLyrics() {
		if choice == nil {
			selected, err := readMetadataEdition(ctx, tx, releaseID, attempt.PositionID)
			if err != nil {
				return current, err
			}
			choice = &selected
		}
		if choice.ProviderTrackID == uuid.Nil || input.ProviderTags.MetadataSource.complete() && !input.ProviderTags.MetadataSource.matches(*choice) {
			return current, ErrPublicationAssetPreparationConflict
		}
		current.metadataPair = MetadataSourceKey{Provider: choice.Code, ProviderReleaseID: choice.ProviderReleaseID, ProviderTrackID: choice.ProviderTrackID}
		current.LyricsRevision = revision
		var prior []byte
		if err := tx.NewRaw(`SELECT initial_lyrics FROM track_publication WHERE position_id=? AND epoch=? AND generation=?`, attempt.PositionID, attempt.Epoch, input.Rewrite.CurrentGeneration).Scan(ctx, &prior); err != nil {
			return current, err
		}
		var projection PublicationInitialLyricsProjection
		if len(prior) > 0 && string(prior) != "null" && (decodeStrictJSON(prior, &projection) != nil || !validPublicationInitialLyricsProjection(projection, input.Rewrite.CurrentGeneration)) {
			return current, ErrPublicationAssetPreparationConflict
		}
		current.LyricsLookupKey = projection.LookupKey
		current.KeepLyrics = !enabled || keepProviderLyrics(input.ProviderTags.Current, projection, desired)
		if current.LyricsLookupKey == "" && projection.ResolutionWarningCode == "" && sameLyricsTags(input.DesiredTags, input.ProviderTags.Current.Tags) {
			// Legacy output without a provider answer must not start a search on a genre-only edit.
			current.KeepLyrics = true
		}
		if current.KeepLyrics {
			return current, nil
		}
	}
	if retry := input.AutomaticLyricsRetry; retry != nil {
		if !enabled || revision != retry.ExpectedMetadataRevision ||
			!sameJSONValue(json.RawMessage(mustJSON(desired)), json.RawMessage(mustJSON(retry.Desired))) {
			return current, ErrPublicationAssetPreparationConflict
		}
		var record TrackPublication
		if err := tx.NewSelect().Model(&record).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
			return current, err
		}
		manual, err := hasManualLyricsReceipt(ctx, tx, record)
		if err != nil {
			return current, err
		}
		fresh := input.Clone()
		if manual || !publicationRewriteMatchesCurrent(record, attempt.Epoch, *input.Rewrite) || !fresh.freezeLyricsRetryCurrent(record) ||
			!sameJSONValue(mustPublicationJSON(fresh.DesiredTags), mustPublicationJSON(input.DesiredTags)) ||
			!sameJSONValue(mustPublicationJSON(fresh.AutomaticLyricsRetry), mustPublicationJSON(retry)) {
			return current, ErrPublicationAssetPreparationConflict
		}
		current.priorLyrics = record.InitialLyrics
		current.LyricsLookupKey = retry.CurrentLookupKey
	}
	if enabled && input.Audio != nil && attempt.CurrentFirstScope == nil {
		// A matching move retains the admitted tags across later rebindings.
		match := input.Audio.LyricsMatch
		current.LyricsMatch = LyricsMatchForTags(input.DesiredTags, match.Duration, match)
	} else if enabled {
		metadata, err := decodePositionPublicationMetadata(raw, revision)
		if err != nil {
			return current, err
		}
		snapshot := &LibraryFirstPublicationContext{
			Library:        &LibraryPublicationContext{ReleaseID: releaseID, PositionID: attempt.PositionID, Metadata: metadata},
			TemplateTokens: make(map[string]string),
		}
		var position firstPublicationPosition
		if choice == nil {
			err = readFirstPublicationTagsTx(ctx, tx, snapshot, &position)
		} else {
			err = readFirstPublicationTagsForEdition(ctx, tx, snapshot, &position, *choice)
		}
		if err != nil {
			// A recovered CURRENT can lack a binding for the original credits.
			// Use its ARTIST verbatim when there is no reliable split.
			if input.AutomaticLyricsRetry != nil && errors.Is(err, ErrIncomingMatchConflict) {
				current.LyricsMatch = LyricsMatchForTags(input.DesiredTags, 0, lrclib.Metadata{})
				return current, nil
			}
			return current, err
		}
		if input.AutomaticLyricsRetry != nil {
			current.LyricsMatch = LyricsMatchForTags(input.DesiredTags, 0, lyricsArtistVariants(snapshot.Tags.Position.Artist))
		} else {
			current.LyricsMatch = snapshot.lyricsMatch(snapshot.providerFacts)
		}
		if input.checkProviderLyrics() {
			current.LyricsMatch = LyricsMatchForTags(input.DesiredTags, current.LyricsMatch.Duration, lyricsArtistVariants(snapshot.Tags.Position.Artist))

		}
	}
	if input.InitialLyrics == nil {
		return current, nil
	}
	current.InitialLyrics = &PublicationInitialLyricsInput{ExpectedMetadataRevision: revision, Desired: desired}
	if input.Audio == nil {
		return current, ErrPublicationAssetPreparationConflict
	}
	// The confirmed source still bounds the command. Refresh only derived
	// lookup data for that exact file version; never pick a different source.
	var metadata PublicationAnalysedMetadata
	var tags, probe json.RawMessage
	sourceMtime := fileversion.NormalizeMTime(input.Audio.MTime)
	if scope := attempt.CurrentFirstScope; scope != nil && scope.ExplicitReleaseID != uuid.Nil {
		err = tx.NewRaw(`SELECT m.id,m.winning_result_id,m.observed_tags,v.ffprobe_json
			FROM release_track position
			JOIN track_source a ON a.track_id=position.track_id AND a.selected AND a.compatible
			JOIN source_work_variant_identity i ON i.media_variant_id=a.media_variant_id
			JOIN source_analysis_work w ON w.id=i.work_id
			JOIN media_metadata_result m ON m.id=a.source_metadata_result_id
			JOIN source_analysis_step p ON p.work_id=w.id AND p.step='probe' AND p.state='succeeded'
			JOIN media_probe_result v ON v.id=p.success_probe_result_id
			WHERE position.id=? AND position.release_id=? AND a.id=? AND a.media_variant_id=?
				AND w.id=? AND w.current_location_id=? AND w.source_root_id=? AND w.invalidated_at IS NULL
				AND w.size_bytes=? AND w.mtime=?`, attempt.PositionID, scope.ExplicitReleaseID, scope.AssociationID,
			input.Audio.MediaVariantID, input.Audio.WorkID, input.Audio.LocationID, input.Audio.RootID, input.Audio.SizeBytes, sourceMtime).
			Scan(ctx, &metadata.MetadataResultID, &metadata.WinningResultID, &tags, &probe)
	} else {
		err = tx.NewRaw(`SELECT m.id AS metadata_result_id,m.winning_result_id,m.observed_tags AS tags,
		COALESCE(v.ffprobe_json,'null'::jsonb) AS probe
		FROM source_analysis_work w
		JOIN source_analysis_step s ON s.work_id=w.id AND s.step='metadata' AND s.state='succeeded'
		JOIN media_metadata_result m ON m.id=s.success_metadata_result_id
		LEFT JOIN source_analysis_step p ON p.work_id=w.id AND p.step='probe' AND p.state='succeeded'
		LEFT JOIN media_probe_result v ON v.id=p.success_probe_result_id
		WHERE w.id=? AND w.current_location_id=? AND w.source_root_id=? AND w.invalidated_at IS NULL
			AND w.size_bytes=? AND w.mtime=?`, input.Audio.WorkID, input.Audio.LocationID, input.Audio.RootID, input.Audio.SizeBytes, sourceMtime).
			Scan(ctx, &metadata.MetadataResultID, &metadata.WinningResultID, &tags, &probe)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return current, nil // No applicable saved metadata for the exact source.
	}
	if err != nil {
		return current, err
	}
	if err := json.Unmarshal(tags, &metadata.Tags); err != nil {
		return current, fmt.Errorf("decode current source tags: %w", err)
	}
	metadata.DurationSeconds, err = exactStoredMetadataDuration(probe)
	if err != nil {
		return current, err
	}
	current.Metadata = &metadata
	return current, nil
}

func readPublicationLyricsPolicy(ctx context.Context, tx bun.Tx) (bool, string, error) {
	var rows []AppSetting
	if err := tx.NewSelect().Model(&rows).Where("setting_name IN (?, ?)", settings.MediaPolicyKey, settings.LRCLIBEnabledKey).Scan(ctx); err != nil {
		return false, "", fmt.Errorf("read lyrics policy: %w", err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Name] = row.Value
	}
	return settings.ParseLyricsPolicy(values)
}

// CommitPublicationAssetPreparation freezes prepared lyrics and atomically
// hands the same operation, attempt, and candidate to the track installation
// job. It validates the exact current authority and returns false without
// changing anything when the delivery is stale or already handed off.
func (repository *SetupManagerRepository) CommitPublicationAssetPreparation(ctx context.Context, client RiverInserter, guard PublicationDeliveryGuard, observed PublicationAssetCurrentInput, prepared PublicationPreparedLyrics) (bool, error) {
	if repository == nil || repository.db == nil || client == nil {
		return false, errors.New("commit publication asset preparation: repository and River client are required")
	}
	if err := validatePublicationAssetGuard(guard); err != nil {
		return false, err
	}
	if err := prepared.Validate(); err != nil {
		return false, fmt.Errorf("commit publication asset preparation: %w", err)
	}
	changed := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readPublicationHandoffAttempt(ctx, tx, guard)
		if err != nil {
			return err
		}
		attempt := &snapshot.TrackPublicationAttempt
		if attempt.Phase != "queued" || attempt.PreparedLyrics != nil {
			return nil
		}
		operation, err := readPublicationAssetHandoffRoute(ctx, tx, guard)
		if err != nil {
			return err
		}
		var claimed bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=?)`, guard.OperationID).
			Scan(ctx, &claimed); err != nil {
			return fmt.Errorf("commit publication asset preparation: inspect execution claim: %w", err)
		}
		if claimed {
			return ErrPublicationAssetPreparationConflict
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: %w", err)
		}
		if input.IntentKind != attempt.IntentKind || !publicationInputsRequireAssetPreparation(input) || prepared.KeepCurrent && !input.checkProviderLyrics() {
			return ErrPublicationAssetPreparationConflict
		}
		current, err := readPublicationAssetCurrentInput(ctx, tx, attempt, input)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: reread current lyrics inputs: %w", err)
		}
		approved, err := approvedMetadataLyrics(ctx, tx, attempt, input, current)
		if err != nil {
			return err
		}
		if approved != nil && prepared != *approved {
			return ErrPublicationAssetPreparationConflict
		}
		if input.checkProviderLyrics() && !current.acceptsProviderLyrics(&prepared, input.ProviderTags.Current) {
			return ErrPublicationAssetInputsChanged
		}
		if retry := input.AutomaticLyricsRetry; retry != nil && !retry.matchesLookup(&prepared, current) {
			return ErrPublicationAssetInputsChanged
		}
		prepared.InputDigest = PublicationFirstLyricsInputDigest(current)
		if prior := PublicationFirstLyricsInputDigest(observed); prepared.InputDigest != prior ||
			prepared.Source != "manual" && prepared.Lyrics != "" && !lrclib.AllowedFormat(current.LyricsMode, lrclib.LyricsFormat(prepared.Lyrics)) {
			return deliverydiagnostic.InputChange(ctx, ErrPublicationAssetInputsChanged, "lyrics_input", true, true, prepared.InputDigest != prior)
		}
		encoded, err := json.Marshal(prepared)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: encode receipt: %w", err)
		}

		// Validate source ownership before inserting any successor delivery. A
		// stale or inconsistent hold must not leave an orphan track job dirty.
		hold, err := readPublicationHandoffHold(ctx, tx, guard)
		if err != nil {
			return err
		}
		switch {
		case input.Audio == nil && hold != nil:
			return ErrPublicationAssetPreparationConflict
		case input.Audio != nil && (!publicationHandoffHoldOwned(hold, guard) || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio)):
			return ErrPublicationAssetPreparationConflict
		}

		initialAuthority, err := json.Marshal(current.InitialLyrics)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: encode initial lyrics authority: %w", err)
		}
		// Transfer only the derived lyrics authority used by the receipt. The
		// confirmed source, namespace and other command inputs stay unchanged.
		if err := updatePublicationHandoffAttempt(ctx, tx, guard, snapshot, `prepared_lyrics=?::jsonb,
			frozen_inputs=CASE WHEN ? THEN jsonb_set(frozen_inputs,'{initial_lyrics}',?::jsonb) ELSE frozen_inputs END`,
			string(encoded), current.InitialLyrics != nil, string(initialAuthority)); err != nil {
			return err
		}
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=?)`, guard.OperationID).
			Scan(ctx, &claimed); err != nil {
			return err
		}
		if claimed {
			return ErrPublicationAssetPreparationConflict
		}
		trackQueue, err := publicationTrackQueue(ctx, tx, guard.OperationID, attempt, input, false)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: resolve install queue: %w", err)
		}
		result, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: guard.OperationID}, publication.TrackInsertOpts(trackQueue))
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: insert River job: %w", err)
		}
		if result == nil || result.Job == nil || result.Job.ID <= 0 {
			return errors.New("commit publication asset preparation: insert River job returned no job")
		}
		if err := deletePublicationHandoffHold(ctx, tx, hold); err != nil {
			return err
		}
		if err := routePublicationAssetHandoff(ctx, tx, guard, operation, result.Job.ID, hold); err != nil {
			return err
		}
		if err := writePublicationAssetHandoffExecution(ctx, tx, guard); err != nil {
			return err
		}
		latest, err := readPublicationAssetCurrentInput(ctx, tx, attempt, input)
		if err != nil {
			return err
		}
		if prepared.InputDigest != PublicationFirstLyricsInputDigest(latest) {
			return deliverydiagnostic.InputChange(ctx, ErrPublicationAssetInputsChanged, "lyrics_input", true, true, true)
		}
		changed = true
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errPublicationHandoffSuperseded) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return changed, nil
}

func validatePublicationAssetGuard(guard PublicationDeliveryGuard) error {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 ||
		guard.Epoch == uuid.Nil || guard.CandidateGeneration == uuid.Nil || guard.ExpectedPositionID == uuid.Nil ||
		guard.RiverAttemptedAt != nil && guard.RiverAttemptedAt.IsZero() {
		return errInvalidPublicationDeliveryGuard
	}
	return nil
}

func (input PublicationInputs) checkProviderLyrics() bool {
	return input.ProviderTags != nil && input.ProviderTags.CheckLyrics
}

func publicationInputsRequireAssetPreparation(input PublicationInputs) bool {
	return input.InitialLyrics != nil || input.AutomaticLyricsRetry != nil || input.checkProviderLyrics()
}

func publicationSourceHoldMatchesFrozenAudio(hold PublicationSourceHold, audio PublicationAudioInput) bool {
	return hold.SourceRootID == audio.RootID && hold.SourceLocationID == audio.LocationID &&
		hold.WorkID == audio.WorkID && hold.MediaVariantID == audio.MediaVariantID &&
		hold.ConfiguredPath == audio.ConfiguredRootPath && hold.InventoryPath == audio.InventoryRootPath &&
		hold.RelativePath == audio.RelativePath &&
		fileversion.Same(hold.SizeBytes, hold.Mtime, audio.SizeBytes, audio.MTime)
}

// publicationAttemptNeedsPreparedLyrics reports whether the frozen contract
// asks for an automatic optional-lyrics decision. Invalid or absent fixture
// contracts are handled elsewhere and do not gate delivery by themselves.
func publicationAttemptNeedsPreparedLyrics(raw json.RawMessage) bool {
	var envelope struct {
		ProviderTags struct {
			CheckLyrics bool `json:"check_lyrics"`
		} `json:"provider_tags"`
		InitialLyrics        json.RawMessage `json:"initial_lyrics"`
		AutomaticLyricsRetry json.RawMessage `json:"automatic_lyrics_retry"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &envelope) != nil {
		return false
	}
	hasValue := func(value json.RawMessage) bool {
		return len(value) != 0 && string(value) != "null"
	}
	return envelope.ProviderTags.CheckLyrics || hasValue(envelope.InitialLyrics) || hasValue(envelope.AutomaticLyricsRetry)
}

// publicationAttemptReadyForTrackDelivery enforces the durable preflight
// receipt for every frozen contract that asks for an automatic lyrics decision.
func publicationAttemptReadyForTrackDelivery(attempt *TrackPublicationAttempt) bool {
	return attempt.PreparedLyrics != nil || !publicationAttemptNeedsPreparedLyrics(attempt.FrozenInputs)
}

func sameLyricsTags(a, b map[string][]string) bool {
	for _, key := range []string{"TITLE", "ARTIST", "ALBUM"} {
		if !slices.Equal(a[key], b[key]) {
			return false
		}
	}
	return true
}
