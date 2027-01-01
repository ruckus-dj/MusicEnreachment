package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// ProviderMatchingSnapshot is a cache-only, source-scoped view of the accepted
// MusicBrainz projection and the exact cached query responses requested by the
// caller. A nil response entry means that no cache row has ever been created;
// a non-nil row with a nil payload is a reserved, not-yet-loaded response.
type ProviderMatchingSnapshot struct {
	Source                     ProviderSource
	Releases                   []catalogdb.MatchingRelease
	Responses                  map[string]*ProviderCachedResponse
	SearchScores               map[string]map[string]MatchingSearchScore
	AcceptedProjectionRevision string
	ProjectionEntities         []MatchingProjectionEntity
	CanonicalDependencies      *MatchingCanonicalDependencies `json:",omitempty"`
	// ReleaseProjectionVersion 1 owns the release and its track layout only.
	// Independent recording cards are read after the selected releases settle.
	ReleaseProjectionVersion int `json:",omitempty"`
	// ObservedProjection retains the live graph before evaluation substitutes
	// immutable accepted releases. It is not part of a persisted snapshot.
	ObservedProjection *ProviderMatchingSnapshot `json:"-"`
}

// ErrMatchingCanonicalGraphUnavailable identifies a missing scope or an
// incomplete canonical graph, rather than a database or validation failure.
var ErrMatchingCanonicalGraphUnavailable = errors.New("matching canonical graph unavailable")

// Keep the original error text and cause for existing consumers while exposing
// the bounded graph-unavailable category through errors.Is.
type matchingCanonicalGraphUnavailableError struct{ error }

func (err matchingCanonicalGraphUnavailableError) Unwrap() []error {
	return []error{ErrMatchingCanonicalGraphUnavailable, err.error}
}

// GetCanonicalMusicBrainzMatchingSnapshot reads scoring values and their
// canonical revisions in the same repeatable-read transaction.
func (repository *ProviderCacheRepository) GetCanonicalMusicBrainzMatchingSnapshot(ctx context.Context, endpoint, expectedIdentity string, releaseKeys, cacheKeys []string) (ProviderMatchingSnapshot, error) {
	if endpoint == "" || expectedIdentity == "" {
		return ProviderMatchingSnapshot{}, fmt.Errorf("get canonical MusicBrainz matching snapshot: endpoint and configuration identity are required")
	}
	var snapshot ProviderMatchingSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, endpoint, expectedIdentity, releaseKeys, cacheKeys, true)
		return err
	})
	if err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	return snapshot, nil
}

func readCanonicalMusicBrainzMatchingSnapshot(ctx context.Context, tx bun.Tx, endpoint, expectedIdentity string, releaseKeys, cacheKeys []string, lockConfig bool) (ProviderMatchingSnapshot, error) {
	return readCanonicalMatchingProjection(ctx, tx, endpoint, expectedIdentity, releaseKeys, cacheKeys, lockConfig, false)
}

