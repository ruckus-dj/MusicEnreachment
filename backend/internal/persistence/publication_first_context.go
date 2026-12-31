package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// FirstPublicationSource is the current inventory selection and the facts
// proven by its successful probe. It contains no filesystem-derived values.
type FirstPublicationSource struct {
	Selection                       PublicationSourceSelection
	AssociationID                   uuid.UUID
	Selected                        bool
	Input                           PublicationAudioInput
	AnalysedMetadata                *PublicationAnalysedMetadata
	Quality                         PersistedAudioFacts
	ChannelLayout                   string
	StreamTitle                     string
	StreamLanguage                  string
	RequiresExplicitStreamSelection bool
	AudioStreamCount                int
	UnsupportedAudioStreamCount     int
}

// ErrPublicationAlbumEditionChanged asks the worker to replan instead of
// settling an album against an edition that changed during preparation.
var ErrPublicationAlbumEditionChanged = errors.New("automatic album artwork edition changed")

// LibraryFirstPublicationContext is a factual snapshot for constructing a
// first publication request. Policy decisions (quality selection and path
// rendering) remain with the caller.
type LibraryFirstPublicationContext struct {
	Library            *LibraryPublicationContext
	Sources            []FirstPublicationSource
	SourceAssociations []PublicationSourceAssociation
	// UnusableAutomaticSourceWorkIDs are compatible automatic sources with
	// exact current successful probes but no usable audio stream.
	UnusableAutomaticSourceWorkIDs    []uuid.UUID `json:"-"`
	Tags                              publication.TagProjectionInput
	FirstPositionTitle                *FirstPublicationPositionTitle `json:"-"`
	TemplateTokens                    map[string]string
	Metadata                          FirstPublicationMetadata
	GenreArtists                      []FirstPublicationGenreArtist `json:"-"`
	ArtistMetadataRevisions           map[string]int64              `json:"artist_metadata_revisions"`
	ArtistDisambiguationDigest        string                        `json:"artist_disambiguation_digest"`
	EffectiveCover                    EffectiveReleaseCoverSummary
	EffectiveCoverInput               PublicationAttemptCoverInput `json:"-"`
	ArtworkEditionMBID                uuid.UUID                    `json:"-"` // MusicBrainz edition used for artwork planning.
	Blockers                          []string
	DefaultSourceBlockers             []string
	ReleasePrimaryCredits             []librarymetadata.ArtistCredit
	PositionPrimaryCredits            []librarymetadata.ArtistCredit
	SelectedReleasePrimaryArtistID    *uuid.UUID
	SelectedPositionPrimaryArtistID   *uuid.UUID
	ResolvedOptionalFields            map[string]librarymetadata.ResolvedField
	ProviderGenres                    []librarymetadata.GenreReference   `json:"provider_genres,omitempty"`
	ProviderGenreDigest               string                             `json:"provider_genre_digest,omitempty"`
	ProviderReleaseIdentifierBaseline *ProviderReleaseIdentifierBaseline `json:"provider_release_identifier_baseline,omitempty"`
	GenreArtistDigest                 string                             `json:"genre_artist_digest,omitempty"`
	NamespaceClaims                   []PublicationNamespaceClaim        `json:"-"`
	MetadataProviderID                uuid.UUID                          `json:"metadata_provider_id,omitzero"`
	MetadataReleaseID                 uuid.UUID                          `json:"metadata_release_id,omitzero"`
	MetadataTrackID                   uuid.UUID                          `json:"metadata_track_id,omitzero"`
	MetadataEdition                   string                             `json:"metadata_edition,omitempty"`
	providerFacts                     *firstPublicationProviderFacts
}

// EffectiveReleaseCoverSummary participates in preview freshness but contains
// no image bytes and never reflects a pending manual choice.
type EffectiveReleaseCoverSummary struct {
	Revision   int64      `json:"revision"`
	Mode       string     `json:"mode"`
	State      string     `json:"state"`
	Generation *uuid.UUID `json:"generation,omitempty"`
}

type FirstPublicationMetadata struct {
	Release, Track, Recording, Position LibraryMetadata
}

type FirstPublicationGenreArtist struct {
	ArtistID         uuid.UUID
	MBID             *string `json:"mbid,omitempty"`
	CreditPosition   int
	MetadataRevision int64
	Metadata         librarymetadata.Envelope
}

type firstPublicationLinkedProviderGenres struct {
	Release   []librarymetadata.GenreReference
	Recording []librarymetadata.GenreReference
	Artists   []firstPublicationLinkedProviderArtist
	Digest    string
}

type firstPublicationLinkedProviderArtist struct {
	ID            uuid.UUID
	MBID          *string
	LocalArtistID *uuid.UUID
	localMetadata json.RawMessage
	localRevision int64
	Genres        []librarymetadata.GenreReference
}

// ReadLibraryFirstPublicationContext reads all first-publication inputs from a
// single read-only repeatable-read snapshot.
func (repository *SetupManagerRepository) ReadLibraryFirstPublicationContext(ctx context.Context, releaseID, positionID uuid.UUID) (*LibraryFirstPublicationContext, error) {
	var result *LibraryFirstPublicationContext
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, &result)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// readLibraryFirstPublicationContextTx reads the same factual inputs as the
// public snapshot reader, but allows admission to consume them in its existing
// transaction rather than opening a nested transaction.
func readLibraryFirstPublicationContextTx(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, out **LibraryFirstPublicationContext) error {
	var library *LibraryPublicationContext
	if err := readLibraryPublicationContextTx(ctx, tx, releaseID, positionID, &library); err != nil {
		return err
	}
	result := &LibraryFirstPublicationContext{Library: library, Sources: []FirstPublicationSource{}, SourceAssociations: []PublicationSourceAssociation{}, TemplateTokens: map[string]string{}, Blockers: []string{}, DefaultSourceBlockers: []string{}}
	result.NamespaceClaims = make([]PublicationNamespaceClaim, 0)
	if library.ActiveEpoch != uuid.Nil {
		claims, err := readPublicationNamespaceClaims(ctx, tx, library.ActiveEpoch)
		if err != nil {
			return fmt.Errorf("read first publication namespace claims: %w", err)
		}
		result.NamespaceClaims = claims
	}
	cover, err := readEffectiveReleaseCoverSummary(ctx, tx, releaseID)
	if err != nil {
		return fmt.Errorf("read first publication effective cover: %w", err)
	}
	result.EffectiveCover = cover
	coverInput, err := readEffectiveReleaseCoverInput(ctx, tx, releaseID, cover)
	if err != nil {
		return fmt.Errorf("read first publication effective cover input: %w", err)
	}
	result.EffectiveCoverInput = coverInput
	var position firstPublicationPosition
	if err := readFirstPublicationTagsTx(ctx, tx, result, &position); err != nil {
		return err
	}
	if err := readFirstPublicationSources(ctx, tx, position.TrackID, &result.Sources, &result.SourceAssociations, &result.DefaultSourceBlockers, &result.UnusableAutomaticSourceWorkIDs); err != nil {
		return err
	}
	lyricsMatch := result.lyricsMatch(result.providerFacts)
	for i := range result.Sources {
		result.Sources[i].Input.LyricsMatch = lyricsMatch
	}
	*out = result
	return nil
}

type firstPublicationPosition struct {
	PositionID      uuid.UUID  `bun:"id,type:uuid"`
	PrimaryArtistID *uuid.UUID `bun:"primary_artist_id,type:uuid"`
	TrackID         uuid.UUID  `bun:"track_id,type:uuid"`
	RecordingID     *uuid.UUID `bun:"recording_id,type:uuid"`
	Medium          int        `bun:"medium"`
	Ordinal         int        `bun:"position"`
}

// Asset preparation needs the same effective tags without rereading sources,
// namespace claims or artwork. CURRENT retries only use the artist credits.
func readFirstPublicationTagsTx(ctx context.Context, tx bun.Tx, result *LibraryFirstPublicationContext, position *firstPublicationPosition) error {
	choice, err := readMetadataEdition(ctx, tx, result.Library.ReleaseID, result.Library.PositionID)
	if err != nil {
		return err
	}
	return readFirstPublicationTagsForEdition(ctx, tx, result, position, choice)
}

