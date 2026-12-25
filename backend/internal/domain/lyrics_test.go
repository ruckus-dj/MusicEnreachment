package domain

import (
	"context"
	"errors"
	"testing"
)

type lyricsAnswer struct {
	value Lyrics
	err   error
}

func (a lyricsAnswer) FindLyrics(context.Context, LyricsTrack, LyricsType) (Lyrics, error) {
	return a.value, a.err
}

func TestFindLyricsPriorityAndEvidence(t *testing.T) {
	plain := lyricsAnswer{value: Lyrics{Type: Plain, Text: "ordinary"}}
	timed := lyricsAnswer{value: Lyrics{Type: Synced, Text: "[00:01]timed"}}
	instrumental := lyricsAnswer{value: Lyrics{Instrumental: true}}
	failed := lyricsAnswer{err: errors.New("unavailable")}
	for _, test := range []struct {
		kind  LyricsType
		order []LyricsProvider
		want  lyricsAnswer
	}{
		{Any, []LyricsProvider{plain, instrumental, timed}, timed},
		{Synced, []LyricsProvider{instrumental, timed}, timed},
		{Any, []LyricsProvider{lyricsAnswer{}, timed}, timed},
		{Any, []LyricsProvider{lyricsAnswer{}, lyricsAnswer{}}, lyricsAnswer{}},
		{Any, []LyricsProvider{plain, lyricsAnswer{value: Lyrics{Type: Plain, Text: "later"}}}, plain},
		{Plain, []LyricsProvider{timed, plain}, plain},
		{Synced, []LyricsProvider{plain}, lyricsAnswer{}},
		{Synced, []LyricsProvider{instrumental, failed}, failed},
		{Any, []LyricsProvider{instrumental, lyricsAnswer{}}, instrumental},
	} {
		got, err := FindLyrics(context.Background(), test.order, LyricsTrack{}, test.kind)
		if got != test.want.value || !errors.Is(err, test.want.err) {
			t.Fatalf("%s: got %+v, %v, want %+v", test.kind, got, err, test.want)
		}
	}
}
