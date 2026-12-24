package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type libraryReleaseDetailReaderFixture struct {
	detail *persistence.LibraryReleaseDetail
	err    error
}

func (fixture libraryReleaseDetailReaderFixture) ReadReleaseDetail(context.Context, uuid.UUID) (*persistence.LibraryReleaseDetail, error) {
	return fixture.detail, fixture.err
}

func TestLibraryReleaseDetailsMapsPersistenceReadModel(t *testing.T) {
	artistID, releaseID, trackID, positionID, variantID, rootID, locationID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New(), uuid.New()
	artistName := "Local Artist"
	origin := "matching"
	reader := libraryReleaseDetailReaderFixture{detail: &persistence.LibraryReleaseDetail{
		ID: releaseID, Title: "Album", MetadataVersion: 4, MetadataRevision: 9,
		PrimaryArtistID: &artistID, PrimaryArtistCandidates: []uuid.UUID{artistID},
		Artists:       []persistence.LibraryArtistCredit{{ArtistID: artistID, ArtistName: &artistName, CreditName: "Credit", JoinPhrase: " & "}},
		ProviderLinks: []persistence.LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: "release-key", Method: "manual"}},
		Tracks: []persistence.LibraryReleaseTrackDetail{{
			ID: positionID, LocalTrackID: trackID, Medium: 1, Position: 2, Title: "Song", MetadataVersion: 7,
			MetadataRevision: 5, TrackMetadataRevision: 12, RecordingMetadataRevision: int64Pointer(3),
			RecordingProviderLinks: []persistence.LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: "recording-key", Method: "automatic"}},
			Publication: &persistence.LibraryPositionPublication{
				RelativePath: "Artist/Album/01-02 - Song.mka", Generation: uuid.New(),
				ValidatedAt: "2026-11-05T12:30:00Z", ActualAudio: json.RawMessage(`{"facts":{"codec":"FLAC","container":"MKA"}}`),
			},
			PrimaryArtistCandidates: []uuid.UUID{artistID},
			Sources: []persistence.LibraryTrackSourceDetail{{
				MediaVariantID: variantID, Selected: true, Compatible: true, DecisionMethod: "automatic", DecisionOrigin: &origin,
				Locations: []persistence.LibrarySourceLocationDetail{{RootID: rootID, LocationID: locationID, RelativePath: "a/song.flac", Mtime: sql.NullTime{Valid: true}}},
			}},
		}},
	}}
	detail, err := NewLibraryReleaseDetails(reader).Read(context.Background(), releaseID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != releaseID || detail.MetadataVersion != 4 || detail.MetadataRevision != 9 || detail.PrimaryArtist.Status != LibraryArtistExplicit || detail.PrimaryArtist.EffectiveArtistID == nil || *detail.PrimaryArtist.EffectiveArtistID != artistID || len(detail.Artists) != 1 || detail.Artists[0].ArtistID != artistID || detail.Artists[0].ArtistName == nil || *detail.Artists[0].ArtistName != artistName {
		t.Fatalf("release metadata/artist mapping = %+v", detail)
	}
	if len(detail.Tracks) != 1 || detail.Tracks[0].ID != positionID || detail.Tracks[0].LocalTrackID != trackID || detail.Tracks[0].Medium != 1 || detail.Tracks[0].Position != 2 || detail.Tracks[0].MetadataRevision != 5 || detail.Tracks[0].TrackMetadataRevision != 12 || detail.Tracks[0].RecordingMetadataRevision == nil || *detail.Tracks[0].RecordingMetadataRevision != 3 || detail.Tracks[0].PrimaryArtist.Status != LibraryArtistAutomatic || len(detail.Tracks[0].Sources) != 1 {
		t.Fatalf("track detail mapping = %+v", detail.Tracks)
	}
	if len(detail.ProviderLinks) != 1 || detail.ProviderLinks[0].ProviderCode != "musicbrainz" || detail.ProviderLinks[0].ProviderKey != "release-key" || detail.ProviderLinks[0].Method != "manual" {
		t.Fatalf("release provider links = %+v", detail.ProviderLinks)
	}
	if len(detail.Tracks[0].RecordingProviderLinks) != 1 || detail.Tracks[0].RecordingProviderLinks[0].ProviderKey != "recording-key" || detail.Tracks[0].RecordingProviderLinks[0].Method != "automatic" {
		t.Fatalf("track recording provider links = %+v", detail.Tracks[0].RecordingProviderLinks)
	}
	source := detail.Tracks[0].Sources[0]
	if source.MediaVariantID != variantID || source.DecisionMethod != "automatic" || source.DecisionOrigin == nil || *source.DecisionOrigin != origin || len(source.Locations) != 1 || source.Locations[0].RootID != rootID || source.Locations[0].LocationID != locationID {
		t.Fatalf("source detail mapping = %+v", source)
	}
	publication := detail.Tracks[0].Publication
	if publication == nil || publication.RelativePath != "Artist/Album/01-02 - Song.mka" || publication.Codec != "FLAC" || publication.Container != "MKA" || publication.ValidatedAt != "2026-11-05T12:30:00Z" {
		t.Fatalf("publication detail mapping = %+v", publication)
	}
}

