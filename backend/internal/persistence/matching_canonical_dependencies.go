package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

const MatchingCanonicalDependenciesSchemaVersion = 1

var ErrMatchingCanonicalDependenciesStale = errors.New("matching canonical dependencies are stale")

// isMatchingCanonicalValidationContention distinguishes a lost validation CAS
// from an observed change to a dependency. Existing callers can still treat
// both as stale, but acquisition can recheck the same receipts in a fresh transaction.
func isMatchingCanonicalValidationContention(err error) bool {
	return errors.Is(err, ErrMatchingCanonicalDependenciesStale) && errors.Is(err, errMusicBrainzMergeStale)
}

type MatchingCanonicalScope struct {
	ProviderSourceID      uuid.UUID `json:"provider_source_id"`
	ConfigurationIdentity string    `json:"configuration_identity"`
}
type MatchingCanonicalKey struct {
	Kind string `json:"kind"`
	MBID string `json:"mbid"`
}

// Absent represents an optional artist or recording without a versioned direct
// lookup. Mandatory entities must instead be reported missing by the reader.
// Reverse dependency indexes must store a NULL revision for absent references.
type MatchingCanonicalEntityRef struct {
	Kind            string `json:"kind"`
	MBID            string `json:"mbid"`
	ContentRevision int64  `json:"content_revision"`
	Absent          bool   `json:"absent,omitempty"`
}
type MatchingCanonicalDiscographyRef struct {
	ArtistMBID      string `json:"artist_mbid"`
	ContentRevision int64  `json:"content_revision"`
}
type MatchingCanonicalDependencies struct {
	SchemaVersion int                               `json:"schema_version"`
	Scope         MatchingCanonicalScope            `json:"scope"`
	Entities      []MatchingCanonicalEntityRef      `json:"entities"`
	Discographies []MatchingCanonicalDiscographyRef `json:"discographies"`
}
type MatchingCanonicalEntity struct {
	Ref    MatchingCanonicalEntityRef
	Name   string
	Fields json.RawMessage
}
type MatchingCanonicalData struct {
	Dependencies         MatchingCanonicalDependencies
	Entities             []MatchingCanonicalEntity
	Discographies        []ArtistDiscographySnapshot
	Missing              []MatchingCanonicalKey
	MissingDiscographies []string
}

func validCanonicalID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}
func validCanonicalKey(key MatchingCanonicalKey) bool {
	return (key.Kind == "artist" || key.Kind == "release" || key.Kind == "recording") && validCanonicalID(key.MBID)
}
func validCanonicalScope(scope MatchingCanonicalScope) bool {
	return scope.ProviderSourceID != uuid.Nil && scope.ConfigurationIdentity != ""
}
func canonicalKeyLess(a, b MatchingCanonicalKey) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.MBID < b.MBID
}

// canonicalMatchingDirectFields keeps only fields proven to originate in a
// direct lookup. Empty arrays remain present; absent fields remain unknown.
func canonicalMatchingDirectFields(kind, name string, fieldsJSON, evidenceJSON []byte, complete bool) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	var evidence map[string]catalogdb.FieldEvidence
	if err := json.Unmarshal(fieldsJSON, &fields); err != nil {
		return nil, false, fmt.Errorf("decode canonical fields: %w", err)
	}
	if err := json.Unmarshal(evidenceJSON, &evidence); err != nil {
		return nil, false, fmt.Errorf("decode canonical field evidence: %w", err)
	}
	direct := func(field string) bool {
		item := evidence[field]
		return item.Authority == 3 && item.FetchOrder > 0
	}
	for field := range fields {
		if field == "score" || strings.HasPrefix(field, "__") || !direct(field) {
			delete(fields, field)
		}
	}
	nameField := "title"
	if kind == "artist" {
		nameField = "name"
	}
	var title string
	if !direct("name") || name == "" || json.Unmarshal(fields[nameField], &title) != nil || title == "" {
		return nil, false, nil
	}
	if kind == "release" {
		track := evidence["__tracks"]
		if !complete || !direct("__tracks") || !direct("media") || !direct("normalized_tracks") ||
			track.FetchOrder != evidence["media"].FetchOrder || track.FetchOrder != evidence["normalized_tracks"].FetchOrder ||
			!providerJSONArray(fields["media"]) || !providerJSONArray(fields["normalized_tracks"]) {
			return nil, false, nil
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, false, fmt.Errorf("encode canonical fields: %w", err)
	}
	return encoded, true, nil
}