func readCanonicalMatchingProjection(ctx context.Context, tx bun.Tx, endpoint, expectedIdentity string, releaseKeys, cacheKeys []string, lockConfig, releaseOnly bool) (ProviderMatchingSnapshot, error) {
	// The snapshot already selects every release, recording and referenced artist.
	// Retain the versions from those same rows without changing the saved projection.
	observed := make(map[MatchingCanonicalKey]versionedProjection)
	snapshot, err := readMatchingProjectionRows(ctx, tx, endpoint, expectedIdentity, releaseKeys, cacheKeys, lockConfig, observed)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ProviderMatchingSnapshot{}, matchingCanonicalGraphUnavailableError{err}
		}
		return ProviderMatchingSnapshot{}, err
	}
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: snapshot.Source.ID, ConfigurationIdentity: expectedIdentity},
		Entities:      []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{},
	}
	refs := make(map[MatchingCanonicalKey]MatchingCanonicalEntityRef)
	entities := make(map[MatchingCanonicalKey]MatchingProjectionEntity)
	readEntity := func(key MatchingCanonicalKey) (MatchingProjectionEntity, bool, error) {
		if !validCanonicalKey(key) {
			return MatchingProjectionEntity{}, false, fmt.Errorf("invalid canonical %s key %q", key.Kind, key.MBID)
		}
		if ref, ok := refs[key]; ok {
			return entities[key], !ref.Absent, nil
		}
		projection := observed[key]
		row, revision := projection.MatchingProjectionEntity, projection.ContentRevision
		ref := MatchingCanonicalEntityRef{Kind: key.Kind, MBID: key.MBID}
		if !revision.Valid {
			ref.Absent = true
		} else if revision.Int64 <= 0 {
			return row, false, fmt.Errorf("invalid canonical revision for %s %s", key.Kind, key.MBID)
		} else {
			ref.ContentRevision = revision.Int64
			entities[key] = row
		}
		refs[key] = ref
		return row, !ref.Absent, nil
	}
	releases := make(map[string]*catalogdb.MatchingRelease, len(snapshot.Releases))
	for i := range snapshot.Releases {
		releases[snapshot.Releases[i].ProviderKey] = &snapshot.Releases[i]
	}
	for _, key := range releaseKeys {
		release := releases[key]
		entity, present, err := readEntity(MatchingCanonicalKey{Kind: "release", MBID: key})
		if err != nil {
			return ProviderMatchingSnapshot{}, err
		}
		if !present || release == nil || !entity.Complete || !canonicalMatchingReleaseComplete(*release) {
			return ProviderMatchingSnapshot{}, matchingCanonicalGraphUnavailableError{fmt.Errorf("canonical matching release %q is missing or incomplete", key)}
		}
	}
	// Rebuild the input entity list from versioned independent observations only.
	snapshot.ProjectionEntities = nil
	for _, release := range snapshot.Releases {
		snapshot.ProjectionEntities = append(snapshot.ProjectionEntities, entities[MatchingCanonicalKey{Kind: "release", MBID: release.ProviderKey}])
		if releaseOnly {
			continue
		}
		for _, track := range release.Tracks {
			key := MatchingCanonicalKey{Kind: "recording", MBID: track.RecordingProviderKey}
			entity, present, err := readEntity(key)
			if err != nil {
				return ProviderMatchingSnapshot{}, err
			}
			if present && !storedRecordingMarker(entity.FieldEvidence) {
				return ProviderMatchingSnapshot{}, matchingCanonicalGraphUnavailableError{fmt.Errorf("canonical recording %q is not direct", key.MBID)}
			}
		}
	}
	// Artist names are consulted only when an independent recording credit lacks
	// its own name. Embedded release credits never borrow a global registry name.
	for key, entity := range entities {
		if key.Kind != "recording" {
			continue
		}
		for _, artist := range canonicalMatchingRecordingArtistKeys(entity.Fields) {
			if _, _, err := readEntity(MatchingCanonicalKey{Kind: "artist", MBID: artist}); err != nil {
				return ProviderMatchingSnapshot{}, err
			}
		}
	}
	for key, entity := range entities {
		if key.Kind != "release" {
			snapshot.ProjectionEntities = append(snapshot.ProjectionEntities, entity)
		}
	}
	sort.Slice(snapshot.ProjectionEntities, func(i, j int) bool {
		a, b := snapshot.ProjectionEntities[i], snapshot.ProjectionEntities[j]
		return canonicalKeyLess(MatchingCanonicalKey{Kind: a.Kind, MBID: a.ProviderKey}, MatchingCanonicalKey{Kind: b.Kind, MBID: b.ProviderKey})
	})
	for i := range snapshot.Releases {
		release := &snapshot.Releases[i]
		canonicalMatchingReleaseCredits(release)
	}
	if releaseOnly {
		snapshot.ReleaseProjectionVersion = 1
		for i := range snapshot.Releases {
			for j := range snapshot.Releases[i].Tracks {
				track := &snapshot.Releases[i].Tracks[j]
				track.RecordingTitle, track.RecordingArtists, track.RecordingLengthMS = "", nil, nil
			}
		}
	} else {
		applyCanonicalMatchingTrackProjections(snapshot.Releases, snapshot.ProjectionEntities)
	}
	for _, ref := range refs {
		deps.Entities = append(deps.Entities, ref)
	}
	sort.Slice(deps.Entities, func(i, j int) bool {
		a, b := deps.Entities[i], deps.Entities[j]
		return canonicalKeyLess(MatchingCanonicalKey{Kind: a.Kind, MBID: a.MBID}, MatchingCanonicalKey{Kind: b.Kind, MBID: b.MBID})
	})
	snapshot.CanonicalDependencies = &deps
	snapshot.AcceptedProjectionRevision = acceptedProjectionRevision(snapshot.Releases, snapshot.ProjectionEntities, snapshot.Responses)
	return snapshot, nil
}

func canonicalMatchingReleaseComplete(release catalogdb.MatchingRelease) bool {
	fields, ok := matchingRawObject(release.Fields)
	return ok && completeMatchingReleaseFields(release, fields)
}

func completeMatchingReleaseFields(release catalogdb.MatchingRelease, fields map[string]json.RawMessage) bool {
	if release.Name == "" {
		return false
	}
	for _, field := range []string{"artist-credit", "normalized_artist_credits", "media", "normalized_tracks"} {
		if !decodedMatchingArray(fields[field]) {
			return false
		}
	}
	var credits, tracks []json.RawMessage
	if json.Unmarshal(fields["normalized_artist_credits"], &credits) != nil ||
		json.Unmarshal(fields["normalized_tracks"], &tracks) != nil ||
		len(credits) != len(release.Credits) || len(tracks) != len(release.Tracks) {
		return false
	}
	normalized := matchingNormalizedTracks(release.Fields)
	if len(normalized) != len(release.Tracks) {
		return false
	}
	for _, track := range release.Tracks {
		coordinate := frozenMaterializationCoordinate(track.Medium, track.Position)
		item, ok := normalized[coordinate]
		delete(normalized, coordinate)
		if !ok || !strings.EqualFold(item.RecordingProviderKey, track.RecordingProviderKey) || !matchingHasEmbeddedRecording(item.Recording) {
			return false
		}
		if _, ok := matchingRawObject(item.Recording); !ok {
			return false
		}
	}
	return true
}

// canonicalMatchingRecordingArtistKeys returns only names that the recording
// actually resolves through independent artist entities.
func canonicalMatchingRecordingArtistKeys(fields json.RawMessage) []string {
	var object map[string]json.RawMessage
	if json.Unmarshal(fields, &object) != nil {
		return nil
	}
	if raw, present := object["artist-credit"]; present {
		var credits []map[string]json.RawMessage
		if json.Unmarshal(raw, &credits) != nil {
			return nil
		}
		var keys []string
		for _, credit := range credits {
			// Display and scoring resolve missing names independently.
			var artist map[string]json.RawMessage
			if json.Unmarshal(credit["artist"], &artist) != nil {
				continue
			}
			if matchingJSONString(credit["name"]) != "" && matchingJSONString(artist["name"]) != "" {
				continue
			}
			if key := strings.ToLower(matchingJSONString(artist["id"])); key != "" {
				keys = append(keys, key)
			}
		}
		return keys
	}
	return nil
}

func canonicalEmbeddedCreditNames(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var credits []map[string]json.RawMessage
	if json.Unmarshal(raw, &credits) != nil {
		return []string{}, true
	}
	return snapshotCreditNames(credits, func(artist map[string]json.RawMessage) string {
		return matchingJSONString(artist["name"])
	}), true
}

