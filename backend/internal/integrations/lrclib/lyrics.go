package lrclib

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

var ErrInvalidLyrics = errors.New("invalid lyrics from LRCLIB")

// Provider shares a single exact request across all three preferences.
type Provider struct {
	Load func(context.Context, Metadata, domain.CatalogMode) (LookupResult, error)
}

func (p Provider) FindLyrics(ctx context.Context, track domain.LyricsTrack, kind domain.LyricsType) (domain.Lyrics, error) {
	reply, err := p.Lookup(ctx, Metadata{Artist: track.Artist, FallbackArtist: track.FallbackArtist, Title: track.Title, Album: track.Album, Duration: track.Duration}, track.Mode, kind)
	if err != nil {
		return domain.Lyrics{}, err
	}
	return reply.Select(kind)
}

// Lookup tries the original credit only after a successful response without
// suitable text. Each exact request has its own cache entry.
func (p Provider) Lookup(ctx context.Context, query Metadata, mode domain.CatalogMode, kind domain.LyricsType) (LookupResult, error) {
	fallback := query.FallbackArtist
	query.FallbackArtist = ""
	first, err := p.Load(ctx, query, mode)
	if err != nil || fallback == "" || fallback == query.Artist {
		return first, err
	}
	selected, err := first.Select(kind)
	if err != nil || selected.Text != "" {
		return first, err
	}
	if err := ctx.Err(); err != nil {
		return LookupResult{}, err
	}
	query.Artist = fallback
	second, err := p.Load(ctx, query, mode)
	if err != nil {
		return second, err
	}
	if second.Outcome == LookupNotFound {
		return first, nil
	}
	if selected.Instrumental {
		alternative, err := second.Select(kind)
		if err != nil {
			return second, err
		}
		if alternative.Text == "" {
			return first, nil
		}
	}
	return second, nil
}

func (reply LookupResult) Select(kind domain.LyricsType) (domain.Lyrics, error) {
	result := domain.Lyrics{Provider: "lrclib"}
	if reply.Track.ID > 0 {
		result.URL = "https://lrclib.net/api/get/" + strconv.FormatInt(reply.Track.ID, 10)
	}
	switch {
	case reply.Track.Instrumental || reply.Outcome == LookupInstrumental:
		result.Instrumental = true
	case reply.Outcome == LookupNotFound:
		return domain.Lyrics{}, nil
	case kind != domain.Plain && (reply.Found || reply.Outcome == LookupFound):
		if LyricsFormat(reply.Lyrics) != "lrc" {
			return domain.Lyrics{}, ErrInvalidLyrics
		}
		result.Type, result.Text = domain.Synced, reply.Lyrics
	case (kind == domain.Any || kind == domain.Plain) && strings.TrimSpace(reply.Track.PlainLyrics) != "":
		if LyricsFormat(reply.Track.PlainLyrics) != "plain" {
			return domain.Lyrics{}, ErrInvalidLyrics
		}
		result.Type, result.Text = domain.Plain, reply.Track.PlainLyrics
	default:
		return domain.Lyrics{}, nil
	}
	return result, nil
}

// LyricsFormat classifies exact tag bytes without normalizing or stripping LRC.
func LyricsFormat(text string) string {
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || strings.ContainsRune(text, 0) || len(text) > 1<<20 {
		return ""
	}
	if _, err := ValidateSyncedLyrics(text); err == nil {
		return "lrc"
	}
	// A damaged or partially timed LRC is not an ordinary text fallback.
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if len(line) > 1 && line[0] == '[' && line[1] >= '0' && line[1] <= '9' && strings.Contains(line, ":") {
			return ""
		}
	}
	return "plain"
}

func AllowedFormat(mode, format string) bool {
	if mode == "" {
		mode = domain.DefaultLyricsMode
	}
	return format == "lrc" && (mode == "synced" || mode == "any") ||
		format == "plain" && (mode == "plain" || mode == "any")
}

// SourceLyrics reports ambiguity only among the best eligible versions.
func SourceLyrics(tags map[string][]string, mode string) (string, bool) {
	var best, format string
	var ambiguous bool
	for key, values := range tags {
		if !strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
			continue
		}
		for _, value := range values {
			candidate := LyricsFormat(value)
			if !AllowedFormat(mode, candidate) || format == "lrc" && candidate == "plain" {
				continue
			}
			if candidate != format {
				best, format, ambiguous = value, candidate, false
			} else if value != best {
				ambiguous = true
			}
		}
	}
	if ambiguous {
		return "", true
	}
	return best, false
}
