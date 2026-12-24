package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

var ErrInvalidResponse = errors.New("invalid accepted matching acquisition response")

// ArtistHydration reads only responses owned by the durable run. Recording
// cards missing from these layouts are scheduled separately by the worker.
type ArtistHydration struct {
	RunID         uuid.UUID
	Input, Output json.RawMessage
	Read          func(context.Context, uuid.UUID, uuid.UUID, string, string) (*persistence.MatchingArtistResponse, error)
}

type ReleaseReceipt struct {
	RequestID  uuid.UUID `json:"request_id"`
	CacheKey   string    `json:"cache_key"`
	PayloadSHA string    `json:"payload_sha256"`
}

type artistSelection struct {
	Hydration             persistence.MatchingArtistHydrationOutput
	Receipts              []ReleaseReceipt
	CanonicalDependencies *persistence.MatchingCanonicalDependencies
	Releases              []catalogdb.MatchingRelease
}

func (snapshot *ArtistHydration) candidates(ctx context.Context) (artistSelection, error) {
	if snapshot.Read == nil {
		return artistSelection{}, ErrCacheMiss
	}
	var phaseInput struct {
		ReleaseIDs            []string                                   `json:"release_ids"`
		CanonicalMode         string                                     `json:"canonical_mode"`
		CanonicalDependencies *persistence.MatchingCanonicalDependencies `json:"canonical_dependencies"`
		RankedReleaseIDs      []string                                   `json:"ranked_release_ids"`
	}
	var phaseOutput persistence.MatchingArtistHydrationOutput
	if json.Unmarshal(snapshot.Input, &phaseInput) != nil || json.Unmarshal(snapshot.Output, &phaseOutput) != nil {
		return artistSelection{}, fmt.Errorf("saved matching release hydration manifest is invalid")
	}
	if phaseInput.CanonicalMode != "canonical_artist_v1" || phaseOutput.CanonicalMode != phaseInput.CanonicalMode ||
		phaseInput.CanonicalDependencies == nil || len(phaseInput.ReleaseIDs) != 0 ||
		phaseOutput.RecordingLookups != nil {
		return artistSelection{}, fmt.Errorf("unsupported or invalid canonical release hydration manifest")
	}
	phaseInput.ReleaseIDs = append([]string(nil), phaseInput.RankedReleaseIDs...)
	sort.Strings(phaseInput.ReleaseIDs)
	if len(phaseInput.ReleaseIDs) == 0 || len(phaseInput.ReleaseIDs) > persistence.MatchingReleaseShortlistLimit || len(phaseInput.ReleaseIDs) != len(phaseOutput.Lookups) {
		return artistSelection{}, fmt.Errorf("saved matching release hydration manifest is invalid")
	}
	releases := make([]catalogdb.MatchingRelease, 0, len(phaseOutput.Lookups))
	provenance := make([]ReleaseReceipt, 0, len(phaseOutput.Lookups))
	for index, lookup := range phaseOutput.Lookups {
		id, err := CanonicalMBID(lookup.ReleaseID)
		if err != nil || id == uuid.Nil.String() || id != lookup.ReleaseID || id != phaseInput.ReleaseIDs[index] ||
			(index > 0 && phaseInput.ReleaseIDs[index-1] == id) || lookup.RequestID == uuid.Nil || lookup.CacheKey != LookupKey("release", id) {
			return artistSelection{}, fmt.Errorf("saved matching release lookup descriptor is invalid")
		}
		response, err := snapshot.Read(ctx, snapshot.RunID, lookup.RequestID, "provider_release_lookup", lookup.CacheKey)
		if err != nil {
			return artistSelection{}, err
		}
		if response == nil {
			return artistSelection{}, ErrCacheMiss
		}
		if err := musicbrainz.ValidateLookupPayload("release", id, response.Payload); err != nil {
			return artistSelection{}, fmt.Errorf("accepted selected release response is malformed: %w", ErrInvalidResponse)
		}
		if _, err := canonicalSelectedReleaseDependencies(id, response); err != nil {
			return artistSelection{}, err
		}
		found := false
		for _, ref := range phaseInput.CanonicalDependencies.Entities {
			if ref.Kind == "release" && ref.MBID == id && !ref.Absent && ref.ContentRevision > 0 {
				found = true
				break
			}
		}
		if !found {
			return artistSelection{}, fmt.Errorf("canonical release header reference is missing")
		}
		releases = append(releases, response.Projection.Releases[0])
		payloadDigest := sha256.Sum256(response.Payload)
		provenance = append(provenance, ReleaseReceipt{RequestID: lookup.RequestID, CacheKey: lookup.CacheKey, PayloadSHA: fmt.Sprintf("%x", payloadDigest[:])})
	}
	return artistSelection{Releases: releases, Hydration: phaseOutput, Receipts: provenance, CanonicalDependencies: phaseInput.CanonicalDependencies}, nil
}

// Selected receipts retain the full projection; header-only receipts cannot
// authorize release hydration even if they refer to the same cache key.
func canonicalSelectedReleaseDependencies(id string, receipt *persistence.MatchingArtistResponse) (*persistence.MatchingCanonicalDependencies, error) {
	if receipt == nil || receipt.Kind != "provider_release_lookup" || receipt.CacheKey != LookupKey("release", id) ||
		receipt.Role != "" || receipt.Canonical != nil || receipt.Projection == nil || receipt.Projection.CanonicalDependencies == nil {
		return nil, fmt.Errorf("selected canonical release receipt is invalid")
	}
	projection := receipt.Projection
	deps, err := projection.SelectedReleaseDependencies(id)
	if err != nil {
		return nil, err
	}
	if projection.Source.ID != deps.Scope.ProviderSourceID || projection.Source.ConfigurationIdentity != deps.Scope.ConfigurationIdentity ||
		len(projection.Releases) != 1 || projection.Releases[0].ProviderKey != id || !projection.Releases[0].Complete {
		return nil, fmt.Errorf("selected canonical release projection is invalid")
	}
	cached := projection.Responses[receipt.CacheKey]
	if cached == nil || (cached.Revision == nil) != (receipt.Revision == nil) ||
		(cached.Revision != nil && *cached.Revision != *receipt.Revision) {
		return nil, fmt.Errorf("selected canonical release response is invalid")
	}
	actual, err := CanonicalJSON(receipt.Payload)
	if err != nil {
		return nil, fmt.Errorf("selected canonical release response is invalid")
	}
	saved, err := CanonicalJSON(cached.Payload)
	if err != nil || !bytes.Equal(actual, saved) {
		return nil, fmt.Errorf("selected canonical release response differs from projection")
	}
	return deps, nil
}
