package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationProviderTagContext is a bounded factual snapshot of the accepted
// MusicBrainz release/position projection and its local owners. It deliberately
// contains no source inventory or optional-asset lookup results.
type PublicationProviderTagContext struct {
	Source         ProviderSource                 `json:"source"`
	Release        catalogdb.MatchingRelease      `json:"release"`
	Position       catalogdb.MatchingReleaseTrack `json:"position"`
	Recording      *MatchingProjectionEntity      `json:"recording,omitempty"`
	ArtistEntities []MatchingProjectionEntity     `json:"artist_entities"`
	ReleaseOwner   PublicationProviderTagOwner    `json:"release_owner"`
	PositionOwner  PublicationProviderTagEdge     `json:"position_owner"`
	TrackOwner     PublicationProviderTagOwner    `json:"track_owner"`
	RecordingOwner PublicationProviderTagOwner    `json:"recording_owner"`
	RecordingBound bool                           `json:"recording_bound"`
	ArtistFacts    []PublicationProviderTagArtist `json:"artist_facts"`
	GenreArtists   []FirstPublicationGenreArtist  `json:"genre_artists"`
	Digest         string                         `json:"digest"`
	// Guards retain owner identities and RecordingBound. Only the full digest
	// includes mutable binding methods and origins for matching and manual writes.
	ProjectionDigest string `json:"-"`
	// Supplied by the caller from the fenced CURRENT audio facts, not from
	// MusicBrainz or output settings. It only controls tag representation.
	OutputContainer publication.AudioContainer `json:"-"`
}

// RefreshGenreArtistDigest fences only the artist owners used by a GENRE patch.
func (snapshot PublicationProviderTagContext) RefreshGenreArtistDigest(patch map[string][]string) (string, error) {
	if _, ok := patch["GENRE"]; !ok {
		return "", nil
	}
	snapshot = snapshot.forGenres()
	fields, err := decodeFrozenObject(snapshot.Release.Fields)
	if err != nil {
		return "", err
	}
	_, _, artistScope, err := resolvePublicationTagGenres(snapshot, fields)
	if err != nil || !artistScope {
		return "", err
	}
	keys, err := acceptedRecordingArtistKeys(snapshot)
	if err != nil {
		return "", err
	}
	revisions := make(map[string]int64)
	for _, artist := range snapshot.GenreArtists {
		field := artist.Metadata.Desired["genre"]
		if artist.MBID != nil && slices.Contains(keys, *artist.MBID) ||
			field.State == librarymetadata.StateValue || field.State == librarymetadata.StateExplicitEmpty {
			revisions[artist.ArtistID.String()] = artist.MetadataRevision
		}
	}
	digest := sha256.Sum256(mustPublicationJSON(revisions))
	return hex.EncodeToString(digest[:]), nil
}

// PublicationProviderTagArtist freezes local artist metadata revisions for the
// provider artist entities used by this publication projection.
type PublicationProviderTagArtist struct {
	ProviderKey      string          `json:"provider_key"`
	Name             string          `json:"name"`
	ProviderMetadata json.RawMessage `json:"provider_metadata"`
	Metadata         json.RawMessage `json:"metadata"`
	MetadataRevision int64           `json:"metadata_revision"`
}

// PublicationProviderTagEdge captures the local release-track relationship and
// its position-scoped metadata authority.
type PublicationProviderTagEdge struct {
	TrackID         uuid.UUID                   `json:"track_id"`
	RecordingID     *uuid.UUID                  `json:"recording_id,omitempty"`
	Medium          int                         `json:"medium"`
	Position        int                         `json:"position"`
	DisplayedNumber string                      `json:"displayed_number"`
	Owner           PublicationProviderTagOwner `json:"owner"`
}

// PublicationProviderTagOwner preserves local authority state without deciding
// whether a manual field value or override protects a provider update.
type PublicationProviderTagOwner struct {
	ID                    uuid.UUID       `json:"id"`
	Title                 string          `json:"title,omitempty"`
	Metadata              json.RawMessage `json:"metadata"`
	Revision              int64           `json:"revision"`
	ManualOverridePresent bool            `json:"manual_matching_override_present"`
	ManualOverride        json.RawMessage `json:"manual_matching_override,omitempty"`
	BindingMethod         string          `json:"binding_method,omitempty"`
	BindingDecisionOrigin *string         `json:"binding_decision_origin,omitempty"`
}

