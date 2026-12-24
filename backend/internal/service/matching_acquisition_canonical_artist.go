package service

import (
	"context"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (service *ProviderFetchService) ReadCanonicalMatchingData(ctx context.Context, scope persistence.MatchingCanonicalScope, keys []persistence.MatchingCanonicalKey, artists []string) (persistence.MatchingCanonicalData, error) {
	if service.cache == nil {
		return persistence.MatchingCanonicalData{}, fmt.Errorf("matching canonical data reader is unavailable")
	}
	return service.cache.ReadCanonicalMatchingData(ctx, scope, keys, artists)
}

// Resolve once per admission attempt so every operation in a batch uses
// the same provider configuration. Empty batches never resolve a source.
type acquisitionBatch struct {
	provider matchingAcquisitionProvider
	source   *persistence.AutomaticFallbackProviderSource
}

func (batch *acquisitionBatch) PrepareOperation(ctx context.Context, kind, key string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	if batch.source == nil {
		resolver, ok := batch.provider.(interface {
			ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error)
		})
		if !ok {
			return batch.provider.PrepareOperation(ctx, kind, key, offset, limit, refresh)
		}
		source, err := resolver.ResolveCurrentMusicBrainzSource(ctx)
		if err != nil {
			return nil, err
		}
		batch.source = &source
	}
	return prepareMusicBrainzOperation(*batch.source, kind, key, offset, limit, refresh)
}