// ReadCanonicalMatchingData reads values and revisions from one database snapshot.
// Missing and legacy unversioned rows are reported rather than silently reused.
func (repository *ProviderCacheRepository) ReadCanonicalMatchingData(ctx context.Context, scope MatchingCanonicalScope, keys []MatchingCanonicalKey, artists []string) (MatchingCanonicalData, error) {
	if !validCanonicalScope(scope) {
		return MatchingCanonicalData{}, errors.New("matching canonical data: invalid scope")
	}
	keySet := make(map[MatchingCanonicalKey]struct{}, len(keys))
	for _, key := range keys {
		if !validCanonicalKey(key) {
			return MatchingCanonicalData{}, errors.New("matching canonical data: invalid entity key")
		}
		keySet[key] = struct{}{}
	}
	keys = make([]MatchingCanonicalKey, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return canonicalKeyLess(keys[i], keys[j]) })
	artistSet := make(map[string]struct{}, len(artists))
	for _, artist := range artists {
		if !validCanonicalID(artist) {
			return MatchingCanonicalData{}, errors.New("matching canonical data: invalid artist key")
		}
		artistSet[artist] = struct{}{}
	}
	artists = make([]string, 0, len(artistSet))
	for artist := range artistSet {
		artists = append(artists, artist)
	}
	sort.Strings(artists)
	result := MatchingCanonicalData{Dependencies: MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion, Scope: scope, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}, Entities: []MatchingCanonicalEntity{}, Discographies: []ArtistDiscographySnapshot{}, Missing: []MatchingCanonicalKey{}, MissingDiscographies: []string{}}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var valid bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_source s JOIN provider p ON p.id=s.provider_id JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity WHERE s.id=? AND s.configuration_identity=? AND p.code='musicbrainz')`, scope.ProviderSourceID, scope.ConfigurationIdentity).Scan(ctx, &valid); err != nil {
			return fmt.Errorf("read matching canonical scope: %w", err)
		}
		entities := make(map[MatchingCanonicalKey]MatchingCanonicalEntity, len(keys))
		if valid {
			for start := 0; start < len(keys); {
				end := start + 1
				for end < len(keys) && keys[end].Kind == keys[start].Kind {
					end++
				}
				ids := make([]string, 0, end-start)
				for _, key := range keys[start:end] {
					ids = append(ids, key.MBID)
				}
				var rows []struct {
					ProviderKey     string `bun:"provider_key"`
					Name            string `bun:"name"`
					Fields          []byte `bun:"fields"`
					Evidence        []byte `bun:"field_evidence"`
					Complete        bool   `bun:"complete"`
					ContentRevision int64  `bun:"content_revision"`
				}
				if err := tx.NewRaw(`SELECT provider_key,name,fields,field_evidence,complete,content_revision FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key IN (?) AND content_revision>0`, scope.ProviderSourceID, keys[start].Kind, bun.List(ids)).Scan(ctx, &rows); err != nil {
					return fmt.Errorf("read matching canonical entities: %w", err)
				}
				for _, row := range rows {
					key := MatchingCanonicalKey{Kind: keys[start].Kind, MBID: row.ProviderKey}
					fields, usable, err := canonicalMatchingDirectFields(key.Kind, row.Name, row.Fields, row.Evidence, row.Complete)
					if err != nil {
						return err
					}
					if usable {
						entities[key] = MatchingCanonicalEntity{Ref: MatchingCanonicalEntityRef{Kind: key.Kind, MBID: key.MBID, ContentRevision: row.ContentRevision}, Name: row.Name, Fields: fields}
					}
				}
				start = end
			}
		}
		for _, key := range keys {
			entity, ok := entities[key]
			if !ok {
				result.Missing = append(result.Missing, key)
			} else {
				result.Entities = append(result.Entities, entity)
				result.Dependencies.Entities = append(result.Dependencies.Entities, entity.Ref)
			}
		}
		discographies := make(map[string]ArtistDiscographySnapshot, len(artists))
		if valid && len(artists) > 0 {
			var rows []struct {
				ArtistMBID      string    `bun:"artist_mbid"`
				ReleaseKeys     []byte    `bun:"release_mbids"`
				ReleaseHints    []byte    `bun:"release_hints"`
				ContentRevision int64     `bun:"content_revision"`
				LastVerifiedAt  time.Time `bun:"last_verified_at"`
			}
			if err := tx.NewRaw(`SELECT d.artist_mbid::text AS artist_mbid,d.release_mbids,d.release_hints,d.content_revision,d.last_verified_at FROM provider_artist_discography d JOIN provider_source s ON s.id=d.provider_source_id AND s.provider_id=d.provider_id WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid IN (?) AND d.content_revision>0 AND d.release_mbids IS NOT NULL AND d.release_hints IS NOT NULL AND d.last_verified_at IS NOT NULL`, scope.ProviderSourceID, scope.ConfigurationIdentity, bun.List(artists)).Scan(ctx, &rows); err != nil {
				return fmt.Errorf("read matching canonical discographies: %w", err)
			}
			for _, row := range rows {
				snapshot := ArtistDiscographySnapshot{Key: ArtistDiscographyKey{ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity, ArtistMBID: row.ArtistMBID}, ContentRevision: row.ContentRevision, LastVerifiedAt: row.LastVerifiedAt}
				if err := json.Unmarshal(row.ReleaseKeys, &snapshot.ReleaseKeys); err != nil || snapshot.ReleaseKeys == nil {
					return errors.New("artist discography: invalid snapshot")
				}
				if err := json.Unmarshal(row.ReleaseHints, &snapshot.ReleaseHints); err != nil || snapshot.ReleaseHints == nil || len(snapshot.ReleaseHints) != len(snapshot.ReleaseKeys) {
					return errors.New("artist discography: invalid snapshot hints")
				}
				for i := range snapshot.ReleaseKeys {
					if snapshot.ReleaseHints[i].ReleaseID != snapshot.ReleaseKeys[i] {
						return errors.New("artist discography: snapshot hints do not match membership")
					}
				}
				discographies[row.ArtistMBID] = snapshot
			}
		}
		for _, artist := range artists {
			snapshot, ok := discographies[artist]
			if !ok {
				result.MissingDiscographies = append(result.MissingDiscographies, artist)
			} else {
				result.Discographies = append(result.Discographies, snapshot)
				result.Dependencies.Discographies = append(result.Dependencies.Discographies, MatchingCanonicalDiscographyRef{ArtistMBID: artist, ContentRevision: snapshot.ContentRevision})
			}
		}
		return nil
	})
	if err != nil {
		return MatchingCanonicalData{}, err
	}
	return result, nil
}

func canonicalDependenciesValid(deps MatchingCanonicalDependencies) bool {
	if deps.SchemaVersion != MatchingCanonicalDependenciesSchemaVersion || !validCanonicalScope(deps.Scope) || deps.Entities == nil || deps.Discographies == nil {
		return false
	}
	for i, ref := range deps.Entities {
		key := MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}
		if !validCanonicalKey(key) ||
			(ref.Absent && (ref.ContentRevision != 0 || ref.Kind == "release")) ||
			(!ref.Absent && ref.ContentRevision <= 0) {
			return false
		}
		if i > 0 {
			prev := deps.Entities[i-1]
			if !canonicalKeyLess(MatchingCanonicalKey{Kind: prev.Kind, MBID: prev.MBID}, key) {
				return false
			}
		}
	}
	for i, ref := range deps.Discographies {
		if !validCanonicalID(ref.ArtistMBID) || ref.ContentRevision <= 0 || (i > 0 && deps.Discographies[i-1].ArtistMBID >= ref.ArtistMBID) {
			return false
		}
	}
	return true
}

// MergeMatchingCanonicalDependencies combines observations without concealing
// a change between snapshots. Missing arrays are not an empty observation.
func MergeMatchingCanonicalDependencies(sets ...MatchingCanonicalDependencies) (MatchingCanonicalDependencies, error) {
	if len(sets) == 0 {
		return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
	}
	result := MatchingCanonicalDependencies{
		SchemaVersion: sets[0].SchemaVersion,
		Scope:         sets[0].Scope,
		Entities:      []MatchingCanonicalEntityRef{},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	entities := make(map[MatchingCanonicalKey]MatchingCanonicalEntityRef)
	discographies := make(map[string]MatchingCanonicalDiscographyRef)
	for _, set := range sets {
		if set.SchemaVersion != MatchingCanonicalDependenciesSchemaVersion || !validCanonicalScope(set.Scope) ||
			set.Scope != result.Scope || set.SchemaVersion != result.SchemaVersion || set.Entities == nil || set.Discographies == nil {
			return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
		}
		for _, ref := range set.Entities {
			key := MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}
			if !validCanonicalKey(key) || (ref.Absent && (ref.ContentRevision != 0 || ref.Kind == "release")) ||
				(!ref.Absent && ref.ContentRevision <= 0) {
				return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
			}
			if previous, ok := entities[key]; ok && previous != ref {
				return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
			}
			entities[key] = ref
		}
		for _, ref := range set.Discographies {
			if !validCanonicalID(ref.ArtistMBID) || ref.ContentRevision <= 0 {
				return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
			}
			if previous, ok := discographies[ref.ArtistMBID]; ok && previous != ref {
				return MatchingCanonicalDependencies{}, ErrMatchingCanonicalDependenciesStale
			}
			discographies[ref.ArtistMBID] = ref
		}
	}
	for _, ref := range entities {
		result.Entities = append(result.Entities, ref)
	}
	sort.Slice(result.Entities, func(i, j int) bool {
		a, b := result.Entities[i], result.Entities[j]
		return canonicalKeyLess(MatchingCanonicalKey{Kind: a.Kind, MBID: a.MBID}, MatchingCanonicalKey{Kind: b.Kind, MBID: b.MBID})
	})
	for _, ref := range discographies {
		result.Discographies = append(result.Discographies, ref)
	}
	sort.Slice(result.Discographies, func(i, j int) bool {
		return result.Discographies[i].ArtistMBID < result.Discographies[j].ArtistMBID
	})
	return result, nil
}

// CheckRecoveryDependencies validates discovery revisions without requiring
// full direct lookups for candidates outside the shortlist. Settlement still
// repeats the validation in the transaction that changes the assignment.
func (repository *ProviderCacheRepository) CheckRecoveryDependencies(ctx context.Context, deps MatchingCanonicalDependencies) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return validateMatchingCanonicalDependenciesTx(ctx, tx, deps)
	})
}

// validateMatchingCanonicalDependenciesTx holds the same configuration and source
// fences as provider writes until the caller's transaction finishes.
func validateMatchingCanonicalDependenciesTx(ctx context.Context, tx bun.Tx, deps MatchingCanonicalDependencies) error {
	if !canonicalDependenciesValid(deps) {
		return ErrMatchingCanonicalDependenciesStale
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return fmt.Errorf("lock matching canonical configuration: %w", err)
	}
	var identity string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMatchingCanonicalDependenciesStale
	}
	if err != nil {
		return fmt.Errorf("read matching canonical configuration: %w", err)
	}
	if identity != deps.Scope.ConfigurationIdentity {
		return ErrMatchingCanonicalDependenciesStale
	}
	var sourceIdentity, code string
	var providerID uuid.UUID
	err = tx.NewRaw(`SELECT s.configuration_identity,p.code,p.id FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR SHARE OF s`, deps.Scope.ProviderSourceID).Scan(ctx, &sourceIdentity, &code, &providerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMatchingCanonicalDependenciesStale
	}
	if err != nil {
		return fmt.Errorf("lock matching canonical source: %w", err)
	}
	if sourceIdentity != identity || code != "musicbrainz" {
		return ErrMatchingCanonicalDependenciesStale
	}
	graph := musicBrainzGraphCapture{providerID: providerID}
	evidence := musicBrainzGraphCapture{sourceID: deps.Scope.ProviderSourceID}
	keys := make(map[string][]string)
	for _, ref := range deps.Entities {
		keys[ref.Kind] = append(keys[ref.Kind], ref.MBID)
	}
	for _, ref := range deps.Discographies {
		keys["artist"] = append(keys["artist"], ref.ArtistMBID)
	}
	for kind, ids := range keys {
		if err := graph.observe(ctx, tx, kind, ids...); err != nil {
			return err
		}
		if err := evidence.observe(ctx, tx, kind, ids...); err != nil {
			return err
		}
	}
	for start := 0; start < len(deps.Entities); {
		end := start + 1
		for end < len(deps.Entities) && deps.Entities[end].Kind == deps.Entities[start].Kind {
			end++
		}
		ids := make([]string, 0, end-start)
		for _, ref := range deps.Entities[start:end] {
			ids = append(ids, ref.MBID)
		}
		var rows []struct {
			Key      string        `bun:"provider_key"`
			Revision sql.NullInt64 `bun:"content_revision"`
		}
		if err := tx.NewRaw(`SELECT provider_key,content_revision FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key IN (?) ORDER BY provider_key`, deps.Scope.ProviderSourceID, deps.Entities[start].Kind, bun.List(ids)).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("read matching canonical entities: %w", err)
		}
		revisions := make(map[string]sql.NullInt64, len(rows))
		for _, row := range rows {
			revisions[row.Key] = row.Revision
		}
		for _, ref := range deps.Entities[start:end] {
			var aliased bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid::text=?)
				OR (?='release' AND EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
					AND previous.provider_id=? AND previous.provider_key=?))`,
				providerID, ref.Kind, ref.MBID, ref.Kind, providerID, ref.MBID).Scan(ctx, &aliased); err != nil {
				return fmt.Errorf("check matching canonical identity: %w", err)
			}
			if aliased {
				return ErrMatchingCanonicalDependenciesStale
			}
			revision, found := revisions[ref.MBID]
			if ref.Absent {
				if found && revision.Valid {
					return ErrMatchingCanonicalDependenciesStale
				}
			} else if !found || !revision.Valid || revision.Int64 != ref.ContentRevision {
				return ErrMatchingCanonicalDependenciesStale
			}
		}
		start = end
	}
	if len(deps.Discographies) > 0 {
		ids := make([]string, 0, len(deps.Discographies))
		for _, ref := range deps.Discographies {
			ids = append(ids, ref.ArtistMBID)
		}
		var rows []struct {
			ArtistMBID string        `bun:"artist_mbid"`
			Revision   sql.NullInt64 `bun:"content_revision"`
			Complete   bool          `bun:"complete"`
		}
		if err := tx.NewRaw(`SELECT artist_mbid::text AS artist_mbid,content_revision,release_mbids IS NOT NULL AND release_hints IS NOT NULL AND last_verified_at IS NOT NULL AS complete FROM provider_artist_discography WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid IN (?) ORDER BY artist_mbid FOR SHARE`, deps.Scope.ProviderSourceID, identity, bun.List(ids)).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("lock matching canonical discographies: %w", err)
		}
		revisions := make(map[string]sql.NullInt64, len(rows))
		for _, row := range rows {
			if row.Complete {
				revisions[row.ArtistMBID] = row.Revision
			}
		}
		for _, ref := range deps.Discographies {
			var aliased bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid::text=?)`, providerID, ref.ArtistMBID).Scan(ctx, &aliased); err != nil {
				return fmt.Errorf("check matching canonical discography alias: %w", err)
			}
			if aliased {
				return ErrMatchingCanonicalDependenciesStale
			}
			revision, found := revisions[ref.ArtistMBID]
			if !found || !revision.Valid || revision.Int64 != ref.ContentRevision {
				return ErrMatchingCanonicalDependenciesStale
			}
		}
	}
	for _, proof := range []*musicBrainzGraphCapture{&graph, &evidence} {
		if err := proof.advance(ctx, tx); err != nil {
			if errors.Is(err, errMusicBrainzMergeStale) {
				return errors.Join(ErrMatchingCanonicalDependenciesStale, err)
			}
			return err
		}
	}
	return nil
}
