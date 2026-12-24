package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestPublicationExecutorRejectsNilRepository(t *testing.T) {
	executor := NewPublicationExecutor(nil, nil, tools.Platform{}, publication.NewCoordinator(), uuid.New(), nil)
	if executor.repository != nil {
		t.Fatal("nil concrete repository was retained as a non-nil interface")
	}
	if err := executor.ExecutePublicationDelivery(context.Background(), uuid.New(), 1, 1); err == nil {
		t.Fatal("delivery with nil dependencies unexpectedly succeeded")
	}
}

func TestPublicationExecutorCurrentFirstContentionRequiresClaimReturn(t *testing.T) {
	t.Parallel()

	postgres := &pgconn.PgError{Code: "55P03"}
	contention := &persistence.CurrentFirstPublicationContentionError{Cause: postgres}
	unknownDB := &pgconn.PgError{Code: "23505"}
	cleanupErr := errors.New("return claim failed")
	for _, tt := range []struct {
		name       string
		startErr   error
		laterErr   error
		returnErr  error
		wantsRetry bool
	}{
		{name: "known pre-file contention", startErr: contention, wantsRetry: true},
		{name: "claim return failed", startErr: contention, returnErr: cleanupErr},
		{name: "unknown database error", startErr: unknownDB},
		{name: "contention after opening output", laterErr: contention},
		{name: "contention during claim return", returnErr: contention},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			outputPath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			sourcePath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			relativePath := "track.flac"
			source := filepath.Join(sourcePath, relativePath)
			if err := os.WriteFile(source, []byte("source witness"), 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(source)
			if err != nil {
				t.Fatal(err)
			}
			installationID := uuid.New()
			variantID := publicationFixtureDigest(t, source)
			frozen, err := json.Marshal(persistence.PublicationInputs{
				Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
				IntentKind: "audio", Format: publication.AudioFormatSource, DesiredTags: map[string][]string{},
				InitialLyrics: &persistence.PublicationInitialLyricsInput{},
				Tools: []persistence.SourceAnalysisToolSelection{
					{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: "tools", Executable: "ffmpeg", Version: "7", VersionBanner: "ffmpeg"},
					{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: "tools", Executable: "ffprobe", Version: "7", VersionBanner: "ffprobe"},
				},
				Audio: &persistence.PublicationAudioInput{
					WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(),
					MediaVariantID: variantID, ProbeResultID: uuid.New(),
					ConfiguredRootPath: sourcePath, InventoryRootPath: sourcePath, RelativePath: relativePath,
					SizeBytes: info.Size(), MTime: info.ModTime().UTC().Truncate(time.Microsecond),
					AnalysisPolicyVersion: 1, FFProbeVersion: "7",
					AudioFacts: persistence.PersistedAudioFacts{Codec: "flac", Lossless: new(true)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			attempt := &persistence.TrackPublicationAttempt{
				PositionID: uuid.New(), Epoch: uuid.New(), CandidateGeneration: uuid.New(), Phase: "preparing",
				FrozenInputs: frozen, CurrentFirstScope: &persistence.CurrentFirstPublicationScope{
					Namespace: persistence.CurrentFirstPublicationNamespace{OutputRoot: outputPath},
				},
				CurrentFirstStart: &persistence.CurrentFirstPublicationStart{},
			}
			jobID := int64(42)
			repository := &currentFirstContentionRepository{
				scriptedPublicationExecutorRepository: &scriptedPublicationExecutorRepository{
					getOperation: func(context.Context, uuid.UUID) (*persistence.Operation, error) {
						return &persistence.Operation{Kind: "publish_track_v1", State: "running", Attempt: 1, RiverJobID: &jobID}, nil
					},
					readAttempt: func(context.Context, uuid.UUID) (*persistence.TrackPublicationAttempt, error) {
						return attempt, nil
					},
					claim: func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error) {
						return persistence.PublicationDeliveryAcquired, nil
					},
					preparationInputs: func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error) {
						if tt.laterErr == nil {
							t.Fatal("unexpected file preparation")
						}
						return persistence.PublicationInputs{}, false, tt.laterErr
					},
				},
				start: func(ready bool) (*persistence.TrackPublicationAttempt, bool, error) {
					if !ready {
						t.Fatal("held source was not ready")
					}
					return attempt, tt.startErr == nil && tt.laterErr == nil, tt.startErr
				},
				returnErr: tt.returnErr,
			}
			registry := settings.New(newScriptedSettingsStore(map[string]string{settings.OutputDirectoryKey: outputPath}), nil)
			commands := &staleResultPreparationCommand{}
			executor := newPublicationExecutor(
				repository, registry, tools.Platform{}, publication.NewCoordinator(), uuid.New(), commands,
			)
			err = executor.ExecutePublicationPreparationDelivery(ctx, uuid.New(), jobID, 1)
			if _, retry := err.(*CurrentFirstPublicationRetryError); retry != tt.wantsRetry {
				t.Errorf("error = %v; retry proof = %t, want %t", err, retry, tt.wantsRetry)
			}
			for _, cause := range []error{tt.startErr, tt.laterErr, tt.returnErr} {
				if cause != nil && !errors.Is(err, cause) {
					t.Errorf("error %v lost cause %v", err, cause)
				}
			}
			if repository.returned != 1 || commands.calls != 0 {
				t.Errorf("claim returns = %d, native commands = %d", repository.returned, commands.calls)
			}
		})
	}
}

type currentFirstContentionRepository struct {
	*scriptedPublicationExecutorRepository
	start     func(ready bool) (*persistence.TrackPublicationAttempt, bool, error)
	returnErr error
	returned  int
}

func (repo *currentFirstContentionRepository) StartCurrentFirstPublication(
	_ context.Context, _ persistence.PublicationDeliveryGuard, ready bool, _ persistence.RiverInserter,
) (*persistence.TrackPublicationAttempt, bool, error) {
	return repo.start(ready)
}

func (repo *currentFirstContentionRepository) MarkPublicationDeliveryReturned(
	_ context.Context, guard persistence.PublicationDeliveryGuard,
) error {
	repo.returned++
	if len(repo.guards) != 1 || repo.guards[0] != guard {
		return errors.New("returned a different publication delivery claim")
	}
	return repo.returnErr
}
