package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type publishedPositionMove struct {
	PositionID, LocalTrackID, OldTrackID uuid.UUID
	OldRecordingID, RecordingID          uuid.UUID
	OldMetadata                          json.RawMessage
	RecordingKey, RecordingTitle         string
	Medium, Position                     int
}

// The caller holds CURRENT and album authority in a serializable transaction.
// Roll back the entire savepoint before recording a review, even on a late
// binding collision. Serialization failures must reach the delivery retry.
func movePublishedEdition(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, album PublishedAlbum, target uuid.UUID, tracks map[uuid.UUID]uuid.UUID, blocked *[]uuid.UUID) error {
	err := applyPublishedEditionMove(ctx, tx, releaseID, album, target, tracks, blocked)
	if err == nil || isMatchingWriteContention(err) {
		return err
	}
	if errors.Is(err, ErrMatchingManualProtection) || errors.Is(err, ErrIncomingMatchConflict) ||
		isMusicBrainzBindingKeyConflict(err) || isMusicBrainzEligibilityViolation(err) {
		return ErrMatchingAlbumReview
	}
	return err
}

func applyPublishedEditionMove(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, album PublishedAlbum, target uuid.UUID, tracks map[uuid.UUID]uuid.UUID, blocked *[]uuid.UUID) error {
	source := album.Snapshot.Source
	providerID := source.ProviderID
	var old uuid.UUID
	destinations := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack)
	for _, release := range album.Snapshot.Releases {
		if release.ProviderKey == album.CurrentKey {
			old = release.ID
		}
		if release.ID == target {
			for _, track := range release.Tracks {
				destinations[track.ID] = track
			}
		}
	}
	if old == uuid.Nil || old == target || len(destinations) == 0 || len(tracks) == 0 {
		return ErrMatchingAlbumReview
	}
	if err := requireCurrentMatchingRelease(ctx, tx, providerID, target); err != nil {
		return err
	}

	// A release binding applies to the whole local edition. Do not strand
	// unpublished positions or absorb pre-existing bindings at either end.
	var eligible bool
	err := tx.NewRaw(`SELECT
			(SELECT count(*) FROM provider_local_track WHERE provider_id=? AND binding_release_id=?)=?
			AND EXISTS (SELECT FROM metadata_edition d WHERE d.release_id=? AND d.position_id IS NULL
				AND d.provider_id=? AND d.provider_release_id=? AND NOT d.pinned AND (`+acceptedEditionBoundSQL+`))
			AND NOT EXISTS (SELECT FROM metadata_edition WHERE provider_id=? AND provider_release_id=?)
			AND NOT EXISTS (SELECT 1 FROM provider_local_release WHERE provider_id=? AND provider_release_id=?)
			AND NOT EXISTS (SELECT 1 FROM provider_local_track WHERE provider_id=? AND binding_release_id=?)
		FROM provider_local_release
		WHERE provider_id=? AND local_release_id=? AND provider_release_id=?
			AND binding_provider_key=? AND method='automatic' FOR UPDATE NOWAIT`,
		providerID, old, len(tracks), releaseID, providerID, old, providerID, target,
		providerID, target, providerID, target,
		providerID, releaseID, old, album.CurrentKey).Scan(ctx, &eligible)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !eligible {
		return ErrMatchingAlbumReview
	}
	if err != nil {
		return fmt.Errorf("lock published release binding: %w", err)
	}

	positions := slices.SortedFunc(maps.Keys(tracks), compareMatchingUUIDs)
	targets := make([]uuid.UUID, len(positions))
	for i, id := range positions {
		targets[i] = tracks[id]
	}
	var moves []publishedPositionMove
	err = tx.NewRaw(`SELECT p.id AS position_id,p.track_id AS local_track_id,b.provider_track_id AS old_track_id,
			prior.metadata AS old_metadata,p.medium,p.position,p.recording_id AS old_recording_id,s.recording_id,r.provider_key AS recording_key,r.title AS recording_title
		FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::uuid[]) AS assignment(position_id,track_id)
		JOIN release_track p ON p.id=assignment.position_id
		JOIN local_track owner ON owner.id=p.track_id
		JOIN local_recording prior ON prior.id=p.recording_id
		JOIN provider_local_track b ON b.local_track_id=p.track_id AND b.provider_id=? AND b.binding_release_id=?
		JOIN provider_local_recording c ON c.local_recording_id=p.recording_id AND c.provider_id=b.provider_id
		JOIN provider_source_release_track s ON s.provider_source_id=? AND s.provider_id=b.provider_id
			AND s.track_id=assignment.track_id AND s.release_id=? AND s.present
		JOIN provider_release_track t ON (t.provider_id,t.id,t.release_id,t.recording_id)=
			(s.provider_id,s.track_id,s.release_id,s.recording_id)
		JOIN provider_recording r ON r.provider_id=s.provider_id AND r.id=s.recording_id
		WHERE p.release_id=? AND b.method='automatic' AND c.method='automatic'
			AND NOT EXISTS (SELECT 1 FROM release_track other WHERE other.track_id=p.track_id AND other.id<>p.id)
		ORDER BY p.id FOR UPDATE OF owner,b,c NOWAIT`,
		bun.List(positions), bun.List(targets), providerID, old, source.ID, target, releaseID).Scan(ctx, &moves)
	if err != nil {
		return fmt.Errorf("lock published track bindings: %w", err)
	}
	if len(moves) != len(positions) {
		return ErrMatchingAlbumReview
	}

	// Lock recording identities in the same order as automatic materialization.
	// An unresolved or retired source edge cannot prove a new local owner.
	recordings := make(map[uuid.UUID]string)
	for i, move := range moves {
		track, ok := destinations[targets[i]]
		if move.PositionID != positions[i] || !ok || track.RecordingProviderKey != move.RecordingKey {
			return ErrMatchingAlbumReview
		}
		recordings[move.RecordingID] = move.RecordingTitle
	}
	bindings := make(matchingBindingChanges)
	owners := make(map[uuid.UUID]uuid.UUID, len(recordings))
	for _, id := range slices.SortedFunc(maps.Keys(recordings), compareMatchingUUIDs) {
		canonical, err := resolveMatchingAlias(ctx, tx, providerID, id, "recording")
		if err != nil {
			return err
		}
		if canonical != id {
			return ErrMatchingAlbumReview
		}
		if err := tryAutomaticBinding(ctx, tx, "recording", providerID, id); err != nil {
			return err
		}
		local, _, err := ensureAutomaticLocalRecording(ctx, tx, providerID, id, recordings[id], DecisionOriginMatching, bindings)
		if err != nil {
			return err
		}
		owners[id] = local
	}
	if err := bindingidentity.ProvisionEntity(ctx, tx, "release", providerID, target); err != nil {
		return err
	}
	var batch metadataEdgeBatch
	n, err := batch.writeCatalogBinding(ctx, tx, "release", bindingidentity.MoveProvisionedSQL("release", "",
		`provider_id=? AND provider_release_id=? AND local_release_id=? AND method='automatic'`),
		target, providerID, old, releaseID)
	if err != nil {
		return fmt.Errorf("move published release binding: %w", err)
	}
	if n != 1 {
		return ErrMatchingAlbumReview
	}
	for _, move := range slices.SortedFunc(slices.Values(moves), func(a, b publishedPositionMove) int {
		return compareMatchingUUIDs(tracks[a.PositionID], tracks[b.PositionID])
	}) {
		local := owners[move.RecordingID]
		if local != move.OldRecordingID {
			changed, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `UPDATE release_track
				SET recording_id=? WHERE id=? AND release_id=? AND track_id=? AND recording_id=?`,
				local, move.PositionID, releaseID, move.LocalTrackID, move.OldRecordingID)
			if err != nil {
				return fmt.Errorf("change published position recording: %w", err)
			}
			if len(changed) != 1 {
				return ErrMatchingAlbumReview
			}
		}
		moved, err := moveMusicBrainzReleaseTrackBinding(ctx, tx, providerID, musicBrainzReleaseTrackBindingMove{
			ReleaseID: releaseID, PositionID: move.PositionID, LocalTrackID: move.LocalTrackID,
			OldTrackID: move.OldTrackID, TargetTrackID: tracks[move.PositionID],
			Medium: move.Medium, Position: move.Position, LocalRecordingID: &local, LocalRecordingKey: move.RecordingKey,
		}, false, &batch)
		if err != nil {
			return err
		}
		if !moved {
			return ErrMatchingAlbumReview
		}
	}

	if err := renumberPublishedPositions(ctx, tx, releaseID, moves, tracks, destinations); err != nil {
		return err
	}
	if err := batch.flush(ctx, tx, metadataEditionScope{
		Albums:   []uuid.UUID{releaseID},
		Editions: []uuid.UUID{old, target},
	}); err != nil {
		return err
	}
	_, err = writeMetadataEdition(ctx, tx, `UPDATE metadata_edition SET provider_release_id=?,decision_id=gen_random_uuid()
		WHERE release_id=? AND position_id IS NULL AND provider_id=? AND provider_release_id=? AND NOT pinned`,
		target, releaseID, providerID, old)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMatchingAlbumReview
	}
	if err != nil {
		return err
	}
	// Automatic moves cannot use the deferred album_review fallback.
	// Resolve every new edge before notifying other consumers or committing.
	configured, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	if !available || configured.ID != source.ID {
		return ErrMatchingCanonicalGraphUnavailable
	}
	for i, position := range positions {
		var projection *PublicationProviderTagContext
		var pending bool
		if err := readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, position,
			configured.Endpoint, configured.ConfigurationIdentity, &projection, &pending); err != nil {
			return err
		}
		if pending || projection == nil || projection.Release.ID != target || projection.Position.ID != targets[i] || !projection.RecordingBound {
			return ErrMatchingCanonicalGraphUnavailable
		}
		safe, err := preservesPublishedMetadata(ctx, tx, moves[i], projection)
		if err != nil {
			return err
		}
		if !safe {
			*blocked = append(*blocked, position)
		}
	}
	if len(*blocked) != 0 {
		return ErrMatchingAlbumReview
	}
	if err := notifyProviderLocalBindings(ctx, tx, "release", releaseID); err != nil {
		return err
	}
	return bindings.request(ctx, tx, positions)
}

