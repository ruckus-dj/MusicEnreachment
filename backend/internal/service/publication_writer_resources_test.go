package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPublicationWriterResourceConflicts(t *testing.T) {
	epoch, position, otherPosition := uuid.New(), uuid.New(), uuid.New()
	for _, tt := range []struct {
		name     string
		position uuid.UUID
		key      string
		blocked  bool
	}{
		{"same canonical target", otherPosition, "artist/album/one", true},
		{"same position at another target", position, "other/album/two", true},
		{"parent used as a file", otherPosition, "artist/album", true},
		{"sibling file", otherPosition, "artist/album/two", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				coordinator := publication.NewCoordinator()
				unlock, err := coordinator.Acquire(t.Context(), publicationWriterResources(epoch, position, "artist/album/one"))
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				started := make(chan struct{})
				go func() {
					release, err := coordinator.Acquire(t.Context(), publicationWriterResources(epoch, tt.position, tt.key))
					if err != nil {
						return
					}
					defer release()
					close(started)
				}()
				synctest.Wait()
				select {
				case <-started:
					if tt.blocked {
						t.Error("conflicting writer entered while the first writer held authority")
					}
				default:
					if !tt.blocked {
						t.Error("independent writer could not enter")
					}
				}
				unlock()
				<-started
			})
		})
	}
}

func TestPublicationPositionWitnessUsesExactWriterAndResetResources(t *testing.T) {
	position, epoch := uuid.New(), uuid.New()
	for _, tt := range []struct {
		name string
		hold []publication.ResourceLock
		wait bool
	}{
		{"same position", publicationWriterResources(epoch, position, "album/first"), true},
		{"other position", publicationWriterResources(epoch, uuid.New(), "album/second"), false},
		{"reset", []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Exclusive}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				coordinator := publication.NewCoordinator()
				release, err := coordinator.Acquire(t.Context(), tt.hold)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				result := make(chan error, 1)
				go func() {
					unlock, err := acquirePublicationPosition(t.Context(), coordinator, position, publication.Shared)
					if err == nil {
						unlock()
					}
					result <- err
				}()
				synctest.Wait()
				select {
				case err := <-result:
					if tt.wait || err != nil {
						t.Errorf("witness entered before holder released: %v", err)
					}
				default:
					if !tt.wait {
						t.Error("unrelated writer delayed the witness")
					}
					release()
					if err := <-result; err != nil {
						t.Error(err)
					}
				}
			})
		})
	}
}

func TestObsoleteOutputCleanupWaitsForCanonicalWriterAndReset(t *testing.T) {
	epoch, position, operationID := uuid.New(), uuid.New(), uuid.New()
	for _, tt := range []struct {
		name string
		hold []publication.ResourceLock
	}{
		{"canonical target held by another position", publicationWriterResources(epoch, uuid.New(), "canonical-target")},
		{"output reset", []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Exclusive}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				coordinator := publication.NewCoordinator()
				unlock, err := coordinator.Acquire(t.Context(), tt.hold)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				repo := &obsoleteCleanupRepoFake{
					operation:    &persistence.Operation{ID: operationID, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "queued", Attempt: 1},
					authority:    &persistence.ObsoletePublicationOutputCleanup{Epoch: epoch, PositionID: position, RelativePath: "Different spelling"},
					canonicalKey: "canonical-target",
					executeErr:   errors.New("settlement entered"),
				}
				runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{}, coordinator, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- runner.Execute(ctx, operationID, 1) }()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("cleanup escaped the fence: %v", err)
				default:
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("cleanup error = %v, want context cancellation", err)
				}
				unlock()
				if err := runner.Execute(t.Context(), operationID, 1); !errors.Is(err, repo.executeErr) {
					t.Fatalf("unblocked cleanup did not enter settlement: %v", err)
				}
			})
		})
	}
}
