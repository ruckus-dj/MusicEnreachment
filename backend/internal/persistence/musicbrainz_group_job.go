package persistence

import "github.com/riverqueue/river"

func (MusicBrainzGroupArgs) Kind() string { return "musicbrainz_release_group_v1" }

func (MusicBrainzGroupArgs) InsertOpts() river.InsertOpts {
	opts := (MusicBrainzArtistCardArgs{}).InsertOpts()
	opts.Priority = 4
	return opts
}
