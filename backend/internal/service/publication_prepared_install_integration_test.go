//go:build integration

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type interceptPreparedNativeRepository struct {
	*persistence.SetupManagerRepository
	install func(context.Context, func(context.Context) error) error
}

func (repo *interceptPreparedNativeRepository) InstallPreparedPublicationCandidate(ctx context.Context, guard persistence.PublicationDeliveryGuard, result persistence.PublicationResult, install func(context.Context) error) (bool, error) {
	return repo.SetupManagerRepository.InstallPreparedPublicationCandidate(ctx, guard, result, func(context.Context) error {
		return repo.install(ctx, install)
	})
}

func TestPreparedInstallPermitOrdersLaterPublicationFormat(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
		defer cancel()
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		executor.repository = &interceptPreparedNativeRepository{fixture.manager, func(ctx context.Context, install func(context.Context) error) error {
			assertPreparedInstallEndpointCount(t, fixture, 3)
			// A later format edit must not invalidate an admitted rename.
			if _, err := fixture.db.ExecContext(ctx, `UPDATE app_setting SET setting_value=CASE WHEN setting_value='source' THEN 'flac' ELSE 'source' END
				WHERE setting_name='publication_format'`); err != nil {
				return err
			}
			return install(ctx)
		}}
		jobID := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(ctx, fixture.operationID, jobID, 1); err != nil {
			t.Fatal(err)
		}
		fixture.assertCurrent(t, attempt)
		assertPreparedInstallEndpointCount(t, fixture, 0)
	})
}

func TestPreparedInstallRetryRequiresProofNativeMutationDidNotRun(t *testing.T) {
	t.Parallel()
	for _, occupied := range []bool{false, true} {
		name := "unchanged"
		if occupied {
			name = "occupied"
		}
		t.Run(name, func(t *testing.T) {
			runT11FirstPublication(t, func(fixture *t11FirstPublication) {
				executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
				fixture.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
					t.Fatal(err)
				}
				attempt := fixture.readAttempt(t)
				interrupted := errors.New("interrupted after permit commit")
				executor.repository = &interceptPreparedNativeRepository{fixture.manager, func(context.Context, func(context.Context) error) error {
					return interrupted
				}}
				jobID := fixture.startInstall(t, 1)
				if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, jobID, 1); !errors.Is(err, interrupted) {
					t.Fatalf("interrupted install: %v", err)
				}
				var permit uuid.UUID
				if err := fixture.db.NewRaw(`SELECT token FROM publication_prepared_install_permit WHERE operation_id=?`, fixture.operationID).Scan(fixture.ctx, &permit); err != nil {
					t.Fatalf("durable permit: %v", err)
				}
				target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
				if occupied {
					if err := os.WriteFile(target, []byte("foreign file"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				restarted := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
				jobID = fixture.startInstall(t, 2)
				err := restarted.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, jobID, 2)
				if occupied {
					var canceled *river.JobCancelError
					if !errors.As(err, &canceled) || !errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
						t.Fatalf("ambiguous retry: %v", err)
					}
					fixture.assertNoCurrent(t)
					got, err := os.ReadFile(target)
					if err != nil || string(got) != "foreign file" {
						t.Fatalf("destination changed: %q, %v", got, err)
					}
					var retained uuid.UUID
					if err := fixture.db.NewRaw(`SELECT token FROM publication_prepared_install_permit WHERE operation_id=?`, fixture.operationID).Scan(fixture.ctx, &retained); err != nil || retained != permit {
						t.Fatalf("ambiguous retry permit: %v, %v", retained, err)
					}
					assertPreparedInstallEndpointCount(t, fixture, 3)
					return
				}
				if err != nil {
					t.Fatalf("proved unstarted retry: %v", err)
				}
				fixture.assertCurrent(t, attempt)
				var remaining bool
				if err := fixture.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?)`, fixture.operationID).Scan(fixture.ctx, &remaining); err != nil || remaining {
					t.Fatalf("completed permit remains: %v, %v", remaining, err)
				}
				assertPreparedInstallEndpointCount(t, fixture, 0)
			})
		})
	}
}

func assertPreparedInstallEndpointCount(t *testing.T, fixture *t11FirstPublication, want int) {
	t.Helper()
	var count int
	err := fixture.db.NewRaw(`SELECT count(*) FROM publication_install_endpoint WHERE operation_id=? AND permit_kind='prepared'`,
		fixture.operationID).Scan(fixture.ctx, &count)
	if err != nil || count != want {
		t.Fatalf("prepared publication endpoint count = %d, %v; want %d", count, err, want)
	}
}