func canonicalMatchingReleaseCredits(release *catalogdb.MatchingRelease) {
	fields, _ := matchingRawObject(release.Fields)
	applyCanonicalReleaseCredits(release, fields["artist-credit"])
}

func applyCanonicalReleaseCredits(release *catalogdb.MatchingRelease, raw json.RawMessage) {
	var credits []json.RawMessage
	_ = json.Unmarshal(raw, &credits)
	for i := range release.Credits {
		credit := &release.Credits[i]
		credit.Name = ""
		if credit.Position >= 0 && credit.Position < len(credits) {
			var value map[string]json.RawMessage
			_ = json.Unmarshal(credits[credit.Position], &value)
			credit.Name = matchingJSONString(value["name"])
			if credit.Name == "" {
				var artist map[string]json.RawMessage
				_ = json.Unmarshal(value["artist"], &artist)
				credit.Name = matchingJSONString(artist["name"])
			}
		}
	}
}

func applyCanonicalMatchingTrackProjections(releases []catalogdb.MatchingRelease, entities []MatchingProjectionEntity) []matchingTrackIndex {
	return applyCanonicalTracks(releases, entities, storedMatchingRecordings(entities))
}

func applyCanonicalTracks(
	releases []catalogdb.MatchingRelease,
	entities []MatchingProjectionEntity,
	recordings map[string]MatchingProjectionEntity,
) []matchingTrackIndex {
	tracks := applyProjectedTracks(releases, entities, recordings)
	for i := range releases {
		normalized := tracks[i]
		for j := range releases[i].Tracks {
			track := &releases[i].Tracks[j]
			item := normalized[frozenMaterializationCoordinate(track.Medium, track.Position)]
			if item.ArtistCredit != nil {
				names, _ := canonicalEmbeddedCreditNames(*item.ArtistCredit)
				track.TrackArtists = &names
				continue
			}
			if recording, ok := recordings[track.RecordingProviderKey]; ok {
				if _, present := matchingRecordingArtistNames(recording.Fields, nil); present {
					continue
				}
			}
			if embedded, ok := matchingRawObject(item.Recording); ok {
				if raw, present := embedded["artist-credit"]; present {
					names, _ := canonicalEmbeddedCreditNames(raw)
					track.TrackArtists = &names
				} else {
					track.TrackArtists = nil
				}
			}
		}
	}
	return tracks
}

type MatchingProjectionEntity struct {
	Kind          string
	ProviderKey   string
	Name          string
	Fields        json.RawMessage
	FieldEvidence json.RawMessage
	RawSource     json.RawMessage
	Authority     int
	FetchOrder    int64
	Complete      bool
}

type MatchingSearchScore = domain.MatchingSearchScore

// GetMusicBrainzMatchingSnapshot reads a consistent cache-only projection for
// one configured source. releaseKeys and cacheKeys are exact provider keys and
// cache keys, respectively; successful-response revisions are deliberately not
// used as projection fences because an unsuccessful refresh reservation must
// not invalidate previously accepted data.
func (repository *ProviderCacheRepository) GetMusicBrainzMatchingSnapshot(
	ctx context.Context,
	endpoint string,
	expectedIdentity string,
	releaseKeys []string,
	cacheKeys []string,
) (ProviderMatchingSnapshot, error) {
	if endpoint == "" || expectedIdentity == "" {
		return ProviderMatchingSnapshot{}, fmt.Errorf("get MusicBrainz matching snapshot: endpoint and configuration identity are required")
	}
	var snapshot ProviderMatchingSnapshot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readMusicBrainzMatchingSnapshot(ctx, tx, endpoint, expectedIdentity, releaseKeys, cacheKeys, true)
		return err
	})
	if err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	return snapshot, nil
}

// readMusicBrainzMatchingSnapshot is shared by standalone reads and publication
// validation. The latter passes a transaction that already owns the config lock.
func readMusicBrainzMatchingSnapshot(ctx context.Context, tx bun.Tx, endpoint, expectedIdentity string, releaseKeys, cacheKeys []string, lockConfig bool) (ProviderMatchingSnapshot, error) {
	snapshot, err := readMatchingProjectionRows(ctx, tx, endpoint, expectedIdentity, releaseKeys, cacheKeys, lockConfig, nil)
	if err != nil {
		return snapshot, err
	}
	applyMatchingTrackProjections(snapshot.Releases, snapshot.ProjectionEntities)
	snapshot.AcceptedProjectionRevision = acceptedProjectionRevision(snapshot.Releases, snapshot.ProjectionEntities, snapshot.Responses)
	return snapshot, nil
}

type versionedProjection struct {
	MatchingProjectionEntity
	ContentRevision sql.NullInt64
}

