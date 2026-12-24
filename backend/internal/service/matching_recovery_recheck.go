package service

import (
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func recoveryAlternatives(original persistence.ProviderMatchingSnapshot, winner string) ([]string, persistence.ProviderMatchingSnapshot) {
	snapshot := original
	snapshot.Releases = nil
	var ids []string
	for _, release := range original.Releases {
		if release.ProviderKey != winner {
			snapshot.Releases = append(snapshot.Releases, release)
			ids = append(ids, release.ProviderKey)
		}
	}
	return ids, snapshot
}
