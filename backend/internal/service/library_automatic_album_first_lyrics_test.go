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

type currentAlbumFirstLyricsSettings struct {
	firstPreviewSettings
	mode *string
}

func (runtime currentAlbumFirstLyricsSettings) ReadPublicationPlanningSettings(ctx context.Context) (settings.RuntimeSettings, error) {
	value, err := runtime.firstPreviewSettings.ReadPublicationPlanningSettings(ctx)
	value.LRCLIBEnabled = true
	value.LyricsMode = *runtime.mode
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

func (r *currentAlbumFirstLyricsFixture) ReadPublicationFirstLyricsResult(_ context.Context, id uuid.UUID, key string) (*persistence.PublicationFirstLyricsResult, int64, error) {
	result := r.results[id]
	if result.LookupKey != key {
		return nil, result.Version, nil
	}
	return &result, result.Version, nil
}

func (r *currentAlbumFirstLyricsFixture) EnqueueAutomaticAlbumFirstLyrics(_ context.Context, _ persistence.PublicationAutoAlbumRequest, lookups []persistence.AutomaticAlbumFirstLyricsArgs, _ persistence.RiverInserter) (bool, error) {
	r.lookups = lookups
	return true, nil
}

func (r *currentAlbumFirstLyricsFixture) ReadAutomaticAlbumFirstLyricsRequest(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	return &r.request, nil
}

func (r *currentAlbumFirstLyricsFixture) SavePublicationFirstLyricsResult(_ context.Context, args persistence.AutomaticAlbumFirstLyricsArgs, witness persistence.PublicationFirstLyricsWriteWitness, result persistence.PublicationFirstLyricsResult, _ persistence.RiverInserter) error {
	if r.results[args.PositionID].Version != witness.ExpectedVersion {
		return persistence.ErrPublicationAdmissionConflict
	}
	r.wakes++
	result.LookupKey, result.Version = args.LookupKey, witness.ExpectedVersion+1
	r.results[args.PositionID] = result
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

func newCurrentAlbumFirstLyricsFixture(t *testing.T) (*currentAlbumFirstLyricsFixture, currentAlbumFirstLyricsSettings) {
	t.Helper()
	base, runtime, release, position, guard := automaticAdmissionFixture(t)
	snapshot := base.snapshot
	snapshot.Sources = snapshot.Sources[:1]
	snapshot.SourceAssociations = snapshot.SourceAssociations[:1]
	snapshot.SourceAssociations[0].DecisionMethod = "automatic"
	snapshot.EffectiveCover = persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}
	snapshot.EffectiveCoverInput = persistence.PublicationAttemptCoverInput{ReleaseID: release, Revision: 1, Mode: "automatic", State: "absent"}
	snapshot.Sources[0].Input.LyricsMatch = lrclib.Metadata{
		Artist: "Zeta feat. Alpha & Beta", Title: "Projected track", Album: "Projected release", Duration: 121.25,
	}
	duration := 119.5
	snapshot.Sources[0].Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{
		MetadataResultID: uuid.New(), WinningResultID: uuid.New(), DurationSeconds: &duration,
		Tags: map[string][]string{"ARTIST": {"Local A", "Local B"}, "TITLE": {"Original", "Alias"}, "ALBUM": {"Local album"}},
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
	mode := "any"
	return fixture, currentAlbumFirstLyricsSettings{runtime, &mode}
}

func TestAutomaticAlbumFirstWithoutLyrics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*currentAlbumFirstLyricsFixture)
		warning string
	}{
		{"provider miss", func(f *currentAlbumFirstLyricsFixture) {
			f.results[f.snapshot.Library.PositionID] = persistence.PublicationFirstLyricsResult{
				LookupKey: persistence.PublicationLyricsKey(f.snapshot.Sources[0].Input.LyricsLookupMetadata(), "any"),
				Outcome:   lrclib.LookupNotFound, Version: 1,
			}
		}, ""},
		{"no analysis", func(f *currentAlbumFirstLyricsFixture) {
			f.snapshot.Sources[0].Input.AnalysedMetadata = nil
		}, ""},
		{"cleared title", func(f *currentAlbumFirstLyricsFixture) {
			f.snapshot.Sources[0].Input.LyricsMatch.Title = ""
		}, "lyrics_lookup_metadata_incomplete"},
		{"cleared artist", func(f *currentAlbumFirstLyricsFixture) {
			f.snapshot.Sources[0].Input.LyricsMatch.Artist = ""
		}, "lyrics_lookup_metadata_incomplete"},
		{"ambiguous synced lyrics", func(f *currentAlbumFirstLyricsFixture) {
			f.snapshot.Sources[0].Input.AnalysedMetadata.Tags["LYRICS"] = []string{"[00:01]one", "[00:02]two"}
		}, "lyrics_source_ambiguous"},
		{"manual opt out", func(f *currentAlbumFirstLyricsFixture) {
			f.snapshot.Metadata.Position.Envelope.Desired = map[string]librarymetadata.FieldValue{
				"synced_lyrics": librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false),
			}
		}, ""},
		{"exhausted exact lookup", func(f *currentAlbumFirstLyricsFixture) {
			f.request.ExhaustedLyrics = map[uuid.UUID]string{f.snapshot.Library.PositionID: persistence.PublicationLyricsKey(f.snapshot.Sources[0].Input.LyricsLookupMetadata(), "any")}
		}, "lyrics_lookup_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, planning := newCurrentAlbumFirstLyricsFixture(t)
			tc.change(fixture)
			position := fixture.snapshot.Library.PositionID
			service := newLibraryPublications(fixture, planning, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
			if err := service.AdmitAutomaticAlbum(t.Context(), fixture.request); !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) ||
				len(fixture.lookups) != 0 || len(fixture.dispatched) != 1 || fixture.dispatched[0] != position {
				t.Fatalf("dispatch: positions=%v lookups=%v err=%v", fixture.dispatched, fixture.lookups, err)
			}
			args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: fixture.request.ApplyOperationID, Delivery: fixture.request.Delivery, PositionID: position}
			if err := service.AdmitAutomaticAlbumPosition(t.Context(), args, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}); err != nil || fixture.admissionWrites != 1 {
				t.Fatalf("position: writes=%d err=%v", fixture.admissionWrites, err)
			}
			got := fixture.lastFirst.AutomaticAlbumPosition.Lyrics
			if got.Source != "none" || got.Lyrics != "" || got.SHA256 != "" || got.WarningCode != tc.warning || got.Validate() != nil {
				t.Fatalf("unexpected lyrics receipt: %+v", got)
			}
		})
	}
}