func readMatchingProjectionRows(ctx context.Context, tx bun.Tx, endpoint, expectedIdentity string, releaseKeys, cacheKeys []string, lockConfig bool, observed map[MatchingCanonicalKey]versionedProjection) (ProviderMatchingSnapshot, error) {
	snapshot := ProviderMatchingSnapshot{Responses: make(map[string]*ProviderCachedResponse, len(cacheKeys)), SearchScores: make(map[string]map[string]MatchingSearchScore, len(cacheKeys))}
	for _, key := range cacheKeys {
		snapshot.Responses[key] = nil
	}
	if lockConfig {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return snapshot, fmt.Errorf("get MusicBrainz matching snapshot: lock configuration: %w", err)
		}
	}
	var identity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
		return snapshot, fmt.Errorf("get MusicBrainz matching snapshot: read configuration: %w", err)
	}
	if identity != expectedIdentity {
		return snapshot, fmt.Errorf("get MusicBrainz matching snapshot: configuration changed")
	}
	if err := tx.NewRaw(`SELECT id, provider_id, namespace, endpoint, configuration_identity FROM provider_source WHERE provider_id=(SELECT id FROM provider WHERE code='musicbrainz') AND endpoint=? AND configuration_identity=?`, endpoint, identity).Scan(ctx, &snapshot.Source); err != nil {
		return snapshot, fmt.Errorf("get MusicBrainz matching snapshot: read active source: %w", err)
	}
	if len(releaseKeys) != 0 {
		if err := readMatchingReleases(ctx, tx, snapshot.Source.ID, snapshot.Source.ProviderID, releaseKeys, &snapshot.Releases); err != nil {
			return snapshot, fmt.Errorf("get MusicBrainz matching snapshot: read release graph: %w", err)
		}
		artistKeys, recordingKeys := map[string]bool{}, map[string]bool{}
		for _, release := range snapshot.Releases {
			for _, credit := range release.Credits {
				artistKeys[credit.ArtistProviderKey] = true
			}
			for _, track := range release.Tracks {
				recordingKeys[track.RecordingProviderKey] = true
			}
		}
		artists, recordings := mapKeys(artistKeys), mapKeys(recordingKeys)
		appendRows := func(rows []versionedProjection) {
			for _, row := range rows {
				snapshot.ProjectionEntities = append(snapshot.ProjectionEntities, row.MatchingProjectionEntity)
				if observed != nil {
					observed[MatchingCanonicalKey{Kind: row.Kind, MBID: row.ProviderKey}] = row
				}
			}
		}
		var related []versionedProjection
		if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name, fields, field_evidence, raw_source, authority, fetch_order, complete, content_revision
			FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND
			((entity_kind='release' AND provider_key IN (?)) OR (entity_kind='artist' AND provider_key IN (?)) OR (entity_kind='recording' AND provider_key IN (?)))
			ORDER BY entity_kind, provider_key`, snapshot.Source.ID, snapshot.Source.ProviderID, bun.List(releaseKeys), bun.List(artists), bun.List(recordings)).Scan(ctx, &related); err != nil {
			return snapshot, fmt.Errorf("read related source entity fences: %w", err)
		}
		appendRows(related)
		recordingArtistKeys := make(map[string]bool)
		for _, entity := range snapshot.ProjectionEntities {
			if entity.Kind == "recording" {
				for _, artistKey := range matchingRecordingArtistKeys(entity.Fields) {
					if !artistKeysContains(artists, artistKey) {
						recordingArtistKeys[artistKey] = true
					}
				}
			}
		}
		if keys := mapKeys(recordingArtistKeys); len(keys) != 0 {
			rows := make([]versionedProjection, 0, len(keys))
			if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name, fields, field_evidence, raw_source, authority, fetch_order, complete, content_revision
				FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND provider_key IN (?)
				ORDER BY provider_key`, snapshot.Source.ID, snapshot.Source.ProviderID, bun.List(keys)).Scan(ctx, &rows); err != nil {
				return snapshot, fmt.Errorf("read recording artist projections: %w", err)
			}
			appendRows(rows)
		}
	}
	if len(cacheKeys) != 0 {
		rows := make([]ProviderCachedResponse, 0, len(cacheKeys))
		if err := tx.NewSelect().TableExpr("provider_response_cache").Column("provider_source_id", "provider_id", "cache_key", "payload", "fetched_at", "revision", "generation", "fetch_order").Where("provider_source_id = ?", snapshot.Source.ID).Where("cache_key IN (?)", bun.List(cacheKeys)).Scan(ctx, &rows); err != nil {
			return snapshot, fmt.Errorf("read cached query responses: %w", err)
		}
		for index := range rows {
			response := rows[index]
			snapshot.Responses[response.CacheKey] = &response
			scores, err := cachedMatchingSearchScores(response.Payload)
			if err != nil {
				return snapshot, fmt.Errorf("read cached query response %q scores: %w", response.CacheKey, err)
			}
			snapshot.SearchScores[response.CacheKey] = scores
		}
	}
	return snapshot, nil
}

// HasMatchingCards checks the detached release layouts and their independent recording evidence.
func (snapshot ProviderMatchingSnapshot) HasMatchingCards() bool {
	cards := make(map[string]bool)
	for _, entity := range snapshot.ProjectionEntities {
		if entity.IsStoredRecording() && strings.TrimSpace(entity.ProviderKey) != "" && strings.TrimSpace(entity.Name) != "" {
			cards[entity.ProviderKey] = true
		}
	}
	for _, release := range snapshot.Releases {
		if !canonicalMatchingReleaseComplete(release) {
			return false
		}
		for _, track := range release.Tracks {
			if !cards[track.RecordingProviderKey] || strings.TrimSpace(track.RecordingTitle) == "" {
				return false
			}
		}
	}
	return true
}

// IsStoredRecording reports whether the projection proves an independent recording card.
func (entity MatchingProjectionEntity) IsStoredRecording() bool {
	return entity.Kind == "recording" && storedRecordingMarker(entity.FieldEvidence)
}

// IsDirectRecording reports whether a stored projection proves a direct lookup.
func (entity MatchingProjectionEntity) IsDirectRecording() bool {
	return entity.Kind == "recording" && storedRecordingSource(entity.FieldEvidence) == DirectRecordingLookupEvidence
}

// Use exact keys at both levels. Struct decoding would also accept case variants.
func directRecordingMarker(fieldEvidence json.RawMessage) map[string]json.RawMessage {
	evidence, _ := matchingRawObject(fieldEvidence)
	marker, _ := matchingRawObject(evidence[DirectRecordingLookupEvidence])
	if string(marker["authority"]) != "3" {
		return nil
	}
	return marker
}

func storedRecordingMarker(fieldEvidence json.RawMessage) bool {
	return storedRecordingSource(fieldEvidence) != ""
}

