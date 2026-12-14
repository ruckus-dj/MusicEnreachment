//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type libraryPublicationTestInserter struct{}

func (libraryPublicationTestInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	queue := river.QueueDefault
	if job, ok := args.(interface{ InsertOpts() river.InsertOpts }); ok && job.InsertOpts().Queue != "" {
		queue = job.InsertOpts().Queue
	}
	if opts != nil && opts.Queue != "" {
		queue = opts.Queue
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO river_job(kind,args,queue,state) VALUES ($1,$2::jsonb,$3,'available') RETURNING id`, args.Kind(), string(raw), queue).Scan(&id); err != nil {
		return nil, err
	}
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: id, Queue: queue}}, nil
}

// startPreparedPublicationFixture drives the real handoff before exercising the
// installation and recovery code with a manually controlled River delivery. It
// completes every queued stage that must run before the installer, including a
// first-audio preparation delivery, so callers receive a started installer job.
func startPreparedPublicationFixture(t *testing.T, ctx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository, registry *settings.Registry, executor *PublicationExecutor, operationID uuid.UUID, assetJobID int64, skipStagedPreparation bool) (int64, context.Context) {
	t.Helper()
	operation, err := repository.GetOperation(ctx, operationID)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("read fixture publication operation = %+v, %v", operation, err)
	}
	var kind, queue string
	if err := db.NewRaw(`SELECT kind,queue FROM river_job WHERE id=?`, assetJobID).Scan(ctx, &kind, &queue); err != nil {
		t.Fatalf("read fixture publication job: %v", err)
	}
	if *operation.RiverJobID == assetJobID && kind == (publication.AssetsArgs{}).Kind() {
		stamp := deliverydiagnostic.ExecutionStamp{JobID: assetJobID, Attempt: 1}
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=? AND queue=? RETURNING attempted_at`,
			assetJobID, publication.AssetsQueue).Scan(ctx, &stamp.AttemptedAt); err != nil {
			t.Fatal(err)
		}
		preparer := NewPublicationAssetPreparer(repository, libraryPublicationTestInserter{}, NewPublicationLyricsResolver(registry, nil), registry, tools.Platform{}, nil)
		if err := preparer.PreparePublicationAssets(deliverydiagnostic.WithExecutionStamp(ctx, stamp), operationID, assetJobID, 1); err != nil {
			t.Fatalf("prepare publication fixture assets: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, assetJobID); err != nil {
			t.Fatal(err)
		}
		operation, err = repository.GetOperation(ctx, operationID)
		if err != nil || operation == nil || operation.RiverJobID == nil || *operation.RiverJobID == assetJobID {
			t.Fatalf("asset preparation did not hand off operation: %+v, %v", operation, err)
		}
	}
	jobID := *operation.RiverJobID
	if err := db.NewRaw(`SELECT kind,queue FROM river_job WHERE id=?`, jobID).Scan(ctx, &kind, &queue); err != nil {
		t.Fatalf("read handed-off publication job: %v", err)
	}
	if kind == (publication.TrackArgs{}).Kind() && queue == publication.PreparationQueue {
		if skipStagedPreparation {
			// This fixture repurposes the admitted operation as a serial recovery
			// shape. Keep it on the installer pool and let the scenario drive the
			// whole publication itself.
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET queue=? WHERE id=?`, publication.Queue, jobID); err != nil {
				t.Fatal(err)
			}
			return jobID, startStampedPublicationTestDelivery(t, ctx, db, jobID, 1)
		}
		if err := executor.ExecutePublicationPreparationDelivery(startStampedPublicationTestDelivery(t, ctx, db, jobID, 1), operationID, jobID, 1); err != nil {
			t.Fatalf("prepare publication fixture candidate: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, jobID); err != nil {
			t.Fatal(err)
		}
		operation, err = repository.GetOperation(ctx, operationID)
		if err != nil || operation == nil || operation.RiverJobID == nil || *operation.RiverJobID == jobID {
			t.Fatalf("candidate preparation did not hand off operation: %+v, %v", operation, err)
		}
		jobID = *operation.RiverJobID
	}
	return jobID, startStampedPublicationTestDelivery(t, ctx, db, jobID, 1)
}

// Capture the timestamp at simulated pickup, not by reading the current
// River row when invoking a potentially obsolete callback.
func startStampedPublicationTestDelivery(t *testing.T, ctx context.Context, db *bun.DB, jobID int64, attempt int) context.Context {
	t.Helper()
	stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: attempt}
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=?,
		attempted_at=GREATEST(clock_timestamp(),attempted_at+interval '1 microsecond')
		WHERE id=? RETURNING attempted_at`, attempt, jobID).Scan(ctx, &stamp.AttemptedAt); err != nil {
		t.Fatalf("start stamped publication delivery: %v", err)
	}
	return deliverydiagnostic.WithExecutionStamp(ctx, stamp)
}
