package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type currentAlbumFirstLyricsSettings struct{ firstPreviewSettings }

func (runtime currentAlbumFirstLyricsSettings) ReadPublicationPlanningSettings(ctx context.Context) (settings.RuntimeSettings, error) {
	value, err := runtime.firstPreviewSettings.ReadPublicationPlanningSettings(ctx)
	value.LRCLIBEnabled = true
	return value, err
}

func (currentAlbumFirstLyricsSettings) GetOutputDirectory(context.Context) (string, bool, error) {
	panic("lyrics work must not touch the output directory")
}

func (currentAlbumFirstLyricsSettings) GetToolsDirectory(context.Context) (string, bool, error) {
	panic("lyrics work must not acquire tools")
}

type currentAlbumFirstLyricsFixture struct {
	*currentAlbumFixture
	lookups []persistence.AutomaticAlbumFirstLyricsArgs
	results map[uuid.UUID]persistence.PublicationFirstLyricsResult
	wakes   int
}

func (r *currentAlbumFirstLyricsFixture) ReadPublicationFirstLyricsResult(_ context.Context, id uuid.UUID) (*persistence.PublicationFirstLyricsResult, error) {
	result, ok := r.results[id]
	if !ok {
		return nil, nil
	}
	return &result, nil
}

func (r *currentAlbumFirstLyricsFixture) EnqueueAutomaticAlbumFirstLyrics(_ context.Context, _ persistence.PublicationAutoAlbumRequest, lookups []persistence.AutomaticAlbumFirstLyricsArgs, _ persistence.CurrentFirstLyricsLookupKey, _ persistence.RiverInserter) (bool, error) {
	r.lookups = lookups
	return true, nil
}

func (r *currentAlbumFirstLyricsFixture) ReadAutomaticAlbumFirstLyricsRequest(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	return &r.request, nil
}

func (r *currentAlbumFirstLyricsFixture) SavePublicationFirstLyricsResult(_ context.Context, args persistence.AutomaticAlbumFirstLyricsArgs, _ persistence.PublicationFirstLyricsWriteWitness, result persistence.PublicationFirstLyricsResult, _ persistence.RiverInserter) error {
	r.wakes++
	if _, exists := r.results[args.PositionID]; !exists {
		r.results[args.PositionID] = result
	}
	return nil
}

func (r *currentAlbumFirstLyricsFixture) ReleaseAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error {
	r.wakes++
	return nil
}

func (*currentAlbumFirstLyricsFixture) ExhaustAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error {
	panic("service test does not run River exhaustion")
}

func (*currentAlbumFirstLyricsFixture) ReadPublicationAssetPreparation(context.Context, uuid.UUID, int64, int) (*persistence.PublicationAssetPreparation, error) {
	panic("first lookup must not claim a publication attempt")
}

func (*currentAlbumFirstLyricsFixture) CommitPublicationAssetPreparation(context.Context, persistence.RiverInserter, persistence.PublicationDeliveryGuard, persistence.PublicationAssetCurrentInput, persistence.PublicationPreparedLyrics) (bool, error) {
	panic("first lookup must not settle a publication attempt")
}

type firstLyricsLookupFunc func(context.Context, lrclib.Metadata) (lrclib.LookupResult, error)

func (lookup firstLyricsLookupFunc) Lookup(ctx context.Context, metadata lrclib.Metadata) (lrclib.LookupResult, error) {
	return lookup(ctx, metadata)
}

