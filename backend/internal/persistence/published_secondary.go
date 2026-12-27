package persistence

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// Only new-edition events can replace an occupied secondary binding. The
// scorer has already compared both editions on the same CURRENT captures.
type secondaryReplacement struct {
	old, target uuid.UUID
	tracks      map[uuid.UUID]uuid.UUID
	identifiers map[uuid.UUID]map[string][]string
}

func (result PublishedSearchResult) replacement(album PublishedAlbum) (secondaryReplacement, error) {
	var change secondaryReplacement
	for _, row := range album.Snapshot.Releases {
		if row.ProviderKey == album.CurrentKey {
			change.old = row.ID
		} else if row.ID == result.Target {
			change.target = row.ID
		}
	}
	if album.CurrentKey == "" || change.old == uuid.Nil || change.target != result.Target {
		return change, ErrIncomingMatchConflict
	}
	// A repeated source can occur on multiple positions. A single pair
	// cannot cover both, even if it is the scorer's only assignment.
	if len(result.Pairs) < len(album.Positions) {
		return change, nil
	}
	tracks, err := result.bindingTargets(album)
	if err != nil {
		return change, err
	}
	if len(tracks) == len(album.Positions) && len(tracks) != 0 {
		change.tracks = tracks
	}
	return change, nil
}

func (change secondaryReplacement) lock(ctx context.Context, tx bun.Tx, release, provider uuid.UUID) error {
	ids := []uuid.UUID{change.old}
	if change.target != uuid.Nil {
		ids = append(ids, change.target)
		slices.SortFunc(ids, compareMatchingUUIDs)
	}
	for _, id := range ids {
		if err := lockAutomaticBinding(ctx, tx, "release", provider, id); err != nil {
			return err
		}
	}
	// The parent FK also fences track bindings that do not exist yet.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_release WHERE provider_id=? AND id IN (?)
		ORDER BY id FOR UPDATE`, provider, bun.List(ids)); err != nil {
		return err
	}
	if err := lockPublishedDestination(ctx, tx, release, provider, change.target); err != nil {
		return err
	}
	// The ACK witness includes the current pair identities and methods.
	_, err := tx.ExecContext(ctx, `SELECT b.provider_track_id FROM provider_local_track b
		JOIN release_track r ON r.track_id=b.local_track_id WHERE r.release_id=? AND b.provider_id=?
		ORDER BY b.provider_track_id FOR UPDATE OF b`, release, provider)
	return err
}

// Lock every edge we would remove or occupy. A pin on another edition,
// unrelated correspondence or manual audio choice does not move with us.
func (change *secondaryReplacement) allowed(ctx context.Context, tx bun.Tx, release, provider uuid.UUID, snapshot ProviderMatchingSnapshot) (int, bool, error) {
	if len(change.tracks) == 0 {
		return 0, false, nil
	}
	var eligible bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_release b
		WHERE b.provider_id=? AND b.local_release_id=? AND b.provider_release_id=? AND b.method='automatic'
		AND NOT EXISTS (SELECT FROM metadata_edition e WHERE e.release_id=b.local_release_id AND e.provider_id=b.provider_id)
		AND NOT EXISTS (SELECT FROM provider_local_release owner WHERE owner.provider_id=b.provider_id AND owner.provider_release_id=?))`,
		provider, release, change.old, change.target).Scan(ctx, &eligible)
	if err != nil || !eligible {
		return 0, false, err
	}
	positions := slices.SortedFunc(maps.Keys(change.tracks), compareMatchingUUIDs)
	var count int
	var blocked bool
	err = tx.NewRaw(`WITH current_tracks AS (
			SELECT track_id,id FROM release_track WHERE release_id=? AND id IN (?)
		), edges AS (
			SELECT b.* FROM provider_local_track b WHERE b.provider_id=? AND
				(b.binding_release_id IN (?,?) OR b.local_track_id IN (SELECT track_id FROM current_tracks))
			ORDER BY b.provider_track_id FOR UPDATE OF b
		)
		SELECT count(*), EXISTS (SELECT FROM current_tracks c JOIN release_track other
			ON other.track_id=c.track_id AND other.id<>c.id)
			OR EXISTS (SELECT FROM edges WHERE method<>'automatic' OR binding_release_id<>?
				OR local_track_id NOT IN (SELECT track_id FROM current_tracks))
		FROM edges`, release, bun.List(positions), provider, change.old, change.target, change.old).Scan(ctx, &count, &blocked)
	if err != nil || blocked || provider == localProviderID {
		return count, !blocked, err
	}
	// Local changes do not replace any MusicBrainz identity. For MB,
	// compare only explicit identifiers on the affected CURRENT owners.
	var fields []struct {
		PositionID uuid.UUID
		Scope      librarymetadata.Scope
		Name       string
		Field      json.RawMessage
	}
	err = tx.NewRaw(`SELECT r.id AS position_id,o.scope,f.key AS name,f.value AS field
		FROM release_track r JOIN local_release a ON a.id=r.release_id JOIN local_track t ON t.id=r.track_id
		LEFT JOIN local_recording c ON c.id=r.recording_id
		CROSS JOIN LATERAL (VALUES ('release',a.metadata),('position',r.metadata),
			('track',t.metadata),('recording',c.metadata)) o(scope,data)
		CROSS JOIN LATERAL jsonb_each(o.data#>'{local_metadata,desired}') f
		WHERE r.release_id=? AND r.id IN (?) AND right(f.key,5)='_mbid'
			AND f.value->>'authority'='manual'`,
		release, bun.List(positions)).Scan(ctx, &fields)
	if err != nil {
		return 0, false, err
	}
	for _, row := range fields {
		var field librarymetadata.FieldValue
		if err := json.Unmarshal(row.Field, &field); err != nil {
			return 0, false, err
		}
		ok, err := change.preservesID(snapshot, row.PositionID, row.Scope, row.Name, field)
		if err != nil {
			return 0, false, err
		}
		blocked = blocked || !ok
	}
	return count, !blocked, nil
}