// ReadPublicationProviderTagContextForPosition reads the selected pair and its
// projection in one repeatable-read transaction.
func (repository *SetupManagerRepository) ReadPublicationProviderTagContextForPosition(ctx context.Context, releaseID, positionID uuid.UUID, endpoint, expectedIdentity string) (*PublicationProviderTagContext, error) {
	if releaseID == uuid.Nil || positionID == uuid.Nil || endpoint == "" || expectedIdentity == "" {
		return nil, fmt.Errorf("read publication provider tag context: required identity is missing")
	}
	var result *PublicationProviderTagContext
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return readPublicationProviderTagContextForPositionTx(ctx, tx, releaseID, positionID, endpoint, expectedIdentity, &result)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ReadRecheckProviderTags projects the proposed MusicBrainz binding even
// while Local remains selected. Only ApplyMatchingLocalRecheck can switch it.
func (repository *SetupManagerRepository) ReadRecheckProviderTags(ctx context.Context, releaseID, positionID uuid.UUID, endpoint, identity string) (*PublicationProviderTagContext, error) {
	var result *PublicationProviderTagContext
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return readBoundMusicBrainzTags(ctx, tx, releaseID, positionID, endpoint, identity, &result, nil)
	})
	return result, err
}

// Matching evaluates the live assignment independently of the metadata decision.
func readBoundMusicBrainzTags(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, endpoint, identity string, result **PublicationProviderTagContext, pending *bool) error {
	var choice metadataEdition
	err := tx.NewRaw(`SELECT p.code,b.provider_id,b.provider_release_id,b.provider_track_id
		FROM bound_metadata_pair b JOIN provider p ON p.id=b.provider_id
		WHERE b.release_id=? AND b.position_id=? AND p.code='musicbrainz'`, releaseID, positionID).Scan(ctx, &choice)
	if err == sql.ErrNoRows {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	return readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, positionID, endpoint, identity, result, pending, choice)
}

func readPublicationProviderTagContextForPositionTx(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, endpoint, expectedIdentity string, result **PublicationProviderTagContext) error {
	return readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, positionID, endpoint, expectedIdentity, result, nil)
}

// An explicit preview pair replaces the whole choice, even within one edition.
// A missing track in either mode is a gap, never a request to consult bindings.
func publicationEdition(ctx context.Context, tx bun.IDB, releaseID, positionID uuid.UUID, candidate []metadataEdition) (metadataEdition, error) {
	switch len(candidate) {
	case 0:
		return readMetadataEdition(ctx, tx, releaseID, positionID)
	case 1:
		return candidate[0], nil
	default:
		return metadataEdition{}, ErrPublicationAdmissionConflict
	}
}

