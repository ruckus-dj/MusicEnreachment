package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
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
// Source "none" settles absence; another source carries exact valid synced LRC
// and the digest of those exact bytes.
type PublicationPreparedLyrics struct {
	Source      string `json:"source"`
	Lyrics      string `json:"lyrics"`
	SHA256      string `json:"sha256"`
	WarningCode string `json:"warning_code"`
	InputDigest string `json:"input_digest,omitempty"`
}

// Validate enforces source provenance, the bounded LRC envelope, and an exact
// digest without normalizing lyric bytes.
func (prepared PublicationPreparedLyrics) Validate() error {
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
	validated, err := lrclib.ValidateSyncedLyrics(prepared.Lyrics)
	if err != nil || validated == "" || validated != prepared.Lyrics {
		return errors.New("prepared lyrics must be exact valid synced LRC")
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
	Input   PublicationInputs
	Guard   PublicationDeliveryGuard
	Current PublicationAssetCurrentInput
}

type PublicationAssetCurrentInput struct {
	InitialLyrics *PublicationInitialLyricsInput
	Metadata      *PublicationAnalysedMetadata
	LRCLIBEnabled bool
}

// PublicationFirstLyricsInputDigest binds a preflight result to its effective
// lyrics authority, analysed source and provider policy, not unrelated fields
// of the position.
func PublicationFirstLyricsInputDigest(current PublicationAssetCurrentInput) string {
	if current.InitialLyrics != nil {
		authority := *current.InitialLyrics
		authority.ExpectedMetadataRevision = 0
		current.InitialLyrics = &authority
	}
	digest := sha256.Sum256(mustPublicationJSON(current))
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
	var attemptNumber int
	if err := tx.NewRaw(`SELECT kind,queue,state,attempt FROM river_job WHERE id=? AND args->>'operation_id'=?`, jobID, operationID.String()).
		Scan(ctx, &kind, &queue, &state, &attemptNumber); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication asset preparation: read River job: %w", err)
	}
	if kind != (publication.AssetsArgs{}).Kind() || queue != publication.AssetsQueue || state != "running" || attemptNumber != riverAttempt {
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
	return &PublicationAssetPreparation{
		Input: input, Current: current,
		Guard: PublicationDeliveryGuard{
			OperationID: operationID, ApplicationAttempt: operation.Attempt,
			RiverJobID: jobID, RiverAttempt: riverAttempt,
			Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration,
			ExpectedPositionID: attempt.PositionID,
		},
	}, nil
}

func readPublicationAssetCurrentInput(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (PublicationAssetCurrentInput, error) {
	var current PublicationAssetCurrentInput
	var raw []byte
	var revision int64
	var generation, epoch *uuid.UUID
	if err := tx.NewRaw(`SELECT p.metadata,p.metadata_revision,c.generation,n.output_epoch
		FROM release_track p CROSS JOIN publication_namespace_state n
		LEFT JOIN track_publication c ON c.position_id=p.id
		WHERE p.id=? AND n.singleton`, attempt.PositionID).Scan(ctx, &raw, &revision, &generation, &epoch); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return current, ErrPublicationAssetPreparationConflict
		}
		return current, err
	}
	if epoch == nil || *epoch != attempt.Epoch || !sameOptionalUUID(generation, attempt.ExpectedGeneration) {
		return current, ErrPublicationAssetPreparationConflict
	}
	enabled, err := readPublicationLyricsProviderEnabled(ctx, tx)
	if err != nil {
		return current, err
	}
	current.LRCLIBEnabled = enabled
	desired, ok := decodePublicationLyricsAuthority(raw)
	if !ok {
		return current, ErrPublicationAssetPreparationConflict
	}
	if retry := input.AutomaticLyricsRetry; retry != nil {
		if revision != retry.ExpectedMetadataRevision ||
			!sameJSONValue(json.RawMessage(mustJSON(desired)), json.RawMessage(mustJSON(retry.Desired))) {
			return current, ErrPublicationAssetPreparationConflict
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
			JOIN media_variant v ON v.id=p.success_probe_variant_id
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
		LEFT JOIN media_variant v ON v.id=p.success_probe_variant_id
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

func readPublicationLyricsProviderEnabled(ctx context.Context, tx bun.Tx) (bool, error) {
	var providerEnabled string
	if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='lrclib_enabled'),'true')`).Scan(ctx, &providerEnabled); err != nil {
		return false, fmt.Errorf("read lyrics provider setting: %w", err)
	}
	enabled, err := strconv.ParseBool(providerEnabled)
	if err != nil {
		return false, errors.New("invalid lyrics provider setting")
	}
	return enabled, nil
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
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Lock order: output gate, epoch, position, attempt, operation,
		// River job, execution claim. The asset phase never owns a claim.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("commit publication asset preparation: acquire output admission: %w", err)
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("commit publication asset preparation: lock epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		var position uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, guard.ExpectedPositionID).Scan(ctx, &position); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("commit publication asset preparation: lock position: %w", err)
		}
		attempt := new(TrackPublicationAttempt)
		if err := tx.NewSelect().Model(attempt).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("commit publication asset preparation: lock attempt: %w", err)
		}
		operation := new(Operation)
		if err := tx.NewSelect().Model(operation).Where("id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("commit publication asset preparation: lock operation: %w", err)
		}
		var riverKind, riverQueue, riverState string
		var riverAttempt int
		if err := tx.NewRaw(`SELECT kind,queue,state,attempt FROM river_job WHERE id=? AND args->>'operation_id'=? FOR UPDATE`, guard.RiverJobID, guard.OperationID.String()).
			Scan(ctx, &riverKind, &riverQueue, &riverState, &riverAttempt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("commit publication asset preparation: lock River job: %w", err)
		}
		if operation.Kind != "publish_track_v1" || operation.State != "queued" || operation.Attempt != guard.ApplicationAttempt ||
			operation.RiverJobID == nil || *operation.RiverJobID != guard.RiverJobID ||
			attempt.PositionID != guard.ExpectedPositionID || attempt.Epoch != guard.Epoch ||
			attempt.CandidateGeneration != guard.CandidateGeneration || attempt.Phase != "queued" ||
			attempt.PreparedLyrics != nil ||
			riverKind != (publication.AssetsArgs{}).Kind() || riverQueue != publication.AssetsQueue ||
			riverState != "running" || riverAttempt != guard.RiverAttempt {
			return nil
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
		if input.IntentKind != attempt.IntentKind || (input.InitialLyrics == nil && input.AutomaticLyricsRetry == nil) {
			return ErrPublicationAssetPreparationConflict
		}
		current, err := readPublicationAssetCurrentInput(ctx, tx, attempt, input)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: reread current lyrics inputs: %w", err)
		}
		if !reflect.DeepEqual(observed, current) {
			return ErrPublicationAssetInputsChanged
		}
		if input.InitialLyrics != nil {
			prepared.InputDigest = PublicationFirstLyricsInputDigest(current)
		}
		encoded, err := json.Marshal(prepared)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: encode receipt: %w", err)
		}

		// Validate source ownership before inserting any successor delivery. A
		// stale or inconsistent hold must not leave an orphan track job dirty.
		hold := new(PublicationSourceHold)
		holdErr := tx.NewSelect().Model(hold).Where("operation_id=?", guard.OperationID).For("UPDATE").Scan(ctx)
		if holdErr != nil && !errors.Is(holdErr, sql.ErrNoRows) {
			return fmt.Errorf("commit publication asset preparation: lock source hold: %w", holdErr)
		}
		switch {
		case input.Audio != nil && errors.Is(holdErr, sql.ErrNoRows):
			return ErrPublicationAssetPreparationConflict
		case input.Audio == nil && holdErr == nil:
			return ErrPublicationAssetPreparationConflict
		case holdErr == nil && (hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID || hold.Epoch != attempt.Epoch):
			return ErrPublicationAssetPreparationConflict
		case holdErr == nil && input.Audio != nil && !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio):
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
		if holdErr == nil {
			if _, err := tx.NewRaw(releasePublicationHoldSQL, guard.OperationID).Exec(ctx); err != nil {
				return fmt.Errorf("commit publication asset preparation: release source hold identity: %w", err)
			}
		}
		updated, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET river_job_id=?, updated_at=now()
			WHERE id=? AND kind='publish_track_v1' AND state='queued' AND attempt=? AND river_job_id=?`),
			result.Job.ID, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: update operation: %w", err)
		}
		if affected, err := updated.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("commit publication asset preparation: update operation: rows=%d err=%v", affected, err)
		}
		initialAuthority, err := json.Marshal(current.InitialLyrics)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: encode initial lyrics authority: %w", err)
		}
		// Transfer only the derived lyrics authority used by the receipt. The
		// confirmed source, namespace and other command inputs stay unchanged.
		frozen, err := tx.NewRaw(`UPDATE track_publication_attempt SET prepared_lyrics=?::jsonb,
			frozen_inputs=CASE WHEN ? THEN jsonb_set(frozen_inputs,'{initial_lyrics}',?::jsonb) ELSE frozen_inputs END
			WHERE operation_id=? AND prepared_lyrics IS NULL AND `+publicationAttemptWithoutInstall,
			string(encoded), current.InitialLyrics != nil, string(initialAuthority), guard.OperationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("commit publication asset preparation: freeze lyrics receipt: %w", err)
		}
		if affected, err := frozen.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("commit publication asset preparation: freeze lyrics receipt: rows=%d err=%v", affected, err)
		}
		if holdErr == nil {
			hold.RiverJobID = result.Job.ID
			if _, err := tx.NewInsert().Model(hold).Exec(ctx); err != nil {
				return fmt.Errorf("commit publication asset preparation: transfer source hold identity: %w", err)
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

func validatePublicationAssetGuard(guard PublicationDeliveryGuard) error {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 ||
		guard.Epoch == uuid.Nil || guard.CandidateGeneration == uuid.Nil || guard.ExpectedPositionID == uuid.Nil {
		return errInvalidPublicationDeliveryGuard
	}
	return nil
}

func publicationInputsRequireAssetPreparation(input PublicationInputs) bool {
	return input.InitialLyrics != nil || input.AutomaticLyricsRetry != nil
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
		InitialLyrics        json.RawMessage `json:"initial_lyrics"`
		AutomaticLyricsRetry json.RawMessage `json:"automatic_lyrics_retry"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &envelope) != nil {
		return false
	}
	hasValue := func(value json.RawMessage) bool {
		return len(value) != 0 && string(value) != "null"
	}
	return hasValue(envelope.InitialLyrics) || hasValue(envelope.AutomaticLyricsRetry)
}

// publicationAttemptReadyForTrackDelivery enforces the durable preflight
// receipt for every frozen contract that asks for an automatic lyrics decision.
func publicationAttemptReadyForTrackDelivery(attempt *TrackPublicationAttempt) bool {
	return attempt.PreparedLyrics != nil || !publicationAttemptNeedsPreparedLyrics(attempt.FrozenInputs)
}
