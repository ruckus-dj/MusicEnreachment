package service

import (
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestMatchingRecheckScopeFencesAllEndpointsWithoutBlockingSiblings(t *testing.T) {
	epoch, predecessor, target, sibling := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, tt := range []struct {
		name string
		hold []publication.ResourceLock
		wait bool
	}{
		{"predecessor position", publicationWriterResources(epoch, predecessor, "elsewhere"), true},
		{"target path", publicationWriterResources(epoch, sibling, "artist/album/new.flac"), true},
		{"destination ancestor as a file", publicationWriterResources(epoch, sibling, "artist/album"), true},
		{"unrelated sibling", publicationWriterResources(epoch, sibling, "artist/album/sibling.flac"), false},
		{"output reset", []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Exclusive}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := &LibraryPublications{coordinator: publication.NewCoordinator()}
				unlock, err := service.coordinator.Acquire(t.Context(), tt.hold)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				done := make(chan error, 1)
				go func() {
					release, err := service.acquireMatchingRecheckPublicationScope(t.Context(), []persistence.MatchingRecheckPublicationEndpoint{
						{Epoch: epoch, PositionID: target, CanonicalKey: "artist/album/new.flac"},
						{Epoch: epoch, PositionID: predecessor, CanonicalKey: "artist/album/old.flac"},
					})
					if err == nil {
						release()
					}
					done <- err
				}()
				synctest.Wait()
				select {
				case err := <-done:
					if tt.wait || err != nil {
						t.Errorf("recheck entered while holder had authority: %v", err)
					}
				default:
					if !tt.wait {
						t.Error("unrelated writer delayed the recheck")
					}
					unlock()
					if err := <-done; err != nil {
						t.Error(err)
					}
				}
			})
		})
	}
}
