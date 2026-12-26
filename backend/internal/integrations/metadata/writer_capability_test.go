package metadata

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"go.senan.xyz/taglib"
)

// These are round-trip capability checks, not mocks: the production metadata
// writer must mutate the copied real container and an independent production
// reader must observe the requested canonical values.
func TestMetadataWriterRoundTripsKnownStandardFields(t *testing.T) {
	for _, ext := range []string{".flac", ".mp3", ".m4a", ".mka"} {
		t.Run(ext, func(t *testing.T) {
			contents, err := os.ReadFile(filepath.Join("testdata", "eg"+ext))
			if err != nil {
				t.Fatal(err)
			}
			path := writeMetadataFixture(t, ext, contents)
			want := map[string][]string{
				taglib.Title:                     {"D09 title"},
				taglib.Album:                     {"юность в стиле панк (baby punk version)"},
				taglib.EncodedBy:                 {"Source encoder"},
				taglib.Encoding:                  {"Source encoder version"},
				"ENCODERSETTINGS":                {"Source parameters"},
				taglib.Artist:                    {"Artist One", "Artist Two"},
				taglib.Artists:                   {"Artist One", "Artist Two"},
				taglib.AlbumArtist:               {"Album Artist One", "Album Artist Two"},
				"ALBUMARTISTS":                   {"Album Artist One", "Album Artist Two"},
				taglib.MusicBrainzArtistID:       {"artist-mbid-one", "artist-mbid-two"},
				taglib.MusicBrainzAlbumArtistID:  {"albumartist-mbid-one", "albumartist-mbid-two"},
				taglib.MusicBrainzAlbumID:        {"album-mbid"},
				taglib.MusicBrainzReleaseGroupID: {"releasegroup-mbid"},
				taglib.MusicBrainzTrackID:        {"recording-mbid"},
				taglib.MusicBrainzReleaseTrackID: {"releasetrack-mbid"},
				taglib.ReleaseType:               {"album", "compilation"},
				"RELEASEDATE":                    {"1999-02-03"},
				"DATE":                           {"1998-07"},
				"ALBUMVERSION":                   {"Deluxe Edition"},
				"ASIN":                           {"B001234567"},
				"SCRIPT":                         {"Latn"},
				"SUBTITLE":                       {"Live at the Forum"},
				"DISCSUBTITLE":                   {"Act two"},
				"TRACKNUMBER":                    {"7"},
				"TRACKTOTAL":                     {"12"},
				"DISCNUMBER":                     {"2"},
				"DISCTOTAL":                      {"3"},
				"MOVEMENTNAME":                   {"序曲"},
				"MOVEMENT":                       {"2"},
				"MOVEMENTTOTAL":                  {"7"},
				"BPM":                            {"101"},
				"MOOD":                           {"calm", "driving"},
				"GROUPING":                       {"A series"},
				"COMMENT":                        {"A source comment"},
				"COPYRIGHT":                      {"Copyright statement"},
				"LICENSE":                        {"CC BY 4.0"},
				"WEBSITE":                        {"https://example.org/music"},
				"LANGUAGE":                       {"eng"},
				"TITLESORT":                      {"Title, D09"},
				"ITUNESADVISORY":                 {"1"},
				taglib.Barcode:                   {"0123456789012"},
				taglib.ReleaseCountry:            {"XW"},
				taglib.ReleaseStatus:             {"non-official"},
				"ARTISTSORT":                     {"Artist Sort One", "Artist Sort Two"},
				"LABEL":                          {"Label One", "Label Two"},
				"CATALOGNUMBER":                  {"Catalog One", "Catalog Two"},
				"GENRE":                          {"Genre One", "Genre Two"},
				"COMPOSER":                       {"Composer One 音楽", "Composer, Two"},
				"LYRICIST":                       {"Lyricist One 作詞者", "Lyricist, Two"},
				"CONDUCTOR":                      {"Conductor One", "Conductor, Two"},
				"ARRANGER":                       {"Arranger One", "Arranger, Two"},
				"ENGINEER":                       {"Engineer One", "Engineer, Two"},
				"PRODUCER":                       {"Producer One", "Producer, Two"},
				"REMIXER":                        {"Remixer One", "Remixer, Two"},
				"DJMIXER":                        {"DJ Mixer One", "DJ Mixer, Two"},
				"MIXER":                          {"Mixer One", "Mixer, Two"},
				"DIRECTOR":                       {"Director One 監督", "Director, Two"},
				"MUSICBRAINZ_COMPOSERID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_LYRICISTID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_CONDUCTORID":        {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_ARRANGERID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_ENGINEERID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_PRODUCERID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_REMIXERID":          {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_DJMIXERID":          {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_MIXERID":            {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				"MUSICBRAINZ_DIRECTORID":         {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
				taglib.Lyrics:                    {"[00:01.00]First synced line\n[00:02.50]Second synced line\n"},
			}
			// Performer IDs are paired with their instrument subrole and must keep
			// the same value order as the names. The empty-subrole sentinel repeats
			// the base key on both sides of the pair.
			performerTags := map[string][]string{
				"PERFORMER:GUITAR":                                {"Guitarist, One", "Guitarist (Live)", "Guitarist, One"},
				"MUSICBRAINZ_PERFORMERID:GUITAR":                  {"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"},
				"PERFORMER:PIANO":                                 {"Pianist (First)", "Pianist, Two"},
				"MUSICBRAINZ_PERFORMERID:PIANO":                   {"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004"},
				"PERFORMER:PERFORMER":                             {"Unspecified performer"},
				"MUSICBRAINZ_PERFORMERID:MUSICBRAINZ_PERFORMERID": {"00000000-0000-4000-8000-000000000005"},
			}
			if ext == ".flac" || ext == ".mka" {
				for key, values := range performerTags {
					want[key] = values
				}
			}
			// Contributor names deliberately include commas, Unicode, and ordered
			// multiple values. A lossy TIPL parse is a capability failure, not a
			// reason to rewrite requested values. Duplicate-value behavior is
			// covered separately below so a container's de-duplication is visible.
			imageBytes := generatedPNG(t)
			result, err := (Writer{}).Write(context.Background(), path, want, &Cover{Data: imageBytes, MIME: "image/png"})
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			for key, values := range want {
				assertValues(t, result.Tags, key, values)
			}
			fresh, err := (Reader{}).Read(context.Background(), path, ReadRequest{CoverInspection: true})
			if err != nil {
				t.Fatalf("fresh Read: %v", err)
			}
			for key, values := range want {
				assertValues(t, fresh.Tags, key, values)
			}
			if ext == ".mp3" || ext == ".m4a" {
				for key := range performerTags {
					assertValues(t, result.Tags, key, nil)
					assertValues(t, fresh.Tags, key, nil)
				}
			}
			if result.Cover == nil || result.Cover.Error != "" || !bytes.Equal(result.Cover.Data, imageBytes) {
				t.Fatalf("write cover observation = %#v", result.Cover)
			}
			if fresh.CoverInspection == nil || !fresh.CoverInspection.Observed || fresh.CoverInspection.Cover == nil {
				t.Fatalf("fresh cover inspection = %#v", fresh.CoverInspection)
			}
			if !bytes.Equal(fresh.CoverInspection.Cover.Data, imageBytes) {
				t.Fatal("fresh cover inspection did not return the written cover image bytes")
			}
			if _, err := (Writer{}).Write(context.Background(), path, map[string][]string{"ASIN": {}, "SCRIPT": {}}, nil); err != nil {
				t.Fatalf("delete release identifiers: %v", err)
			}
			deleted, err := (Reader{}).Read(context.Background(), path, ReadRequest{})
			if err != nil {
				t.Fatalf("fresh Read after deleting release identifiers: %v", err)
			}
			for _, key := range []string{"ASIN", "SCRIPT"} {
				if _, exists := deleted.Tags[key]; exists {
					t.Errorf("deleted %s remains after fresh read: %#v", key, deleted.Tags[key])
				}
			}
		})
	}
}

func TestMetadataWriterKeepsOnlyTheContainerSelectedMusicalKeyAlias(t *testing.T) {
	for _, test := range []struct {
		ext      string
		valueKey string
		clearKey string
	}{
		{ext: ".mp3", valueKey: "INITIALKEY", clearKey: "KEY"},
		{ext: ".m4a", valueKey: "INITIALKEY", clearKey: "KEY"},
		{ext: ".flac", valueKey: "KEY", clearKey: "INITIALKEY"},
		{ext: ".mka", valueKey: "KEY", clearKey: "INITIALKEY"},
	} {
		t.Run(test.ext, func(t *testing.T) {
			contents, err := os.ReadFile(filepath.Join("testdata", "eg"+test.ext))
			if err != nil {
				t.Fatal(err)
			}
			path := writeMetadataFixture(t, test.ext, contents)
			requested := map[string][]string{test.valueKey: {"D♭ minor"}, test.clearKey: {}}
			written, err := (Writer{}).Write(context.Background(), path, requested, nil)
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			assertValues(t, written.Tags, test.valueKey, []string{"D♭ minor"})
			assertValues(t, written.Tags, test.clearKey, nil)
			fresh, err := (Reader{}).Read(context.Background(), path, ReadRequest{})
			if err != nil {
				t.Fatalf("fresh Read: %v", err)
			}
			assertValues(t, fresh.Tags, test.valueKey, []string{"D♭ minor"})
			assertValues(t, fresh.Tags, test.clearKey, nil)
		})
	}
}

func TestMetadataWriterRoundTripsDuplicateContributorValues(t *testing.T) {
	for _, ext := range []string{".flac", ".mp3", ".m4a", ".mka"} {
		t.Run(ext, func(t *testing.T) {
			contents, err := os.ReadFile(filepath.Join("testdata", "eg"+ext))
			if err != nil {
				t.Fatal(err)
			}
			path := writeMetadataFixture(t, ext, contents)
			want := map[string][]string{
				"COMPOSER":  {"Same Contributor", "Same Contributor"},
				"LYRICIST":  {"Same Contributor", "Same Contributor"},
				"CONDUCTOR": {"Same Contributor", "Same Contributor"},
				"ARRANGER":  {"Same Contributor", "Same Contributor"},
				"ENGINEER":  {"Same Contributor", "Same Contributor"},
				"PRODUCER":  {"Same Contributor", "Same Contributor"},
				"REMIXER":   {"Same Contributor", "Same Contributor"},
				"DJMIXER":   {"Same Contributor", "Same Contributor"},
				"MIXER":     {"Same Contributor", "Same Contributor"},
			}
			result, err := (Writer{}).Write(context.Background(), path, want, nil)
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			for key, values := range want {
				assertValues(t, result.Tags, key, values)
			}
			fresh, err := (Reader{}).Read(context.Background(), path, ReadRequest{})
			if err != nil {
				t.Fatalf("fresh Read: %v", err)
			}
			for key, values := range want {
				assertValues(t, fresh.Tags, key, values)
			}
		})
	}
}

// TestTagLibDirectMPEGProducerCommaIsAnUpstreamLimitation records the TagLib
// behavior that the production writer adapter exists to avoid. TagLib's
// normalized MPEG writer serializes PRODUCER as a comma-joined TIPL value, so a
// direct fresh TagLib read splits "Producer, Two" into separate values. This
// regression documents why Writer.Write routes canonical contributor roles
// through native aliases; the production round-trip matrix above is the hard
// contract, not this upstream serialization.
func TestTagLibDirectMPEGProducerCommaIsAnUpstreamLimitation(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("testdata", "eg.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	path := writeMetadataFixture(t, ".mp3", contents)
	if err := taglib.WriteTags(path, map[string][]string{"PRODUCER": {"Producer One", "Producer, Two"}}, taglib.Clear); err != nil {
		t.Fatalf("direct WriteTags: %v", err)
	}
	got, err := taglib.ReadTags(path)
	if err != nil {
		t.Fatalf("direct fresh ReadTags: %v", err)
	}
	assertValues(t, got, "PRODUCER", []string{"Producer One", "Producer", " Two"})
}

func generatedPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	img.Set(1, 0, color.RGBA{G: 255, A: 255})
	img.Set(0, 1, color.RGBA{B: 255, A: 255})
	img.Set(1, 1, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatalf("encode test cover: %v", err)
	}
	return encoded.Bytes()
}
