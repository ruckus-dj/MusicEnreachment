package persistence

import (
	"testing"

	"github.com/google/uuid"
)

func artistPhotoProviderRecord(provider, imageURL, sourceURL, license string) LibraryArtistPhotoRecord {
	return LibraryArtistPhotoRecord{
		ConfigIdentity: "config-1",
		ArtistMBID:     uuid.New(),
		Provider:       provider,
		ImageURL:       imageURL,
		SourceURL:      sourceURL,
		Author:         "",
		License:        license,
		Data:           []byte("thumbnail"),
		MIME:           "image/png",
		Width:          8,
		Height:         6,
	}
}

func TestValidateLibraryArtistPhotoProviderAttribution(t *testing.T) {
	const (
		appleArtistURL = "https://music.apple.com/us/artist/mira/123"
		commonsImage   = "https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png"
		commonsSource  = "https://commons.wikimedia.org/wiki/File:Photo.png"
	)
	for _, test := range []struct {
		name    string
		record  LibraryArtistPhotoRecord
		wantErr bool
	}{
		{
			name:   "legacy empty provider defaults to commons",
			record: artistPhotoProviderRecord("", commonsImage, commonsSource, "CC BY-SA 4.0"),
		},
		{
			name:   "apple music artist page without license",
			record: artistPhotoProviderRecord(LibraryArtistPhotoProviderAppleMusic, appleArtistURL, appleArtistURL, ""),
		},
		{
			name:    "apple music requires artist page",
			record:  artistPhotoProviderRecord(LibraryArtistPhotoProviderAppleMusic, "https://music.apple.com/us/album/mira/123", "https://music.apple.com/us/album/mira/123", ""),
			wantErr: true,
		},
		{
			name:    "apple music rejects commons source",
			record:  artistPhotoProviderRecord(LibraryArtistPhotoProviderAppleMusic, appleArtistURL, commonsSource, ""),
			wantErr: true,
		},
		{
			name:    "commons still requires a license",
			record:  artistPhotoProviderRecord("", commonsImage, commonsSource, ""),
			wantErr: true,
		},
		{
			name:    "unknown provider",
			record:  artistPhotoProviderRecord("audio-db", commonsImage, commonsSource, "CC BY-SA 4.0"),
			wantErr: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			normalized, err := validateLibraryArtistPhotoRecord(test.record, false)
			if (err != nil) != test.wantErr {
				t.Fatalf("validate error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && normalized.Provider == "" {
				t.Fatal("normalized provider is empty")
			}
			if test.wantErr {
				assertInvalidArtistPhotoSave(t, test.record)
			}
		})
	}
}

func TestSaveLibraryArtistPhotoRejectsInvalidInputBeforeStorage(t *testing.T) {
	commons := artistPhotoProviderRecord("",
		"https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png",
		"https://commons.wikimedia.org/wiki/File:Photo.png", "CC BY-SA 4.0")
	const page = "https://music.apple.com/us/artist/mira/123"
	apple := artistPhotoProviderRecord(LibraryArtistPhotoProviderAppleMusic, page, page, "")
	license := "https://creativecommons.org/licenses/by/4.0/"
	for _, test := range []struct {
		name   string
		base   LibraryArtistPhotoRecord
		change func(*LibraryArtistPhotoRecord)
	}{
		{"unverified image URL", commons, func(r *LibraryArtistPhotoRecord) { r.ImageURL = "https://example.invalid/photo.png" }},
		{"unverified source URL", commons, func(r *LibraryArtistPhotoRecord) { r.SourceURL = "https://example.invalid/photo" }},
		{"unsupported MIME", commons, func(r *LibraryArtistPhotoRecord) { r.MIME = "text/html" }},
		{"oversized dimensions", commons, func(r *LibraryArtistPhotoRecord) { r.Width = MaxLibraryArtistPhotoDimension + 1 }},
		{"empty image", commons, func(r *LibraryArtistPhotoRecord) { r.Data = nil }},
		{"blank license", commons, func(r *LibraryArtistPhotoRecord) { r.License = " " }},
		{"license URL on Apple Music", apple, func(r *LibraryArtistPhotoRecord) { r.LicenseURL = &license }},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := test.base
			test.change(&record)
			assertInvalidArtistPhotoSave(t, record)
		})
	}
}

func assertInvalidArtistPhotoSave(t *testing.T, record LibraryArtistPhotoRecord) {
	t.Helper()
	// Invalid records must fail before the repository needs a connection.
	var repository LibraryRepository
	if err := repository.SaveLibraryArtistPhoto(t.Context(), record); err == nil {
		t.Fatal("save accepted invalid photo")
	}
}

func TestCanonicalAppleMusicArtistURLFollowsExactPageValidation(t *testing.T) {
	for _, test := range []struct {
		name  string
		raw   string
		want  string
		valid bool
	}{
		{name: "artist page", raw: "https://music.apple.com/us/artist/mira/123", want: "https://music.apple.com/us/artist/mira/123", valid: true},
		{name: "artist without slug", raw: "https://music.apple.com/ru/artist/123", want: "https://music.apple.com/ru/artist/123", valid: true},
		{name: "album page", raw: "https://music.apple.com/us/album/mira/123"},
		{name: "other host", raw: "https://example.invalid/us/artist/mira/123"},
		{name: "http", raw: "http://music.apple.com/us/artist/mira/123"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := canonicalAppleMusicArtistURL(test.raw)
			if ok != test.valid || got != test.want {
				t.Fatalf("canonicalAppleMusicArtistURL(%q) = (%q, %v), want (%q, %v)",
					test.raw, got, ok, test.want, test.valid)
			}
		})
	}
}
