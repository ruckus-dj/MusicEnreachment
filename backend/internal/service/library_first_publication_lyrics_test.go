package service

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestFirstPublicationLyricsPlanIsLocalOnly(t *testing.T) {
	const exact = "[00:01.250] Keep bytes exactly \r\n"
	selected := &persistence.FirstPublicationSource{AssociationID: uuid.New(), AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
		Tags: map[string][]string{"LYRICS": {"[00:01]automatic"}},
	}}
	for _, tc := range []struct {
		name    string
		field   librarymetadata.FieldValue
		state   string
		warning string
		text    string
	}{
		{name: "manual value", field: librarymetadata.ManualFieldValue(librarymetadata.StateValue, exact, false), state: "value", text: exact},
		{name: "manual explicit empty", field: librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false), state: "absent"},
		{name: "manual protected absent", field: librarymetadata.ManualFieldValue(librarymetadata.StateAbsent, nil, false), state: "absent"},
		{name: "manual invalid value", field: librarymetadata.ManualFieldValue(librarymetadata.StateValue, "not synced lyrics", true), state: "unprocessable", warning: "lyrics_manual_value_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planFirstPublicationLyrics(context.Background(), selected, &persistence.PublicationInitialLyricsInput{Desired: &tc.field}, true, "plain", nil, "", nil)
			if err != nil || plan.State != tc.state || plan.Lyrics != tc.text || plan.Origin != "manual" || plan.WarningCode != tc.warning {
				t.Fatalf("manual plan = %#v, %v", plan, err)
			}
		})
	}

	selected.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{Tags: map[string][]string{"ARTIST": {"A"}, "TITLE": {"T"}, "ALBUM": {"B"}, "LYRICS": {exact}}}
	selected.AnalysedMetadata.DurationSeconds = func() *float64 { value := 123.456789; return &value }()
	current := &persistence.LibraryPublicationCurrent{Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{"lyrics": {exact}}}}
	plan, err := planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "", nil)
	if err != nil || plan.Lyrics != exact || plan.CurrentStatus != "matches" {
		t.Fatalf("selected source/current exact comparison = %#v, %v", plan, err)
	}
	current.Metadata.Tags["lyrics"] = []string{exact + " "}
	plan, err = planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "", nil)
	if err != nil || plan.CurrentStatus != "differs" {
		t.Fatalf("byte-different CURRENT comparison = %#v, %v", plan, err)
	}
	current.Metadata.Tags["lyrics"] = []string{}
	plan, err = planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "", nil)
	if err != nil || plan.CurrentStatus != "unavailable" {
		t.Fatalf("legacy present-empty CURRENT comparison = %#v, %v", plan, err)
	}
}

func TestFirstAndRepeatPublicationSourceLyrics(t *testing.T) {
	const plain, synced = "line\r\n", "[00:01]line\r\n"
	for _, tc := range []struct {
		mode   string
		values []string
		want   string
	}{
		{"", []string{plain}, plain},
		{"synced", []string{plain}, ""},
		{"any", []string{plain, synced}, synced},
		{"plain", []string{plain, synced}, plain},
	} {
		tags := map[string][]string{"LYRICS": tc.values}
		metadata := &persistence.PublicationAnalysedMetadata{Tags: tags}
		audio := &persistence.PublicationAudioInput{AnalysedMetadata: metadata}
		first, _, ready, err := planExplicitFirstLyrics(t.Context(), &persistence.PublicationInitialLyricsInput{}, audio,
			tags, false, tc.mode, persistence.CurrentFirstPublicationIntent{}, nil)
		if err != nil || !ready || first.Lyrics != tc.want || first.WarningCode != "" {
			t.Fatalf("first mode %q: %+v, ready=%v, err=%v", tc.mode, first, ready, err)
		}
		current := &persistence.LibraryPublicationCurrent{Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{}}}
		if first.Lyrics != "" {
			current.Metadata.Tags["LYRICS"] = []string{first.Lyrics}
		}
		selected := &persistence.FirstPublicationSource{AnalysedMetadata: metadata}
		repeat, err := planFirstPublicationLyrics(t.Context(), selected, nil, false, tc.mode, current, "", nil)
		if err != nil || repeat.Lyrics != tc.want || repeat.CurrentStatus != "matches" {
			t.Fatalf("republish mode %q: %+v, err=%v", tc.mode, repeat, err)
		}
	}
}

