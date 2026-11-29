package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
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
	artistID, releaseID, trackID, positionID, variantID, rootID, locationID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistName := "Local Artist"
	policy := "policy-v1"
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
				MediaVariantID: variantID, Selected: true, Compatible: true, DecisionMethod: "automatic", PolicyVersion: &policy,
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
	if source.MediaVariantID != variantID || source.DecisionMethod != "automatic" || source.PolicyVersion == nil || len(source.Locations) != 1 || source.Locations[0].RootID != rootID || source.Locations[0].LocationID != locationID {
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
