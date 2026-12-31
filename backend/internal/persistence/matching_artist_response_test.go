package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestValidMatchingDiscographySnapshot(t *testing.T) {
	artist := uuid.NewString()
	release := uuid.NewString()
	valid := ArtistDiscographySnapshot{
		Key:            ArtistDiscographyKey{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config", ArtistMBID: artist},
		ReleaseKeys:    []string{release},
		ReleaseHints:   []ArtistDiscographyReleaseHint{{ReleaseID: release}},
		LastVerifiedAt: time.Now(),
	}
	if !validMatchingDiscographySnapshot(valid) {
		t.Fatal("valid snapshot rejected")
	}
	tests := map[string]func(*ArtistDiscographySnapshot){
		"unverified":    func(s *ArtistDiscographySnapshot) { s.LastVerifiedAt = time.Time{} },
		"missing hints": func(s *ArtistDiscographySnapshot) { s.ReleaseHints = nil },
		"wrong hint": func(s *ArtistDiscographySnapshot) {
			s.ReleaseHints = []ArtistDiscographyReleaseHint{{ReleaseID: uuid.NewString()}}
		},
		"zero release": func(s *ArtistDiscographySnapshot) {
			s.ReleaseKeys = []string{uuid.Nil.String()}
			s.ReleaseHints = []ArtistDiscographyReleaseHint{{ReleaseID: uuid.Nil.String()}}
		},
		"duplicate release": func(s *ArtistDiscographySnapshot) {
			s.ReleaseKeys = []string{release, release}
			s.ReleaseHints = []ArtistDiscographyReleaseHint{{ReleaseID: release}, {ReleaseID: release}}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot := valid
			mutate(&snapshot)
			if validMatchingDiscographySnapshot(snapshot) {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
}