func TestFirstPublicationLyricsPlanDefersProviderLookupWithoutNetwork(t *testing.T) {
	duration := 123.5
	withoutLyrics := &persistence.FirstPublicationSource{
		Input:         persistence.PublicationAudioInput{LyricsMatch: lrclib.Metadata{Artist: "A", Title: "T"}},
		AssociationID: uuid.New(),
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
			Tags: map[string][]string{"ARTIST": {"A"}, "TITLE": {"T"}, "ALBUM": {"B"}}, DurationSeconds: &duration,
		},
	}
	plan, err := planFirstPublicationLyrics(context.Background(), withoutLyrics, nil, true, "synced", nil, "lookup-key", nil)
	if err != nil || plan.State != firstPublicationLyricsStatePending || plan.WarningCode != firstPublicationLyricsWarningPending {
		t.Fatalf("pending plan = %#v, %v", plan, err)
	}
	if plan.SemanticAuthority == "" || plan.CurrentStatus != "unavailable" {
		t.Fatalf("pending plan authority/comparison = %#v", plan)
	}

	disabled, err := planFirstPublicationLyrics(context.Background(), withoutLyrics, nil, false, "synced", nil, "", nil)
	if err != nil || disabled.State != "absent" || disabled.Origin != "none" {
		t.Fatalf("disabled plan = %#v, %v", disabled, err)
	}

	incomplete := &persistence.FirstPublicationSource{
		AssociationID: uuid.New(),
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
			Tags: map[string][]string{"ARTIST": {"A"}},
		},
	}
	missing, err := planFirstPublicationLyrics(context.Background(), incomplete, nil, true, "synced", nil, "lookup-key", nil)
	if err != nil || missing.State != "absent" || missing.WarningCode != "lyrics_lookup_metadata_incomplete" {
		t.Fatalf("incomplete lookup plan = %#v, %v", missing, err)
	}
}