func storedRecordingSource(fieldEvidence json.RawMessage) string {
	evidence, _ := matchingRawObject(fieldEvidence)
	if marker, _ := matchingRawObject(evidence[DirectRecordingLookupEvidence]); validStoredRecordingMarker(marker) {
		return DirectRecordingLookupEvidence
	}
	if marker, _ := matchingRawObject(evidence[RecordingBrowseEvidence]); validStoredRecordingMarker(marker) && validRecordingBrowse(marker["browse"]) {
		return RecordingBrowseEvidence
	}
	return ""
}

func validStoredRecordingMarker(marker map[string]json.RawMessage) bool {
	var order int64
	return string(marker["authority"]) == "3" && json.Unmarshal(marker["fetch_order"], &order) == nil && order > 0
}

func validRecordingBrowse(raw json.RawMessage) bool {
	page, _ := matchingRawObject(raw)
	var releaseID string
	if json.Unmarshal(page["release_id"], &releaseID) != nil || !validCanonicalID(releaseID) {
		return false
	}
	// Missing and null coordinates must not decode as the first item.
	offset, index := int64(-1), int64(-1)
	var count int64
	return json.Unmarshal(page["offset"], &offset) == nil && offset >= 0 &&
		json.Unmarshal(page["index"], &index) == nil && index >= 0 && index < 100 &&
		json.Unmarshal(page["count"], &count) == nil && count > offset && index < count-offset
}

func matchingHasEmbeddedRecording(raw json.RawMessage) bool {
	return len(raw) != 0 && string(raw) != "null"
}

type matchingNormalizedTrackRecord struct {
	RecordingProviderKey string
	Title                string
	LengthMS             *int64
	ArtistCredit         *json.RawMessage
	Recording            json.RawMessage
}

type matchingTrackIndex map[string]matchingNormalizedTrackRecord

func matchingNormalizedTracks(fields json.RawMessage) matchingTrackIndex {
	tracks := make(matchingTrackIndex)
	var release struct {
		Tracks []struct {
			Medium               int              `json:"medium"`
			Position             int              `json:"position"`
			RecordingProviderKey string           `json:"recording_provider_key"`
			Title                string           `json:"title"`
			LengthMS             *int64           `json:"length"`
			ArtistCredit         *json.RawMessage `json:"artist-credit"`
			Recording            json.RawMessage  `json:"recording"`
		} `json:"normalized_tracks"`
	}
	if json.Unmarshal(fields, &release) != nil {
		return tracks
	}
	for _, track := range release.Tracks {
		key := frozenMaterializationCoordinate(track.Medium, track.Position)
		if _, exists := tracks[key]; exists {
			continue
		}
		tracks[key] = matchingNormalizedTrackRecord{
			RecordingProviderKey: track.RecordingProviderKey, Title: track.Title,
			LengthMS: track.LengthMS, ArtistCredit: track.ArtistCredit, Recording: track.Recording,
		}
	}
	return tracks
}

func matchingRawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, false
	}
	return value, true
}

func matchingScoringCredits(raw json.RawMessage, names map[string]string) []domain.ArtistCredit {
	var values []struct {
		Name, JoinPhrase string
		Artist           struct{ ID, Name string }
	}
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	credits := make([]domain.ArtistCredit, 0, len(values))
	for _, v := range values {
		name := v.Artist.Name
		if name == "" {
			name = names[strings.ToLower(v.Artist.ID)]
		}
		credits = append(credits, domain.ArtistCredit{Name: v.Name, EmbeddedName: name, JoinPhrase: v.JoinPhrase})
	}
	return credits
}

// Only independent cards can supply shared recording values. Embedded values
// are position-specific and may supply missing evidence on that track.
func applyMatchingTrackProjections(releases []catalogdb.MatchingRelease, entities []MatchingProjectionEntity) {
	applyProjectedTracks(releases, entities, storedMatchingRecordings(entities))
}

func storedMatchingRecordings(entities []MatchingProjectionEntity) map[string]MatchingProjectionEntity {
	recordings := make(map[string]MatchingProjectionEntity)
	for _, entity := range entities {
		if entity.IsStoredRecording() {
			recordings[entity.ProviderKey] = entity
		}
	}
	return recordings
}

func applyProjectedTracks(
	releases []catalogdb.MatchingRelease,
	entities []MatchingProjectionEntity,
	recordingProjections map[string]MatchingProjectionEntity,
) []matchingTrackIndex {
	sourceArtistNames := make(map[string]string)
	for _, entity := range entities {
		if entity.Kind == "artist" {
			sourceArtistNames[entity.ProviderKey] = entity.Name
		}
	}
	// Borrowed only for this projection and its materialization. A later
	// stage can have different accepted fields even for the same release.
	tracks := make([]matchingTrackIndex, len(releases))
	for releaseIndex := range releases {
		release := &releases[releaseIndex]
		normalizedTracks := matchingNormalizedTracks(release.Fields)
		tracks[releaseIndex] = normalizedTracks
		for trackIndex := range release.Tracks {
			track := &release.Tracks[trackIndex]
			normalized, hasNormalized := normalizedTracks[frozenMaterializationCoordinate(track.Medium, track.Position)]
			if hasNormalized && !strings.EqualFold(normalized.RecordingProviderKey, track.RecordingProviderKey) {
				hasNormalized = false
			}
			embedded := hasNormalized && matchingHasEmbeddedRecording(normalized.Recording)
			projection, hasProjection := recordingProjections[track.RecordingProviderKey]
			track.RecordingTitle, track.RecordingArtists, track.RecordingLengthMS = "", nil, nil
			track.ScoringCredits = nil
			directArtistsPresent := false
			if hasProjection {
				fields, _ := matchingRawObject(projection.Fields)
				track.RecordingTitle = projection.Name
				if track.RecordingTitle == "" {
					track.RecordingTitle = matchingJSONString(fields["title"])
				}
				track.RecordingArtists, directArtistsPresent = matchingArtistCreditNames(fields["artist-credit"], sourceArtistNames)
				track.RecordingLengthMS = matchingLengthFromFields(fields)
				if directArtistsPresent {
					track.ScoringCredits = matchingScoringCredits(fields["artist-credit"], sourceArtistNames)
				}
			}
			if !embedded {
				continue
			}
			fields, _ := matchingRawObject(normalized.Recording)
			track.TrackTitle = normalized.Title
			if track.TrackTitle == "" {
				track.TrackTitle = track.RecordingTitle
			}
			if track.TrackTitle == "" {
				track.TrackTitle = matchingJSONString(fields["title"])
			}
			if normalized.ArtistCredit != nil {
				track.ScoringCredits = matchingScoringCredits(*normalized.ArtistCredit, nil)
				artists, _ := matchingArtistCreditNames(*normalized.ArtistCredit, sourceArtistNames)
				if artists == nil {
					artists = []string{}
				}
				track.TrackArtists = &artists
			} else if directArtistsPresent {
				artists := track.RecordingArtists
				if artists == nil {
					artists = []string{}
				}
				track.TrackArtists = &artists
			} else if embeddedArtists, present := matchingArtistCreditNames(fields["artist-credit"], sourceArtistNames); present {
				track.TrackArtists = &embeddedArtists
				track.ScoringCredits = matchingScoringCredits(fields["artist-credit"], nil)
			} else {
				track.TrackArtists = nil
			}
			switch {
			case normalized.LengthMS != nil:
				track.TrackLengthMS = normalized.LengthMS
			case track.RecordingLengthMS != nil:
				track.TrackLengthMS = track.RecordingLengthMS
			default:
				track.TrackLengthMS = matchingLengthFromFields(fields)
			}
		}
	}
	return tracks
}

