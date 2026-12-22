package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type currentAlbumCoverFixture struct {
	*currentAlbumFixture
	coverRequests int
	coverResult   error
}

func (r *currentAlbumCoverFixture) EnqueueAutomaticAlbumFirstCover(_ context.Context, _ persistence.PublicationAutoAlbumRequest, _, _ uuid.UUID, _ persistence.RiverInserter) (bool, error) {
	r.coverRequests++
	return r.coverResult == nil, r.coverResult
}

type currentAlbumCoverAcquirer struct {
	artworkPreparationFixture
	acquire func(context.Context, uuid.UUID, uuid.UUID) error
}

func (a *currentAlbumCoverAcquirer) AcquireAutomaticFirstCover(ctx context.Context, release, edition uuid.UUID) error {
	return a.acquire(ctx, release, edition)
}

func TestCurrentAutomaticAlbumDispatcherWaitsForCoverProof(t *testing.T) {
	t.Run("linked edition", func(t *testing.T) { testCurrentAutomaticAlbumDispatcherWaitsForCoverProof(t, uuid.New()) })
	t.Run("local edition", func(t *testing.T) { testCurrentAutomaticAlbumDispatcherWaitsForCoverProof(t, uuid.Nil) })
}

func testCurrentAutomaticAlbumDispatcherWaitsForCoverProof(t *testing.T, edition uuid.UUID) {
	t.Helper()
	base, runtime, release, position, guard := automaticAdmissionFixture(t)
	snapshot := base.snapshot
	snapshot.Sources = snapshot.Sources[:1]
	snapshot.SourceAssociations = snapshot.SourceAssociations[:1]
	snapshot.SourceAssociations[0].DecisionMethod = "automatic"
	snapshot.Sources[0].Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{
		MetadataResultID: uuid.New(), WinningResultID: uuid.New(), Tags: map[string][]string{"LYRICS": {"[00:01.00]source"}},
	}
	snapshot.ArtworkEditionMBID = edition
	snapshot.EffectiveCover = persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}
	snapshot.EffectiveCoverInput = persistence.PublicationAttemptCoverInput{ReleaseID: release, Revision: 1, Mode: "automatic", State: "absent"}
	repo := &currentAlbumCoverFixture{currentAlbumFixture: &currentAlbumFixture{
		automaticAdmissionServiceRepository: base,
		request: persistence.PublicationAutoAlbumRequest{
			ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: release, OutputEpoch: guard.OutputEpoch,
			Scope: []persistence.PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{snapshot.Sources[0].Input.WorkID}}},
		},
	}}
	unavailable := errors.New("front temporarily unavailable")
	acquisitions := 0
	artwork := &currentAlbumCoverAcquirer{
		artworkPreparationFixture: artworkPreparationFixture{err: errors.New("legacy artwork must not run")},
		acquire: func(_ context.Context, gotRelease, gotEdition uuid.UUID) error {
			acquisitions++
			if gotRelease != release || gotEdition != snapshot.ArtworkEditionMBID {
				t.Fatalf("acquired artwork for wrong release/edition: %s/%s", gotRelease, gotEdition)
			}
			if acquisitions == 1 {
				return unavailable
			}
			applyCurrentAlbumTestCover(snapshot)
			repo.coverReady = true
			return nil
		},
	}
	publications := newLibraryPublications(repo, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).
		WithPublicationArtwork(artwork)
	ctx := t.Context()
	// A stale request without an eligible output epoch must not route local
	// artwork or dispatch positions simply because a provider isn't required.
	stale := repo.request
	stale.OutputEpoch = uuid.New()
	if err := publications.AdmitAutomaticAlbum(ctx, stale); err != nil || repo.coverRequests != 0 || len(repo.dispatched) != 0 {
		t.Fatalf("ineligible request routed work: %v", err)
	}
	outOfScope := repo.request
	outOfScope.Scope = []persistence.PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{uuid.New()}}}
	if err := publications.AdmitAutomaticAlbum(ctx, outOfScope); !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) || repo.coverRequests != 0 || len(repo.dispatched) != 0 {
		t.Fatalf("request without an authorized source routed work: %v", err)
	}
	dispatch := func() {
		t.Helper()
		if err := publications.AdmitAutomaticAlbum(ctx, repo.request); !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) {
			t.Fatalf("dispatch = %v", err)
		}
	}
	dispatch()
	if repo.coverRequests != 1 || acquisitions != 0 || len(repo.dispatched) != 0 {
		t.Fatalf("dispatcher did not delegate missing cover: requests=%d acquisitions=%d positions=%v", repo.coverRequests, acquisitions, repo.dispatched)
	}
	args := persistence.AutomaticAlbumFirstCoverArgs{
		ApplyOperationID: repo.request.ApplyOperationID, Delivery: repo.request.Delivery, ReleaseID: release,
		EditionID: snapshot.ArtworkEditionMBID, PositionID: position,
	}
	if err := publications.PrepareAutomaticAlbumFirstCover(ctx, args); !errors.Is(err, unavailable) {
		t.Fatalf("temporary outage turned into a cover decision: %v", err)
	}
	dispatch()
	if len(repo.dispatched) != 0 {
		t.Fatalf("delayed front admitted a position: %v", repo.dispatched)
	}
	if err := publications.PrepareAutomaticAlbumFirstCover(ctx, args); err != nil {
		t.Fatal(err)
	}
	// Deliver an older planner observation while the enqueue-side proof
	// already sees the repaired cover. Do not retry or wait for another wake.
	repo.coverReady = false
	repo.coverResult = persistence.ErrAutomaticAlbumFirstCoverSatisfied
	dispatch()
	if acquisitions != 2 || repo.coverRequests != 3 || len(repo.dispatched) != 1 || repo.dispatched[0] != position || artwork.calls != 0 {
		t.Fatalf("current proof did not wake the position: acquisitions=%d positions=%v legacy=%d", acquisitions, repo.dispatched, artwork.calls)
	}
}