func TestFirstPublicationLyricsPlanReusesOnlyTiedCurrentResult(t *testing.T) {
	const saved = "[00:02.000]Saved\n"
	duration := 60.0
	canonical := sha256.Sum256([]byte("source bytes"))
	selected := &persistence.FirstPublicationSource{
		Input:         persistence.PublicationAudioInput{LyricsMatch: lrclib.Metadata{Artist: "A", Title: "T"}},
		AssociationID: uuid.New(),
		Selection:     persistence.PublicationSourceSelection{LocationID: uuid.New(), MediaVariantID: canonical},
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
			Tags: map[string][]string{"ARTIST": {"A"}, "TITLE": {"T"}}, DurationSeconds: &duration,
		},
	}
	current := &persistence.LibraryPublicationCurrent{
		Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{"LYRICS": {saved}}},
		Assets: persistence.PublicationAssetOutcomes{Lyrics: persistence.PublicationLyricsOutcome{
			State: persistence.PublicationAssetEmbedded, SHA256: lyricsSHA256(saved), Format: "lrc",
		}},
		SourceAuthority: &persistence.CurrentSourceAuthority{
			Status: "present", SourceLocationID: selected.Selection.LocationID, MediaVariantID: selected.Selection.MediaVariantID,
		},
	}
	selected.Input.AnalysedMetadata = selected.AnalysedMetadata
	current.Record.Generation = uuid.New()
	key := persistence.PublicationLyricsKey(selected.Input.LyricsLookupMetadata(), "synced")
	current.InitialLyrics = &persistence.PublicationInitialLyricsProjection{
		Generation: current.Record.Generation, Source: "lrclib", SHA256: lyricsSHA256(saved),
		Outcome: persistence.PublicationOptionalLyricsExactRoundTrip, LookupKey: key,
	}
	selected.AnalysedMetadata.Tags["GENRE"] = []string{"Rock"}
	tied, err := planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "lookup-key", nil)
	if err != nil || tied.State != "value" || tied.Origin != firstPublicationLyricsOriginCurrent || tied.Lyrics != saved {
		t.Fatalf("tied CURRENT lyrics = %#v, %v", tied, err)
	}
	if tied.CurrentStatus != "matches" || publicationRepublishLyrics(tied).LookupKey != key {
		t.Fatalf("tied CURRENT comparison = %#v", tied)
	}

	current.SourceAuthority.MediaVariantID[0] ^= 1
	pending, err := planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "lookup-key", nil)
	if err != nil || pending.State != firstPublicationLyricsStatePending {
		t.Fatalf("untied CURRENT lyrics must require exact lookup: %#v, %v", pending, err)
	}

	current.SourceAuthority.MediaVariantID = selected.Selection.MediaVariantID
	selected.Input.LyricsMatch.Title = "Edited"
	lookup := publicationRepublishLyricsLookup(&selected.Input, true, "synced")
	newKey := persistence.PublicationLyricsKey(selected.Input.LyricsLookupMetadata(), "synced")
	pending, err = planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "lookup-key", nil)
	if err != nil || pending.State != firstPublicationLyricsStatePending {
		t.Fatalf("same source reused lyrics for a changed title: %+v, %v", pending, err)
	}
	failed := &persistence.PublicationLyricsLookup{
		LookupKey: "lookup-key", Lookup: lookup, State: persistence.PublicationLyricsLookupFailed, SafeError: "lyrics_lookup_failed",
	}
	preserved, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "lookup-key", failed)
	if err != nil || preserved.State != "value" || preserved.Origin != firstPublicationLyricsOriginCurrent ||
		preserved.Lyrics != saved || preserved.WarningCode != failed.SafeError || publicationRepublishLyrics(preserved).LookupKey != "" {
		t.Fatalf("exhausted lookup lost verified CURRENT lyrics: %+v, %v", preserved, err)
	}

	prepared := &persistence.PublicationLyricsLookup{
		LookupKey: "lookup-key", State: persistence.PublicationLyricsLookupReady,
		Lookup: lookup, Source: "lrclib", Lyrics: saved, SHA256: lyricsSHA256(saved),
	}
	resolved, err := planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "lookup-key", prepared)
	if err != nil || resolved.State != "value" || resolved.Origin != "lrclib" || resolved.Lyrics != saved || resolved.CurrentStatus != "matches" || resolved.LookupKey != newKey {
		t.Fatalf("resolved CURRENT lyrics = %#v, %v", resolved, err)
	}

	selected.Input.LyricsMatch.Album = "New album"
	changed, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "lookup-key", prepared)
	if err != nil || changed.State != firstPublicationLyricsStatePending {
		t.Fatalf("accepted in-flight answer for previous album: %+v, %v", changed, err)
	}
	selected.Input.LyricsMatch.Album = ""
	changed, err = planFirstPublicationLyrics(t.Context(), selected, nil, true, "any", current, "lookup-key", prepared)
	if err != nil || changed.State != firstPublicationLyricsStatePending {
		t.Fatalf("accepted in-flight answer for previous mode: %+v, %v", changed, err)
	}
	current.Record.Generation = uuid.New()
	current.InitialLyrics = &persistence.PublicationInitialLyricsProjection{
		Generation: current.Record.Generation, Source: "current", SHA256: preserved.SHA256,
		ResolutionWarningCode: publicationRepublishLyrics(preserved).WarningCode,
	}
	otherKey, err := planFirstPublicationLyrics(context.Background(), selected, nil, true, "synced", current, "other-key", prepared)
	if err != nil || otherKey.State != firstPublicationLyricsStatePending {
		t.Fatalf("result for another key was reused: %#v, %v", otherKey, err)
	}

	current.InitialLyrics.LookupKey, current.InitialLyrics.Outcome = key, persistence.PublicationOptionalLyricsExactRoundTrip
	retry, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "next-generation", nil)
	if err != nil || retry.State != firstPublicationLyricsStatePending || retry.LookupKey != "" {
		t.Fatalf("previous success suppressed a retry for edited tags: %+v, %v", retry, err)
	}

	absent := &persistence.PublicationLyricsLookup{
		LookupKey: "lookup-key", Lookup: lookup, State: persistence.PublicationLyricsLookupReady, Source: "none",
	}
	retained, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "lookup-key", absent)
	if err != nil || retained.State != "absent" || retained.Lyrics != "" || retained.CurrentStatus != "differs" ||
		publicationRepublishLyrics(retained).LookupKey != newKey {
		t.Fatalf("confirmed absence inherited previous lyrics: %+v, %v", retained, err)
	}
	current.Metadata.Tags = map[string][]string{}
	current.Assets.Lyrics = persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
	current.InitialLyrics = &persistence.PublicationInitialLyricsProjection{
		Generation: current.Record.Generation, Source: "none", LookupKey: newKey,
		Outcome: persistence.PublicationAutomaticLyricsRetryNoResult, ResolutionWarningCode: "lyrics_instrumental",
	}
	absentPlan, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "next-generation", nil)
	if err != nil || absentPlan.State != "absent" || absentPlan.CurrentStatus != "matches" || absentPlan.WarningCode != "lyrics_instrumental" || absentPlan.LookupKey != newKey {
		t.Fatalf("resolved absence plan = %#v, %v", absentPlan, err)
	}
}

