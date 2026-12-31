package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestValidateDiscographyKey(t *testing.T) {
	valid := ArtistDiscographyKey{
		ProviderSourceID: uuid.New(), ConfigurationIdentity: "config",
		ArtistMBID: "12345678-1234-1234-1234-123456789abc",
	}
	tests := []struct {
		name string
		key  ArtistDiscographyKey
		want bool
	}{
		{"valid", valid, true},
		{"missing source", ArtistDiscographyKey{ConfigurationIdentity: valid.ConfigurationIdentity, ArtistMBID: valid.ArtistMBID}, false},
		{"missing identity", ArtistDiscographyKey{ProviderSourceID: valid.ProviderSourceID, ArtistMBID: valid.ArtistMBID}, false},
		{"zero artist", ArtistDiscographyKey{ProviderSourceID: valid.ProviderSourceID, ConfigurationIdentity: valid.ConfigurationIdentity, ArtistMBID: uuid.Nil.String()}, false},
		{"noncanonical artist", ArtistDiscographyKey{ProviderSourceID: valid.ProviderSourceID, ConfigurationIdentity: valid.ConfigurationIdentity, ArtistMBID: "12345678-1234-1234-1234-123456789ABC"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateDiscographyKey(tt.key) == nil; got != tt.want {
				t.Fatalf("valid = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNilDiscographyClaimsRejected(t *testing.T) {
	repository := &ProviderCacheRepository{}
	if err := repository.RenewArtistDiscographyClaim(context.Background(), nil, ArtistDiscographyOwner{}); !errors.Is(err, ErrArtistDiscographyClaimStale) {
		t.Fatalf("renew nil claim: %v", err)
	}
	if err := repository.ReleaseArtistDiscographyClaim(context.Background(), nil); !errors.Is(err, ErrArtistDiscographyClaimStale) {
		t.Fatalf("release nil claim: %v", err)
	}
	if err := repository.ResetArtistDiscographyProgress(context.Background(), nil, ArtistDiscographyOwner{}); !errors.Is(err, ErrArtistDiscographyClaimStale) {
		t.Fatalf("reset nil claim: %v", err)
	}
}
