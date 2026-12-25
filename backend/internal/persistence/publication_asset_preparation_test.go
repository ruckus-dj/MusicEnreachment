package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestPublicationPreparedLyricsValidation(t *testing.T) {
	lyrics := "[00:01.00]hello\n[00:02.50]world\n"
	digest := sha256.Sum256([]byte(lyrics))
	validDigest := hex.EncodeToString(digest[:])
	for _, test := range []struct {
		name      string
		prepared  PublicationPreparedLyrics
		wantError bool
	}{
		{name: "settled absence", prepared: PublicationPreparedLyrics{Source: "none"}},
		{name: "settled absence warning", prepared: PublicationPreparedLyrics{Source: "none", WarningCode: "lyrics_lookup_failed"}},
		{name: "source lyrics", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: validDigest}},
		{name: "lrclib lyrics", prepared: PublicationPreparedLyrics{Source: "lrclib", Lyrics: lyrics, SHA256: validDigest}},
		{name: "none with text", prepared: PublicationPreparedLyrics{Source: "none", Lyrics: lyrics}, wantError: true},
		{name: "none with digest", prepared: PublicationPreparedLyrics{Source: "none", SHA256: validDigest}, wantError: true},
		{name: "none with unsupported warning", prepared: PublicationPreparedLyrics{Source: "none", WarningCode: "cover_failed"}, wantError: true},
		{name: "unknown source", prepared: PublicationPreparedLyrics{Source: "unknown"}, wantError: true},
		{name: "text with warning", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: validDigest, WarningCode: "lyrics_lookup_failed"}, wantError: true},
		{name: "default accepts plain", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "plain text", SHA256: testAssetDigest("plain text")}},
		{name: "synced rejects plain", prepared: PublicationPreparedLyrics{Mode: "synced", Source: "source", Lyrics: "plain text", SHA256: testAssetDigest("plain text")}, wantError: true},
		{name: "manual requires timestamp", prepared: PublicationPreparedLyrics{Source: "manual", Lyrics: "[ar:Artist]\n", SHA256: testAssetDigest("[ar:Artist]\n")}, wantError: true},
		{name: "digest mismatch", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: strings.Repeat("0", 64)}, wantError: true},
		{name: "uppercase digest", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: strings.ToUpper(validDigest)}, wantError: true},
		{name: "oversized lyrics", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "[00:01.00]" + strings.Repeat("a", maxPublicationPreparedLyricsBytes), SHA256: validDigest}, wantError: true},
		{name: "invalid utf8", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "[00:01.00]\xff", SHA256: validDigest}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.prepared.Validate(); (err != nil) != test.wantError {
				t.Fatalf("Validate() error = %v, wantError %t", err, test.wantError)
			}
		})
	}
}

func TestFirstLyricsSelectsExactStoredVariant(t *testing.T) {
	synced, plain := "[00:01]line", "line\r\n"
	a, b := sha256.Sum256([]byte(synced)), sha256.Sum256([]byte(plain))
	result := PublicationFirstLyricsResult{Outcome: "found", Lyrics: &synced, LyricsSHA256: a[:], PlainLyrics: &plain, PlainSHA256: b[:]}
	for mode, want := range map[string]string{"synced": synced, "any": synced, "plain": plain} {
		got, err := result.Prepared(mode)
		if err != nil || got.Lyrics != want {
			t.Fatalf("%s: %+v, %v", mode, got, err)
		}
	}
	result.Lyrics, result.LyricsSHA256 = &plain, b[:]
	if _, err := result.Prepared("any"); err == nil {
		t.Fatal("accepted plain text in the synced field of a found result")
	}
	result.Outcome, result.Lyrics, result.LyricsSHA256 = "no_synced_lyrics", nil, nil
	if got, err := result.Prepared("synced"); err != nil || got.Source != "none" {
		t.Fatalf("plain leaked into synced publication: %+v, %v", got, err)
	}
	if got, err := result.Prepared("any"); err != nil || got.Lyrics != plain {
		t.Fatalf("lost plain fallback: %+v, %v", got, err)
	}
	result.PlainSHA256 = a[:]
	if _, err := result.Prepared("plain"); err == nil {
		t.Fatal("accepted wrong plain digest")
	}
}