func readFirstPublicationTagsForEdition(ctx context.Context, tx bun.Tx, result *LibraryFirstPublicationContext, position *firstPublicationPosition, choice metadataEdition) error {
	library := result.Library
	releaseID, positionID := library.ReleaseID, library.PositionID
	var release struct {
		ID              uuid.UUID       `bun:"id,type:uuid"`
		PrimaryArtistID *uuid.UUID      `bun:"primary_artist_id,type:uuid"`
		Title           string          `bun:"title"`
		Metadata        json.RawMessage `bun:"metadata,type:jsonb"`
		Revision        int64           `bun:"metadata_revision"`
		ProviderID      uuid.UUID       `bun:"provider_id,type:uuid"`
		ArtworkMBID     *uuid.UUID      `bun:"artwork_mbid,type:uuid"`
	}
	if err := tx.NewRaw(`SELECT l.id,l.primary_artist_id,l.title,l.metadata,l.metadata_revision,p.id AS provider_id,
		CASE WHEN p.code='musicbrainz' THEN lower(r.provider_key)
			ELSE (`+releaseMusicBrainzEditionQuery+`l.id) END AS artwork_mbid
		FROM local_release l LEFT JOIN provider_release r ON r.id=?
		LEFT JOIN provider p ON p.id=r.provider_id AND p.code=?
		WHERE l.id=?`, choice.ProviderReleaseID, choice.Code, releaseID).Scan(ctx, &release); err != nil {
		return fmt.Errorf("read first publication release metadata: %w", err)
	}
	if choice.Code != "" && (release.ProviderID == uuid.Nil || choice.ProviderID != uuid.Nil && choice.ProviderID != release.ProviderID) {
		return ErrPublicationAdmissionConflict
	}
	choice.ProviderID = release.ProviderID
	if release.ArtworkMBID != nil {
		result.ArtworkEditionMBID = *release.ArtworkMBID
	}
	if err := tx.NewRaw(`SELECT id,primary_artist_id,track_id,recording_id,medium,position FROM release_track WHERE id=? AND release_id=?`, positionID, releaseID).Scan(ctx, position); err != nil {
		return fmt.Errorf("read first publication position: %w", err)
	}
	var track struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Title    string          `bun:"title"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
		Revision int64           `bun:"metadata_revision"`
	}
	if err := tx.NewRaw(`SELECT id,title,metadata,metadata_revision FROM local_track WHERE id=?`, position.TrackID).Scan(ctx, &track); err != nil {
		return fmt.Errorf("read first publication track metadata: %w", err)
	}
	releaseEnv, err := decodeFirstPublicationEnvelope(release.Metadata, librarymetadata.ScopeRelease)
	if err != nil {
		return err
	}
	result.Metadata.Release = LibraryMetadata{Revision: release.Revision, Envelope: *releaseEnv}
	releaseProjection := releaseEnv.ForPublication()
	releaseEnv = &releaseProjection
	result.Tags.Release.Desired = releaseEnv
	if err := readFirstPublicationProviderRelease(ctx, tx, releaseID, positionID, position.Medium, position.Ordinal, position.RecordingID, result, choice); err != nil {
		return err
	}
	facts := result.providerFacts
	var manualTitle *string
	if result.MetadataEdition != "" {
		release.Title = facts.ReleaseTitle
		track.Title = facts.TrackTitle
		if track.Title == "" {
			track.Title = facts.RecordingTitle
		}
		manualTitle, _ = materializedPositionTitle(track.Metadata)
		if manualTitle != nil {
			track.Title = *manualTitle
		}
	}
	releaseTitle := release.Title
	if title, exists := releaseEnv.Desired["title"]; exists {
		switch title.State {
		case librarymetadata.StateExplicitEmpty:
			releaseTitle = ""
		case librarymetadata.StateValue:
			if value, ok := title.Value.(string); ok {
				releaseTitle = value
			}
		}
	}
	positionProjection := library.Metadata.Envelope.ForPublication()
	positionEnv := &positionProjection
	result.Metadata.Track = LibraryMetadata{Revision: track.Revision}
	result.Metadata.Track.Envelope, err = decodeFirstPublicationEnvelopeValue(track.Metadata, librarymetadata.ScopeTrack)
	if err != nil {
		return err
	}
	result.Metadata.Position = library.Metadata
	rawMetadata := result.Metadata
	result.Metadata.Position.Envelope = *positionEnv
	result.Metadata.Release.Envelope = *cloneFirstPublicationEnvelope(releaseEnv)
	result.Metadata.Track.Envelope = result.Metadata.Track.Envelope.ForPublication()
	positionTagsEnvelope := cloneFirstPublicationEnvelope(positionEnv)
	result.TemplateTokens["ALBUM_NAME"] = releaseTitle
	result.TemplateTokens["TRACK_NAME"] = track.Title
	result.TemplateTokens["POSITION_ID"] = positionID.String()
	result.TemplateTokens["ALBUM_ID"] = releaseID.String()
	if result.MetadataEdition == "" {
		facts.DiscNumber = firstPublicationIntPointer(position.Medium + 1)
		facts.TrackNumber = firstPublicationIntPointer(position.Ordinal + 1)
	}
	if facts.DiscNumber != nil {
		result.TemplateTokens["DISC_NUMBER"] = strconv.Itoa(*facts.DiscNumber)
	}
	result.Tags = publication.TagProjectionInput{
		Release:  publication.ReleaseTags{Title: release.Title, Desired: releaseEnv},
		Position: publication.PositionTags{Title: track.Title, Desired: positionTagsEnvelope, DiscNumber: facts.DiscNumber},
	}
	if result.MetadataEdition == "" {
		result.ReleasePrimaryCredits, err = firstPublicationEditionCredits(ctx, tx, "release_artist", "release_id", releaseID, result.MetadataEdition)
	} else {
		result.ReleasePrimaryCredits, err = hydrateBoundCredits(ctx, tx, facts.ReleaseCredits, result.MetadataEdition)
	}
	if err != nil {
		return err
	}
	if result.MetadataEdition == "" || manualCreditOverridePresent(track.Metadata) {
		result.PositionPrimaryCredits, err = firstPublicationEditionCredits(ctx, tx, "track_artist", "track_id", position.TrackID, result.MetadataEdition)
	} else {
		result.PositionPrimaryCredits, err = hydrateBoundCredits(ctx, tx, facts.PositionCredits, result.MetadataEdition)
	}
	if err != nil {
		return err
	}
	result.ArtistMetadataRevisions = make(map[string]int64)
	for _, credit := range append(append([]librarymetadata.ArtistCredit{}, result.ReleasePrimaryCredits...), result.PositionPrimaryCredits...) {
		if credit.MetadataRevision > 0 {
			result.ArtistMetadataRevisions[credit.ArtistID] = credit.MetadataRevision
		}
	}
	result.SelectedReleasePrimaryArtistID = release.PrimaryArtistID
	result.SelectedPositionPrimaryArtistID = position.PrimaryArtistID
	result.Tags.Release.ID = firstPublicationUUID(releaseEnv, "release_mbid")
	result.Tags.Release.GroupID = firstPublicationUUID(releaseEnv, "release_group_mbid")
	result.Tags.Release.Compilation = firstPublicationBool(releaseEnv, "compilation")
	result.Tags.Position.ReleaseTrackID = firstPublicationUUID(positionEnv, "release_track_mbid")
	result.Tags.Position.RecordingID = firstPublicationUUID(positionEnv, "recording_mbid")
	setReleaseMBIDTemplateTokens(result.TemplateTokens, result.Tags.Release.ID)
	result.Tags.Position.TrackTotal = nil
	var recordingTitle string
	if position.RecordingID != nil {
		var recording struct {
			ID       uuid.UUID       `bun:"id,type:uuid"`
			Title    string          `bun:"title"`
			Metadata json.RawMessage `bun:"metadata,type:jsonb"`
			Revision int64           `bun:"metadata_revision"`
		}
		if err := tx.NewRaw(`SELECT id,title,metadata,metadata_revision FROM local_recording WHERE id=?`, *position.RecordingID).Scan(ctx, &recording); err != nil {
			return fmt.Errorf("read first publication recording metadata: %w", err)
		}
		result.Metadata.Recording = LibraryMetadata{Revision: recording.Revision}
		result.Metadata.Recording.Envelope, err = decodeFirstPublicationEnvelopeValue(recording.Metadata, librarymetadata.ScopeRecording)
		if err != nil {
			return err
		}
		rawMetadata.Recording = result.Metadata.Recording
		result.Metadata.Recording.Envelope = result.Metadata.Recording.Envelope.ForPublication()
		recordingTitle = recording.Title
		result.GenreArtists, err = readFirstPublicationGenreArtists(ctx, tx, *position.RecordingID, nil)
		if err != nil {
			return err
		}
		for i := range result.GenreArtists {
			artist := &result.GenreArtists[i]
			if result.MetadataEdition != "musicbrainz" {
				artist.MBID = nil
			}
			if artist.MetadataRevision > 0 {
				result.ArtistMetadataRevisions[artist.ArtistID.String()] = artist.MetadataRevision
			}
		}
		if result.Tags.Position.RecordingID == nil {
			result.Tags.Position.RecordingID = firstPublicationUUID(&result.Metadata.Recording.Envelope, "recording_mbid")
		}
	}
	if result.MetadataEdition == "" {
		result.FirstPositionTitle = resolveFirstPublicationPositionTitle(result.Metadata, track.Metadata, track.Title, recordingTitle)
	} else {
		title := resolveEditionPositionTitle(result.Metadata, manualTitle, facts.TrackTitle != "", track.Title, facts.RecordingTitle)
		// ProjectTags requires a title before it applies the desired fields.
		if (facts.LocalExternalRecording || facts.localRecordingConflict()) && strings.TrimSpace(title.Baseline) == "" && title.Desired != nil &&
			title.Desired.State == librarymetadata.StateValue && title.Desired.Authority == librarymetadata.AuthorityManual {
			title.Baseline = firstPublicationStringValue(title.Desired.Value)
			result.TemplateTokens["TRACK_NAME"] = title.Baseline
		}
		result.FirstPositionTitle = title
	}
	if err := resolveFirstPublicationArtistCredits(ctx, tx, result, releaseEnv, positionEnv, track.Metadata, position.RecordingID); err != nil {
		return err
	}
	if err := resolveFirstPublicationOptionalFields(result); err != nil {
		return err
	}
	applyFirstPublicationProviderFacts(result)
	applyFirstPublicationPathTokens(result)
	if err := resolveFirstPublicationGenres(ctx, tx, result, releaseID, positionID, choice); err != nil {
		return err
	}
	result.Metadata = rawMetadata
	return nil
}

// Local coordinates need not match the provider coordinates of an explicitly paired track.
func readFirstPublicationProviderRelease(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, _, _ int, recordingID *uuid.UUID, result *LibraryFirstPublicationContext, choice metadataEdition) error {
	var err error
	if choice.Disabled && (result.Library == nil || result.Library.Current == nil) {
		result.Blockers = append(result.Blockers, "no enabled catalog has a matching edition")
	}
	edition := choice.Code
	result.MetadataProviderID = choice.ProviderID
	result.MetadataReleaseID = choice.ProviderReleaseID
	result.MetadataTrackID = choice.ProviderTrackID
	if positionID != uuid.Nil && edition != "" && choice.ProviderTrackID == uuid.Nil {
		result.Blockers = append(result.Blockers, "selected metadata edition does not cover this position")
	}
	result.MetadataEdition = edition
	result.providerFacts = newFirstPublicationProviderFacts()
	switch edition {
	case "":
		return nil
	case "local":
		result.providerFacts, err = readFirstPublicationLocalProviderFacts(ctx, tx, releaseID, positionID, choice)
		return err
	case "musicbrainz":
	default:
		return fmt.Errorf("unsupported metadata edition %q", edition)
	}
	accepted, err := readMusicBrainzEditionFields(ctx, tx, choice.ProviderReleaseID)
	if err != nil {
		return err
	}
	if accepted != nil {
		result.ProviderReleaseIdentifierBaseline, err = accepted.identifierBaseline(releaseID)
		if err != nil {
			return fmt.Errorf("read first publication release identifiers: %w", err)
		}
		musicBrainzFacts, err := readFirstPublicationMusicBrainzProviderFacts(ctx, tx, accepted, releaseID, positionID, choice, recordingID)
		if err != nil {
			return err
		}
		result.providerFacts = musicBrainzFacts
		// A saved title override already determines ALBUM. Do not make it depend
		// on a provider suffix that will not be written.
		if !firstPublicationTitleOverridePresent(result) {
			if evidence, present := accepted.evidence["disambiguation"]; present {
				if _, err := acceptedReleaseFieldEvidence(evidence); err != nil {
					return fmt.Errorf("accepted provider release disambiguation evidence: %w", err)
				}
				value, err := decodeNonemptyAcceptedString(accepted.fields["disambiguation"])
				if err != nil {
					return fmt.Errorf("decode accepted provider release disambiguation: %w", err)
				}
				if value != nil && strings.TrimSpace(*value) != "" {
					result.providerFacts.ReleaseTitle = domain.ReleaseTitle(result.providerFacts.ReleaseTitle, *value)
				}
			}
		}
	}
	return nil
}

func firstPublicationTitleOverridePresent(result *LibraryFirstPublicationContext) bool {
	if result.Tags.Release.Desired == nil {
		return false
	}
	switch result.Tags.Release.Desired.Desired["title"].State {
	case librarymetadata.StateValue, librarymetadata.StateExplicitEmpty:
		return true
	}
	return false
}

func resolveFirstPublicationArtistCredits(ctx context.Context, tx bun.IDB, result *LibraryFirstPublicationContext, release, position *librarymetadata.Envelope, trackMetadata json.RawMessage, recordingID *uuid.UUID) error {
	releaseCredits, err := librarymetadata.ResolveReleaseArtistCredits(release, result.ReleasePrimaryCredits)
	if err != nil {
		return fmt.Errorf("resolve first publication release artist credits: %w", err)
	}
	if hasDesiredCredit(*release) {
		releaseCredits.Credits, err = hydrateEditionArtistCredits(ctx, tx, releaseCredits.Credits, result.MetadataEdition)
	}
	if err != nil {
		return err
	}
	result.Tags.Release.Artist = releaseCredits.Credits
	result.Tags.Release.ArtistCreditsResolved = true
	result.Tags.Release.ArtistCreditTerminal = hasDesiredCredit(*release)
	for _, credit := range releaseCredits.Credits {
		if credit.MetadataRevision > 0 {
			result.ArtistMetadataRevisions[credit.ArtistID] = credit.MetadataRevision
		}
	}
	delete(result.Tags.Release.Desired.Desired, "artist_credit")

	manualPresent := manualCreditOverridePresent(trackMetadata)
	var manualCandidate, providerCandidate librarymetadata.CreditCandidate
	if manualPresent {
		manualCandidate = librarymetadata.CreditCandidate{Present: true, Credits: result.PositionPrimaryCredits, Origin: librarymetadata.CreditOriginManualMatching}
	} else if result.MetadataEdition != "" {
		providerCandidate = librarymetadata.CreditCandidate{Present: result.providerFacts.PositionOverride, Credits: result.PositionPrimaryCredits}
	} else if !hasDesiredCredit(*position) {
		marker, present, err := artistCreditOrigin(trackMetadata)
		if err != nil {
			return err
		}
		if !present {
			return ErrIncomingMatchConflict
		}
		if marker.Kind == artistCreditOriginProviderPosition {
			providerCandidate = librarymetadata.CreditCandidate{Present: true, Credits: result.PositionPrimaryCredits, Origin: librarymetadata.CreditOriginProviderPosition}
		} else if marker.Kind == artistCreditOriginRecordingFallback && recordingID == nil {
			return ErrIncomingMatchConflict
		}
	}
	var recordingEnvelope *librarymetadata.Envelope
	var recordingCandidate librarymetadata.CreditCandidate
	if recordingID != nil || result.MetadataEdition != "" {
		recordingCredits := result.PositionPrimaryCredits
		if result.MetadataEdition == "" {
			recordingCredits, err = firstPublicationEditionCredits(ctx, tx, "recording_artist", "recording_id", *recordingID, result.MetadataEdition)
		}
		if err != nil {
			return err
		}
		recordingCandidate = librarymetadata.CreditCandidate{Present: true, Credits: recordingCredits, Origin: librarymetadata.CreditOriginRecording}
		if result.Metadata.Recording.Envelope.Scope == librarymetadata.ScopeRecording {
			recordingEnvelope = &result.Metadata.Recording.Envelope
		}
	}
	effective, err := librarymetadata.ResolveArtistCredits(position, manualCandidate, providerCandidate, recordingEnvelope, recordingCandidate)
	if err != nil {
		return fmt.Errorf("resolve first publication position artist credits: %w", err)
	}
	if effective.Origin == librarymetadata.CreditOriginPosition || effective.Origin == librarymetadata.CreditOriginRecording && recordingEnvelope != nil && hasDesiredCredit(*recordingEnvelope) {
		effective.Credits, err = hydrateEditionArtistCredits(ctx, tx, effective.Credits, result.MetadataEdition)
	}
	if err != nil {
		return err
	}
	result.Tags.Position.Artist = effective.Credits
	result.Tags.Position.ArtistCreditsResolved = true
	result.Tags.Position.ArtistCreditTerminal = hasDesiredCredit(*position) || manualPresent || providerCandidate.Present || recordingEnvelope != nil && hasDesiredCredit(*recordingEnvelope)
	for _, credit := range effective.Credits {
		if credit.MetadataRevision > 0 {
			result.ArtistMetadataRevisions[credit.ArtistID] = credit.MetadataRevision
		}
	}
	result.ArtistDisambiguationDigest, err = firstPublicationArtistDisambiguationDigest(result.Tags.Release.Artist, result.Tags.Position.Artist)
	if err != nil {
		return fmt.Errorf("digest effective first publication artist disambiguation: %w", err)
	}
	delete(result.Tags.Position.Desired.Desired, "artist_credit")
	return nil
}

func resolveFirstPublicationOptionalFields(result *LibraryFirstPublicationContext) error {
	position := &result.Metadata.Position.Envelope
	track := &result.Metadata.Track.Envelope
	release := &result.Metadata.Release.Envelope
	var recording *librarymetadata.Envelope
	if result.Metadata.Recording.Envelope.Scope == librarymetadata.ScopeRecording {
		recording = &result.Metadata.Recording.Envelope
	}
	result.ResolvedOptionalFields = make(map[string]librarymetadata.ResolvedField)
	for _, definition := range librarymetadata.Fields() {
		if definition.Name == "genre" || definition.Type == librarymetadata.TypeGenreList {
			continue
		}
		if definition.Canonical || definition.Type == librarymetadata.TypeUUID || definition.Type == librarymetadata.TypeUUIDList || definition.Type == librarymetadata.TypeInteger {
			continue
		}
		var resolved librarymetadata.ResolvedField
		var err error
		if definition.Name == "asin" || definition.Name == "script" {
			var desired *librarymetadata.FieldValue
			if value, exists := release.Desired[definition.Name]; exists {
				desired = &value
			}
			var provider *librarymetadata.FieldValue
			if baseline := result.ProviderReleaseIdentifierBaseline; baseline != nil {
				value := baseline.ASIN
				if definition.Name == "script" {
					value = baseline.Script
				}
				if value != nil {
					sourceField := definition.Name
					if definition.Name == "script" {
						sourceField = "text-representation.script"
					}
					candidate := librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: *value, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider, SourceField: sourceField}}
					provider = &candidate
				}
			}
			resolved, err = librarymetadata.ResolveReleaseIdentifier(definition.Name, desired, provider)
		} else {
			resolved, err = librarymetadata.ResolveOptionalField(definition.Name, position, track, recording, release)
		}
		if err != nil {
			return fmt.Errorf("resolve first publication metadata %q: %w", definition.Name, err)
		}
		// Optional values reach ProjectTags only through the two projection
		// envelopes, and position is applied after release. A value that lost
		// resolution in one scope (for example an empty position list) would
		// otherwise still be projected and overwrite the resolved winner, so
		// drop the field from both projections before placing the winner. The
		// raw owner envelopes are the audit snapshot and share their desired
		// maps with the cloned projection envelopes, so they stay untouched.
		delete(result.Tags.Release.Desired.Desired, definition.Name)
		delete(result.Tags.Position.Desired.Desired, definition.Name)
		if !resolved.Present {
			continue
		}
		result.ResolvedOptionalFields[definition.Name] = resolved
		fieldScope := librarymetadata.ScopePosition
		if resolved.Scope == librarymetadata.ScopeRelease || len(definition.Scopes) == 1 && definition.Scopes[0] == librarymetadata.ScopeRelease {
			fieldScope = librarymetadata.ScopeRelease
		}
		if fieldScope == librarymetadata.ScopeRelease {
			result.Tags.Release.Desired.Desired[definition.Name] = resolved.Field
		} else {
			result.Tags.Position.Desired.Desired[definition.Name] = resolved.Field
		}
	}
	return nil
}

func resolveFirstPublicationGenres(ctx context.Context, tx bun.Tx, result *LibraryFirstPublicationContext, releaseID, positionID uuid.UUID, candidate ...metadataEdition) error {
	found, err := resolveFirstPublicationLocalGenres(result)
	if err != nil || found {
		return err
	}
	var localProvider *firstPublicationLinkedProviderGenres
	if result.MetadataEdition == "local" {
		localProvider, err = readFirstPublicationLocalProviderGenres(ctx, tx, releaseID, positionID, result.providerFacts, candidate...)
	}
	if err != nil {
		return fmt.Errorf("read first publication Local provider genres: %w", err)
	}
	if localProvider != nil {
		result.ProviderGenreDigest = localProvider.Digest
		if len(localProvider.Recording) != 0 {
			result.ProviderGenres = append([]librarymetadata.GenreReference(nil), localProvider.Recording...)
			field := librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: localProvider.Recording, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
			return setFirstPublicationGenres(result, localProvider.Recording, librarymetadata.ScopeRecording, &field, false)
		}
		if len(localProvider.Release) != 0 {
			result.ProviderGenres = append([]librarymetadata.GenreReference(nil), localProvider.Release...)
			field := librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: localProvider.Release, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
			return setFirstPublicationGenres(result, localProvider.Release, librarymetadata.ScopeRelease, &field, false)
		}
		// Include missing owners in freshness checks, but apply their edits in credit order.
		for i := range localProvider.Artists {
			credit := &localProvider.Artists[i]
			if credit.LocalArtistID == nil || slices.ContainsFunc(result.GenreArtists, func(artist FirstPublicationGenreArtist) bool {
				return artist.ArtistID == *credit.LocalArtistID
			}) {
				continue
			}
			envelope, err := decodeFirstPublicationEnvelopeValue(credit.localMetadata, librarymetadata.ScopeArtist)
			if err != nil {
				return err
			}
			owner := FirstPublicationGenreArtist{
				ArtistID: *credit.LocalArtistID, CreditPosition: i,
				MetadataRevision: credit.localRevision, Metadata: envelope.ForPublication(),
			}
			result.GenreArtists = append(result.GenreArtists, owner)
			if owner.MetadataRevision > 0 {
				result.ArtistMetadataRevisions[owner.ArtistID.String()] = owner.MetadataRevision
			}
		}
		result.GenreArtistDigest, err = firstPublicationGenreArtistDigest(result.GenreArtists)
		if err != nil {
			return fmt.Errorf("digest first publication recording artist genres: %w", err)
		}
		genres, explicitEmpty, err := firstPublicationLinkedProviderArtistGenreUnion(result.GenreArtists, localProvider.Artists)
		if err != nil {
			return fmt.Errorf("resolve first publication Local recording artist genres: %w", err)
		}
		result.ProviderGenres = append([]librarymetadata.GenreReference(nil), genres...)
		if len(genres) == 0 && !explicitEmpty {
			return nil
		}
		field := &librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: genres, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
		if explicitEmpty {
			field.State = librarymetadata.StateExplicitEmpty
		}
		return setFirstPublicationGenres(result, genres, librarymetadata.ScopeArtist, field, explicitEmpty)
	}
	var provider *PublicationProviderTagContext
	if result.MetadataEdition == "musicbrainz" {
		provider, err = readFirstPublicationProviderGenres(ctx, tx, releaseID, positionID, candidate...)
		if provider != nil {
			result.GenreArtists = provider.GenreArtists
			for _, artist := range result.GenreArtists {
				if artist.MetadataRevision > 0 {
					result.ArtistMetadataRevisions[artist.ArtistID.String()] = artist.MetadataRevision
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("read first publication provider genres: %w", err)
	}
	var providerGenres []librarymetadata.GenreReference
	var providerScope librarymetadata.Scope
	if provider != nil {
		result.ProviderGenreDigest = provider.Digest
		releaseFields, decodeErr := decodeFrozenObject(provider.Release.Fields)
		if decodeErr != nil {
			return fmt.Errorf("decode accepted release genres: %w", decodeErr)
		}
		providerGenres, providerScope, err = acceptedPublicationGenresWithScope(*provider, releaseFields)
		if err != nil {
			return fmt.Errorf("resolve accepted first publication genres: %w", err)
		}
		if providerScope == librarymetadata.ScopeRecording {
			result.ProviderGenres = append([]librarymetadata.GenreReference(nil), providerGenres...)
			field := librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: providerGenres, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
			return setFirstPublicationGenres(result, providerGenres, providerScope, &field, false)
		}
	}
	if providerScope == librarymetadata.ScopeRelease && len(providerGenres) != 0 {
		result.ProviderGenres = append([]librarymetadata.GenreReference(nil), providerGenres...)
		field := librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: providerGenres, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
		return setFirstPublicationGenres(result, providerGenres, librarymetadata.ScopeRelease, &field, false)
	}
	result.GenreArtistDigest, err = firstPublicationGenreArtistDigest(result.GenreArtists)
	if err != nil {
		return fmt.Errorf("digest first publication recording artist genres: %w", err)
	}
	genres, explicitEmpty, err := firstPublicationArtistGenreUnion(result.GenreArtists, provider)
	if err != nil {
		return fmt.Errorf("resolve first publication recording artist genres: %w", err)
	}
	result.ProviderGenres = append([]librarymetadata.GenreReference(nil), genres...)
	if len(genres) == 0 && !explicitEmpty {
		return nil
	}
	if explicitEmpty {
		field := &librarymetadata.FieldValue{State: librarymetadata.StateExplicitEmpty, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
		return setFirstPublicationGenres(result, nil, librarymetadata.ScopeArtist, field, true)
	}
	field := &librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: genres, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
	return setFirstPublicationGenres(result, genres, librarymetadata.ScopeArtist, field, false)
}

func firstPublicationGenreArtistDigest(artists []FirstPublicationGenreArtist) (string, error) {
	encoded, err := json.Marshal(artists)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func readFirstPublicationLocalProviderGenres(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, facts *firstPublicationProviderFacts, candidate ...metadataEdition) (*firstPublicationLinkedProviderGenres, error) {
	choice, err := publicationEdition(ctx, tx, releaseID, positionID, candidate)
	if err != nil || choice.Code != "local" || choice.ProviderTrackID == uuid.Nil {
		return nil, err
	}
	var release struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
	}
	err = tx.NewRaw(`SELECT id,metadata FROM provider_release
		WHERE provider_id=? AND id=?`, localProviderID, choice.ProviderReleaseID).Scan(ctx, &release)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read linked Local release: %w", err)
	}
	result := &firstPublicationLinkedProviderGenres{}
	result.Release, err = firstPublicationProviderMetadataGenres(release.Metadata)
	if err != nil {
		return nil, fmt.Errorf("decode linked Local release genres: %w", err)
	}

	var recording struct {
		ID          uuid.UUID       `bun:"id,type:uuid"`
		ProviderID  uuid.UUID       `bun:"provider_id,type:uuid"`
		ProviderKey string          `bun:"provider_key"`
		Metadata    json.RawMessage `bun:"metadata,type:jsonb"`
	}
	query := `SELECT recording.id,recording.provider_id,recording.provider_key,recording.metadata
		FROM provider_release_track t JOIN provider_recording recording ON recording.id=t.recording_id
		WHERE t.provider_id=? AND t.release_id=? AND t.id=? AND t.present`
	err = tx.NewRaw(query, localProviderID, release.ID, choice.ProviderTrackID).Scan(ctx, &recording)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read linked Local recording: %w", err)
	}
	// Reconciliation also reads the raw dependencies without projecting tags.
	if err == nil && (facts == nil || !facts.localRecordingConflict()) {
		result.Recording, result.Artists, err = readFirstPublicationLinkedProviderRecordingGenres(ctx, tx, recording)
		if err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(struct {
		ReleaseID uuid.UUID
		TrackID   uuid.UUID
		Genres    []librarymetadata.GenreReference
		Recording any
	}{release.ID, choice.ProviderTrackID, result.Release, struct {
		ID          uuid.UUID
		ProviderID  uuid.UUID
		ProviderKey string
		Genres      []librarymetadata.GenreReference
		Artists     []firstPublicationLinkedProviderArtist
	}{recording.ID, recording.ProviderID, recording.ProviderKey, result.Recording, result.Artists}})
	if err != nil {
		return nil, fmt.Errorf("encode linked Local genre context: %w", err)
	}
	digest := sha256.Sum256(encoded)
	result.Digest = hex.EncodeToString(digest[:])
	return result, nil
}

func readFirstPublicationLinkedProviderRecordingGenres(ctx context.Context, tx bun.Tx, recording struct {
	ID          uuid.UUID       `bun:"id,type:uuid"`
	ProviderID  uuid.UUID       `bun:"provider_id,type:uuid"`
	ProviderKey string          `bun:"provider_key"`
	Metadata    json.RawMessage `bun:"metadata,type:jsonb"`
}) ([]librarymetadata.GenreReference, []firstPublicationLinkedProviderArtist, error) {
	var providerCode string
	if err := tx.NewRaw(`SELECT code FROM provider WHERE id=?`, recording.ProviderID).Scan(ctx, &providerCode); err != nil {
		return nil, nil, fmt.Errorf("read linked recording provider: %w", err)
	}
	var credits []uuid.UUID
	var genres []librarymetadata.GenreReference
	var err error
	switch providerCode {
	case "local":
		genres, err = firstPublicationProviderMetadataGenres(recording.Metadata)
		if err != nil {
			return nil, nil, fmt.Errorf("decode linked Local recording genres: %w", err)
		}
		var metadata struct {
			Credits []struct {
				ArtistID uuid.UUID `json:"artist_id"`
			} `json:"credits"`
		}
		if err := json.Unmarshal(recording.Metadata, &metadata); err != nil {
			return nil, nil, fmt.Errorf("decode linked Local recording credits: %w", err)
		}
		for _, credit := range metadata.Credits {
			credits = append(credits, credit.ArtistID)
		}
	case "musicbrainz":
		fields, evidence, found, err := firstPublicationAcceptedMBEntity(ctx, tx, recording.ProviderID, recording.ProviderKey, "recording")
		if err != nil {
			return nil, nil, err
		}
		if found && hasProviderFieldEvidence(evidence, "genres") {
			genres, err = acceptedProviderGenreReferences(fields["genres"])
			if err != nil {
				return nil, nil, fmt.Errorf("decode accepted MusicBrainz recording genres: %w", err)
			}
		}
		if found && hasProviderFieldEvidence(evidence, "artist-credit") {
			acceptedCredits, _, err := decodeFrozenCredits(fields["artist-credit"])
			if err != nil {
				return nil, nil, fmt.Errorf("decode accepted MusicBrainz recording artist credits: %w", err)
			}
			for _, credit := range acceptedCredits {
				var artistID uuid.UUID
				if err := tx.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, recording.ProviderID, credit.ArtistProviderKey).Scan(ctx, &artistID); err != nil {
					return nil, nil, fmt.Errorf("resolve accepted MusicBrainz recording artist: %w", err)
				}
				credits = append(credits, artistID)
			}
		}
	}
	artists := make([]firstPublicationLinkedProviderArtist, 0, len(credits))
	for _, artistID := range credits {
		var artist struct {
			ID            uuid.UUID       `bun:"id,type:uuid"`
			ProviderID    uuid.UUID       `bun:"provider_id,type:uuid"`
			ProviderKey   string          `bun:"provider_key"`
			Metadata      json.RawMessage `bun:"metadata,type:jsonb"`
			LocalArtistID *uuid.UUID      `bun:"local_artist_id,type:uuid"`
			LocalMetadata json.RawMessage `bun:"local_metadata,type:jsonb"`
			LocalRevision int64           `bun:"local_revision"`
		}
		query := `SELECT a.id,a.provider_id,a.provider_key,a.metadata,b.local_artist_id,
				l.metadata AS local_metadata,l.metadata_revision AS local_revision
			FROM provider_artist a
			LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
			LEFT JOIN local_artist l ON l.id=b.local_artist_id
			WHERE a.id=?`
		if err := tx.NewRaw(query, artistID).Scan(ctx, &artist); err != nil {
			return nil, nil, fmt.Errorf("read linked recording artist: %w", err)
		}
		var artistGenres []librarymetadata.GenreReference
		var artistProviderCode string
		if err := tx.NewRaw(`SELECT code FROM provider WHERE id=?`, artist.ProviderID).Scan(ctx, &artistProviderCode); err != nil {
			return nil, nil, fmt.Errorf("read linked artist provider: %w", err)
		}
		switch artistProviderCode {
		case "local":
			artistGenres, err = firstPublicationProviderMetadataGenres(artist.Metadata)
		case "musicbrainz":
			fields, evidence, found, readErr := firstPublicationAcceptedMBEntity(ctx, tx, artist.ProviderID, artist.ProviderKey, "artist")
			if readErr != nil {
				return nil, nil, readErr
			}
			if found && hasProviderFieldEvidence(evidence, "genres") {
				artistGenres, err = acceptedProviderGenreReferences(fields["genres"])
			}
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read linked recording artist genres: %w", err)
		}
		linkedArtist := firstPublicationLinkedProviderArtist{
			ID: artist.ID, LocalArtistID: artist.LocalArtistID, Genres: artistGenres,
			localMetadata: artist.LocalMetadata, localRevision: artist.LocalRevision,
		}
		if artistProviderCode == "musicbrainz" {
			if mbid, parseErr := domain.ParseUUID(artist.ProviderKey); parseErr == nil && mbid != uuid.Nil {
				value := mbid.String()
				linkedArtist.MBID = &value
			}
		}
		artists = append(artists, linkedArtist)
	}
	return genres, artists, nil
}

func firstPublicationAcceptedMBEntity(ctx context.Context, tx bun.IDB, providerID uuid.UUID, providerKey, kind string) (map[string]json.RawMessage, map[string]catalogdb.FieldEvidence, bool, error) {
	if providerKey == "" {
		return nil, nil, false, nil
	}
	txValue, ok := tx.(bun.Tx)
	if !ok {
		return nil, nil, false, errors.New("linked MusicBrainz genre context requires a transaction")
	}
	source, found, err := CatalogMusicBrainzSource(ctx, txValue)
	if err != nil || !found {
		return nil, nil, false, err
	}
	var fieldsRaw, evidenceRaw string
	err = tx.NewRaw(`SELECT fields,field_evidence FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind=? AND provider_key=?`, source.ID, providerID, kind, providerKey).Scan(ctx, &fieldsRaw, &evidenceRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("read accepted MusicBrainz linked %s: %w", kind, err)
	}
	if kind == "recording" && !storedRecordingMarker(json.RawMessage(evidenceRaw)) {
		return nil, nil, false, nil
	}
	fields, err := decodeFrozenObject(json.RawMessage(fieldsRaw))
	if err != nil {
		return nil, nil, false, fmt.Errorf("decode accepted MusicBrainz linked %s fields: %w", kind, err)
	}
	var evidence map[string]catalogdb.FieldEvidence
	if err := json.Unmarshal([]byte(evidenceRaw), &evidence); err != nil {
		return nil, nil, false, fmt.Errorf("decode accepted MusicBrainz linked %s evidence: %w", kind, err)
	}
	return fields, evidence, true, nil
}

func firstPublicationProviderMetadataGenres(metadata json.RawMessage) ([]librarymetadata.GenreReference, error) {
	var fields struct {
		Genres []librarymetadata.GenreReference `json:"genres"`
	}
	if err := json.Unmarshal(metadata, &fields); err != nil {
		return nil, err
	}
	for _, genre := range fields.Genres {
		id, err := domain.ParseUUID(genre.ID)
		if err != nil || id == uuid.Nil || strings.TrimSpace(genre.SourceName) == "" || strings.TrimSpace(genre.Name) == "" {
			return nil, errors.New("local provider genre reference is incomplete")
		}
	}
	return append([]librarymetadata.GenreReference(nil), fields.Genres...), nil
}

func firstPublicationLinkedProviderArtistGenreUnion(artists []FirstPublicationGenreArtist, providerArtists []firstPublicationLinkedProviderArtist) ([]librarymetadata.GenreReference, bool, error) {
	owners := make(map[uuid.UUID]librarymetadata.FieldValue, len(artists))
	for _, artist := range artists {
		owners[artist.ArtistID] = artist.Metadata.Desired["genre"]
	}
	var genres []librarymetadata.GenreReference
	seenGenres := make(map[string]struct{})
	appendGenres := func(values []librarymetadata.GenreReference) {
		for _, genre := range values {
			id, err := domain.ParseUUID(genre.ID)
			if err != nil || id == uuid.Nil {
				continue
			}
			key := strings.ToLower(id.String())
			if _, exists := seenGenres[key]; exists {
				continue
			}
			seenGenres[key] = struct{}{}
			genres = append(genres, genre)
		}
	}
	explicitEmpty := false
	appendArtist := func(field librarymetadata.FieldValue, providerGenres []librarymetadata.GenreReference) error {
		switch field.State {
		case librarymetadata.StateExplicitEmpty:
			explicitEmpty = true
			return nil
		case librarymetadata.StateValue:
			localGenres, err := genreReferencesFromField(field)
			if err != nil {
				return err
			}
			if len(localGenres) != 0 {
				providerGenres = localGenres
			}
		}
		appendGenres(providerGenres)
		return nil
	}
	// Follow the accepted credit order, then retain edits from materialized-only artists.
	for _, credit := range providerArtists {
		var field librarymetadata.FieldValue
		if credit.LocalArtistID != nil {
			field = owners[*credit.LocalArtistID]
		}
		if err := appendArtist(field, credit.Genres); err != nil {
			return nil, false, err
		}
	}
	for _, credit := range providerArtists {
		if credit.LocalArtistID != nil {
			delete(owners, *credit.LocalArtistID)
		}
	}
	for _, artist := range artists {
		if field, ok := owners[artist.ArtistID]; ok {
			if err := appendArtist(field, nil); err != nil {
				return nil, false, err
			}
		}
	}
	return genres, explicitEmpty && len(genres) == 0, nil
}

func resolveFirstPublicationLocalGenres(result *LibraryFirstPublicationContext, scopes ...librarymetadata.Scope) (bool, error) {
	position := &result.Metadata.Position.Envelope
	track := &result.Metadata.Track.Envelope
	recording := &result.Metadata.Recording.Envelope
	release := &result.Metadata.Release.Envelope
	allOwners := []struct {
		envelope *librarymetadata.Envelope
		scope    librarymetadata.Scope
	}{{position, librarymetadata.ScopePosition}, {track, librarymetadata.ScopeTrack}, {recording, librarymetadata.ScopeRecording}, {release, librarymetadata.ScopeRelease}}
	owners := allOwners
	if len(scopes) != 0 {
		owners = make([]struct {
			envelope *librarymetadata.Envelope
			scope    librarymetadata.Scope
		}, 0, len(scopes))
		for _, scope := range scopes {
			for _, owner := range allOwners {
				if owner.scope == scope {
					owners = append(owners, owner)
					break
				}
			}
		}
	}
	genres, scope, field, found, err := firstPublicationLocalGenreWinner(owners)
	if err != nil {
		return false, err
	}
	if found {
		return true, setFirstPublicationGenres(result, genres, scope, field, field.State == librarymetadata.StateExplicitEmpty || len(genres) == 0)
	}
	return false, nil
}

func firstPublicationLocalGenreWinner(owners []struct {
	envelope *librarymetadata.Envelope
	scope    librarymetadata.Scope
}) ([]librarymetadata.GenreReference, librarymetadata.Scope, *librarymetadata.FieldValue, bool, error) {
	for _, owner := range owners {
		candidate := owner.envelope
		if value, exists := candidate.Desired["genre"]; exists && value.State != librarymetadata.StateAbsent {
			genres, err := genreReferencesFromField(value)
			if err != nil {
				return nil, "", nil, false, fmt.Errorf("resolve first publication genres: %w", err)
			}
			if value.State == librarymetadata.StateValue && len(genres) == 0 {
				continue
			}
			return genres, owner.scope, &value, true, nil
		}
	}
	return nil, "", nil, false, nil
}

func readFirstPublicationGenreArtists(ctx context.Context, tx bun.IDB, recordingID uuid.UUID, acceptedKeys []string) ([]FirstPublicationGenreArtist, error) {
	var rows []struct {
		ArtistID         uuid.UUID       `bun:"artist_id,type:uuid"`
		CreditPosition   int             `bun:"position"`
		MetadataRevision int64           `bun:"metadata_revision"`
		Metadata         json.RawMessage `bun:"metadata,type:jsonb"`
	}
	query := `SELECT credit.artist_id, credit.position, artist.metadata_revision, artist.metadata
		FROM recording_artist credit JOIN local_artist artist ON artist.id=credit.artist_id
		WHERE credit.recording_id=?`
	args := []any{recordingID}
	if len(acceptedKeys) != 0 {
		// A bound credit need not have a materialized edge or an artist projection.
		query += ` UNION ALL
			SELECT artist.id, -1, artist.metadata_revision, artist.metadata
			FROM provider_artist external_artist
			JOIN provider p ON p.id=external_artist.provider_id AND p.code='musicbrainz'
			JOIN provider_local_artist binding ON binding.provider_id=p.id AND binding.provider_artist_id=external_artist.id
			JOIN local_artist artist ON artist.id=binding.local_artist_id
			WHERE external_artist.provider_key IN (?) AND NOT EXISTS (
				SELECT 1 FROM recording_artist credit WHERE credit.recording_id=? AND credit.artist_id=artist.id)`
		args = append(args, bun.List(acceptedKeys), recordingID)
	}
	query += " ORDER BY position, artist_id"
	if err := tx.NewRaw(query, args...).Scan(ctx, &rows); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("read first publication recording artist genres: %w", err)
	}
	if len(rows) == 0 {
		return []FirstPublicationGenreArtist{}, nil
	}
	result := make([]FirstPublicationGenreArtist, 0, len(rows))
	artistIDs := make([]uuid.UUID, 0, len(rows))
	seenArtistIDs := make(map[uuid.UUID]struct{}, len(rows))
	for _, row := range rows {
		if _, seen := seenArtistIDs[row.ArtistID]; !seen {
			seenArtistIDs[row.ArtistID] = struct{}{}
			artistIDs = append(artistIDs, row.ArtistID)
		}
	}
	mbids, err := loadMusicBrainzArtistMBIDs(ctx, tx, artistIDs)
	if err != nil {
		return nil, fmt.Errorf("read first publication recording artist MBIDs: %w", err)
	}
	for _, row := range rows {
		envelope, err := decodeFirstPublicationEnvelopeValue(row.Metadata, librarymetadata.ScopeArtist)
		if err != nil {
			return nil, fmt.Errorf("decode first publication artist metadata: %w", err)
		}
		artist := FirstPublicationGenreArtist{ArtistID: row.ArtistID, CreditPosition: row.CreditPosition, MetadataRevision: row.MetadataRevision, Metadata: envelope.ForPublication()}
		if mbid := mbids[row.ArtistID]; mbid != nil {
			value := mbid.String()
			artist.MBID = &value
		}
		result = append(result, artist)
	}
	return result, nil
}

func firstPublicationArtistGenreUnion(artists []FirstPublicationGenreArtist, provider *PublicationProviderTagContext) ([]librarymetadata.GenreReference, bool, error) {
	providerGenres := make(map[string][]librarymetadata.GenreReference)
	var providerOrder []string
	if provider != nil {
		var err error
		providerGenres, providerOrder, err = acceptedRecordingArtistGenreMap(*provider)
		if err != nil {
			return nil, false, err
		}
	}
	return resolvePublicationRecordingArtistGenres(artists, providerGenres, providerOrder)
}

func setFirstPublicationGenres(result *LibraryFirstPublicationContext, genres []librarymetadata.GenreReference, sourceScope librarymetadata.Scope, sourceField *librarymetadata.FieldValue, explicitEmpty bool) error {
	if result.ResolvedOptionalFields == nil {
		result.ResolvedOptionalFields = make(map[string]librarymetadata.ResolvedField)
	}
	for _, envelope := range []*librarymetadata.Envelope{result.Tags.Release.Desired, result.Tags.Position.Desired} {
		if envelope != nil {
			delete(envelope.Desired, "genre")
		}
	}
	fieldScope := sourceScope
	field := *sourceField
	if explicitEmpty {
		field = librarymetadata.FieldValue{State: librarymetadata.StateExplicitEmpty, Authority: sourceField.Authority, Provenance: sourceField.Provenance}
	} else if field.State != librarymetadata.StateValue {
		encoded, err := json.Marshal(genres)
		if err != nil {
			return fmt.Errorf("encode resolved genre references: %w", err)
		}
		var typed []librarymetadata.GenreReference
		if err := json.Unmarshal(encoded, &typed); err != nil {
			return fmt.Errorf("decode resolved genre references: %w", err)
		}
		field = librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: typed, Authority: librarymetadata.AuthorityAutomatic, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider}}
	}
	result.ResolvedOptionalFields["genre"] = librarymetadata.ResolvedField{Present: true, Scope: fieldScope, Field: field}
	if sourceScope == librarymetadata.ScopeRelease && result.Tags.Release.Desired != nil {
		result.Tags.Release.Desired.Desired["genre"] = field
	} else if result.Tags.Position.Desired != nil {
		result.Tags.Position.Desired.Desired["genre"] = field
	}
	return nil
}

func readFirstPublicationProviderGenres(ctx context.Context, tx bun.IDB, releaseID, positionID uuid.UUID, candidate ...metadataEdition) (*PublicationProviderTagContext, error) {
	if releaseID == uuid.Nil || positionID == uuid.Nil {
		return nil, nil
	}
	txValue, ok := tx.(bun.Tx)
	if !ok {
		return nil, errors.New("publication genre context requires a transaction")
	}
	source, found, err := CatalogMusicBrainzSource(ctx, txValue)
	if err != nil {
		return nil, fmt.Errorf("read configured MusicBrainz source for publication genres: %w", err)
	}
	if !found {
		return nil, nil
	}
	var result *PublicationProviderTagContext
	// The caller already resolved the effective edition, including a proposed priority switch.
	if err := readPublicationProviderTagContextForPositionTxWithAvailability(ctx, txValue, releaseID, positionID, source.Endpoint, source.ConfigurationIdentity, &result, nil, candidate...); err != nil {
		if catalogConfirmationBusy(err) {
			return nil, err
		}
		if (errors.Is(err, ErrPublicationAdmissionConflict) && !errors.Is(err, errPublicationProjectionChanged)) || errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read accepted MusicBrainz genre context: %w", err)
	}
	genres := result.forGenres()
	return &genres, nil
}

func genreReferencesFromField(value librarymetadata.FieldValue) ([]librarymetadata.GenreReference, error) {
	if value.State != librarymetadata.StateValue {
		return nil, nil
	}
	encoded, err := json.Marshal(value.Value)
	if err != nil {
		return nil, err
	}
	var genres []librarymetadata.GenreReference
	if err := json.Unmarshal(encoded, &genres); err != nil {
		return nil, err
	}
	return genres, nil
}

func cloneFirstPublicationEnvelope(envelope *librarymetadata.Envelope) *librarymetadata.Envelope {
	if envelope == nil {
		return nil
	}
	clone := *envelope
	clone.Desired = make(map[string]librarymetadata.FieldValue, len(envelope.Desired))
	for name, value := range envelope.Desired {
		clone.Desired[name] = value
	}
	return &clone
}

func decodeFirstPublicationEnvelope(raw json.RawMessage, scope librarymetadata.Scope) (*librarymetadata.Envelope, error) {
	envelope, err := decodeFirstPublicationEnvelopeValue(raw, scope)
	if err != nil {
		return nil, err
	}
	if envelope.Scope == "" {
		return nil, nil
	}
	return &envelope, nil
}

// applyFirstPublicationPathTokens resolves metadata tokens from the same
// effective fields that feed publication tags. It never adds a hidden default.
func applyFirstPublicationPathTokens(result *LibraryFirstPublicationContext) {
	tokens := result.TemplateTokens
	if tokens == nil {
		return
	}
	if number := firstPublicationTrackNumberToken(result.Tags.Position); number != "" {
		tokens["TRACK_NUMBER"] = number
	} else {
		delete(tokens, "TRACK_NUMBER")
	}
	delete(tokens, "ALBUM_YEAR")
	delete(tokens, "ALBUM_PRIMARY_TYPE")
	delete(tokens, "ALBUM_SECONDARY_TYPES")
	delete(tokens, "ALBUM_TYPE")
	if field, ok := result.ResolvedOptionalFields["release_date"]; ok && field.Present {
		if date := firstPublicationStringValue(field.Field.Value); len(date) >= 4 {
			tokens["ALBUM_YEAR"] = date[:4]
		}
	}
	primary := ""
	if field, ok := result.ResolvedOptionalFields["release_primary_type"]; ok && field.Present {
		primary = firstPublicationStringValue(field.Field.Value)
	}
	var secondary []string
	if field, ok := result.ResolvedOptionalFields["release_secondary_types"]; ok && field.Present {
		secondary = firstPublicationStringListValue(field.Field.Value)
	}
	if primary != "" {
		tokens["ALBUM_PRIMARY_TYPE"] = primary
	}
	if len(secondary) != 0 {
		tokens["ALBUM_SECONDARY_TYPES"] = strings.Join(secondary, ", ")
	}
	if albumType := firstPublicationAlbumType(primary, secondary); albumType != "" {
		tokens["ALBUM_TYPE"] = albumType
	}
}

func firstPublicationTrackNumberToken(position publication.PositionTags) string {
	if position.Desired != nil {
		override := position.Desired.Desired["track_number"]
		switch override.State {
		case librarymetadata.StateExplicitEmpty:
			return ""
		case librarymetadata.StateValue:
			encoded, err := json.Marshal(override.Value)
			if err != nil {
				return ""
			}
			if value, err := strconv.Atoi(string(encoded)); err == nil && value >= 0 {
				return strconv.Itoa(value)
			}
			return ""
		}
	}
	if position.TrackNumber != nil {
		return strconv.Itoa(*position.TrackNumber)
	}
	return ""
}

// firstPublicationAlbumType renders the combined path type. A primary type is
// followed by ordered secondary types, for example "Album - Remix"; EP and
// Single therefore remain themselves.
func firstPublicationAlbumType(primary string, secondary []string) string {
	if strings.EqualFold(primary, "EP") || strings.EqualFold(primary, "Single") {
		return primary
	}
	parts := make([]string, 0, len(secondary)+1)
	if strings.TrimSpace(primary) != "" {
		parts = append(parts, primary)
	}
	for _, value := range secondary {
		if strings.TrimSpace(value) != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " - ")
}

func firstPublicationStringValue(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func firstPublicationStringListValue(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		result := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func setReleaseMBIDTemplateTokens(tokens map[string]string, mbid *uuid.UUID) {
	if mbid == nil || *mbid == uuid.Nil {
		return
	}
	full := mbid.String()
	tokens["ALBUM_MBID"] = full
	tokens["ALBUM_MBID_PART"] = full[:8]
}

func firstPublicationUUID(envelope *librarymetadata.Envelope, field string) *uuid.UUID {
	if envelope == nil {
		return nil
	}
	value, ok := envelope.Desired[field]
	if !ok || value.State != librarymetadata.StateValue {
		return nil
	}
	text, ok := value.Value.(string)
	if !ok {
		return nil
	}
	id, err := domain.ParseUUID(text)
	if err != nil {
		return nil
	}
	return &id
}

func firstPublicationBool(envelope *librarymetadata.Envelope, field string) *bool {
	if envelope == nil {
		return nil
	}
	value, ok := envelope.Desired[field]
	if !ok || value.State != librarymetadata.StateValue {
		return nil
	}
	flag, ok := value.Value.(bool)
	if !ok {
		return nil
	}
	return &flag
}

func decodeFirstPublicationEnvelopeValue(raw json.RawMessage, scope librarymetadata.Scope) (librarymetadata.Envelope, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return librarymetadata.Envelope{}, fmt.Errorf("decode first publication metadata: %w", err)
	}
	encoded := object["local_metadata"]
	if len(encoded) == 0 {
		return librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: scope, Desired: map[string]librarymetadata.FieldValue{}}, nil
	}
	envelope, err := librarymetadata.DecodeEnvelope(encoded)
	if err != nil {
		return librarymetadata.Envelope{}, fmt.Errorf("decode first publication metadata envelope: %w", err)
	}
	if envelope.Scope != scope {
		return librarymetadata.Envelope{}, fmt.Errorf("first publication metadata envelope has wrong scope")
	}
	return envelope, nil
}

// Hydrate local identities without losing the order of provider-only
// credits. A stale or unresolved row invalidates the entire credit list.
func hydrateBoundCredits(ctx context.Context, tx bun.IDB, credits []librarymetadata.ArtistCredit, edition string) ([]librarymetadata.ArtistCredit, error) {
	bound := make([]librarymetadata.ArtistCredit, 0, len(credits))
	for _, credit := range credits {
		if credit.ArtistID != "" {
			bound = append(bound, credit)
		} else if credit.MBID == nil || credit.ArtistName == "" {
			return nil, nil
		}
	}
	hydrated, err := hydrateEditionArtistCredits(ctx, tx, bound, edition)
	if err != nil {
		return nil, err
	}
	result := make([]librarymetadata.ArtistCredit, len(credits))
	for i, credit := range credits {
		if credit.ArtistID == "" {
			result[i] = credit
			continue
		}
		result[i], hydrated = hydrated[0], hydrated[1:]
		// Local may explicitly reference an artist from MusicBrainz.
		if edition == "local" && credit.MBID != nil {
			if id, ok := canonicalProviderMBID(*credit.MBID); ok {
				result[i].MBID = &id
			}
		}
	}
	return result, nil
}

func firstPublicationEditionCredits(ctx context.Context, tx bun.IDB, relation, parentColumn string, parent uuid.UUID, edition string) ([]librarymetadata.ArtistCredit, error) {
	if (relation != "release_artist" && relation != "recording_artist" && relation != "track_artist") || (parentColumn != "release_id" && parentColumn != "recording_id" && parentColumn != "track_id") {
		return nil, errors.New("invalid first publication artist relation")
	}
	var credits []librarymetadata.ArtistCredit
	query := `SELECT credit.artist_id::text AS artist_id,credit.name AS credit_name,credit.name_join_phrase AS join_phrase
		FROM ` + relation + ` credit WHERE credit.` + parentColumn + `=? ORDER BY credit.position`
	if err := tx.NewRaw(query, parent).Scan(ctx, &credits); err != nil {
		return nil, fmt.Errorf("read first publication artist credits: %w", err)
	}
	return hydrateEditionArtistCredits(ctx, tx, credits, edition)
}

func firstPublicationProviderArtistDisambiguations(ctx context.Context, tx bun.IDB, artistIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	result := make(map[uuid.UUID]string)
	if len(artistIDs) == 0 {
		return result, nil
	}
	var rows []struct {
		ArtistID       uuid.UUID `bun:"local_artist_id,type:uuid"`
		ProviderKey    string    `bun:"provider_key"`
		Disambiguation *string   `bun:"disambiguation"`
	}
	if err := tx.NewRaw(`SELECT binding.local_artist_id,artist.provider_key,NULLIF(artist.metadata->>'disambiguation','') AS disambiguation
		FROM provider_local_artist binding
		JOIN provider ON provider.id=binding.provider_id AND provider.code='musicbrainz'
		JOIN provider_artist artist ON artist.id=binding.provider_artist_id AND artist.provider_id=binding.provider_id
		WHERE binding.local_artist_id IN (?)
		ORDER BY binding.local_artist_id,artist.provider_key`, bun.List(artistIDs)).Scan(ctx, &rows); err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	keysByArtist := make(map[uuid.UUID]map[string]struct{}, len(rows))
	for _, row := range rows {
		keys := keysByArtist[row.ArtistID]
		if keys == nil {
			keys = make(map[string]struct{})
			keysByArtist[row.ArtistID] = keys
		}
		keys[row.ProviderKey] = struct{}{}
		if row.Disambiguation != nil {
			result[row.ArtistID] = *row.Disambiguation
		}
	}
	for artistID, keys := range keysByArtist {
		if len(keys) != 1 {
			delete(result, artistID)
		}
	}
	return result, nil
}

func firstPublicationArtistDisambiguationDigest(groups ...[]librarymetadata.ArtistCredit) (string, error) {
	type artistIdentity struct {
		ID             string  `json:"id"`
		MBID           *string `json:"mbid,omitempty"`
		Disambiguation string  `json:"disambiguation"`
	}
	identityGroups := make([][]artistIdentity, len(groups))
	for groupIndex, credits := range groups {
		identityGroups[groupIndex] = make([]artistIdentity, 0, len(credits))
		for _, credit := range credits {
			identityGroups[groupIndex] = append(identityGroups[groupIndex], artistIdentity{
				ID: credit.ArtistID, MBID: credit.MBID, Disambiguation: credit.Disambiguation,
			})
		}
	}
	encoded, err := json.Marshal(identityGroups)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func readFirstPublicationSources(ctx context.Context, tx bun.IDB, trackID uuid.UUID, result *[]FirstPublicationSource, resultAssociations *[]PublicationSourceAssociation, blockers *[]string, unusableAutomaticWorkIDs *[]uuid.UUID) error {
	// Capture every persisted association as an admission witness, including
	// associations which are not eligible to become source candidates.
	var associations []PublicationSourceAssociation
	if err := tx.NewRaw(`SELECT id,track_id,media_variant_id,source_metadata_result_id,selected,compatible,decision_method,decision_origin,metadata,updated_at
		FROM track_source WHERE track_id=? ORDER BY id ASC`, trackID).Scan(ctx, &associations); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read first publication source associations: %w", err)
	}
	*resultAssociations = append(*resultAssociations, associations...)
	// Candidate sources must still point at inventory's current location and
	// have successful probe provenance for that exact variant.
	var rows []struct {
		AssociationID      uuid.UUID             `bun:"association_id,type:uuid"`
		MetadataResultID   *uuid.UUID            `bun:"metadata_result_id,type:uuid,nullzero"`
		MetadataTags       json.RawMessage       `bun:"metadata_tags,type:jsonb,nullzero"`
		MetadataProperties json.RawMessage       `bun:"metadata_properties,type:jsonb,nullzero"`
		WinningResultID    uuid.UUID             `bun:"winning_result_id,type:uuid"`
		Selected           bool                  `bun:"selected"`
		AutomaticSettled   bool                  `bun:"automatic_settled"`
		ProbeResultID      uuid.UUID             `bun:"probe_result_id,type:uuid"`
		RootID             uuid.UUID             `bun:"root_id,type:uuid"`
		LocationID         uuid.UUID             `bun:"location_id,type:uuid"`
		WorkID             uuid.UUID             `bun:"work_id,type:uuid"`
		VariantID          domain.MediaVariantID `bun:"variant_id,type:bytea"`
		Configured         string                `bun:"configured_path"`
		Inventory          string                `bun:"inventory_path"`
		Relative           string                `bun:"relative_path"`
		Size               int64                 `bun:"size_bytes"`
		MTime              time.Time             `bun:"mtime"`
		Variant            MediaProbeResult      `bun:"embed:variant__"`
	}
	var rejected struct {
		UnavailableRoots int `bun:"unavailable_roots"`
		StaleLocations   int `bun:"stale_locations"`
		Unprobed         int `bun:"unprobed"`
	}
	if err := tx.NewRaw(`SELECT
		count(*) FILTER (WHERE root.id IS NULL OR root.status<>'available' OR root.inventory_path IS DISTINCT FROM work.inventory_path OR root.configured_path IS DISTINCT FROM work.configured_path) AS unavailable_roots,
			count(*) FILTER (WHERE work.invalidated_at IS NOT NULL OR location.id IS NULL OR work.current_location_id IS DISTINCT FROM location.id OR location.media_variant_id IS DISTINCT FROM identity.media_variant_id OR location.relative_path IS DISTINCT FROM work.relative_path OR location.size_bytes<>work.size_bytes OR location.mtime<>work.mtime OR location.probe_status<>'audio') AS stale_locations,
		count(*) FILTER (WHERE probe.work_id IS NULL OR probe.state<>'succeeded' OR probe.success_probe_result_id IS NULL OR probeResult.id IS NULL) AS unprobed
		FROM track_source selected
		LEFT JOIN source_work_variant_identity identity ON identity.media_variant_id=selected.media_variant_id
		LEFT JOIN source_analysis_work work ON work.id=identity.work_id
		LEFT JOIN source_root root ON root.id=work.source_root_id
		LEFT JOIN source_location location ON location.id=work.current_location_id
		LEFT JOIN source_analysis_step probe ON probe.work_id=work.id AND probe.step='probe'
		LEFT JOIN media_probe_result probeResult ON probeResult.id=probe.success_probe_result_id
		WHERE selected.track_id=? AND selected.selected`, trackID).Scan(ctx, &rejected); err != nil {
		return fmt.Errorf("read first publication source blockers: %w", err)
	}
	selectedBlockers := make([]string, 0, 3)
	if rejected.UnavailableRoots > 0 {
		selectedBlockers = append(selectedBlockers, "one or more selected source roots are unavailable or changed")
	}
	if rejected.StaleLocations > 0 {
		selectedBlockers = append(selectedBlockers, "one or more selected source inventory locations are stale")
	}
	if rejected.Unprobed > 0 {
		selectedBlockers = append(selectedBlockers, "one or more selected sources lack a fresh successful probe")
	}
	err := tx.NewRaw(`SELECT ts.id AS association_id, ts.source_metadata_result_id AS metadata_result_id, mr.observed_tags AS metadata_tags, mr.properties AS metadata_properties, mr.winning_result_id,
		 ts.selected, (ts.decision_method='automatic' AND p.execution_operation_id IS NULL) AS automatic_settled,
		 p.success_probe_result_id AS probe_result_id,
		r.id AS root_id, l.id AS location_id, w.id AS work_id, i.media_variant_id AS variant_id,
		w.configured_path, w.inventory_path, w.relative_path, l.size_bytes, l.mtime,
		v.id AS "variant__id", v.size_bytes AS "variant__size_bytes", v.analysis_policy_version AS "variant__analysis_policy_version",
		v.ffprobe_version AS "variant__ffprobe_version", v.ffprobe_json AS "variant__ffprobe_json", v.observed_tags AS "variant__observed_tags",
		v.inspected_at AS "variant__inspected_at", v.applied_operation_id AS "variant__applied_operation_id", v.audio_stream_count AS "variant__audio_stream_count"
		FROM track_source ts LEFT JOIN media_metadata_result mr ON mr.id=ts.source_metadata_result_id JOIN media_variant identity_variant ON identity_variant.source_sha256=ts.media_variant_id
		JOIN source_work_variant_identity i ON i.media_variant_id=identity_variant.source_sha256 JOIN source_analysis_work w ON w.id=i.work_id
		JOIN source_location l ON l.id=w.current_location_id AND l.id=w.location_id AND l.source_root_id=w.source_root_id
		JOIN source_root r ON r.id=w.source_root_id
		JOIN source_analysis_step p ON p.work_id=w.id AND p.step='probe' AND p.state='succeeded' AND p.success_probe_result_id IS NOT NULL
		JOIN media_probe_result v ON v.id=p.success_probe_result_id AND v.source_sha256 IS NOT DISTINCT FROM identity_variant.source_sha256
		WHERE ts.track_id=? AND ts.compatible AND r.status='available' AND r.inventory_path=w.inventory_path
		AND r.configured_path=w.configured_path AND l.probe_status='audio' AND v.size_bytes=w.size_bytes
		AND v.analysis_policy_version IS NOT NULL AND v.ffprobe_version IS NOT NULL AND v.inspected_at IS NOT NULL
		AND v.audio_stream_count IS NOT NULL
		AND l.media_variant_id=i.media_variant_id AND l.size_bytes=w.size_bytes AND l.mtime=w.mtime
		AND w.relative_path=l.relative_path AND w.invalidated_at IS NULL
		ORDER BY ts.created_at, ts.id`, trackID).Scan(ctx, &rows)
	if err != nil {
		return fmt.Errorf("read first publication source candidates: %w", err)
	}
	hasEligibleCandidate := false
	for _, row := range rows {
		row.MTime = fileversion.NormalizeMTime(row.MTime)
		blocker := func(message string) {
			if row.Selected {
				selectedBlockers = append(selectedBlockers, message)
			}
		}
		streams, streamErr := publicationAudioStreams(row.Variant.FFProbeJSON)
		if streamErr != nil || len(streams) == 0 {
			blocker(fmt.Sprintf("selected source %s has no usable audio streams", row.LocationID))
			continue
		}
		selection := PublicationSourceSelection{RootID: row.RootID, LocationID: row.LocationID, WorkID: row.WorkID, MediaVariantID: row.VariantID, ConfiguredPath: row.Configured, InventoryPath: row.Inventory, RelativePath: row.Relative, SizeBytes: row.Size, MTime: row.MTime}
		input := PublicationAudioInput{
			RootID: row.RootID, LocationID: row.LocationID, WorkID: row.WorkID, MediaVariantID: row.VariantID,
			ProbeResultID: row.ProbeResultID, ConfiguredRootPath: row.Configured, InventoryRootPath: row.Inventory,
			RelativePath: row.Relative, SizeBytes: row.Size, MTime: row.MTime,
		}
		var analysed *PublicationAnalysedMetadata
		if row.MetadataResultID != nil {
			var tags map[string][]string
			if err := json.Unmarshal(row.MetadataTags, &tags); err != nil || tags == nil || row.WinningResultID == uuid.Nil {
				blocker(fmt.Sprintf("selected source %s has invalid metadata provenance", row.LocationID))
				continue
			}
			duration, err := exactStoredMetadataDuration(row.Variant.FFProbeJSON)
			if err != nil {
				blocker(fmt.Sprintf("selected source %s has invalid probe metadata", row.LocationID))
				continue
			}
			analysed = &PublicationAnalysedMetadata{Tags: tags, DurationSeconds: duration, MetadataResultID: *row.MetadataResultID, WinningResultID: row.WinningResultID}
			input.AnalysedMetadata = analysed
		}
		if row.Variant.AnalysisPolicyVersion != nil {
			input.AnalysisPolicyVersion = *row.Variant.AnalysisPolicyVersion
		}
		if row.Variant.FFProbeVersion != nil {
			input.FFProbeVersion = *row.Variant.FFProbeVersion
		}
		if row.Variant.AnalysisPolicyVersion == nil || row.Variant.FFProbeVersion == nil || row.Variant.InspectedAt == nil || row.Variant.SizeBytes != row.Size {
			blocker(fmt.Sprintf("selected source %s has stale or incomplete probe provenance", row.LocationID))
			continue
		}
		added := 0
		unsupported := 0
		unusable := 0
		resultStart := len(*result)
		for _, stream := range streams {
			facts, factsErr := publicationAudioFactsFromProbe(row.Variant, stream.Index)
			if factsErr != nil {
				unsupported++
				if errors.Is(factsErr, errPublicationUnusableProbeAudio) {
					unusable++
				}
				continue
			}
			streamInput := input
			streamInput.AudioFacts = facts
			*result = append(*result, FirstPublicationSource{
				Selection: selection, AssociationID: row.AssociationID, Selected: row.Selected, Input: streamInput, AnalysedMetadata: clonePublicationAnalysedMetadata(analysed), Quality: facts, StreamTitle: stream.Title, StreamLanguage: stream.Language,
				ChannelLayout:                   stream.ChannelLayout,
				RequiresExplicitStreamSelection: len(streams) > 1, AudioStreamCount: len(streams),
			})
			added++
		}
		if added == 0 {
			blocker(fmt.Sprintf("selected source %s has unusable probe facts", row.LocationID))
			if unusableAutomaticWorkIDs != nil && row.AutomaticSettled && unusable == len(streams) {
				*unusableAutomaticWorkIDs = append(*unusableAutomaticWorkIDs, row.WorkID)
			}
		} else {
			hasEligibleCandidate = true
		}
		for i := resultStart; i < len(*result); i++ {
			(*result)[i].UnsupportedAudioStreamCount = unsupported
		}
	}
	if !hasEligibleCandidate {
		*blockers = append(*blockers, selectedBlockers...)
	}
	if len(*result) == 0 && len(*blockers) == 0 {
		*blockers = append(*blockers, "no selected source has a current inventory identity and successful probe")
	}
	return nil
}

func exactStoredMetadataDuration(raw json.RawMessage) (*float64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var probe struct {
		Format struct {
			Duration json.RawMessage `json:"duration"`
		} `json:"format"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	if err := decoder.Decode(&probe); err != nil {
		return nil, err
	}
	if len(probe.Format.Duration) == 0 || string(probe.Format.Duration) == "null" {
		return nil, nil
	}
	var rawDuration string
	if err := json.Unmarshal(probe.Format.Duration, &rawDuration); err != nil {
		return nil, nil
	}
	seconds, err := strconv.ParseFloat(rawDuration, 64)
	if err != nil {
		return nil, nil
	}
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return nil, nil
	}
	return &seconds, nil
}

type publicationAudioStream struct {
	Index           int
	Title, Language string
	ChannelLayout   string
}

func publicationAudioStreams(raw json.RawMessage) ([]publicationAudioStream, error) {
	var probe struct {
		Streams []struct {
			Index         json.Number       `json:"index"`
			Type          string            `json:"codec_type"`
			ChannelLayout string            `json:"channel_layout"`
			Tags          map[string]string `json:"tags"`
		} `json:"streams"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if decoder.Decode(&probe) != nil {
		return nil, errors.New("decode ffprobe streams")
	}
	result := make([]publicationAudioStream, 0)
	for _, stream := range probe.Streams {
		if stream.Type != "audio" {
			continue
		}
		n, err := stream.Index.Int64()
		if err != nil || n < 0 || int64(int(n)) != n {
			return nil, errors.New("invalid ffprobe stream index")
		}
		result = append(result, publicationAudioStream{Index: int(n), Title: stream.Tags["title"], Language: stream.Tags["language"], ChannelLayout: stream.ChannelLayout})
	}
	return result, nil
}

func firstPublicationIntPointer(value int) *int { return &value }
