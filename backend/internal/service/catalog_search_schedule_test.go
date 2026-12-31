package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type scheduledSnapshot struct {
	reconcileSnapshotStub
	reads int
}

func (s *scheduledSnapshot) LoadMatchingIdentification(_ context.Context, captures []persistence.IncomingGroupingCapture) error {
	s.reads += len(captures)
	return nil
}

func TestScheduledSearchUsesOnlyRequestedCatalog(t *testing.T) {
	for _, code := range []string{"musicbrainz", "local", "resume", "withEdit"} {
		t.Run(code, func(t *testing.T) {
			id, token := uuid.New(), uuid.New()
			snapshot := fallbackActivationSnapshot(id, domain.MediaVariantID{2}, `{"ALBUM":["Album"],"TITLE":["Track"]}`)
			if code == "withEdit" || code == "resume" {
				snapshot.Groups[0].Group.Manual = true
				snapshot.Groups[0].Authority.Revision = 2
			}
			requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{{
				GroupID: id, RequestedGeneration: 12, ReconciledGeneration: 12, LocalOnly: true,
				ScheduledCatalog: code, ScheduledSearchID: token,
			}}}
			if code == "resume" {
				requests.requests[0].ScheduledCatalog = "musicbrainz"
				requests.requests[0].ResumeScheduledLocal = true
			}
			if code == "withEdit" {
				requests.requests[0].ScheduledCatalog = "musicbrainz"
				requests.requests = append(requests.requests, persistence.IncomingMatchingCurrentRequest{
					GroupID: id, RequestedGeneration: 12, ReconciledGeneration: 12, LocalOnly: true,
				})
			}
			provider := &fallbackActivationProvider{plan: fallbackActivationSource()}
			admission := &fallbackActivationAdmission{}
			local := &reconcileOutageFallbackStub{requests: requests, changes: &persistence.LocalEditionChanges{RefreshMiss: true}}
			layout := MatchingLocalLayoutStage{Stage: MatchingLayoutStage{Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}}}
			reader := &scheduledSnapshot{reconcileSnapshotStub: reconcileSnapshotStub{snapshot}}
			service := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reader, provider, admission, reconcileRiverStub{}, requests).
				WithLocalFallback(local, reconcileLocalLayoutStub{layout: layout})
			delivery := IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}
			if err := service.ReconcileCurrent(t.Context(), delivery); err != nil {
				t.Fatal(err)
			}
			if len(requests.acked) != 0 || local.resolutions != 0 || admission.artist != 0 {
				t.Fatal("scheduled work reopened the primary generation")
			}
			if code == "resume" {
				if local.resumed != token || reader.reads != 0 || local.saveCalls != 0 || len(admission.fallbacks)+len(provider.prepared) != 0 {
					t.Fatal("resuming a saved decision started a new search")
				}
				return
			}
			wantSaves := 0
			if code == "withEdit" {
				wantSaves = 1
			}
			if code == "local" {
				if reader.reads != 0 || local.saveCalls != 1 || len(local.localResult.Evidence) == 0 || len(admission.fallbacks)+len(provider.prepared) != 0 {
					t.Fatal("empty Local result lost or MusicBrainz contacted")
				}
			} else if reader.reads != 1 || local.saveCalls != wantSaves || len(admission.fallbacks) != 1 || admission.fallbacks[0].ScheduledSearchID != token || admission.fallbacks[0].RequestGeneration != 12 {
				t.Fatal("scheduled MusicBrainz delivery lost its token or invoked Local")
			}
		})
	}
}

type scheduleRecorder struct {
	busy                        bool
	localErr                    error
	local, mb                   time.Time
	publishedLocal, publishedMB time.Time
}

func (r *scheduleRecorder) RequiredMusicBrainzWorkReady(context.Context) (bool, error) {
	return r.busy, nil
}

func (r *scheduleRecorder) ScheduleIncomingCatalogSearch(_ context.Context, code string, source *persistence.AutomaticFallbackProviderSource, now time.Time) error {
	if code == "local" && source == nil {
		r.local = now
		return r.localErr
	}
	if code != "musicbrainz" || source == nil || source.ID == uuid.Nil {
		return errors.New("invalid scheduled source")
	}
	r.mb = now
	return nil
}

func (r *scheduleRecorder) SchedulePublishedSearch(_ context.Context, _ persistence.RiverInserter, code string, source *persistence.AutomaticFallbackProviderSource, now time.Time) error {
	if code == "local" && source == nil {
		r.publishedLocal = now
		return nil
	}
	if code != "musicbrainz" || source == nil || source.ID == uuid.Nil {
		return errors.New("invalid published search source")
	}
	r.publishedMB = now
	return nil
}

func TestCatalogScheduleIndependentClocks(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	store := &scheduleRecorder{busy: true}
	resolutions := 0
	var configErr error
	resolve := func(context.Context) (persistence.AutomaticFallbackProviderSource, error) {
		resolutions++
		return fallbackActivationSource(), configErr
	}
	run := func() error {
		now = now.Add(time.Minute)
		return scheduleCatalogSearches(t.Context(), now, store, nil, resolve)
	}
	if err := run(); err != nil || resolutions != 0 || store.local != now || !store.mb.IsZero() || store.publishedLocal != now || !store.publishedMB.IsZero() {
		t.Fatalf("foreground priority: %+v, %v", store, err)
	}
	store.busy = false
	configErr = ErrMusicBrainzConfigurationMissing
	if err := run(); err != nil || resolutions != 1 || store.local != now || !store.mb.IsZero() || store.publishedLocal != now || !store.publishedMB.IsZero() {
		t.Fatalf("missing source blocked Local: %+v, %v", store, err)
	}
	configErr = nil
	store.localErr = errors.New("Local unavailable")
	if err := run(); !errors.Is(err, store.localErr) || store.mb != now || store.local != now || store.publishedLocal != now || store.publishedMB != now {
		t.Fatalf("Local failure blocked MusicBrainz: %+v, %v", store, err)
	}
}
