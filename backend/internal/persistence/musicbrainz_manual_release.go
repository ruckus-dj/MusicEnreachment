package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

var ErrLibraryReleaseRematchConflict = errors.New("musicbrainz manual release rematch conflicts with the current state")
var errMusicBrainzManualReleaseConflict = ErrLibraryReleaseRematchConflict

type LibraryReleaseRematchAssignment struct {
	PositionID    uuid.UUID `json:"position_id"`
	TargetTrackID uuid.UUID `json:"target_track_id"`
}

type LibraryReleaseRematchIntent struct {
	Source      AutomaticFallbackProviderSource
	LocalID     uuid.UUID
	OldMBID     uuid.UUID
	TargetMBID  uuid.UUID
	Assignments []LibraryReleaseRematchAssignment
	FreshAfter  time.Time
}

type LibraryReleaseRematchConfirmation struct {
	RequestID     uuid.UUID
	PreviewDigest string
}

type LibraryReleaseRematchPosition struct {
	PositionID              uuid.UUID  `json:"position_id" bun:"position_id"`
	Medium                  int        `json:"medium" bun:"medium"`
	Position                int        `json:"position" bun:"position"`
	CompatibleTargetTrackID *uuid.UUID `json:"compatible_target_track_id,omitempty" bun:"-"`
	OldReleaseID            *uuid.UUID `json:"-" bun:"old_release_id"`
	OldRecordingKey         string     `json:"-" bun:"old_recording_key"`
	LocalRecordingKey       string     `json:"-" bun:"local_recording_key"`
	Shared                  bool       `json:"-" bun:"shared"`
}

type LibraryReleaseRematchTargetTrack struct {
	TargetTrackID uuid.UUID `json:"target_track_id"`
	Medium        int       `json:"medium"`
	Position      int       `json:"position"`
	RecordingMBID string    `json:"recording_mbid"`
	TrackMBID     string    `json:"track_mbid"`
}

type LibraryReleaseRematchCandidate struct {
	SuggestedAssignments []LibraryReleaseRematchAssignment  `json:"suggested_assignments"`
	Matching             *PublishedAlbum                    `json:"-"`
	LocalID              uuid.UUID                          `json:"local_id"`
	OldMBID              uuid.UUID                          `json:"old_mbid"`
	TargetMBID           uuid.UUID                          `json:"target_mbid"`
	Positions            []LibraryReleaseRematchPosition    `json:"positions"`
	Tracks               []LibraryReleaseRematchTargetTrack `json:"tracks"`
}

type musicBrainzManualReleaseInput struct {
	Source                       AutomaticFallbackProviderSource
	LocalID, OldMBID, TargetMBID uuid.UUID
	Assignments                  map[uuid.UUID]uuid.UUID
	FreshAfter                   time.Time
}

func manualReleaseInput(intent LibraryReleaseRematchIntent) (musicBrainzManualReleaseInput, error) {
	input := musicBrainzManualReleaseInput{Source: intent.Source, LocalID: intent.LocalID, OldMBID: intent.OldMBID, TargetMBID: intent.TargetMBID, FreshAfter: intent.FreshAfter, Assignments: make(map[uuid.UUID]uuid.UUID, len(intent.Assignments))}
	for _, assignment := range intent.Assignments {
		if assignment.PositionID == uuid.Nil || assignment.TargetTrackID == uuid.Nil {
			return input, ErrLibraryReleaseRematchConflict
		}
		if _, exists := input.Assignments[assignment.PositionID]; exists {
			return input, ErrLibraryReleaseRematchConflict
		}
		input.Assignments[assignment.PositionID] = assignment.TargetTrackID
	}
	return input, nil
}

// AuthorizeLibraryReleaseRematch only admits recovery for the currently bound
// release and its current configured source's unresolved direct lookup issue.
func (repository *LibraryRepository) AuthorizeLibraryReleaseRematch(ctx context.Context, localReleaseID, oldMBID uuid.UUID) error {
	return authorizeLibraryReleaseRematchTx(ctx, repository.db, localReleaseID, oldMBID, uuid.Nil, "")
}

const libraryMusicBrainzRematchBinding = ` JOIN provider_release old ON old.provider_id=source.provider_id AND old.provider_key=issue.mbid::text
	JOIN provider_local_release b ON (b.provider_id,b.provider_release_id)=(old.provider_id,old.id)`