func TestFirstPublicationLyricsPlanPreservesSavedCurrentWhenProviderCannotRun(t *testing.T) {
	const saved = "[00:03.000]Preserved\n"
	selected := &persistence.FirstPublicationSource{
		AssociationID:    uuid.New(),
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{Tags: map[string][]string{"ARTIST": {"A"}, "TITLE": {"T"}}},
	}
	current := &persistence.LibraryPublicationCurrent{
		Metadata: persistence.PublicationCommitMetadata{Tags: map[string][]string{"LYRICS": {saved}}},
		Assets: persistence.PublicationAssetOutcomes{Lyrics: persistence.PublicationLyricsOutcome{
			State: persistence.PublicationAssetEmbedded, SHA256: lyricsSHA256(saved), Format: "lrc",
		}},
	}
	plan, err := planFirstPublicationLyrics(context.Background(), selected, nil, false, "synced", current, "", nil)
	if err != nil || plan.State != "value" || plan.Origin != firstPublicationLyricsOriginCurrent || plan.Lyrics != saved {
		t.Fatalf("preserved CURRENT lyrics with disabled lookup = %#v, %v", plan, err)
	}
	selected.AnalysedMetadata.Tags["LYRICS"] = []string{"[00:01]one", "[00:02]two"}
	ambiguous, err := planFirstPublicationLyrics(t.Context(), selected, nil, true, "synced", current, "", nil)
	if err != nil || ambiguous.Origin != firstPublicationLyricsOriginCurrent || ambiguous.Lyrics != saved ||
		ambiguous.WarningCode != "lyrics_source_ambiguous" {
		t.Fatalf("ambiguous source displaced CURRENT lyrics: %+v, %v", ambiguous, err)
	}
	delete(selected.AnalysedMetadata.Tags, "LYRICS")
	plain, err := planFirstPublicationLyrics(t.Context(), selected, nil, false, "plain", current, "", nil)
	if err != nil || plain.State != "absent" || plain.CurrentStatus != "differs" {
		t.Fatalf("verified synced lyrics prevented plain publication: %+v, %v", plain, err)
	}
	current.Assets.Lyrics = persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
	invalid, err := planFirstPublicationLyrics(context.Background(), selected, nil, false, "synced", current, "", nil)
	if err != nil || invalid.State != "unknown" || invalid.WarningCode != firstPublicationLyricsWarningCurrentInvalid {
		t.Fatalf("CURRENT lyrics without exact asset evidence = %#v, %v", invalid, err)
	}
}