func TestAutomaticAlbumFirstLyricsDispatcherUsesPositionResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture, planning := newCurrentAlbumFirstLyricsFixture(t)
	snapshot := fixture.snapshot
	position := snapshot.Library.PositionID
	client := libraryPublicationsTestRiver{}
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
	want := lrclib.Metadata{Artist: "Zeta feat. Alpha & Beta", Title: "Projected track", Album: "Projected release", Duration: 121.25}
	if len(failedLookup.metadata) != 1 || failedLookup.metadata[0] != want || persistence.PublicationLyricsKey(want, "any") != args.LookupKey {
		t.Fatalf("lookup did not use the projected tags: %+v", failedLookup.metadata)
	}
	localTags := snapshot.Sources[0].Input.AnalysedMetadata.Tags
	snapshot.Sources[0].Input.AnalysedMetadata.Tags = map[string][]string{
		"ARTIST": {"Wrong artist"}, "TITLE": {"Wrong title"}, "ALBUM": {"Wrong release"},
	}
	failedLookup.err = nil
	if err := failedWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); err == nil || len(fixture.results) != 0 || fixture.wakes != 0 ||
		len(failedLookup.metadata) != 2 || failedLookup.metadata[1] != want {
		t.Fatalf("retry with incorrect local tags: requests=%+v results=%v wakes=%d err=%v", failedLookup.metadata, fixture.results, fixture.wakes, err)
	}
	snapshot.Sources[0].Input.AnalysedMetadata.Tags = localTags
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
		snapshot.Sources[0].Input.LyricsMatch.Title = "Changed"
		return lrclib.LookupResult{Outcome: lrclib.LookupFound, Found: true, Lyrics: "[00:01.00]old query"}, nil
	})
	staleWriter := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, stale), planning, tools.Platform{}, nil)
	if err := staleWriter.PrepareAutomaticAlbumFirstLyrics(ctx, args, execution); err != nil || len(fixture.results) != 0 || fixture.wakes != 1 {
		t.Fatalf("superseded lookup wrote a result or failed to wake: %+v, %v", fixture, err)
	}
	fixture.request.ExhaustedLyrics = map[uuid.UUID]string{position: args.LookupKey}
	dispatch()
	next := fixture.lookups[0]
	if next.LookupKey == args.LookupKey || len(fixture.dispatched) != 0 || fixture.admissionWrites != 0 {
		t.Fatalf("stale query unlocked publication: %+v", fixture)
	}
	desired := snapshot.Metadata.Position.Envelope.Desired
	for _, step := range []struct {
		name   string
		change func()
		undo   func()
	}{
		{
			name:   "same query under a different mode",
			change: func() { *planning.mode = "plain" },
			undo:   func() { *planning.mode = "any" },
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
	// A stored miss for a different mode cannot satisfy this demand.
	fixture.results[position] = persistence.PublicationFirstLyricsResult{
		LookupKey: persistence.PublicationLyricsKey(snapshot.Sources[0].Input.LyricsLookupMetadata(), "plain"),
		Outcome:   lrclib.LookupNotFound, Version: 1,
	}
	dispatch()
	if len(fixture.dispatched) != 0 || len(fixture.lookups) != 1 || fixture.lookups[0] != next {
		t.Fatal("wrong-mode result unlocked publication")
	}
	calls := 0
	result := firstLyricsLookupFunc(func(_ context.Context, _ lrclib.Metadata) (lrclib.LookupResult, error) {
		calls++
		replacement := uuid.New()
		snapshot.Sources[0].AssociationID = replacement
		snapshot.SourceAssociations[0].ID = replacement
		snapshot.Sources[0].Input.AnalysedMetadata.Tags["GENRE"] = []string{"Rock"}
		snapshot.Metadata.Position.Revision++
		return lrclib.LookupResult{Outcome: lrclib.LookupInstrumental}, nil
	})
	freshWriter := NewPublicationAssetPreparer(fixture, client, NewPublicationLyricsResolver(nil, result), planning, tools.Platform{}, nil)
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil || fixture.results[position].Version != 2 || fixture.wakes != 4 {
		t.Fatalf("replacement input has no definitive absence: %+v, %v", fixture, err)
	}
	snapshot.Library.ActiveAttempt = &persistence.LibraryPublicationOperation{ID: owner}
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil || calls != 1 || fixture.wakes != 5 {
		t.Fatalf("settled lyrics should release duplicate demand even during publication: %d, %v", calls, err)
	}
	snapshot.Library.ActiveAttempt = nil
	dispatch()
	if len(fixture.dispatched) != 1 || fixture.dispatched[0] != position || fixture.admissionWrites != 0 {
		t.Fatalf("exact absence was not sufficient for position delivery: %+v", fixture)
	}
	positionArgs := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: args.ApplyOperationID, Delivery: args.Delivery, PositionID: position}
	// The transactional recheck must reject an exact query with a stale mode.
	fixture.settings[settings.MediaPolicyKey] = `{"lyrics_mode":"plain"}`
	if err := publications.AdmitAutomaticAlbumPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}); err != nil || fixture.admissionWrites != 0 || fixture.redispatched != 1 {
		t.Fatalf("stale mode admitted: writes=%d redispatched=%d err=%v", fixture.admissionWrites, fixture.redispatched, err)
	}
	delete(fixture.settings, settings.MediaPolicyKey)
	if err := publications.AdmitAutomaticAlbumPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1}); err != nil || fixture.admissionWrites != 1 {
		t.Fatalf("position did not consume current lyrics fact: %+v, %v", fixture, err)
	}
	if got := fixture.lastFirst.AutomaticAlbumPosition.Lyrics; got.Source != "none" || got.Lyrics != "" || got.WarningCode != "lyrics_instrumental" {
		t.Fatalf("position consumed old query's lyrics: %+v", got)
	}
	snapshot.SourceAssociations[0].DecisionMethod = "manual"
	if err := freshWriter.PrepareAutomaticAlbumFirstLyrics(ctx, next, execution); err != nil ||
		fixture.wakes != 6 || calls != 1 {
		t.Fatalf("manual source did not wake the dispatcher without querying provider: %+v, %v", fixture, err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, fixture.request); !errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired) {
		t.Fatalf("late dispatcher did not surface manual source selection: %v", err)
	}
}