// Authorize again inside the durable admission transaction when an exact
// source is captured. That caller holds the configured source write fence.
func authorizeLibraryReleaseRematchTx(ctx context.Context, db bun.IDB, localReleaseID, oldMBID, sourceID uuid.UUID, configurationIdentity string) error {
	var exists bool
	err := db.NewRaw(`SELECT EXISTS (SELECT 1 `+libraryMusicBrainzIssueSource+libraryMusicBrainzRematchBinding+`
		WHERE b.local_release_id=? AND issue.mbid=? AND (NOT ? OR (source.id=? AND issue.configuration_identity=?))
		AND `+libraryMusicBrainzRematchAllowed+`)`, localReleaseID, oldMBID, sourceID != uuid.Nil, sourceID, configurationIdentity).Scan(ctx, &exists)
	if err != nil {
		return fmt.Errorf("authorize manual release rematch: %w", err)
	}
	if !exists {
		return ErrLibraryReleaseNotFound
	}
	return nil
}

func (repository *LibraryRepository) PreviewLibraryReleaseRematch(ctx context.Context, intent LibraryReleaseRematchIntent) (string, error) {
	input, err := manualReleaseInput(intent)
	if err != nil {
		return "", err
	}
	return repository.previewMusicBrainzManualRelease(ctx, input)
}

func (repository *LibraryRepository) ConfirmLibraryReleaseRematch(ctx context.Context, intent LibraryReleaseRematchIntent, confirmation LibraryReleaseRematchConfirmation) error {
	input, err := manualReleaseInput(intent)
	if err != nil {
		return err
	}
	return repository.confirmMusicBrainzManualRelease(ctx, confirmation.RequestID, input, confirmation.PreviewDigest)
}