func TestAutomaticAlbumFirstLyricsDispatcherUsesPositionResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base, runtime, release, position, guard := automaticAdmissionFixture(t)
	snapshot := base.snapshot
	snapshot.Sources = snapshot.Sources[:1]
	snapshot.SourceAssociations = snapshot.SourceAssociations[:1]
	snapshot.SourceAssociations[0].DecisionMethod = "automatic"
	snapshot.EffectiveCover = persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}
	snapshot.EffectiveCoverInput = persistence.PublicationAttemptCoverInput{ReleaseID: release, Revision: 1, Mode: "automatic", State: "absent"}
	duration := 121.25
	snapshot.Sources[0].Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{
		MetadataResultID: uuid.New(), WinningResultID: uuid.New(), DurationSeconds: &duration,
		Tags: map[string][]string{"ARTIST": {"Artist"}, "TITLE": {"Original"}, "ALBUM": {"Album"}},
	}
	base.settings[settings.LRCLIBEnabledKey] = "true"
	fixture := &currentAlbumFirstLyricsFixture{currentAlbumFixture: &currentAlbumFixture{
		automaticAdmissionServiceRepository: base,
		coverReady:                          true,
		request: persistence.PublicationAutoAlbumRequest{
			ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: release, OutputEpoch: guard.OutputEpoch,
			Scope: []persistence.PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{snapshot.Sources[0].Input.WorkID}}},
		},
	}, results: make(map[uuid.UUID]persistence.PublicationFirstLyricsResult)}
	client := libraryPublicationsTestRiver{}
	planning := currentAlbumFirstLyricsSettings{runtime}
	publications := newLibraryPublications(fixture, planning, client, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	owner := uuid.New()
	snapshot.Library.ActiveAttempt = &persistence.LibraryPublicationOperation{ID: owner}
	var busy AutomaticAlbumPositionBusy
	if err := publications.AdmitAutomaticAlbum(ctx, fixture.request); !errors.Is(err, ErrAutomaticAlbumCurrentPositionBusy) ||
		!errors.As(err, &busy) || busy.OwnerOperationID != owner {
		t.Fatalf("dispatch busy error = %v, owner = %v, want %v", err, busy.OwnerOperationID, owner)
	}
	snapshot.Library.ActiveAttempt = nil
	dispatch := func() {
		t.Helper()
		if err := publications.AdmitAutomaticAlbum(ctx, fixture.request); !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) {
			t.Fatalf("dispatch = %v", err)
		}
	}
	dispatch()
	if len(fixture.lookups) != 1 || len(fixture.dispatched) != 0 || fixture.admissionWrites != 0 {
		t.Fatalf("position admitted before exact lyrics result: %+v", fixture)
	}
	args := fixture.lookups[0]
	execution := persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}
	outage := errors.New("injected LRCLIB outage")
	failedLookup := &publicationLyricsLookupFixture{err: outage}
	failedWriter := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, failedLookup), planning, tools.Platform{}, nil)
	if err := failedWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); !errors.Is(err, outage) || len(fixture.results) != 0 || fixture.wakes != 0 {
		t.Fatalf("an outage produced a result or dispatcher wake: %+v, %v", fixture, err)
	}
	if len(failedLookup.metadata) != 1 || failedLookup.metadata[0].Duration != duration || failedLookup.metadata[0].ExactLookupKey() != args.LookupKey {
		t.Fatalf("lookup did not use the exact analysed query: %+v", failedLookup.metadata)
	}
	failedLookup.err = nil
	if err := failedWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); err == nil || len(fixture.results) != 0 || fixture.wakes != 0 {
		t.Fatalf("untyped provider response produced a result or dispatcher wake: %+v, %v", fixture, err)
	}
	currentSources := snapshot.Sources
	snapshot.Sources = nil
	if err := failedWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) ||
		fixture.wakes != 0 || len(failedLookup.metadata) != 2 {
		t.Fatalf("late missing source did not preserve demand without consulting provider: %+v, %v", fixture, err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, fixture.request); !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		t.Fatalf("late dispatcher treated missing source as a successful skip: %v", err)
	}
	snapshot.Sources = currentSources

	stale := firstLyricsLookupFunc(func(_ context.Context, _ lrclib.Metadata) (lrclib.LookupResult, error) {
		snapshot.Sources[0].Input.AnalysedMetadata.Tags["TITLE"] = []string{"Changed"}
		return lrclib.LookupResult{Outcome: lrclib.LookupFound, Found: true, Lyrics: "[00:01.00]old query"}, nil
	})
	staleWriter := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, stale), planning, tools.Platform{}, nil)
	if err := staleWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); err != nil || len(fixture.results) != 0 || fixture.wakes != 1 {
		t.Fatalf("superseded lookup wrote a result or failed to wake: %+v, %v", fixture, err)
	}
	dispatch()
	next := fixture.lookups[0]
	if next.LookupKey == args.LookupKey || len(fixture.dispatched) != 0 || fixture.admissionWrites != 0 {
		t.Fatalf("stale query unlocked publication: %+v", fixture)
	}
	associationID := snapshot.Sources[0].AssociationID
	desired := snapshot.Metadata.Position.Envelope.Desired
	for _, step := range []struct {
		name   string
		change func()
		undo   func()
	}{
		{
			name: "same query under a replaced association",
			change: func() {
				replacement := uuid.New()
				snapshot.Sources[0].AssociationID = replacement
				snapshot.SourceAssociations[0].ID = replacement
			},
			undo: func() {
				snapshot.Sources[0].AssociationID = associationID
				snapshot.SourceAssociations[0].ID = associationID
			},
		},
		{
			name: "manual lyrics selected during lookup",
			change: func() {
				snapshot.Metadata.Position.Envelope.Desired = map[string]librarymetadata.FieldValue{
					"synced_lyrics": librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false),
				}
			},
			undo: func() {
				snapshot.Metadata.Position.Envelope.Desired = desired
			},
		},
	} {
		t.Run(step.name, func(t *testing.T) {
			defer step.undo()
			lookup := firstLyricsLookupFunc(func(_ context.Context, _ lrclib.Metadata) (lrclib.LookupResult, error) {
				step.change()
				return lrclib.LookupResult{Outcome: lrclib.LookupFound, Lyrics: "[00:01.00]stale"}, nil
			})
			writer := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, lookup), planning, tools.Platform{}, nil)
			before := fixture.wakes
			if err := writer.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil ||
				len(fixture.results) != 0 || fixture.wakes != before+1 {
				t.Fatalf("a stale result was saved or not reconsidered: %+v, %v", fixture, err)
			}
		})
	}
	result := &publicationLyricsLookupFixture{result: lrclib.LookupResult{Outcome: lrclib.LookupInstrumental}}
	freshWriter := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, result), planning, tools.Platform{}, nil)
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil || len(fixture.results) != 1 || fixture.wakes != 4 {
		t.Fatalf("replacement input has no definitive absence: %+v, %v", fixture, err)
	}
	snapshot.Library.ActiveAttempt = &persistence.LibraryPublicationOperation{ID: owner}
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil || len(result.metadata) != 1 || fixture.wakes != 5 {
		t.Fatalf("settled lyrics should release duplicate demand even during publication: %+v, %v", result.metadata, err)
	}
	snapshot.Library.ActiveAttempt = nil
	dispatch()
	if len(fixture.dispatched) != 1 || fixture.dispatched[0] != position || fixture.admissionWrites != 0 {
		t.Fatalf("exact absence was not sufficient for position delivery: %+v", fixture)
	}
	positionArgs := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: args.ApplyOperationID, Delivery: args.Delivery, PositionID: position}
	// The transactional recheck must reject an exact query with a stale mode.
	base.settings[settings.MediaPolicyKey] = `{"lyrics_mode":"plain"}`
	if err := publications.AdmitAutomaticAlbumPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}); err != nil || fixture.admissionWrites != 0 || fixture.redispatched != 1 {
		t.Fatalf("stale mode admitted: writes=%d redispatched=%d err=%v", fixture.admissionWrites, fixture.redispatched, err)
	}
	delete(base.settings, settings.MediaPolicyKey)
	if err := publications.AdmitAutomaticAlbumPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}); err != nil || fixture.admissionWrites != 1 {
		t.Fatalf("position did not consume current lyrics fact: %+v, %v", fixture, err)
	}
	if got := fixture.lastFirst.AutomaticAlbumPosition.Lyrics; got.Source != "none" || got.Lyrics != "" || got.WarningCode != "lyrics_instrumental" {
		t.Fatalf("position consumed old query's lyrics: %+v", got)
	}
	snapshot.SourceAssociations[0].DecisionMethod = "manual"
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil ||
		fixture.wakes != 6 || len(result.metadata) != 1 {
		t.Fatalf("manual source did not wake the dispatcher without querying provider: %+v, %v", fixture, err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, fixture.request); !errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired) {
		t.Fatalf("late dispatcher did not surface manual source selection: %v", err)
	}
}
