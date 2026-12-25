package domain

import "context"

type LyricsType string

const (
	Synced LyricsType = "synced"
	Plain  LyricsType = "plain"
	Any    LyricsType = "any"
)

// LyricsTrack freezes the effective recording, artist and release data.
// Keep fractional seconds for providers supporting exact duration queries.
type LyricsTrack struct {
	Artist, FallbackArtist, Title, Album string
	Duration                             float64
	Mode                                 CatalogMode
}

type Lyrics struct {
	Type         LyricsType
	Text         string
	Instrumental bool
	Provider     string
	URL          string
}

type LyricsProvider interface {
	FindLyrics(context.Context, LyricsTrack, LyricsType) (Lyrics, error)
}

// FindLyrics keeps the first plain fallback while looking for a timed version.
// An incomplete search cannot establish absence or an instrumental recording.
func FindLyrics(ctx context.Context, providers []LyricsProvider, track LyricsTrack, kind LyricsType) (Lyrics, error) {
	var plain, instrumental Lyrics
	var failure error
	for _, provider := range providers {
		if err := ctx.Err(); err != nil {
			return Lyrics{}, err
		}
		result, err := provider.FindLyrics(ctx, track, kind)
		if ctx.Err() != nil {
			return Lyrics{}, ctx.Err()
		}
		switch {
		case err != nil:
			if failure == nil {
				failure = err
			}
		case result.Instrumental:
			if !instrumental.Instrumental {
				instrumental = result
				instrumental.Text, instrumental.Type = "", ""
			}
		case result.Text == "":
		case result.Type == kind || kind == Any && result.Type == Synced:
			return result, nil
		case kind == Any && result.Type == Plain && plain.Text == "":
			plain = result
		}
	}
	if plain.Text != "" {
		return plain, nil
	}
	if failure != nil {
		return Lyrics{}, failure
	}
	return instrumental, ctx.Err()
}