// ReadLibraryReleaseRematchCandidate returns only tracks proven by the exact
// accepted target response. Reading the candidate does not change bindings.
func (repository *LibraryRepository) ReadLibraryReleaseRematchCandidate(ctx context.Context, intent LibraryReleaseRematchIntent) (LibraryReleaseRematchCandidate, error) {
	input, err := manualReleaseInput(intent)
	if err != nil {
		return LibraryReleaseRematchCandidate{}, err
	}
	input.Assignments = nil
	result := LibraryReleaseRematchCandidate{LocalID: input.LocalID, OldMBID: input.OldMBID, TargetMBID: input.TargetMBID}
	if !validMusicBrainzManualRematch(input.LocalID, input.OldMBID, input.TargetMBID, input.FreshAfter) {
		return result, ErrLibraryReleaseRematchConflict
	}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		state, err := readMusicBrainzManualRematchScope(ctx, tx, input.Source, input.LocalID)
		if err != nil {
			return err
		}
		state, err = readMusicBrainzManualReleaseState(ctx, tx, input, state, nil)
		if err != nil {
			return err
		}
		result.Matching = state.Matching
		if err := tx.NewRaw(`SELECT p.id AS position_id,p.medium,p.position,
			old_track.release_id AS old_release_id,
			COALESCE(old_recording.provider_key,'') AS old_recording_key,
			COALESCE(local_recording.provider_key,'') AS local_recording_key,
			EXISTS (SELECT 1 FROM release_track other WHERE other.track_id=p.track_id AND other.id<>p.id) AS shared
			FROM release_track p
			LEFT JOIN provider_local_track b ON b.provider_id=? AND b.local_track_id=p.track_id
			LEFT JOIN provider_release_track old_track ON (old_track.provider_id,old_track.id)=(b.provider_id,b.provider_track_id)
			LEFT JOIN provider_recording old_recording ON (old_recording.provider_id,old_recording.id)=(old_track.provider_id,old_track.recording_id)
			LEFT JOIN provider_local_recording r ON r.provider_id=? AND r.local_recording_id=p.recording_id
			LEFT JOIN provider_recording local_recording ON (local_recording.provider_id,local_recording.id)=(r.provider_id,r.provider_recording_id)
			WHERE p.release_id=? ORDER BY p.medium,p.position,p.id`, input.Source.ProviderID, input.Source.ProviderID, input.LocalID).Scan(ctx, &result.Positions); err != nil {
			return err
		}
		tracks, err := readMusicBrainzManualSnapshotTracks(ctx, tx, input.Source.ID, input.Source.ProviderID, state.TargetProviderID, input.TargetMBID.String())
		if err != nil {
			return err
		}
		if len(tracks) == 0 || len(result.Positions) == 0 {
			return ErrLibraryReleaseRematchConflict
		}
		for slot, track := range tracks {
			result.Tracks = append(result.Tracks, LibraryReleaseRematchTargetTrack{TargetTrackID: track.TrackID, Medium: slot[0], Position: slot[1], RecordingMBID: track.RecordingKey, TrackMBID: track.NativeKey})
		}
		for i := range result.Positions {
			position := &result.Positions[i]
			track, exists := tracks[[2]int{position.Medium, position.Position}]
			if !exists || position.Shared || position.OldReleaseID == nil || *position.OldReleaseID != state.OldProviderID {
				continue
			}
			equal, err := musicBrainzSnapshotRecordingKeysEqual(ctx, tx, input.Source.ProviderID, position.OldRecordingKey, position.LocalRecordingKey, track.RecordingKey)
			if err != nil {
				return err
			}
			if !equal {
				continue
			}
			var occupied bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_local_track WHERE provider_id=? AND provider_track_id=?)`, input.Source.ProviderID, track.TrackID).Scan(ctx, &occupied); err != nil {
				return err
			}
			if !occupied {
				id := track.TrackID
				position.CompatibleTargetTrackID = &id
			}
		}
		sort.Slice(result.Tracks, func(i, j int) bool {
			if result.Tracks[i].Medium != result.Tracks[j].Medium {
				return result.Tracks[i].Medium < result.Tracks[j].Medium
			}
			return result.Tracks[i].Position < result.Tracks[j].Position
		})
		return nil
	})
	return result, err
}

type musicBrainzManualReleaseState struct {
	Editions           json.RawMessage
	Matching           *PublishedAlbum `json:"-"`
	Threshold          float64
	CaptureDigest      string
	ProjectionRevision string
	Dependencies       *MatchingCanonicalDependencies
	SourceID           uuid.UUID
	Configuration      string
	OutputEpoch        uuid.UUID
	IssueFetchOrder    int64
	LocalID            uuid.UUID
	OldProviderID      uuid.UUID
	TargetProviderID   uuid.UUID
	TargetRevision     int64
	TargetGeneration   int64
	TargetSHA256       []byte
	Tracks             []musicBrainzManualReleaseTrackPlan
}

func (repository *LibraryRepository) previewMusicBrainzManualRelease(ctx context.Context, input musicBrainzManualReleaseInput) (string, error) {
	if len(input.Assignments) == 0 || !validMusicBrainzManualRematch(input.LocalID, input.OldMBID, input.TargetMBID, input.FreshAfter) {
		return "", ErrLibraryReleaseRematchConflict
	}
	var digest string
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		state, err := readMusicBrainzManualRematchScope(ctx, tx, input.Source, input.LocalID)
		if err != nil {
			return err
		}
		state, err = readMusicBrainzManualReleaseState(ctx, tx, input, state, nil)
		if err != nil {
			return err
		}
		digest, err = musicBrainzManualReleaseDigest(state)
		return err
	})
	return digest, err
}

func (repository *LibraryRepository) confirmMusicBrainzManualRelease(
	ctx context.Context, requestID uuid.UUID, input musicBrainzManualReleaseInput, previewDigest string,
) error {
	if requestID == uuid.Nil || len(previewDigest) != 64 {
		return errMusicBrainzManualReleaseConflict
	}
	intent, err := json.Marshal(struct {
		ProviderID  uuid.UUID
		LocalID     uuid.UUID
		OldMBID     uuid.UUID
		TargetMBID  uuid.UUID
		Assignments map[uuid.UUID]uuid.UUID
	}{input.Source.ProviderID, input.LocalID, input.OldMBID, input.TargetMBID, input.Assignments})
	if err != nil {
		return fmt.Errorf("encode musicbrainz manual release rematch intent: %w", err)
	}
	// A committed receipt can be replayed even during reset. Check again
	// inside the snapshot in case another confirmation won while we waited.
	if replayed, err := readMusicBrainzManualReleaseReplay(ctx, repository.db, requestID, previewDigest, intent); err != nil || replayed {
		return err
	}
	err = repository.runUnpublishedRematch(ctx, func(ctx context.Context, tx bun.Tx) error {
		replayed, err := readMusicBrainzManualReleaseReplay(ctx, tx, requestID, previewDigest, intent)
		if err != nil || replayed {
			return err
		}
		state, err := observeMusicBrainzManualReleaseScope(ctx, tx, input)
		if err != nil {
			return err
		}
		var proof manualRematchProof
		proof.graph.providerID = input.Source.ProviderID
		state, err = readMusicBrainzManualReleaseState(ctx, tx, input, state, &proof.graph)
		if err != nil {
			return err
		}
		actual, err := musicBrainzManualReleaseDigest(state)
		if err != nil {
			return err
		}
		if actual != previewDigest {
			return errMusicBrainzManualReleaseConflict
		}
		if err := proof.observe(ctx, tx, musicBrainzMergeContext{
			ProviderID: input.Source.ProviderID, ProviderSourceID: input.Source.ID, Kind: "release",
			OldMBID: input.OldMBID.String(), TargetMBID: input.TargetMBID.String(),
			OldProviderEntityID: state.OldProviderID, TargetProviderEntityID: state.TargetProviderID, OldOwnerID: input.LocalID,
		}); err != nil {
			return err
		}
		if err := guardUnpublishedRematch(ctx, tx, state); err != nil {
			return err
		}
		before, err := readMusicBrainzManualReleaseBindingPositions(ctx, tx, input, state)
		if err != nil {
			return err
		}
		if err := applyMusicBrainzManualReleaseBindings(ctx, tx, input.Source.ProviderID, state); err != nil {
			return err
		}
		if err := enqueueLibraryReleaseArtworkTx(ctx, tx, repository.artistPhotoJobs, input.LocalID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO musicbrainz_manual_release_receipt
			(request_id,provider_id,source_id,configuration_identity,local_release_id,retired_mbid,target_mbid,preview_digest,intent)
			VALUES (?,?,?,?,?,?,?,?,?::jsonb)`, requestID, input.Source.ProviderID, input.Source.ID, state.Configuration,
			input.LocalID, input.OldMBID, input.TargetMBID, previewDigest, string(intent)); err != nil {
			return fmt.Errorf("save musicbrainz manual release rematch receipt: %w", err)
		}
		after, err := readMusicBrainzManualReleaseBindingPositions(ctx, tx, input, state)
		if err != nil {
			return err
		}
		if err := requestPublicationBindingChanges(ctx, tx, append(before, after...), nil); err != nil {
			return err
		}
		if err := proof.confirm(ctx, tx, nil); err != nil {
			return err
		}
		return notifyMusicBrainzLookupIssueChange(ctx, tx, input.Source.ProviderID, "release", input.TargetMBID.String())
	})
	if errors.Is(err, errMusicBrainzMergeStale) || isMusicBrainzEligibilityViolation(err) || isMusicBrainzBindingKeyConflict(err) ||
		isMatchingWriteContention(err) || deliverydiagnostic.SQLStateOf(err) == "55P03" {
		return errors.Join(errMusicBrainzManualReleaseConflict, err)
	}
	return err
}

