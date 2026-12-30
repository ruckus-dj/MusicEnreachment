package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type automaticLyricsRetryRepository struct {
	mu           sync.Mutex
	capture      *persistence.PublicationAssetPreparation
	installation *persistence.ToolInstallation
	reads        int
	prepared     *persistence.PublicationPreparedLyrics
}

func (repository *automaticLyricsRetryRepository) ReadPublicationAssetPreparation(
	_ context.Context, _ uuid.UUID, _ int64, _ int,
) (*persistence.PublicationAssetPreparation, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.reads++
	if repository.capture == nil {
		return nil, nil
	}
	clone := *repository.capture
	clone.Input = repository.capture.Input.Clone()
	return &clone, nil
}

func (repository *automaticLyricsRetryRepository) CommitPublicationAssetPreparation(
	_ context.Context, _ persistence.RiverInserter, _ persistence.PublicationDeliveryGuard,
	_ persistence.PublicationAssetCurrentInput, prepared persistence.PublicationPreparedLyrics,
) (bool, error) {
	repository.prepared = &prepared
	return true, nil
}

func (repository *automaticLyricsRetryRepository) GetInstallation(
	_ context.Context, id uuid.UUID,
) (*persistence.ToolInstallation, error) {
	if repository.installation == nil || repository.installation.ID != id {
		return nil, errors.New("tool installation is unavailable")
	}
	clone := *repository.installation
	return &clone, nil
}

type automaticLyricsRetrySettings struct {
	output, tools string
}

func (settings automaticLyricsRetrySettings) GetOutputDirectory(context.Context) (string, bool, error) {
	return settings.output, settings.output != "", nil
}

func (settings automaticLyricsRetrySettings) GetToolsDirectory(context.Context) (string, bool, error) {
	return settings.tools, settings.tools != "", nil
}

type automaticLyricsRetryLyricsSettings struct{ enabled bool }

func (settings automaticLyricsRetryLyricsSettings) GetMediaPolicy(context.Context) (domain.MediaPolicy, error) {
	return fixtureLyricsPolicy(settings.enabled), nil
}

type automaticLyricsRetryLookup struct {
	mu       sync.Mutex
	calls    int
	metadata lrclib.Metadata
	result   lrclib.LookupResult
	err      error
}

func (lookup *automaticLyricsRetryLookup) Lookup(_ context.Context, request lrclib.Metadata) (lrclib.LookupResult, error) {
	lookup.mu.Lock()
	defer lookup.mu.Unlock()
	lookup.calls++
	lookup.metadata = request
	return lookup.result, lookup.err
}

func (lookup *automaticLyricsRetryLookup) callCount() int {
	lookup.mu.Lock()
	defer lookup.mu.Unlock()
	return lookup.calls
}

type automaticLyricsRetryCommands struct {
	mu              sync.Mutex
	quiescence      bool
	probeQuiescence *bool
	probeErr        error
	probeOutput     []byte
	probeCalls      int
}

func (commands *automaticLyricsRetryCommands) Run(
	_ context.Context, name string, args ...string,
) (PublicationCommandResult, error) {
	commands.mu.Lock()
	defer commands.mu.Unlock()
	if len(args) == 1 && args[0] == "-version" {
		banner := []byte("ffmpeg version 7.0 build\n")
		if filepath.Base(name) == "ffprobe" {
			banner = []byte("ffprobe version 7.0 build\n")
		}
		return PublicationCommandResult{Output: banner, QuiescenceEstablished: commands.quiescence}, nil
	}
	commands.probeCalls++
	quiescence := commands.quiescence
	if commands.probeQuiescence != nil {
		quiescence = *commands.probeQuiescence
	}
	if commands.probeErr != nil {
		return PublicationCommandResult{QuiescenceEstablished: quiescence}, commands.probeErr
	}
	output := commands.probeOutput
	if output == nil {
		output = []byte(`{"format":{"duration":"183.375"}}`)
	}
	return PublicationCommandResult{Output: output, QuiescenceEstablished: quiescence}, nil
}

type automaticLyricsRetryFixture struct {
	service     *PublicationAssetPreparer
	repository  *automaticLyricsRetryRepository
	commands    *automaticLyricsRetryCommands
	lookup      *automaticLyricsRetryLookup
	currentPath string
}

