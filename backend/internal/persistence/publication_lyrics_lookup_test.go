package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
)

func TestPublicationLyricsLookupStartAndRowValidation(t *testing.T) {
	duration := 90.0
	start := PublicationLyricsLookupStart{
		OperationID: uuid.New(), LookupKey: "key", ReleaseID: uuid.New(), PositionID: uuid.New(),
		CurrentGeneration: uuid.New(), SourceAuthorityRevision: uuid.New(), AssociationID: uuid.New(),
		CanonicalSourceSHA256: sha256.New().Sum(nil),
		Lookup: PublicationRepublishLyricsLookup{
			Enabled: true, Artist: "Artist", Track: "Track", DurationSeconds: &duration,
		},
		SourceTags: map[string][]string{"ARTIST": {"Artist"}},
	}
	if err := start.Validate(); err != nil {
		t.Fatalf("valid start = %v", err)
	}
	invalid := start
	invalid.LookupKey = "metadata:" + publicationTestLyricsSHA("intent")
	if invalid.Validate() == nil {
		t.Fatal("source preparation accepted a metadata intent key")
	}
	invalid = start
	invalid.AssociationID = uuid.Nil
	if invalid.Validate() == nil {
		t.Fatal("source preparation lost association requirement")
	}
	invalid = start
	invalid.Lookup.Enabled = false
	if err := invalid.Validate(); err == nil {
		t.Fatal("disabled lookup start was accepted")
	}
	invalid = start
	invalid.CanonicalSourceSHA256 = make([]byte, 3)
	if err := invalid.Validate(); err == nil {
		t.Fatal("truncated canonical digest was accepted")
	}

	row := &PublicationLyricsLookup{
		LookupKey: "key", ReleaseID: start.ReleaseID, PositionID: start.PositionID,
		CurrentGeneration: start.CurrentGeneration, SourceAuthorityRevision: start.SourceAuthorityRevision,
		AssociationID: start.AssociationID, CanonicalSourceSHA256: start.CanonicalSourceSHA256,
		Lookup: start.Lookup, SourceTags: start.SourceTags, State: PublicationLyricsLookupQueued,
		OperationID: uuid.New(),
	}
	if err := validatePublicationLyricsLookupRow(row); err != nil {
		t.Fatalf("queued row = %v", err)
	}
	row.State = PublicationLyricsLookupReady
	row.Source, row.Lyrics = "lrclib", "[00:01.00]line"
	row.SHA256 = publicationTestLyricsSHA(row.Lyrics)
	if validatePublicationLyricsLookupRow(row) == nil {
		t.Fatal("ready row retained execution ownership")
	}
	row.OperationID = uuid.Nil
	if err := validatePublicationLyricsLookupRow(row); err != nil {
		t.Fatalf("ready row = %v", err)
	}
	row.MetadataIntent = &MetadataSourceIntent{ReleaseID: start.ReleaseID}
	if validatePublicationLyricsLookupRow(row) == nil {
		t.Fatal("metadata result accepted by source republish")
	}
	row.MetadataIntent = nil
	row.WarningCode = "lyrics_lookup_failed"
	if err := validatePublicationLyricsLookupRow(row); err == nil {
		t.Fatal("ready row with a failure warning was accepted")
	}
	row.WarningCode, row.Source, row.Lyrics, row.SHA256 = "", "", "", ""
	row.OperationID = start.OperationID
	row.State, row.SafeError = PublicationLyricsLookupFailed, "lyrics_lookup_failed"
	if err := validatePublicationLyricsLookupRow(row); err != nil {
		t.Fatalf("failed row = %v", err)
	}
}

func publicationTestLyricsSHA(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