// Even SELECT pg_advisory_xact_lock_shared takes its snapshot before it
// waits. Hold the output gate on the same connection before starting RR so
// the epoch and reset journal reflect any reset that won the race.
func (repository *LibraryRepository) runUnpublishedRematch(ctx context.Context, confirm func(context.Context, bun.Tx) error) (resultErr error) {
	db, pooled := repository.db.(*bun.DB)
	if !pooled {
		// A savepoint cannot replace an outer transaction's snapshot. Only
		// READ COMMITTED gets a fresh view after AcquireOutputAdmissionGate.
		return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var isolation string
			if err := tx.NewRaw("SHOW transaction_isolation").Scan(ctx, &isolation); err != nil {
				return err
			}
			if isolation != "read committed" {
				return ErrLibraryReleaseRematchConflict
			}
			return confirm(ctx, tx)
		})
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := conn.Close(); err != nil && resultErr == nil {
			resultErr = err
		}
	}()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock_shared(?, ?)", toolsCoordinationNamespace, outputAdmissionGateKey); err != nil {
		// Cancellation may have lost the reply after the server took the lock.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return err
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		err := conn.QueryRowContext(unlockCtx, "SELECT pg_advisory_unlock_shared(?, ?)", toolsCoordinationNamespace, outputAdmissionGateKey).Scan(&unlocked)
		if err != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			resultErr = errors.Join(resultErr, errors.New("failed to release rematch output gate"), err)
		}
	}()
	return conn.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, confirm)
}