func readPublicationProviderTagContextForPositionTxWithAvailability(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, endpoint, expectedIdentity string, result **PublicationProviderTagContext, graphPending *bool, candidate ...metadataEdition) error {
	if releaseID == uuid.Nil || positionID == uuid.Nil || endpoint == "" || expectedIdentity == "" {
		return fmt.Errorf("read publication provider tag context: required identity is missing")
	}
	choice, err := publicationEdition(ctx, tx, releaseID, positionID, candidate)
	if err != nil {
		return err
	}
	if choice.Code != "musicbrainz" || choice.ProviderTrackID == uuid.Nil {
		return ErrPublicationAdmissionConflict
	}
	var source ProviderSource
	if err := tx.NewRaw(`SELECT id,provider_id,namespace,endpoint,configuration_identity FROM provider_source
		WHERE provider_id=(SELECT id FROM provider WHERE code='musicbrainz') AND endpoint=? AND configuration_identity=?
		AND configuration_identity=(SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity')`,
		endpoint, expectedIdentity).Scan(ctx, &source); err != nil {
		return fmt.Errorf("read publication provider tag context: read active source: %w", err)
	}
	if choice.ProviderID != uuid.Nil && choice.ProviderID != source.ProviderID {
		return ErrPublicationAdmissionConflict
	}
	var releaseKey string
	err = tx.NewRaw(`SELECT r.provider_key FROM provider_release r
		JOIN provider_source_release_track t ON t.provider_id=r.provider_id AND t.release_id=r.id
		WHERE r.provider_id=? AND r.id=? AND t.provider_source_id=? AND t.track_id=? AND t.present`,
		source.ProviderID, choice.ProviderReleaseID, source.ID, choice.ProviderTrackID).Scan(ctx, &releaseKey)
	if err == sql.ErrNoRows {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("read publication provider tag context: resolve pair: %w", err)
	}
	trackKey := choice.ProviderTrackID.String()
	snapshot, err := readPublicationProviderProjection(ctx, tx, source, releaseKey, trackKey)
	if err != nil {
		return fmt.Errorf("read publication provider tag context: read accepted projection: %w", err)
	}
	var release *catalogdb.MatchingRelease
	for index := range snapshot.Releases {
		if snapshot.Releases[index].ProviderKey == releaseKey {
			if release != nil {
				return fmt.Errorf("read publication provider tag context: selected release is ambiguous")
			}
			release = &snapshot.Releases[index]
		}
	}
	_, hasTrackEvidence := releaseEvidence(release, "__tracks")
	if release != nil && release.ID != choice.ProviderReleaseID {
		return ErrPublicationAdmissionConflict
	}
	if release == nil || !hasTrackEvidence {
		if graphPending != nil {
			*graphPending = true
			return nil
		}
		return fmt.Errorf("read publication provider tag context: accepted release track graph is unavailable")
	}
	var selected *catalogdb.MatchingReleaseTrack
	for index := range release.Tracks {
		track := &release.Tracks[index]
		if track.ID.String() == trackKey {
			if track.ID == uuid.Nil || track.RecordingProviderKey == "" || selected != nil {
				return fmt.Errorf("read publication provider tag context: selected track is ambiguous")
			}
			selected = track
		}
	}
	if selected == nil {
		return fmt.Errorf("read publication provider tag context: selected release-track edge is unavailable")
	}
	// Capture accepted projection and local owner facts for the authority digest.
	var ctxSnapshot PublicationProviderTagContext
	ctxSnapshot.Source, ctxSnapshot.Release, ctxSnapshot.Position = snapshot.Source, *release, *selected
	ctxSnapshot.Source.CreatedAt, ctxSnapshot.Source.UpdatedAt = time.Time{}, time.Time{}
	for index := range snapshot.ProjectionEntities {
		entity := snapshot.ProjectionEntities[index]
		if entity.Kind == "recording" && entity.ProviderKey == selected.RecordingProviderKey {
			copy := entity
			ctxSnapshot.Recording = &copy
		} else if entity.Kind == "artist" {
			ctxSnapshot.ArtistEntities = append(ctxSnapshot.ArtistEntities, entity)
		}
	}
	if err := readPublicationProviderTagOwners(ctx, tx, release.ID, selected.ID, releaseID, positionID, &ctxSnapshot, choice.binding); err != nil {
		return fmt.Errorf("read publication provider tag context: read local owners: %w", err)
	}
	ctxSnapshot.GenreArtists = []FirstPublicationGenreArtist{}
	if ctxSnapshot.PositionOwner.RecordingID != nil {
		keys, err := acceptedRecordingArtistKeys(ctxSnapshot.forGenres())
		if err != nil {
			return fmt.Errorf("read accepted recording artist keys: %w", err)
		}
		ctxSnapshot.GenreArtists, err = readFirstPublicationGenreArtists(ctx, tx, *ctxSnapshot.PositionOwner.RecordingID, keys)
		if err != nil {
			return fmt.Errorf("read publication provider tag context: read recording artist genres: %w", err)
		}
	}
	ctxSnapshot.ArtistFacts, err = readPublicationProviderTagArtists(ctx, tx, source.ProviderID, ctxSnapshot.ArtistEntities)
	if err != nil {
		return fmt.Errorf("read publication provider tag context: read local artist metadata: %w", err)
	}
	// Preserve the local recording owner facts unconditionally, but do not expose
	// provider recording projection as an eligible fallback without its explicit
	// provider/local recording binding.
	if !ctxSnapshot.RecordingBound {
		ctxSnapshot.Recording = nil
	}
	encoded, err := json.Marshal(ctxSnapshot)
	if err != nil {
		return fmt.Errorf("encode publication provider tag context: %w", err)
	}
	digest := sha256.Sum256(encoded)
	projection := ctxSnapshot
	projection.ReleaseOwner.BindingMethod, projection.ReleaseOwner.BindingDecisionOrigin = "", nil
	projection.TrackOwner.BindingMethod, projection.TrackOwner.BindingDecisionOrigin = "", nil
	projection.RecordingOwner.BindingMethod, projection.RecordingOwner.BindingDecisionOrigin = "", nil
	ctxSnapshot.ProjectionDigest, err = metadataDigest(projection)
	if err != nil {
		return err
	}
	ctxSnapshot.Digest = hex.EncodeToString(digest[:])
	*result = &ctxSnapshot
	return nil
}

