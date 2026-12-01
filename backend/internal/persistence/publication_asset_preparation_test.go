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
		{name: "invalid lrc", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "plain text", SHA256: validDigest}, wantError: true},
		{name: "no timestamp", prepared: PublicationPreparedLyrics{Source: "source", Lyrics: "[ar:Artist]\n", SHA256: validDigest}, wantError: true},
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