// Release, position and track retain their owners. A different recording
// must neither discard an override nor introduce another owner's decision.
func preservesPublishedMetadata(ctx context.Context, tx bun.Tx, move publishedPositionMove, projection *PublicationProviderTagContext) (bool, error) {
	if projection.RecordingOwner.ID == uuid.Nil {
		return false, nil
	}
	if move.OldRecordingID != projection.RecordingOwner.ID {
		previous := publicationTagOwner(move.OldRecordingID, move.OldMetadata, 0, "", nil)
		for _, owner := range []PublicationProviderTagOwner{previous, projection.RecordingOwner} {
			manual, err := matchingRecheckManualAuthority(librarymetadata.ScopeRecording, owner)
			if err != nil {
				return false, err
			}
			if len(manual.Desired) != 0 || len(manual.Override) != 0 {
				return false, nil
			}
		}
	}
	// Genre is resolved by scope in the provider projection. Other protected
	// tags are retained from CURRENT, which must already reflect the override.
	protection, err := BuildPublicationProviderTagProtection(projection)
	if err != nil || len(protection.Keys) == 0 {
		return err == nil, err
	}
	var library *LibraryPublicationContext
	if err := readLibraryPublicationContextTx(ctx, tx, projection.ReleaseOwner.ID, move.PositionID, &library); err != nil {
		if errors.Is(err, ErrPublicationPositionNotFound) || errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if library.Current == nil {
		return false, nil
	}
	first := &LibraryFirstPublicationContext{Library: library, TemplateTokens: make(map[string]string)}
	if err := readFirstPublicationTagsTx(ctx, tx, first, &firstPublicationPosition{}); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if first.MetadataEdition != "musicbrainz" || first.metadataSource() != projection.MetadataSource() {
		return false, nil
	}
	current := library.Current
	input := WithFirstPublicationTitle(first).Tags
	input.OutputContainer = current.Audio.Facts.Container
	next, err := publication.ProjectTags(input)
	if err != nil || current.Metadata.Tags == nil {
		return false, nil
	}
	projection.OutputContainer = input.OutputContainer
	canonical, err := BuildMusicBrainzRefreshTagProjection(*projection)
	if err != nil {
		return false, err
	}
	return publishedProtectedTagsMatch(protection.Keys, current.Metadata.Tags, next.Tags, canonical.Tags,
		first.Metadata.Release.Envelope.Desired["release_mbid"]), nil
}

func publishedProtectedTagsMatch(keys []string, current, next, canonical map[string][]string, releaseID librarymetadata.FieldValue) bool {
	for _, key := range keys {
		actual, present := current[key]
		// ProjectTags expresses a clear as an empty list. A physical file
		// with that override already applied has no such tag.
		if !slices.Equal(actual, next[key]) {
			return false
		}
		if !strings.HasPrefix(key, "MUSICBRAINZ_") {
			continue
		}
		if key == "MUSICBRAINZ_ALBUMID" && releaseID.Authority == librarymetadata.AuthorityManual && releaseID.State == librarymetadata.StateExplicitEmpty {
			if present {
				return false
			}
			continue
		}
		if len(actual) == 0 || !slices.Equal(actual, canonical[key]) {
			return false
		}
	}
	return true
}

func renumberPublishedPositions(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, moves []publishedPositionMove,
	tracks map[uuid.UUID]uuid.UUID, destinations map[uuid.UUID]catalogdb.MatchingReleaseTrack,
) error {
	// The position PK is immediate. Free all changed coordinates first so
	// swaps keep the same UUIDs and CURRENT files throughout the transaction.
	var scratch int64
	if err := tx.NewRaw(`SELECT max(position)::bigint+1 FROM release_track WHERE release_id=?`, releaseID).Scan(ctx, &scratch); err != nil {
		return err
	}
	for _, track := range destinations {
		scratch = max(scratch, int64(track.Position)+1)
	}
	if scratch+int64(len(moves))-1 > 2147483647 {
		return ErrMatchingAlbumReview
	}
	for i, move := range moves {
		dest := destinations[tracks[move.PositionID]]
		if move.Medium == dest.Medium && move.Position == dest.Position {
			continue
		}
		if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `UPDATE release_track SET position=? WHERE id=?`, scratch+int64(i), move.PositionID); err != nil {
			return err
		}
	}
	for _, move := range moves {
		dest := destinations[tracks[move.PositionID]]
		if move.Medium != dest.Medium {
			if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, dest.Medium, "", ""); err != nil {
				return err
			}
		}
		var occupied bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM release_track WHERE release_id=? AND medium=? AND position=? AND id<>?)`,
			releaseID, dest.Medium, dest.Position, move.PositionID).Scan(ctx, &occupied); err != nil {
			return err
		}
		if occupied {
			return ErrMatchingAlbumReview
		}
		if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `UPDATE release_track SET medium=?,position=?,displayed_number=?,
			metadata_revision=metadata_revision+1 WHERE id=? AND (medium,position,displayed_number) IS DISTINCT FROM (?,?,?)`,
			dest.Medium, dest.Position, dest.DisplayedNumber, move.PositionID, dest.Medium, dest.Position, dest.DisplayedNumber); err != nil {
			return err
		}
	}
	return nil
}