func newAutomaticLyricsRetryFixture(t *testing.T) *automaticLyricsRetryFixture {
	t.Helper()
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(base, "output")
	if err := os.MkdirAll(output, 0o700); err != nil {
		t.Fatal(err)
	}
	toolsRoot, selections, pinned := pinnedToolFixture(t, true)
	const relative = "Artist/Album/track.flac"
	currentPath := filepath.Join(output, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(currentPath), 0o700); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(currentPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, currentPath, map[string][]string{
		"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}, "ALBUM": {"Current Album"},
		"LYRICS": {"[00:01.00]stale current lyrics"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	digest := sha256.Sum256(written)
	lossless := true
	generation := uuid.New()
	previousKey := strings.Repeat("b", 64)
	input := persistence.PublicationInputs{
		Version:              persistence.PublicationInputsVersion,
		QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind:           "rewrite",
		Format:               publication.AudioFormatSource,
		Rewrite: &persistence.PublicationRewriteInput{
			CurrentGeneration: generation,
			RelativePath:      relative,
			Ownership: persistence.PublicationFileIdentity{
				SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:]),
			},
			AudioFacts: persistence.PersistedAudioFacts{
				StreamIndex: 0, Codec: "flac", Lossless: &lossless,
				Container: "flac", SupportedSourceContainer: true,
			},
		},
		DesiredTags: map[string][]string{
			"TITLE": {"Current Title"}, "ARTIST": {"Current Artist"}, "ALBUM": {"Current Album"},
		},
		Tools: selections,
		AutomaticLyricsRetry: &persistence.PublicationAutomaticLyricsRetryInput{
			CurrentLookupKey:           previousKey,
			ExpectedMetadataRevision:   1,
			ConfirmedCurrentGeneration: generation,
			CurrentAssets: persistence.PublicationAssetOutcomes{
				Version: persistence.PublicationAssetOutcomesVersion,
				Cover:   persistence.PublicationCoverOutcome{State: persistence.PublicationAssetAbsent},
				Lyrics:  persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, Format: "lrc", SHA256: lyricsSHA256("[00:01.00]stale current lyrics")},
			},
		},
	}
	guard := persistence.PublicationDeliveryGuard{
		OperationID: uuid.New(), ApplicationAttempt: 1, RiverJobID: 42, RiverAttempt: 1,
		Epoch: uuid.New(), CandidateGeneration: uuid.New(), ExpectedPositionID: uuid.New(),
	}
	repository := &automaticLyricsRetryRepository{
		capture: &persistence.PublicationAssetPreparation{Input: input, Guard: guard,
			Current: persistence.PublicationAssetCurrentInput{
				LRCLIBEnabled: true, LyricsMode: "synced", LyricsLookupKey: previousKey,
				LyricsMatch: persistence.LyricsMatchForTags(input.DesiredTags, 0, lrclib.Metadata{}),
			}},
		installation: pinned.installation,
	}
	commands := &automaticLyricsRetryCommands{quiescence: true}
	lookup := &automaticLyricsRetryLookup{result: lrclib.LookupResult{
		Found: true, Lyrics: "[00:02.00]replacement",
	}}
	return &automaticLyricsRetryFixture{
		currentPath: currentPath,
		repository:  repository,
		commands:    commands,
		lookup:      lookup,
		service: &PublicationAssetPreparer{
			repository: repository,
			river:      reconcileRiverStub{},
			lyrics:     NewPublicationLyricsResolver(automaticLyricsRetryLyricsSettings{enabled: true}, lookup),
			registry:   automaticLyricsRetrySettings{output: output, tools: toolsRoot},
			platform:   tools.Platform{GOOS: "linux", GOARCH: "amd64"},
			commands:   commands,
		},
	}
}

func TestPrepareAutomaticLyricsRetryUsesExactCurrentDurationAndStripsLyrics(t *testing.T) {
	fixture := newAutomaticLyricsRetryFixture(t)
	fixture.repository.capture.Current.LyricsMatch.Duration = 999
	fixture.service.lyrics.provider.Load = func(ctx context.Context, query lrclib.Metadata, mode domain.CatalogMode) (lrclib.LookupResult, error) {
		if mode != domain.ForceRefresh {
			t.Fatalf("explicit retry used catalog mode %v", mode)
		}
		return fixture.lookup.Lookup(ctx, query)
	}
	want := lrclib.Metadata{Artist: "Current Artist", Title: "Current Title", Album: "Current Album", Duration: 183.375}
	lyrics := fixture.lookup.result.Lyrics
	fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
		Mode: "synced", Source: "lrclib", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics),
		MeasuredDuration: want.Duration, LookupKey: persistence.PublicationLyricsKey(want, "synced"),
	}, 1, 1)
	request := fixture.lookup.metadata
	if request != want {
		t.Fatalf("lookup request = %#v", request)
	}
	if fixture.repository.reads < 2 {
		t.Fatal("capture was not re-read during tool verification")
	}
}