func TestLibraryReleaseDetailsRejectsMalformedPublicationAudio(t *testing.T) {
	reader := libraryReleaseDetailReaderFixture{detail: &persistence.LibraryReleaseDetail{
		Tracks: []persistence.LibraryReleaseTrackDetail{{
			Publication: &persistence.LibraryPositionPublication{ActualAudio: []byte(`{`)}},
		},
	}}
	if _, err := NewLibraryReleaseDetails(reader).Read(context.Background(), uuid.New()); err == nil {
		t.Fatal("malformed current publication audio was accepted")
	}
}

func TestLibraryReleaseDetailsMapsStoredSelectedSourceAudio(t *testing.T) {
	positionID := uuid.New()
	observation := json.RawMessage(`{"format":{"format_name":"flac","bit_rate":"1411200"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","sample_rate":"44100","channels":2,"bits_per_raw_sample":"16","bits_per_sample":"0"}]}`)
	reader := libraryReleaseDetailReaderFixture{detail: &persistence.LibraryReleaseDetail{
		Tracks: []persistence.LibraryReleaseTrackDetail{{
			ID: positionID,
			Sources: []persistence.LibraryTrackSourceDetail{
				{
					MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), Selected: false,
					Locations: []persistence.LibrarySourceLocationDetail{{Observation: observation}},
				},
				{
					MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), Selected: true,
					Locations: []persistence.LibrarySourceLocationDetail{
						{RootID: uuid.New(), LocationID: uuid.New()},
						{Observation: observation},
					},
				},
			},
		}},
	}}
	detail, err := NewLibraryReleaseDetails(reader).Read(context.Background(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	audio := detail.Tracks[0].SourceAudio
	if audio == nil || audio.BitsPerSample == nil || *audio.BitsPerSample != 16 || audio.SampleRateHz == nil || *audio.SampleRateHz != 44100 {
		t.Fatalf("stored selected source audio = %+v", audio)
	}
	// publicationAudioFactsFromProbe treats only an explicit stream bit rate as
	// the fact; the container rate is never substituted for a stream.
	if audio.BitRate != nil {
		t.Fatalf("container bit rate substituted for stream bit rate: %+v", audio)
	}
	if detail.Tracks[0].AvailableSourceVariantCount == nil || *detail.Tracks[0].AvailableSourceVariantCount != 0 {
		t.Fatalf("available source variant count = %v, want 0", detail.Tracks[0].AvailableSourceVariantCount)
	}
}

func TestLibraryReleaseDetailsLeavesAmbiguousAndMalformedSourceAudioUnresolved(t *testing.T) {
	for _, test := range []struct {
		name        string
		observation json.RawMessage
	}{
		{name: "multiple audio streams", observation: json.RawMessage(`{"format":{"format_name":"matroska"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","sample_rate":"44100"},{"index":1,"codec_type":"audio","codec_name":"aac","sample_rate":"48000"}]}`)},
		{name: "malformed stored observation", observation: json.RawMessage(`{`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := libraryReleaseDetailReaderFixture{detail: &persistence.LibraryReleaseDetail{
				Tracks: []persistence.LibraryReleaseTrackDetail{{
					ID: uuid.New(),
					Sources: []persistence.LibraryTrackSourceDetail{{
						MediaVariantID: domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), Selected: true,
						Locations: []persistence.LibrarySourceLocationDetail{{Observation: test.observation}},
					}},
				}},
			}}
			detail, err := NewLibraryReleaseDetails(reader).Read(context.Background(), uuid.New())
			if err != nil {
				t.Fatalf("release detail failed on an unusable source observation: %v", err)
			}
			if detail.Tracks[0].SourceAudio != nil {
				t.Fatalf("ambiguous stored source audio = %+v", detail.Tracks[0].SourceAudio)
			}
		})
	}
}