func guardUnpublishedRematch(ctx context.Context, tx bun.Tx, state musicBrainzManualReleaseState) error {
	// Losing the last CURRENT must not reopen the legacy writer on a
	// release already reviewed through catalog match, even for Local.
	// After observing the layout revision, check cardinality too: a caller
	// in READ COMMITTED could have gained a position since planning. Each
	// planned position is checked individually by the conditional moves.
	var blocked bool
	if err := tx.NewRaw(`SELECT (`+matchingAlbumCurrentSQL+`) OR
		EXISTS (SELECT FROM catalog_match_receipt WHERE release_id=?) OR
		(SELECT count(*) FROM release_track WHERE release_id=?)<>?`,
		state.LocalID, state.LocalID, state.LocalID, len(state.Tracks)).Scan(ctx, &blocked); err != nil {
		return err
	}
	if blocked {
		return ErrLibraryReleaseRematchConflict
	}
	return nil
}

func readMusicBrainzManualReleaseBindingPositions(ctx context.Context, tx bun.Tx,
	input musicBrainzManualReleaseInput, state musicBrainzManualReleaseState,
) ([]uuid.UUID, error) {
	positions, err := readMusicBrainzMergeBindingPositions(ctx, tx, musicBrainzMergeContext{
		Kind: "release", ProviderID: input.Source.ProviderID, OldOwnerID: state.LocalID,
		OldMBID: input.OldMBID.String(), TargetMBID: input.TargetMBID.String(),
		OldProviderEntityID: state.OldProviderID, TargetProviderEntityID: state.TargetProviderID,
	})
	if err != nil {
		return nil, err
	}
	localIDs := make([]uuid.UUID, 0, len(state.Tracks))
	trackIDs := make([]uuid.UUID, 0, 2*len(state.Tracks))
	for _, track := range state.Tracks {
		localIDs = append(localIDs, track.LocalTrackID)
		if track.OldTrackID != nil {
			trackIDs = append(trackIDs, *track.OldTrackID)
		}
		trackIDs = append(trackIDs, track.TargetTrackID)
	}
	tracks, err := readPublicationBindingPositions(ctx, tx, "track", input.Source.ProviderID, localIDs, trackIDs)
	if err != nil {
		return nil, err
	}
	return append(positions, tracks...), nil
}

func readMusicBrainzManualReleaseReplay(ctx context.Context, tx bun.IDB, id uuid.UUID, digest string, intent []byte) (bool, error) {
	var same bool
	err := tx.NewRaw(`SELECT (preview_digest=? AND intent=?::jsonb)
		FROM musicbrainz_manual_release_receipt WHERE request_id=?`, digest, string(intent), id).Scan(ctx, &same)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read musicbrainz manual release rematch receipt: %w", err)
	}
	if !same {
		return false, errMusicBrainzManualReleaseConflict
	}
	return true, nil
}

func observeMusicBrainzManualReleaseScope(
	ctx context.Context, tx bun.Tx, input musicBrainzManualReleaseInput,
) (musicBrainzManualReleaseState, error) {
	var state musicBrainzManualReleaseState
	if !validMusicBrainzManualRematch(input.LocalID, input.OldMBID, input.TargetMBID, input.FreshAfter) {
		return state, errMusicBrainzManualReleaseConflict
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return state, err
	}
	return readMusicBrainzManualRematchScope(ctx, tx, input.Source, input.LocalID)
}