func TestAutomaticLyricsRetryAbsence(t *testing.T) {
	const unconfirmed = "DoesNotHandOffUnconfirmedAbsence/"
	for _, test := range []struct {
		name  string
		calls int
	}{
		{"ReturnsAbsenceOnProviderMiss", 1},
		{unconfirmed + "disabled", 0},
		{unconfirmed + "changed tags", 0},
		{unconfirmed + "changed lyrics", 0},
		{unconfirmed + "missing duration", 0},
		{unconfirmed + "network failure", 1},
		{unconfirmed + "empty reply", 1},
		{unconfirmed + "unknown fallback", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newAutomaticLyricsRetryFixture(t)
			capture := fixture.repository.capture
			var want *persistence.PublicationPreparedLyrics
			switch test.name {
			case "ReturnsAbsenceOnProviderMiss":
				fixture.lookup.result = lrclib.LookupResult{Outcome: lrclib.LookupNotFound}
				match := capture.Current.LyricsMatch
				match.Duration = 183.375
				want = &persistence.PublicationPreparedLyrics{
					Mode: "synced", Source: "none", MeasuredDuration: match.Duration, LookupKey: persistence.PublicationLyricsKey(match, "synced"),
				}
			case unconfirmed + "disabled":
				capture.Current.LRCLIBEnabled = false
			case unconfirmed + "changed tags":
				capture.Input.DesiredTags["TITLE"] = []string{"changed"}
			case unconfirmed + "changed lyrics":
				capture.Input.AutomaticLyricsRetry.CurrentAssets.Lyrics.SHA256 = strings.Repeat("a", 64)
			case unconfirmed + "missing duration":
				fixture.commands.probeOutput = []byte(`{"format":{"duration":"N/A"}}`)
			case unconfirmed + "network failure":
				fixture.lookup.err = errors.New("offline")
			case unconfirmed + "empty reply":
				fixture.lookup.result = lrclib.LookupResult{}
			case unconfirmed + "unknown fallback":
				match := &capture.Current.LyricsMatch
				match.Artist, match.FallbackArtist = "Current; Artist", match.Artist
				fixture.service.lyrics.provider.Load = func(ctx context.Context, query lrclib.Metadata, _ domain.CatalogMode) (lrclib.LookupResult, error) {
					fixture.lookup.result = lrclib.LookupResult{Outcome: lrclib.LookupInstrumental}
					if query.Artist == match.FallbackArtist {
						fixture.lookup.result = lrclib.LookupResult{Outcome: "unknown"}
					}
					return fixture.lookup.Lookup(ctx, query)
				}
			}
			if want == nil {
				capture.MaxAttempts = capture.Guard.RiverAttempt
			}
			err := fixture.prepareAssets()
			got := fixture.repository.prepared
			if (err != nil) != (want == nil) || (got == nil) != (want == nil) || fixture.lookup.callCount() != test.calls {
				t.Fatalf("receipt=%+v, calls=%d, err=%v", got, fixture.lookup.callCount(), err)
			}
			if want != nil && (*got != *want || fixture.commands.probeCalls != 1) {
				t.Fatalf("receipt=%+v, want %+v, probes=%d", got, want, fixture.commands.probeCalls)
			}
		})
	}
}

func TestPrepareAutomaticLyricsRetryRejectsChangedCurrentWitness(t *testing.T) {
	fixture := newAutomaticLyricsRetryFixture(t)
	file, err := os.OpenFile(fixture.currentPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("tampered")); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.prepareAutomaticLyricsRetry(context.Background(), fixture.repository.capture); err == nil {
		t.Fatal("changed current witness was accepted")
	}
	if fixture.lookup.callCount() != 0 {
		t.Fatal("provider was consulted without a stable local witness")
	}
}

