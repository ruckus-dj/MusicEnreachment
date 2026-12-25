package domain

const DefaultLyricsMode = string(Any)

// MediaPolicy lists enabled providers in priority order, independently of catalogs.
type MediaPolicy struct {
	LyricsMode   string         `json:"lyrics_mode" enum:"synced,plain,any"`
	Lyrics       []string       `json:"lyrics" nullable:"false" doc:"Enabled lyrics providers in order. Supported code is lrclib."`
	Covers       []string       `json:"covers" nullable:"false" doc:"Enabled cover providers in order. Supported codes are apple_music and caa."`
	ArtistImages []string       `json:"artist_images" nullable:"false" doc:"Enabled artist image providers in order. Supported codes are apple_music and wikimedia."`
	RefreshHours map[string]int `json:"refresh_hours" doc:"Hours between successful checks for each provider, including disabled ones. Range 1 to 2562047."`
}