func readPublicationProviderTagArtists(ctx context.Context, tx bun.Tx, providerID uuid.UUID, entities []MatchingProjectionEntity) ([]PublicationProviderTagArtist, error) {
	keys := make([]string, 0, len(entities))
	seen := make(map[string]struct{}, len(entities))
	for _, entity := range entities {
		if entity.Kind != "artist" {
			continue
		}
		id, err := uuid.Parse(entity.ProviderKey)
		if err != nil || id == uuid.Nil {
			continue
		}
		key := id.String()
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return []PublicationProviderTagArtist{}, nil
	}
	query := `SELECT artist.provider_key,local.name,artist.metadata AS provider_metadata,local.metadata,local.metadata_revision
		FROM provider_local_artist binding
		JOIN provider_artist artist ON artist.id=binding.provider_artist_id AND artist.provider_id=binding.provider_id
		JOIN local_artist local ON local.id=binding.local_artist_id
		WHERE binding.provider_id=? AND artist.provider_key IN (?) ORDER BY artist.provider_key`
	rows := []PublicationProviderTagArtist{}
	if err := tx.NewRaw(query, providerID, bun.List(keys)).Scan(ctx, &rows); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("read bound local artist metadata: %w", err)
	}
	return rows, nil
}

func readPublicationProviderTagOwners(ctx context.Context, tx bun.Tx, providerReleaseID, providerTrackID, requestedReleaseID, requestedPositionID uuid.UUID, result *PublicationProviderTagContext, view *recordingBindingView) error {
	var releaseOwner struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Title    string          `bun:"title"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
		Revision int64           `bun:"metadata_revision"`
		Method   string          `bun:"method"`
		Origin   *string         `bun:"decision_origin"`
	}
	queryRelease := `SELECT r.id,r.title,r.metadata,r.metadata_revision,COALESCE(m.method,'') AS method,m.decision_origin
		FROM local_release r LEFT JOIN provider_local_release m ON r.id=m.local_release_id AND m.provider_id=? AND m.provider_release_id=?
		WHERE r.id=?`
	if err := tx.NewRaw(queryRelease, result.Source.ProviderID, providerReleaseID, requestedReleaseID).Scan(ctx, &releaseOwner); err != nil {
		return fmt.Errorf("read bound release owner: %w", err)
	}
	result.ReleaseOwner = publicationTagOwner(releaseOwner.ID, releaseOwner.Metadata, releaseOwner.Revision, releaseOwner.Method, releaseOwner.Origin)
	result.ReleaseOwner.Title = releaseOwner.Title
	var edge struct {
		TrackID         uuid.UUID       `bun:"track_id,type:uuid"`
		RecordingID     *uuid.UUID      `bun:"recording_id,type:uuid,nullzero"`
		Medium          int             `bun:"medium"`
		Position        int             `bun:"position"`
		DisplayedNumber string          `bun:"displayed_number"`
		ID              uuid.UUID       `bun:"id,type:uuid"`
		Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
		Revision        int64           `bun:"metadata_revision"`
	}
	queryEdge := `SELECT track.id,track.track_id,track.recording_id,track.medium,track.position,track.displayed_number,track.metadata,track.metadata_revision FROM release_track track WHERE track.release_id=? AND track.id=?`
	if err := tx.NewRaw(queryEdge, requestedReleaseID, requestedPositionID).Scan(ctx, &edge); err != nil {
		return fmt.Errorf("read local release-track edge: %w", err)
	}
	result.PositionOwner = PublicationProviderTagEdge{TrackID: edge.TrackID, RecordingID: edge.RecordingID, Medium: edge.Medium, Position: edge.Position, DisplayedNumber: edge.DisplayedNumber, Owner: publicationTagOwner(edge.ID, edge.Metadata, edge.Revision, "", nil)}
	var trackOwner struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Title    string          `bun:"title"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
		Revision int64           `bun:"metadata_revision"`
		Method   string          `bun:"method"`
		Origin   *string         `bun:"decision_origin"`
	}
	queryTrack := `SELECT local_track.id,local_track.title,local_track.metadata,local_track.metadata_revision,COALESCE(m.method,'') AS method,m.decision_origin
		FROM local_track LEFT JOIN provider_local_track m ON local_track.id=m.local_track_id
			AND m.provider_id=? AND m.provider_track_id=? AND m.binding_release_id=?
		WHERE local_track.id=?`
	if err := tx.NewRaw(queryTrack, result.Source.ProviderID, providerTrackID, providerReleaseID, edge.TrackID).Scan(ctx, &trackOwner); err != nil {
		return fmt.Errorf("read bound local track owner: %w", err)
	}
	result.TrackOwner = publicationTagOwner(trackOwner.ID, trackOwner.Metadata, trackOwner.Revision, trackOwner.Method, trackOwner.Origin)
	result.TrackOwner.Title = trackOwner.Title
	if edge.RecordingID == nil {
		return nil
	}
	var recordingOwner struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Title    string          `bun:"title"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
		Revision int64           `bun:"metadata_revision"`
	}
	queryRecording := `SELECT recording.id,recording.title,recording.metadata,recording.metadata_revision FROM local_recording recording WHERE recording.id=?`
	if err := tx.NewRaw(queryRecording, *edge.RecordingID).Scan(ctx, &recordingOwner); err != nil {
		return fmt.Errorf("read bound recording owner: %w", err)
	}
	result.RecordingOwner = publicationTagOwner(recordingOwner.ID, recordingOwner.Metadata, recordingOwner.Revision, "", nil)
	result.RecordingOwner.Title = recordingOwner.Title
	if entity := view.entity(result.Source.ProviderID, *edge.RecordingID); entity != nil {
		if result.Position.RecordingProviderKey == view.key {
			result.RecordingBound = true
			result.RecordingOwner.BindingMethod = view.method
			result.RecordingOwner.BindingDecisionOrigin = view.origin
		}
		return nil
	}
	var binding struct {
		Method string  `bun:"method"`
		Origin *string `bun:"decision_origin"`
	}
	queryBinding := `SELECT m.method,m.decision_origin FROM provider_local_recording m JOIN provider_recording pr ON pr.id=m.provider_recording_id AND pr.provider_id=m.provider_id WHERE m.provider_id=? AND pr.provider_key=? AND m.local_recording_id=?`
	if err := tx.NewRaw(queryBinding, result.Source.ProviderID, result.Position.RecordingProviderKey, *edge.RecordingID).Scan(ctx, &binding); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return fmt.Errorf("read provider/local recording binding: %w", err)
	}
	result.RecordingBound = true
	result.RecordingOwner.BindingMethod = binding.Method
	result.RecordingOwner.BindingDecisionOrigin = binding.Origin
	return nil
}

func releaseEvidence(release *catalogdb.MatchingRelease, field string) (catalogdb.FieldEvidence, bool) {
	if release == nil {
		return catalogdb.FieldEvidence{}, false
	}
	evidence, ok := release.FieldEvidence[field]
	return evidence, ok
}

func publicationTagOwner(id uuid.UUID, metadata json.RawMessage, revision int64, method string, origin *string) PublicationProviderTagOwner {
	owner := PublicationProviderTagOwner{ID: id, Metadata: append(json.RawMessage(nil), metadata...), Revision: revision, BindingMethod: method, BindingDecisionOrigin: origin}
	var root map[string]json.RawMessage
	if json.Unmarshal(metadata, &root) == nil {
		value, present := root["manual_matching_override"]
		owner.ManualOverridePresent = present
		if present {
			owner.ManualOverride = append(json.RawMessage(nil), value...)
		}
	}
	return owner
}