func TestPrepareAutomaticLyricsRetryLocalProbeErrors(t *testing.T) {
	for _, test := range []struct {
		name            string
		probeErr        error
		probeQuiescence *bool
		wantErr         string
	}{
		{
			name:     "TreatsProbeFailureAsLocalError",
			probeErr: errors.New("probe unavailable"),
			wantErr:  "probe current publication duration",
		},
		{
			name:            "TreatsUnknownProbeQuiescenceAsLocalError",
			probeQuiescence: new(false),
			wantErr:         "duration probe quiescence",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newAutomaticLyricsRetryFixture(t)
			fixture.commands.probeErr = test.probeErr
			fixture.commands.probeQuiescence = test.probeQuiescence
			_, err := fixture.service.prepareAutomaticLyricsRetry(context.Background(), fixture.repository.capture)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) || fixture.lookup.callCount() != 0 {
				t.Fatalf("probe error = %v, want containing %q, provider calls = %d", err, test.wantErr, fixture.lookup.callCount())
			}
		})
	}
}

func TestPrepareAutomaticLyricsRetryRejectsSupersededCapture(t *testing.T) {
	fixture := newAutomaticLyricsRetryFixture(t)
	capture := fixture.repository.capture
	fixture.repository.capture = nil
	_, err := fixture.service.prepareAutomaticLyricsRetry(context.Background(), capture)
	if err == nil || !strings.Contains(err.Error(), "pinned tools are unavailable") {
		t.Fatalf("superseded capture error = %v", err)
	}
	if fixture.lookup.callCount() != 0 {
		t.Fatal("provider was consulted after the capture was superseded")
	}
}

func TestPrepareAutomaticLyricsRetryRequiresFrozenRetryInput(t *testing.T) {
	fixture := newAutomaticLyricsRetryFixture(t)
	capture := *fixture.repository.capture
	capture.Input.AutomaticLyricsRetry = nil
	if _, err := fixture.service.prepareAutomaticLyricsRetry(context.Background(), &capture); err == nil {
		t.Fatal("capture without automatic retry authority was accepted")
	}
	if _, err := fixture.service.prepareAutomaticLyricsRetry(context.Background(), nil); err == nil {
		t.Fatal("nil capture was accepted")
	}
}

func newProviderTagLyricsFixture(t *testing.T) *automaticLyricsRetryFixture {
	t.Helper()
	fixture := newAutomaticLyricsRetryFixture(t)
	capture := fixture.repository.capture
	capture.Input.Version = persistence.PublicationProviderTagInputsVersion
	capture.Input.AutomaticLyricsRetry = nil
	capture.Input.ProviderTags = &persistence.PublicationProviderTagInput{CheckLyrics: true}
	capture.Current.LyricsMode = "synced"
	capture.Current.LyricsMatch = lrclib.Metadata{Title: "New title", Artist: "New artist", Album: "New album", Duration: 201.25}
	capture.Current.LyricsLookupKey = strings.Repeat("a", 64)
	return fixture
}

func (fixture *automaticLyricsRetryFixture) prepareAssets() error {
	guard := fixture.repository.capture.Guard
	return fixture.service.PreparePublicationAssets(context.Background(), guard.OperationID, guard.RiverJobID, guard.RiverAttempt)
}

func (fixture *automaticLyricsRetryFixture) expectPrepared(t *testing.T, want persistence.PublicationPreparedLyrics, probes, calls int) {
	t.Helper()
	if err := fixture.prepareAssets(); err != nil {
		t.Fatal(err)
	}
	if got := fixture.repository.prepared; got == nil || *got != want {
		t.Fatalf("prepared = %+v, want %+v", got, want)
	}
	if fixture.commands.probeCalls != probes || fixture.lookup.callCount() != calls {
		t.Fatalf("probes = %d, lookups = %d, want %d and %d", fixture.commands.probeCalls, fixture.lookup.callCount(), probes, calls)
	}
}