func TestLibraryReleaseDetailsCountsCurrentlyAvailableSourceVariants(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "song.flac")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	positionID, availableVariantID, missingVariantID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	reader := libraryReleaseDetailReaderFixture{detail: &persistence.LibraryReleaseDetail{
		Tracks: []persistence.LibraryReleaseTrackDetail{{
			ID: positionID,
			Sources: []persistence.LibraryTrackSourceDetail{
				{MediaVariantID: availableVariantID},
				{MediaVariantID: missingVariantID},
			},
		}},
		AudioCandidates: []persistence.LibraryCatalogAudioCandidate{
			{PositionID: positionID, VariantID: &availableVariantID, RootPath: root, RelativePath: "song.flac", SizeBytes: info.Size(), MTime: info.ModTime(), Kind: "source"},
			{PositionID: positionID, VariantID: &missingVariantID, RootPath: root, RelativePath: "absent.flac", Kind: "source"},
		},
	}}
	detail, err := NewLibraryReleaseDetails(reader).Read(context.Background(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if count := detail.Tracks[0].AvailableSourceVariantCount; count == nil || *count != 1 {
		t.Fatalf("available source variant count = %v, want 1", count)
	}
}

func TestResolveLibraryArtistDoesNotChooseFirstAmbiguousCredit(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	mbid := uuid.New()
	if first.String() > second.String() {
		first, second = second, first
	}
	resolution := resolveLibraryArtist(nil, []uuid.UUID{first, second})
	if resolution.Status != LibraryArtistRequired || resolution.EffectiveArtistID != nil {
		t.Fatalf("ambiguous artists were resolved arbitrarily: %+v", resolution)
	}
	invalid := resolveLibraryArtist(&first, []uuid.UUID{second})
	if invalid.Status != LibraryArtistInvalid || invalid.EffectiveArtistID != nil {
		t.Fatalf("non-member explicit artist was accepted: %+v", invalid)
	}
	selected := resolveLibraryArtist(&first, []uuid.UUID{first, second}, map[uuid.UUID]*uuid.UUID{first: &mbid})
	if selected.Status != LibraryArtistExplicit || selected.EffectiveArtistMBID == nil || *selected.EffectiveArtistMBID != mbid {
		t.Fatalf("selected artist identity = %+v", selected)
	}
	ambiguous := resolveLibraryArtist(nil, []uuid.UUID{first}, map[uuid.UUID]*uuid.UUID{first: &mbid})
	if ambiguous.Status != LibraryArtistAutomatic || ambiguous.EffectiveArtistMBID == nil {
		t.Fatalf("sole candidate identity = %+v", ambiguous)
	}
	duplicateMBID := resolveLibraryArtist(&first, []uuid.UUID{first, second}, map[uuid.UUID]*uuid.UUID{first: &mbid, second: &mbid})
	if duplicateMBID.Status != LibraryArtistExplicit || duplicateMBID.EffectiveArtistMBID != nil {
		t.Fatalf("ambiguous MusicBrainz links were exposed: %+v", duplicateMBID)
	}
}

func TestLibraryReleaseDetailsPreservesNotFound(t *testing.T) {
	_, err := NewLibraryReleaseDetails(libraryReleaseDetailReaderFixture{err: persistence.ErrLibraryReleaseNotFound}).Read(context.Background(), uuid.New())
	if !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("not found error = %v", err)
	}
}
