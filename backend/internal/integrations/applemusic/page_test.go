package applemusic

import "testing"

func TestParsePageURLNormalizesExactAlbumAndArtistRoutes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want Page
	}{
		{
			name: "album with slug and tracking",
			raw:  "https://music.apple.com/us/album/album-name/1478281717?uo=4&at=tracking",
			want: Page{Kind: AlbumPage, Storefront: "us", ID: "1478281717", URL: "https://music.apple.com/us/album/album-name/1478281717"},
		},
		{
			name: "album without slug",
			raw:  "https://music.apple.com/ru/album/1478281717",
			want: Page{Kind: AlbumPage, Storefront: "ru", ID: "1478281717", URL: "https://music.apple.com/ru/album/1478281717"},
		},
		{
			name: "artist with percent-encoded slug",
			raw:  "https://music.apple.com/ru/artist/%D0%BA%D0%B8%D1%81-%D0%BA%D0%B8%D1%81/1445549139?l=en",
			want: Page{Kind: ArtistPage, Storefront: "ru", ID: "1445549139", URL: "https://music.apple.com/ru/artist/%D0%BA%D0%B8%D1%81-%D0%BA%D0%B8%D1%81/1445549139"},
		},
		{
			name: "default HTTPS port is canonicalized",
			raw:  "https://music.apple.com:443/gb/album/foo/123?app=music",
			want: Page{Kind: AlbumPage, Storefront: "gb", ID: "123", URL: "https://music.apple.com/gb/album/foo/123"},
		},
		{
			name: "usual tracking parameters are ignored",
			raw:  "https://music.apple.com/us/album/foo/1478281717?uo=4&at=affiliate&l=en&itscg=30200&itsct=campaign",
			want: Page{Kind: AlbumPage, Storefront: "us", ID: "1478281717", URL: "https://music.apple.com/us/album/foo/1478281717"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, ok := ParsePageURL(test.raw)
			if !ok || got != test.want {
				t.Fatalf("ParsePageURL() = %+v, %v; want %+v", got, ok, test.want)
			}
		})
	}
}

func TestParsePageURLRejectsNonExactRoutes(t *testing.T) {
	for _, raw := range []string{
		"",
		"http://music.apple.com/us/album/foo/123",
		"https://itunes.apple.com/us/album/foo/123",
		"https://music.apple.com.evil.example/us/album/foo/123",
		"https://user@music.apple.com/us/album/foo/123",
		"https://music.apple.com:8443/us/album/foo/123",
		"https://music.apple.com/us/song/foo/123",
		"https://music.apple.com/us/music-video/foo/123",
		"https://music.apple.com/us/playlist/foo/123",
		"https://music.apple.com/us/album/foo/123/",
		"https://music.apple.com/us/album/foo/123/extra",
		"https://music.apple.com/us/album/foo/",
		"https://music.apple.com/us/album//123",
		"https://music.apple.com/us/album/../123",
		"https://music.apple.com/us/album/foo%2Fbar/123",
		"https://music.apple.com/us/album/foo/0123",
		"https://music.apple.com/us/album/foo/0",
		"https://music.apple.com/us/album/foo/18446744073709551616",
		"https://music.apple.com/US/album/foo/123",
		"https://music.apple.com/us/Album/foo/123",
		"https://music.apple.com/us/album/foo/123#fragment",
		"https://music.apple.com/us/album/foo/123?i=1478281727",
		"https://music.apple.com/us/album/foo/123?uo=4&i=1478281727",
		"https://music.apple.com/us/album/foo/123?%69=1478281727",
	} {
		if page, ok := ParsePageURL(raw); ok {
			t.Errorf("ParsePageURL(%q) accepted %+v", raw, page)
		}
	}
}

func TestPageURLNormalizers(t *testing.T) {
	album := "https://music.apple.com/us/album/foo/123"
	artist := "https://music.apple.com/ru/artist/bar/456"
	if got, ok := NormalizeAlbumURL(album + "?uo=4"); !ok || got != album {
		t.Fatalf("NormalizeAlbumURL() = %q, %v", got, ok)
	}
	if got, ok := NormalizeArtistURL(artist + "?l=en"); !ok || got != artist {
		t.Fatalf("NormalizeArtistURL() = %q, %v", got, ok)
	}
	if _, ok := NormalizeAlbumURL(artist); ok {
		t.Fatal("NormalizeAlbumURL accepted an artist URL")
	}
	if _, ok := NormalizeArtistURL(album); ok {
		t.Fatal("NormalizeArtistURL accepted an album URL")
	}
}

func TestPageKindString(t *testing.T) {
	if AlbumPage.String() != "album" || ArtistPage.String() != "artist" {
		t.Fatalf("unexpected page kind names: %q %q", AlbumPage.String(), ArtistPage.String())
	}
}