// The caller commits the event with the write. Never swallow a conflict
// after deleting even one edge, including a failure during promotion.
func (change *secondaryReplacement) apply(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, provider uuid.UUID, snapshot ProviderMatchingSnapshot) error {
	count, allowed, err := change.allowed(ctx, tx, args.ReleaseID, provider, snapshot)
	if err != nil || !allowed {
		return err
	}
	n, err := writeCatalogBinding(ctx, tx, "track", `DELETE FROM provider_local_track
		WHERE provider_id=? AND binding_release_id=? AND method='automatic'`, provider, change.old)
	if err != nil {
		return err
	}
	if n != int64(count) {
		return ErrIncomingMatchConflict
	}
	n, err = writeCatalogBinding(ctx, tx, "release", `DELETE FROM provider_local_release
		WHERE provider_id=? AND provider_release_id=? AND local_release_id=? AND method='automatic'`,
		provider, change.old, args.ReleaseID)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrIncomingMatchConflict
	}
	return insertPublishedBindings(ctx, tx, args, provider, change.target, change.tracks)
}

// A clear stays on the same local owner and asserts no competing ID.
func (change *secondaryReplacement) preservesID(snapshot ProviderMatchingSnapshot, position uuid.UUID, scope librarymetadata.Scope, name string, field librarymetadata.FieldValue) (bool, error) {
	if field.State != librarymetadata.StateValue {
		return true, nil
	}
	tags, err := change.canonicalIDs(snapshot, position)
	if err != nil {
		return false, err
	}
	return publication.MatchesDesiredTag(tags, tagProtectionScope(scope), name, field), nil
}

// Cache only identifiers for positions with manual IDs. ACK reuses them
// after validating canonical dependencies, without retaining release graphs.
func (change *secondaryReplacement) canonicalIDs(snapshot ProviderMatchingSnapshot, position uuid.UUID) (map[string][]string, error) {
	if tags := change.identifiers[position]; tags != nil {
		return tags, nil
	}
	var candidate PublicationProviderTagContext
	for _, release := range snapshot.Releases {
		if release.ID == change.target {
			candidate.Release = release
			break
		}
	}
	for _, track := range candidate.Release.Tracks {
		if track.ID == change.tracks[position] {
			candidate.Position = track
			break
		}
	}
	if candidate.Position.ID == uuid.Nil {
		// A new manual identifier since scoring requires fresh evidence.
		return nil, ErrIncomingMatchConflict
	}
	for i := range snapshot.ProjectionEntities {
		entity := &snapshot.ProjectionEntities[i]
		if entity.Kind == "artist" {
			candidate.ArtistEntities = append(candidate.ArtistEntities, *entity)
		} else if entity.Kind == "recording" && entity.ProviderKey == candidate.Position.RecordingProviderKey {
			candidate.Recording = entity
		}
	}
	// Project the candidate's recording identity, independent of which
	// catalog currently supplies the published tags.
	candidate.RecordingBound = true
	tags, err := buildPublicationProviderCanonicalTagPatch(candidate, nil)
	if err != nil {
		return nil, err
	}
	if change.identifiers == nil {
		change.identifiers = make(map[uuid.UUID]map[string][]string)
	}
	ids := make(map[string][]string)
	for key, values := range tags {
		if strings.HasPrefix(key, "MUSICBRAINZ_") {
			ids[key] = values
		}
	}
	change.identifiers[position] = ids
	return ids, nil
}
