package settings_test

import (
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestMusicBrainzBasicAuthValidation(t *testing.T) {
	tests := []struct {
		name, mode, url, username, password string
		valid                               bool
	}{
		{"https", "self-hosted", "https://example.test", "user", "secret", true},
		{"http", "self-hosted", "http://example.test", "user", "secret", false},
		{"public", "public", "", "user", "secret", false},
		{"colon", "self-hosted", "https://example.test", "user:name", "secret", false},
		{"control", "self-hosted", "https://example.test", "user\nname", "secret", false},
		{"password control", "self-hosted", "https://example.test", "user", "secret\n", false},
		{"public host", "self-hosted", "https://musicbrainz.org", "user", "secret", false},
		{"public subdomain", "self-hosted", "https://test.musicbrainz.org", "user", "secret", false},
		{"empty user", "self-hosted", "https://example.test", "", "secret", false},
		{"empty password", "self-hosted", "https://example.test", "user", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := settings.ValidateMusicBrainzBasicAuth(tt.mode, tt.url, &settings.MusicBrainzBasicAuthEdit{Username: tt.username, Password: tt.password})
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, error=%v", tt.valid, err)
			}
		})
	}
}
