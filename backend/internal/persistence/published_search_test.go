package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestPublishedSearchBindingTargets(t *testing.T) {
	first, second := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	position, target, track := uuid.New(), uuid.New(), uuid.New()
	album := PublishedAlbum{Positions: map[uuid.UUID]domain.MediaVariantID{position: first, uuid.New(): second}}
	pair := MatchingLayoutDecisionAssignment{FileMemberID: first, ProviderTrackID: track}
	result := PublishedSearchResult{Target: target, Pairs: []MatchingLayoutDecisionAssignment{pair}}
	if tracks, err := result.bindingTargets(album); err != nil || len(tracks) != 1 || tracks[position] != track {
		t.Fatalf("partial bindings = %v, %v", tracks, err)
	}

	withExtraPair := func(source domain.MediaVariantID, id uuid.UUID) PublishedSearchResult {
		return PublishedSearchResult{Target: target, Pairs: []MatchingLayoutDecisionAssignment{
			pair, {FileMemberID: source, ProviderTrackID: id},
		}}
	}
	for name, invalid := range map[string]PublishedSearchResult{
		"missing release": {Pairs: result.Pairs},
		"missing track":   withExtraPair(second, uuid.Nil),
		"unknown source":  withExtraPair(domain.MediaVariantID{3}, uuid.New()),
		"same position":   withExtraPair(first, uuid.New()),
		"same track":      withExtraPair(second, track),
	} {
		if tracks, err := invalid.bindingTargets(album); !errors.Is(err, ErrIncomingMatchConflict) || tracks != nil {
			t.Errorf("%s bindings = %v, %v", name, tracks, err)
		}
	}
	album.Positions[uuid.New()] = first
	if tracks, err := result.bindingTargets(album); !errors.Is(err, ErrIncomingMatchConflict) || tracks != nil {
		t.Fatalf("ambiguous source bindings = %v, %v", tracks, err)
	}
}