func artistKeysContains(keys []string, target string) bool {
	for _, key := range keys {
		if key == target {
			return true
		}
	}
	return false
}

// matchingArtistCreditNames decodes one artist-credit array. Presence is
// reported separately so an explicit empty array can suppress a fallback.
func matchingArtistCreditNames(raw json.RawMessage, sourceArtistNames map[string]string) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if string(raw) == "null" {
		return []string{}, true
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		return []string{}, true
	}
	credits := make([]map[string]json.RawMessage, 0, len(values))
	for _, value := range values {
		var credit map[string]json.RawMessage
		if json.Unmarshal(value, &credit) == nil {
			credits = append(credits, credit)
		}
	}
	return snapshotCreditNames(credits, func(artist map[string]json.RawMessage) string {
		return sourceArtistNames[strings.ToLower(matchingJSONString(artist["id"]))]
	}), true
}

func snapshotCreditNames(values []map[string]json.RawMessage, artistName func(map[string]json.RawMessage) string) []string {
	credits := make([]domain.ArtistCredit, len(values))
	for i, value := range values {
		credits[i].Name = matchingJSONString(value["name"])
		if credits[i].Name == "" {
			var artist map[string]json.RawMessage
			_ = json.Unmarshal(value["artist"], &artist)
			credits[i].EmbeddedName = artistName(artist)
		}
	}
	return matching.ArtistNames(credits)
}

// Distinguish missing credit evidence from an explicitly empty credit.
func matchingRecordingArtistNames(fields json.RawMessage, sourceArtistNames map[string]string) ([]string, bool) {
	var projection map[string]json.RawMessage
	if json.Unmarshal(fields, &projection) != nil {
		return nil, false
	}
	if credits, present := projection["artist-credit"]; present {
		return matchingArtistCreditNames(credits, sourceArtistNames)
	}
	return nil, false
}

func matchingRecordingArtistKeys(fields json.RawMessage) []string {
	var projection map[string]json.RawMessage
	if json.Unmarshal(fields, &projection) != nil {
		return nil
	}
	var credits []map[string]json.RawMessage
	if json.Unmarshal(projection["artist-credit"], &credits) == nil && len(credits) != 0 {
		keys := make([]string, 0, len(credits))
		for _, credit := range credits {
			var artist map[string]json.RawMessage
			if json.Unmarshal(credit["artist"], &artist) == nil {
				if key := matchingJSONString(artist["id"]); key != "" {
					keys = append(keys, strings.ToLower(key))
				}
			}
		}
		return keys
	}
	return nil
}

func matchingRecordingLength(fields json.RawMessage) *int64 {
	projection, _ := matchingRawObject(fields)
	return matchingLengthFromFields(projection)
}