func TestPrepareProviderTagLyrics(t *testing.T) {
	keep := persistence.PublicationPreparedLyrics{Source: "none", KeepCurrent: true}
	t.Run("protected", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		fixture.repository.capture.Current.KeepLyrics = true
		fixture.expectPrepared(t, keep, 0, 0)
	})
	t.Run("same key after measuring CURRENT", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		current := &fixture.repository.capture.Current
		measured := current.LyricsMatch
		measured.Duration = 183.375
		current.LyricsLookupKey = persistence.PublicationLyricsKey(measured, current.LyricsMode)
		current.LyricsMatch.Duration = 0
		fixture.expectPrepared(t, keep, 1, 0)
	})
	t.Run("changed tags without source audio", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		current := &fixture.repository.capture.Current
		current.LyricsMatch.Duration = 0
		want := current.LyricsMatch
		want.Duration = 183.375
		lyrics := fixture.lookup.result.Lyrics
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Mode: "synced", Source: "lrclib", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics),
			LookupKey: persistence.PublicationLyricsKey(want, current.LyricsMode),
		}, 1, 1)
		if fixture.lookup.metadata != want {
			t.Fatalf("lookup = %+v, want %+v", fixture.lookup.metadata, want)
		}
	})
	t.Run("confirmed absence", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		fixture.lookup.result = lrclib.LookupResult{Outcome: lrclib.LookupNotFound}
		current := fixture.repository.capture.Current
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Mode: "synced", Source: "none", LookupKey: persistence.PublicationLyricsKey(current.LyricsMatch, current.LyricsMode),
		}, 0, 1)
	})
	t.Run("missing title", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		fixture.repository.capture.Current.LyricsMatch.Title = ""
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Source: "none", KeepCurrent: true, WarningCode: "lyrics_lookup_metadata_incomplete",
		}, 0, 0)
	})
	t.Run("empty reply is not a negative answer", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		fixture.repository.capture.MaxAttempts = 1
		fixture.lookup.result = lrclib.LookupResult{}
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Source: "none", KeepCurrent: true, WarningCode: "lyrics_lookup_failed",
		}, 0, 1)
	})
	t.Run("empty fallback after instrumental preserves CURRENT", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		fixture.repository.capture.MaxAttempts = 1
		match := &fixture.repository.capture.Current.LyricsMatch
		match.Artist, match.FallbackArtist = "A; B", "A feat. B"
		fixture.lookup.result = lrclib.LookupResult{Outcome: lrclib.LookupInstrumental}
		load := fixture.service.lyrics.provider.Load
		fixture.service.lyrics.provider.Load = func(ctx context.Context, query lrclib.Metadata, mode domain.CatalogMode) (lrclib.LookupResult, error) {
			reply, err := load(ctx, query, mode)
			if query.Artist == match.FallbackArtist {
				return lrclib.LookupResult{}, err
			}
			return reply, err
		}
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Source: "none", KeepCurrent: true, WarningCode: "lyrics_lookup_failed",
		}, 0, 2)
	})
	t.Run("network failure retries then preserves CURRENT without a new key", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		capture := fixture.repository.capture
		capture.MaxAttempts = 3
		const text = "[00:01.00]Saved"
		capture.Input.ProviderTags.Current.Tags = map[string][]string{"LYRICS": {text}}
		capture.Input.ProviderTags.Current.Assets.Lyrics = persistence.PublicationLyricsOutcome{
			State: persistence.PublicationAssetEmbedded, Format: "lrc", SHA256: lyricsSHA256(text),
		}
		fixture.lookup.err = errors.New("offline")
		if err := fixture.prepareAssets(); err == nil || fixture.repository.prepared != nil {
			t.Fatalf("expected retry without handoff, got %+v, %v", fixture.repository.prepared, err)
		}
		fixture.repository.capture.Guard.RiverAttempt = fixture.repository.capture.MaxAttempts
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Source: "none", KeepCurrent: true, WarningCode: "lyrics_lookup_failed",
		}, 0, 2)
	})
	t.Run("plain from any is incompatible with synced after exhaustion", func(t *testing.T) {
		fixture := newProviderTagLyricsFixture(t)
		capture := fixture.repository.capture
		capture.MaxAttempts = 1
		capture.Current.LyricsLookupKey = persistence.PublicationLyricsKey(capture.Current.LyricsMatch, "any")
		capture.Input.ProviderTags.Current.Tags = map[string][]string{"LYRICS": {"plain"}}
		capture.Input.ProviderTags.Current.Assets.Lyrics = persistence.PublicationLyricsOutcome{
			State: persistence.PublicationAssetEmbedded, Format: "plain", SHA256: lyricsSHA256("plain"),
		}
		fixture.lookup.err = errors.New("offline")
		fixture.expectPrepared(t, persistence.PublicationPreparedLyrics{
			Source: "none", Mode: "synced", WarningCode: "lyrics_lookup_failed",
		}, 0, 1)
	})
}
