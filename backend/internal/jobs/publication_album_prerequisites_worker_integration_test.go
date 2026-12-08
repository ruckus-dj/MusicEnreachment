//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type prerequisiteFailInserter struct{}

func (prerequisiteFailInserter) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("injected enqueue failure")
}

func TestAutomaticAlbumPrerequisitesFanInPostgreSQL(t *testing.T) {
	for _, name := range []string{"lyrics_first", "cover_first", "concurrent"} {
		coverFirst := name == "cover_first"
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumLyricsArgs]) error { return nil }))
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumPositionArgs]) error { return nil }))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			repo := persistence.NewSetupManagerRepository(db)
			applyID, edition := uuid.New(), uuid.New()
			releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, edition.String())
			// An unlinked edition has a definitive no-cover answer.
			if _, err := db.NewRaw(`DELETE FROM provider_local_release WHERE local_release_id=?`, releaseID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			positions := []persistence.PublicationAutoAlbumPosition{{PositionID: uuid.New()}, {PositionID: uuid.New()}}
			scope, err := json.Marshal(positions)
			if err != nil {
				t.Fatal(err)
			}
			var epoch uuid.UUID
			var layout json.RawMessage
			if err := db.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb WHERE apply_operation_id=? RETURNING output_epoch,local_layout`, string(scope), applyID).Scan(ctx, &epoch, &layout); err != nil {
				t.Fatal(err)
			}
			request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, OutputEpoch: epoch, ReleaseID: releaseID, Scope: positions, LocalLayout: layout}
			inputs := []persistence.AutomaticAlbumPositionInput{
				{PositionID: positions[0].PositionID, Fingerprint: "one", LyricsInput: json.RawMessage(`{}`)},
				{PositionID: positions[1].PositionID, Fingerprint: "two", LyricsInput: json.RawMessage(`{}`)},
			}
			for i := 0; i < 2; i++ {
				if err := repo.BeginAutomaticAlbumPrerequisites(ctx, request, inputs, client); err != nil {
					t.Fatalf("begin %d: %v", i, err)
				}
			}
			jobID := func(kind string, position uuid.UUID) int64 {
				t.Helper()
				var id int64
				if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'apply_operation_id'=? AND args->>'position_id'=?`, kind, applyID.String(), position.String()).Scan(ctx, &id); err != nil {
					t.Fatalf("read %s job: %v", kind, err)
				}
				return id
			}
			execution := func(id int64) persistence.AutomaticAlbumJobExecution {
				t.Helper()
				var e persistence.AutomaticAlbumJobExecution
				e.ID = id
				if err := db.NewRaw(`SELECT attempt,attempted_at FROM river_job WHERE id=?`, id).Scan(ctx, &e.Attempt, &e.AttemptedAt); err != nil {
					t.Fatal(err)
				}
				return e
			}
			count := func(kind string) int {
				t.Helper()
				var n int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`, kind, applyID.String()).Scan(ctx, &n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := count((persistence.AutomaticAlbumLyricsArgs{}).Kind()); n != 2 {
				t.Fatalf("lyrics jobs after duplicate begin: %d", n)
			}
			lyricsID := jobID((persistence.AutomaticAlbumLyricsArgs{}).Kind(), positions[0].PositionID)
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, lyricsID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			lyricsArgs := persistence.AutomaticAlbumLyricsArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: positions[0].PositionID}
			receipt := persistence.PublicationPreparedLyrics{Source: "none"}
			cover := func(inserter persistence.RiverInserter) error {
				return repo.MarkAutomaticAlbumCoverReady(ctx, applyID, delivery, uuid.Nil, inserter)
			}
			settle := func(id int64, inserter persistence.RiverInserter) error {
				e := execution(lyricsID)
				e.ID = id
				return repo.SettleAutomaticAlbumLyrics(ctx, lyricsArgs, e, receipt, inserter)
			}
			if err := settle(lyricsID+1000000, client); err != nil {
				t.Fatal(err)
			}
			var prepared bool
			if err := db.NewRaw(`SELECT COALESCE(jsonb_exists(scope->0->'prerequisites', 'prepared'), false) FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &prepared); err != nil || prepared {
				t.Fatalf("stale lyrics owner persisted receipt: %v, %v", prepared, err)
			}
			staleLyrics := execution(lyricsID)
			if _, err := db.NewRaw(`UPDATE river_job SET attempt=2,attempted_at=clock_timestamp() WHERE id=?`, lyricsID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			wrongLyricsTime := execution(lyricsID)
			wrongLyricsTime.AttemptedAt = nil
			if input, err := repo.ReadAutomaticAlbumLyricsInput(ctx, lyricsArgs, wrongLyricsTime); err != nil || input != nil {
				t.Fatalf("wrong lyrics timestamp read = %+v, %v", input, err)
			}
			if err := repo.SettleAutomaticAlbumLyrics(ctx, lyricsArgs, wrongLyricsTime, receipt, client); err != nil {
				t.Fatal(err)
			}
			if input, err := repo.ReadAutomaticAlbumLyricsInput(ctx, lyricsArgs, staleLyrics); err != nil || input != nil {
				t.Fatalf("stale lyrics attempt read = %+v, %v", input, err)
			}
			if err := repo.SettleAutomaticAlbumLyrics(ctx, lyricsArgs, staleLyrics, receipt, client); err != nil {
				t.Fatal(err)
			}
			if err := repo.FailAutomaticAlbumLyrics(ctx, lyricsArgs, staleLyrics); err != nil {
				t.Fatal(err)
			}
			if err := db.NewRaw(`SELECT COALESCE(jsonb_exists(scope->0->'prerequisites', 'prepared'), false) FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &prepared); err != nil || prepared {
				t.Fatalf("stale lyrics attempt changed grant: %v, %v", prepared, err)
			}
			if name == "concurrent" {
				exact := execution(lyricsID)
				start := make(chan struct{})
				results := make(chan error, 2)
				go func() {
					<-start
					results <- repo.SettleAutomaticAlbumLyrics(ctx, lyricsArgs, exact, receipt, client)
				}()
				go func() {
					<-start
					results <- cover(client)
				}()
				close(start)
				for range 2 {
					if err := <-results; err != nil {
						t.Fatalf("concurrent predecessor settlement: %v", err)
					}
				}
			} else if coverFirst {
				if err := cover(client); err != nil {
					t.Fatal(err)
				}
			} else if err := settle(lyricsID, client); err != nil {
				t.Fatal(err)
			}
			if n := count((persistence.AutomaticAlbumPositionArgs{}).Kind()); name != "concurrent" && n != 0 {
				t.Fatalf("position jobs before both prerequisites: %d", n)
			}
			// A failed second handoff must not commit either readiness or a job.
			if name != "concurrent" {
				if coverFirst {
					err = settle(lyricsID, prerequisiteFailInserter{})
				} else {
					err = cover(prerequisiteFailInserter{})
				}
				if err == nil {
					t.Fatal("expected enqueue failure")
				}
				if n := count((persistence.AutomaticAlbumPositionArgs{}).Kind()); n != 0 {
					t.Fatalf("position jobs after failed enqueue: %d", n)
				}
				if coverFirst {
					err = settle(lyricsID, client)
				} else {
					err = cover(client)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := settle(lyricsID, client); err != nil {
				t.Fatal(err)
			}
			if err := cover(client); err != nil {
				t.Fatal(err)
			}
			if n := count((persistence.AutomaticAlbumPositionArgs{}).Kind()); n != 1 {
				t.Fatalf("position jobs after duplicate readiness: %d", n)
			}
			if err := repo.CompletePublicationAutoAlbumDelivery(ctx, applyID, delivery, true); err != nil {
				t.Fatal(err)
			}
			if ready, err := repo.AutomaticAlbumCoverAlreadyReleased(ctx, applyID, delivery); err != nil || !ready {
				t.Fatalf("replayed planner interfered with ready child: ready=%v err=%v", ready, err)
			}
			positionArgs := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: positions[0].PositionID}
			positionID := jobID(positionArgs.Kind(), positions[0].PositionID)
			if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: positionID, Attempt: 1}); err != nil || ready != nil {
				t.Fatalf("non-running position read = %+v, %v", ready, err)
			}
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, positionID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: positionID + 1000000, Attempt: 1}); err != nil || ready != nil {
				t.Fatalf("stale position read = %+v, %v", ready, err)
			}
			stalePosition := execution(positionID)
			if _, err := db.NewRaw(`UPDATE river_job SET attempt=2,attempted_at=clock_timestamp() WHERE id=?`, positionID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			wrongPositionTime := execution(positionID)
			wrongPositionTime.AttemptedAt = nil
			if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, positionArgs, wrongPositionTime); err != nil || ready != nil {
				t.Fatalf("wrong position timestamp read = %+v, %v", ready, err)
			}
			if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, positionArgs, wrongPositionTime, true); err != nil {
				t.Fatal(err)
			}
			if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, positionArgs, stalePosition); err != nil || ready != nil {
				t.Fatalf("stale position attempt read = %+v, %v", ready, err)
			}
			if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, positionArgs, stalePosition, true); err != nil {
				t.Fatal(err)
			}
			ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, positionArgs, execution(positionID))
			if err != nil || ready == nil || ready.Lyrics != receipt {
				t.Fatalf("persisted no-lyrics receipt = %+v, %v", ready, err)
			}
			if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, positionArgs, persistence.AutomaticAlbumJobExecution{ID: positionID + 1000000, Attempt: 1}, false); err != nil {
				t.Fatal(err)
			}
			if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, positionArgs, execution(positionID), false); err != nil {
				t.Fatal(err)
			}
			var grants int
			if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &grants); err != nil || grants != 1 {
				t.Fatalf("grant before last position = %d, %v", grants, err)
			}
			secondLyricsID := jobID(lyricsArgs.Kind(), positions[1].PositionID)
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, secondLyricsID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			lyricsArgs.PositionID = positions[1].PositionID
			if err := repo.SettleAutomaticAlbumLyrics(ctx, lyricsArgs, execution(secondLyricsID), receipt, client); err != nil {
				t.Fatal(err)
			}
			positionArgs.PositionID = positions[1].PositionID
			secondID := jobID(positionArgs.Kind(), positions[1].PositionID)
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, secondID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, positionArgs, execution(secondID), false); err != nil {
				t.Fatal(err)
			}
			if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &grants); err != nil || grants != 0 {
				t.Fatalf("grant after last position = %d, %v", grants, err)
			}
		})
	}
}