func readMusicBrainzManualReleaseState(ctx context.Context, tx bun.Tx, input musicBrainzManualReleaseInput,
	state musicBrainzManualReleaseState, graph *musicBrainzGraphCapture,
) (musicBrainzManualReleaseState, error) {
	source := input.Source
	err := tx.NewRaw(`SELECT old.id,issue.fetch_order `+libraryMusicBrainzIssueSource+libraryMusicBrainzRematchBinding+`
		WHERE source.id=? AND issue.configuration_identity=? AND issue.mbid=?
			AND b.provider_id=? AND b.local_release_id=? AND `+libraryMusicBrainzRematchAllowed,
		source.ID, source.ConfigurationIdentity, input.OldMBID,
		source.ProviderID, input.LocalID).Scan(ctx, &state.OldProviderID, &state.IssueFetchOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errMusicBrainzManualReleaseConflict
	}
	if err != nil {
		return state, fmt.Errorf("read incumbent for manual musicbrainz release rematch: %w", err)
	}
	err = tx.NewRaw(`SELECT p.id,e.content_revision,c.accepted_generation,c.accepted_payload_sha256
		FROM provider_release p
		JOIN provider_source_entity e ON e.provider_source_id=? AND e.provider_id=p.provider_id
			AND e.entity_kind='release' AND e.provider_key=p.provider_key
		JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=p.provider_id
			AND c.cache_key='release-lookup:' || p.provider_key
		WHERE p.provider_id=? AND p.provider_key=? AND e.complete AND e.authority=3
			AND e.content_revision IS NOT NULL AND e.last_successful_check_at>=?
			AND c.accepted_generation IS NOT NULL AND c.accepted_payload_sha256 IS NOT NULL
			AND c.accepted_configuration_identity=? AND lower(c.payload->>'id')=p.provider_key AND e.raw_source=c.payload
			AND NOT EXISTS (SELECT 1 FROM provider_local_release bound WHERE bound.provider_id=p.provider_id AND bound.provider_release_id=p.id)
			AND NOT EXISTS (SELECT FROM metadata_edition owner WHERE owner.provider_id=p.provider_id
				AND owner.provider_release_id=p.id AND owner.release_id<>?)
			AND NOT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=p.provider_id AND a.entity_kind='release' AND a.old_mbid=?::uuid)
			AND NOT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue issue
				WHERE issue.provider_source_id=e.provider_source_id AND issue.configuration_identity=c.accepted_configuration_identity
					AND issue.entity_kind='release' AND issue.mbid=?::uuid)`,
		source.ID, source.ProviderID, input.TargetMBID.String(), input.FreshAfter, source.ConfigurationIdentity, input.LocalID,
		input.TargetMBID, input.TargetMBID).Scan(ctx, &state.TargetProviderID, &state.TargetRevision, &state.TargetGeneration, &state.TargetSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errMusicBrainzManualReleaseConflict
	}
	if err != nil {
		return state, fmt.Errorf("read target for manual musicbrainz release rematch: %w", err)
	}
	if err := state.readRematchInputs(ctx, tx, input); err != nil {
		return state, err
	}
	if input.Assignments == nil {
		return state, nil
	}
	tracks, reason, err := planMusicBrainzManualReleaseTracks(ctx, tx, source.ID, source.ProviderID,
		state.OldProviderID, state.TargetProviderID, state.LocalID, input.TargetMBID.String(), input.Assignments, graph)
	if err != nil {
		return state, err
	}
	if reason != "" {
		return state, fmt.Errorf("%s: %w", reason, errMusicBrainzManualReleaseConflict)
	}
	state.Tracks = tracks
	return state, nil
}