func matchingLengthFromFields(projection map[string]json.RawMessage) *int64 {
	raw, ok := projection["length"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var value *int64
	if json.Unmarshal(raw, &value) != nil || value == nil || *value < 0 {
		return nil
	}
	return value
}

func matchingJSONString(value json.RawMessage) string {
	var result string
	_ = json.Unmarshal(value, &result)
	return result
}

func acceptedProjectionRevision(releases []catalogdb.MatchingRelease, entities []MatchingProjectionEntity, responses map[string]*ProviderCachedResponse) string {
	type responseRevision struct {
		Key           string  `json:"key"`
		Revision      *string `json:"revision"`
		PayloadSHA256 string  `json:"payload_sha256"`
	}
	keys := make([]string, 0, len(responses))
	for key := range responses {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	revisions := make([]responseRevision, 0, len(keys))
	for _, key := range keys {
		var revision *string
		var payloadDigest string
		if response := responses[key]; response != nil {
			revision = response.Revision
			payloadHash := sha256.Sum256(response.Payload)
			payloadDigest = hex.EncodeToString(payloadHash[:])
		}
		revisions = append(revisions, responseRevision{key, revision, payloadDigest})
	}
	encoded, _ := json.Marshal(struct {
		Releases  []catalogdb.MatchingRelease `json:"releases"`
		Entities  []MatchingProjectionEntity  `json:"entities"`
		Responses []responseRevision          `json:"responses"`
	}{releases, entities, revisions})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func mapKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func cachedMatchingSearchScores(payload json.RawMessage) (map[string]MatchingSearchScore, error) {
	result := make(map[string]MatchingSearchScore)
	if len(payload) == 0 {
		return result, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, fmt.Errorf("decode search envelope: %w", err)
	}
	for _, key := range []string{"releases", "recordings"} {
		rawItems, ok := envelope[key]
		if !ok || string(rawItems) == "null" {
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(rawItems, &items); err != nil {
			return nil, fmt.Errorf("decode %s search results: %w", key, err)
		}
		for _, rawItem := range items {
			var item struct {
				ID    string          `json:"id"`
				Score json.RawMessage `json:"score"`
			}
			if err := json.Unmarshal(rawItem, &item); err != nil {
				return nil, fmt.Errorf("decode %s search result: %w", key, err)
			}
			if item.ID == "" {
				continue
			}
			score := MatchingSearchScore{}
			if len(item.Score) != 0 && string(item.Score) != "null" {
				var value float64
				if err := json.Unmarshal(item.Score, &value); err != nil || value < 0 || value > 100 {
					return nil, fmt.Errorf("invalid MusicBrainz search score")
				}
				score = MatchingSearchScore{Value: value, Present: true}
			}
			result[item.ID] = score
		}
	}
	return result, nil
}

type matchingEntityRow struct {
	ID            uuid.UUID `bun:"id"`
	ProviderKey   string    `bun:"provider_key"`
	Name          string    `bun:"name"`
	Fields        []byte    `bun:"fields"`
	FieldEvidence []byte    `bun:"field_evidence"`
	RawSource     []byte    `bun:"raw_source"`
	Authority     int       `bun:"authority"`
	FetchOrder    int64     `bun:"fetch_order"`
	Complete      bool      `bun:"complete"`
}

type matchingCreditRow struct {
	ReleaseKey string `bun:"release_key"`
	Position   int    `bun:"position"`
	ArtistKey  string `bun:"artist_key"`
	Name       string `bun:"name"`
	JoinPhrase string `bun:"name_join_phrase"`
	Authority  int    `bun:"authority"`
	FetchOrder int64  `bun:"fetch_order"`
}

type matchingTrackRow struct {
	ReleaseKey      string    `bun:"release_key"`
	ID              uuid.UUID `bun:"id"`
	Medium          int       `bun:"medium"`
	Position        int       `bun:"position"`
	DisplayedNumber string    `bun:"displayed_number"`
	RecordingKey    string    `bun:"recording_key"`
	RecordingTitle  string    `bun:"recording_title"`
	Authority       int       `bun:"authority"`
	FetchOrder      int64     `bun:"fetch_order"`
}

func readMatchingReleases(ctx context.Context, tx bun.IDB, sourceID, providerID uuid.UUID, keys []string, releases *[]catalogdb.MatchingRelease) error {
	return readMatchingReleasesWithProfile(ctx, tx, sourceID, providerID, keys, releases, domain.ReleaseMatching())
}

func readMatchingReleasesWithProfile(
	ctx context.Context, tx bun.IDB, sourceID, providerID uuid.UUID,
	keys []string, releases *[]catalogdb.MatchingRelease, profile domain.ReleaseProfile,
) error {
	return readMatchingReleaseRows(ctx, tx, sourceID, providerID, keys, releases, profile, fullMatchingCards)
}

// Only the current fallback graph omits the release wire image and the
// recording's discovery list. Its witness binds the accepted layout and
// independent recording values, never these transport or search inputs.
type matchingCardProjection uint8

const (
	fullMatchingCards matchingCardProjection = iota
	fallbackScoringCards
)

func readMatchingReleaseRows(
	ctx context.Context, tx bun.IDB, sourceID, providerID uuid.UUID,
	keys []string, releases *[]catalogdb.MatchingRelease, profile domain.ReleaseProfile, projection matchingCardProjection,
) error {
	if err := profile.ValidateGraph(); err != nil {
		return err
	}
	// Group is embedded in the accepted release fields.
	entities := make([]matchingEntityRow, 0, len(keys))
	wire := "e.raw_source, "
	if projection == fallbackScoringCards {
		wire = ""
	}
	if err := tx.NewRaw(`SELECT r.id, e.provider_key, e.name, e.fields, e.field_evidence, `+wire+`e.authority, e.fetch_order, e.complete
		FROM provider_source_entity e
		JOIN provider_release r ON r.provider_id=e.provider_id AND r.provider_key=e.provider_key
		WHERE e.provider_source_id=? AND e.provider_id=? AND e.entity_kind='release' AND e.provider_key IN (?)
		ORDER BY e.provider_key`, sourceID, providerID, bun.List(keys)).Scan(ctx, &entities); err != nil {
		return err
	}
	byKey := make(map[string]int, len(entities))
	for _, row := range entities {
		release := catalogdb.MatchingRelease{ID: row.ID, ProviderKey: row.ProviderKey, Name: row.Name, Fields: append(json.RawMessage(nil), row.Fields...), RawSource: append(json.RawMessage(nil), row.RawSource...), Authority: row.Authority, FetchOrder: row.FetchOrder, Complete: row.Complete, FieldEvidence: make(map[string]catalogdb.FieldEvidence)}
		if err := json.Unmarshal(row.FieldEvidence, &release.FieldEvidence); err != nil {
			return err
		}
		release.Name = release.FullTitle()
		*releases = append(*releases, release)
		byKey[row.ProviderKey] = len(*releases) - 1
	}
	if len(byKey) == 0 || (profile.Credits == domain.Raise && profile.Tracks == domain.Raise) {
		return nil
	}
	requested := make([]string, 0, len(byKey))
	for key := range byKey {
		requested = append(requested, key)
	}
	sort.Strings(requested)
	if profile.Credits == domain.SelectIn {
		credits := make([]matchingCreditRow, 0)
		if err := tx.NewRaw(`SELECT r.provider_key AS release_key, c.position, a.provider_key AS artist_key,
		COALESCE(NULLIF(c.name, ''), NULLIF(ae.name, ''), ae.fields->>'name', '') AS name,
		c.name_join_phrase, c.authority, c.fetch_order
		FROM provider_source_release_artist_credit c
		JOIN provider_release r ON r.id=c.release_id AND r.provider_id=c.provider_id
		JOIN provider_artist a ON a.id=c.artist_id AND a.provider_id=c.provider_id
		LEFT JOIN provider_source_entity ae ON ae.provider_source_id=c.provider_source_id AND ae.provider_id=c.provider_id AND ae.entity_kind='artist' AND ae.provider_key=a.provider_key
		JOIN provider_source_entity e ON e.provider_source_id=c.provider_source_id AND e.provider_id=c.provider_id AND e.entity_kind='release' AND e.provider_key=r.provider_key
		WHERE c.provider_source_id=? AND c.provider_id=? AND c.present=true AND r.provider_key IN (?) AND COALESCE((e.field_evidence->'__credits'->>'authority')::integer, -1)=c.authority
		AND COALESCE((e.field_evidence->'__credits'->>'fetch_order')::bigint, -1)=c.fetch_order
		ORDER BY r.provider_key, c.position`, sourceID, providerID, bun.List(requested)).Scan(ctx, &credits); err != nil {
			return err
		}
		for _, row := range credits {
			index := byKey[row.ReleaseKey]
			(*releases)[index].Credits = append((*releases)[index].Credits, catalogdb.MatchingReleaseCredit{Position: row.Position, ArtistProviderKey: row.ArtistKey, Name: row.Name, NameJoinPhrase: row.JoinPhrase, Authority: row.Authority, FetchOrder: row.FetchOrder})
		}
	}
	if profile.Tracks == domain.Raise {
		return nil
	}
	recordingColumns, recordingJoins := "", ""
	if profile.Recording == domain.Joined {
		recordingColumns = `COALESCE(NULLIF(re.name, ''), re.fields->>'title', '') AS recording_title,`
		recordingJoins = `LEFT JOIN provider_source_entity re ON re.provider_source_id=t.provider_source_id
		  AND re.provider_id=t.provider_id AND re.entity_kind='recording' AND re.provider_key=rec.provider_key`
	}
	tracks := make([]matchingTrackRow, 0)
	if err := tx.NewRaw(`SELECT r.provider_key AS release_key, t.track_id AS id, t.medium, t.position, t.displayed_number,
		rec.provider_key AS recording_key, `+recordingColumns+` t.authority, t.fetch_order
		FROM provider_source_release_track t
		JOIN provider_release r ON r.id=t.release_id AND r.provider_id=t.provider_id
		JOIN provider_recording rec ON rec.id=t.recording_id AND rec.provider_id=t.provider_id
		`+recordingJoins+`
		JOIN provider_source_entity e ON e.provider_source_id=? AND e.provider_id=t.provider_id AND e.entity_kind='release' AND e.provider_key=r.provider_key
		WHERE t.provider_source_id=? AND t.provider_id=? AND t.present=true AND r.provider_key IN (?) AND COALESCE((e.field_evidence->'__tracks'->>'authority')::integer, -1)=t.authority
		AND COALESCE((e.field_evidence->'__tracks'->>'fetch_order')::bigint, -1)=t.fetch_order
		ORDER BY r.provider_key, t.medium, t.position, t.track_id`, sourceID, sourceID, providerID, bun.List(requested)).Scan(ctx, &tracks); err != nil {
		return err
	}
	// Rows are ordered by release. Decode each layout once for the entire track batch.
	var lengths map[matchingLengthKey]*int64
	previous := -1
	for _, row := range tracks {
		index := byKey[row.ReleaseKey]
		release := &(*releases)[index]
		if index != previous {
			lengths = matchingTrackLengths(release.Fields)
			previous = index
		}
		length := lengths[matchingLengthKey{row.Medium, row.Position, strings.ToLower(row.RecordingKey)}]
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: row.ID, Medium: row.Medium, Position: row.Position, DisplayedNumber: row.DisplayedNumber,
			RecordingProviderKey: row.RecordingKey, RecordingTitle: row.RecordingTitle,
			ReleaseLengthMS: length,
			Authority:       row.Authority, FetchOrder: row.FetchOrder,
		})
	}
	return nil
}

func matchingReleaseTrackLength(fields json.RawMessage, medium, position int, recordingKey string) *int64 {
	return matchingTrackLengths(fields)[matchingLengthKey{medium, position, strings.ToLower(recordingKey)}]
}

type matchingLengthKey struct {
	medium, position int
	recordingKey     string
}

func matchingTrackLengths(fields json.RawMessage) map[matchingLengthKey]*int64 {
	var release struct {
		Tracks []struct {
			Medium               int             `json:"medium"`
			Position             int             `json:"position"`
			RecordingProviderKey string          `json:"recording_provider_key"`
			Length               json.RawMessage `json:"length"`
		} `json:"normalized_tracks"`
	}
	if json.Unmarshal(fields, &release) != nil {
		return nil
	}
	lengths := make(map[matchingLengthKey]*int64, len(release.Tracks))
	for _, track := range release.Tracks {
		slot := matchingLengthKey{track.Medium, track.Position, strings.ToLower(track.RecordingProviderKey)}
		if _, exists := lengths[slot]; exists {
			continue
		}
		var length *int64
		if len(track.Length) == 0 || json.Unmarshal(track.Length, &length) != nil || length == nil || *length < 0 {
			length = nil
		}
		lengths[slot] = length
	}
	return lengths
}