func musicBrainzManualReleaseDigest(state musicBrainzManualReleaseState) (string, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return "", fmt.Errorf("encode musicbrainz manual rematch witness: %w", err)
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// applyMusicBrainzManualReleaseBindings is only part of confirmation. The
// caller must compare the freshly planned digest, then persist an immutable
// request receipt in this transaction. It does not update local music data.
func applyMusicBrainzManualReleaseBindings(ctx context.Context, tx bun.Tx, providerID uuid.UUID, state musicBrainzManualReleaseState) error {
	// Claim the live release by conditional DML before touching the fences
	// or tracks. A pin that already held the edge can commit first.
	if err := bindingidentity.ProvisionEntity(ctx, tx, "release", providerID, state.TargetProviderID); err != nil {
		return err
	}
	var batch metadataEdgeBatch
	n, err := batch.writeCatalogBinding(ctx, tx, "release", bindingidentity.MoveProvisionedSQL("release", ", method='manual', decision_origin=NULL",
		`provider_id=? AND provider_release_id=? AND local_release_id=?`),
		state.TargetProviderID, providerID, state.OldProviderID, state.LocalID)
	if err != nil {
		return fmt.Errorf("move explicit musicbrainz release binding: %w", err)
	}
	if n != 1 {
		return errMusicBrainzManualReleaseConflict
	}
	// Take the release edge before track revisions, as in catalog match.
	// Even a zero-change receipt needs CURRENT. A first publication advances
	// a track revision (including an observed absence), and proof.confirm
	// fences positions added or moved since the snapshot.
	if err := claimManualTrackRevisions(ctx, tx, state.Tracks); err != nil {
		return err
	}
	tracks := append([]musicBrainzManualReleaseTrackPlan(nil), state.Tracks...)
	sort.Slice(tracks, func(i, j int) bool {
		return compareMatchingUUIDs(tracks[i].TargetTrackID, tracks[j].TargetTrackID) < 0
	})
	for _, track := range tracks {
		if track.OldTrackID == nil {
			return errMusicBrainzManualReleaseConflict
		}
		moved, err := moveMusicBrainzReleaseTrackBinding(ctx, tx, providerID, musicBrainzReleaseTrackBindingMove{
			ReleaseID: state.LocalID, PositionID: track.PositionID, LocalTrackID: track.LocalTrackID,
			OldTrackID: *track.OldTrackID, TargetTrackID: track.TargetTrackID, Medium: track.Medium,
			Position: track.Position, LocalRecordingID: track.LocalRecordingID, LocalRecordingKey: track.LocalRecordingKey,
		}, true, &batch)
		if err != nil {
			return err
		}
		if !moved {
			return errMusicBrainzManualReleaseConflict
		}
	}
	// The optimistic writer holds binding revisions. A parent of a
	// fence or snapshot pair can already be waiting for those revisions.
	if err := withMetadataCAS(ctx, tx, func() error {
		// A concurrent pin must invalidate this repeatable-read snapshot
		// even without an incumbent decision.
		if err := batch.flush(ctx, tx, metadataEditionScope{
			Albums:   []uuid.UUID{state.LocalID},
			Editions: []uuid.UUID{state.OldProviderID, state.TargetProviderID},
		}); err != nil {
			return err
		}
		// Only the confirmed, unpinned incumbent follows this explicit rematch.
		_, err := writeMetadataEdition(ctx, tx, `UPDATE metadata_edition SET provider_release_id=?,decision_id=gen_random_uuid()
			WHERE release_id=? AND position_id IS NULL AND NOT pinned AND provider_id=? AND provider_release_id=?`,
			state.TargetProviderID, state.LocalID, providerID, state.OldProviderID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	return notifyProviderLocalBindings(ctx, tx, "release", state.LocalID)
}

// Candidate, preview and confirm read the same inputs in their respective
// repeatable-read snapshots. Missing scoring evidence never grants compatibility.
func (state *musicBrainzManualReleaseState) readRematchInputs(ctx context.Context, tx bun.Tx, input musicBrainzManualReleaseInput) error {
	var protected bool
	if err := tx.NewRaw(`SELECT (`+matchingEditionWitnessSQL+`), EXISTS (
		SELECT FROM metadata_edition d WHERE d.release_id=? AND d.provider_id=? AND d.provider_release_id=?
			AND (d.pinned OR NOT (`+acceptedEditionBoundSQL+`) OR `+matchingEditionGuardSQL+`))
		FROM (VALUES (?::uuid)) d(release_id)`, input.LocalID, input.Source.ProviderID, state.OldProviderID, input.LocalID).
		Scan(ctx, &state.Editions, &protected); err != nil {
		return fmt.Errorf("read rematch editions: %w", err)
	}
	if protected {
		return ErrLibraryReleaseRematchConflict
	}
	album, err := readPublishedInputs(ctx, tx, input.LocalID, false)
	if err != nil {
		return err
	}
	state.Threshold = album.Threshold
	if len(album.Captures) == 0 {
		return nil
	}
	state.CaptureDigest, err = matchingLocalRecheckCaptureDigest(album.Captures)
	if err != nil {
		return err
	}
	album.Snapshot, err = readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, input.Source.Endpoint,
		input.Source.ConfigurationIdentity, []string{input.TargetMBID.String()}, nil, false)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	if album.Snapshot.Source.ID != input.Source.ID {
		return ErrLibraryReleaseRematchConflict
	}
	state.ProjectionRevision = album.Snapshot.AcceptedProjectionRevision
	state.Dependencies = album.Snapshot.CanonicalDependencies
	state.Matching = &album
	return nil
}
