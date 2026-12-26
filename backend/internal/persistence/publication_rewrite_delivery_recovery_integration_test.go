//go:build integration

package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestMissingRewriteDeliveriesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	tests := []struct {
		name        string
		rewrite     string
		failed      bool
		nativeProof bool
		preflight   bool
	}{
		{name: "manual cover before claim", rewrite: "cover"},
		{name: "manual lyrics before claim", rewrite: "lyrics"},
		{name: "manual cover retry with candidate", rewrite: "cover", failed: true, nativeProof: true},
		{name: "manual lyrics retry with candidate", rewrite: "lyrics", failed: true, nativeProof: true},
		{name: "automatic lyrics before preflight", rewrite: "automatic"},
		{name: "automatic lyrics after preflight before claim", rewrite: "automatic", preflight: true},
		{name: "automatic lyrics retry after preflight", rewrite: "automatic", failed: true, preflight: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			f, repository, input, _ := prepareManualLyricsCommitFixtureWithDatabase(t, db, uuid.NewString())
			client := openPublicationRiver(t, f.db)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch tt.rewrite {
			case "cover":
				var releaseID uuid.UUID
				if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, f.guard.ExpectedPositionID).Scan(ctx, &releaseID); err != nil {
					t.Fatal(err)
				}
				input.ManualLyrics = nil
				input.ManualCover = &PublicationManualCoverInput{ReleaseID: releaseID, AuthorityRevision: 1, SelectedGeneration: uuid.New(), AuthorityMode: "manual"}
			case "automatic":
				// Keep the frozen authority current for missing-job recovery.
				exec(`UPDATE release_track SET metadata='{}' WHERE id=?`, f.guard.ExpectedPositionID)
				input.ManualLyrics = nil
				input.DesiredTags["ARTIST"] = []string{"Artist"}
				metadata := PublicationCommitMetadata{Version: 1, Tags: input.DesiredTags}
				exec(`UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id=?`,
					string(mustJSON(metadata)), f.guard.ExpectedPositionID)
				input.AutomaticLyricsRetry = &PublicationAutomaticLyricsRetryInput{
					ExpectedMetadataRevision: 7, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration,
					CurrentAssets: PublicationAssetOutcomes{
						Version: PublicationAssetOutcomesVersion,
						Cover:   PublicationCoverOutcome{State: PublicationAssetAbsent},
						Lyrics:  PublicationLyricsOutcome{State: PublicationAssetAbsent},
					},
				}
			}
			if err := input.Validate(); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE track_publication_attempt SET frozen_inputs=?::jsonb,prepared_lyrics=NULL WHERE operation_id=?`, string(mustJSON(input)), f.guard.OperationID)
			if tt.nativeProof {
				start := CurrentManualRewriteStart{
					Version: 1, Inputs: input, OutputRoot: filepath.Join(t.TempDir(), "output"), ToolsRoot: filepath.Join(t.TempDir(), "tools"),
					Candidate: &PublicationFileIdentity{SizeBytes: publicationFixtureInt64(11), MTime: publicationFixtureInt64(21), SHA256: strings.Repeat("a", 64)},
				}
				exec(`UPDATE track_publication_attempt SET manual_rewrite_start=?::jsonb WHERE operation_id=?`, string(mustJSON(start)), f.guard.OperationID)
			}
			if tt.preflight {
				const lyrics = "[00:01.00]Recovered lyrics\r\n"
				digest := sha256.Sum256([]byte(lyrics))
				current := PublicationAssetCurrentInput{LRCLIBEnabled: true, LyricsMode: "any"}
				current.LyricsMatch.Title, current.LyricsMatch.Artist = input.DesiredTags["TITLE"][0], input.DesiredTags["ARTIST"][0]
				match := current.LyricsMatch
				match.Duration = 183.375
				receipt := PublicationPreparedLyrics{
					Source: "lrclib", Mode: current.LyricsMode, Lyrics: lyrics, SHA256: hex.EncodeToString(digest[:]),
					LookupKey: PublicationLyricsKey(match, current.LyricsMode), MeasuredDuration: match.Duration,
					InputDigest: PublicationFirstLyricsInputDigest(current),
				}
				if tt.failed {
					start := CurrentPublicationExecutionStart{Version: 1, OutputRoot: t.TempDir(), ToolsRoot: t.TempDir(), Inputs: input}
					exec(`UPDATE track_publication_attempt SET execution_start=?::jsonb WHERE operation_id=?`, string(mustJSON(start)), f.guard.OperationID)
				}
				exec(`UPDATE track_publication_attempt SET prepared_lyrics=?::jsonb WHERE operation_id=?`, string(mustJSON(receipt)), f.guard.OperationID)
			}
			if tt.failed {
				exec(`UPDATE publication_execution_claim SET state='quiescent' WHERE operation_id=?`, f.guard.OperationID)
			} else {
				exec(`DELETE FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID)
				exec(`UPDATE track_publication_attempt SET phase='queued' WHERE operation_id=?`, f.guard.OperationID)
				exec(`UPDATE operation SET state='queued',stage='queued',started_at=NULL WHERE id=?`, f.guard.OperationID)
			}
			exec(`DELETE FROM river_job WHERE id=?`, f.guard.RiverJobID)
			before, err := repository.ReadPublicationAttempt(ctx, f.guard.OperationID)
			if err != nil || before == nil {
				t.Fatalf("read retained rewrite: %+v, %v", before, err)
			}
			wantAttempt := f.guard.ApplicationAttempt
			if tt.failed {
				failed, err := repository.FailTerminalPublication(ctx, TerminalPublicationCandidate{
					OperationID: f.guard.OperationID, ApplicationAttempt: wantAttempt, RiverJobID: f.guard.RiverJobID, RiverState: "missing",
				})
				if err != nil || !failed {
					t.Fatalf("fail missing delivery: %v, %v", failed, err)
				}
				wantAttempt++
				if _, err := repository.RetryPublicationOperationAndEnqueue(ctx, f.guard.OperationID, client); err != nil {
					t.Fatalf("retry missing delivery: %v", err)
				}
			} else if err := repository.RecoverMissingPublicationDeliveries(ctx, f.guard.RiverJobID, client); err != nil {
				t.Fatalf("restore missing delivery: %v", err)
			}
			op, err := repository.GetOperation(ctx, f.guard.OperationID)
			if err != nil || op == nil || op.State != "queued" || op.Attempt != wantAttempt || op.RiverJobID == nil || *op.RiverJobID == f.guard.RiverJobID {
				t.Fatalf("replacement operation = %+v, %v", op, err)
			}
			wantKind, wantQueue := (publication.TrackArgs{}).Kind(), publication.Queue
			if tt.rewrite == "automatic" && !tt.preflight {
				wantKind, wantQueue = (publication.AssetsArgs{}).Kind(), publication.AssetsQueue
			}
			var routed bool
			err = f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=? AND args=jsonb_build_object('operation_id',?::text))`,
				*op.RiverJobID, wantKind, wantQueue, f.guard.OperationID.String()).Scan(ctx, &routed)
			if err != nil || !routed {
				t.Fatalf("replacement did not route to %s/%s: %v", wantKind, wantQueue, err)
			}
			after, err := repository.ReadPublicationAttempt(ctx, f.guard.OperationID)
			before.Phase = "queued"
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("replacement changed rewrite intent or evidence: before=%+v after=%+v err=%v", before, after, err)
			}
			var generation uuid.UUID
			if err := f.db.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, f.guard.ExpectedPositionID).
				Scan(ctx, &generation); err != nil || generation != input.Rewrite.CurrentGeneration {
				t.Fatalf("replacement changed CURRENT: %s, %v", generation, err)
			}
		})
	}
}

func TestMissingRewriteRestoreRollsBackOnOperationChangePostgreSQL(t *testing.T) {
	ctx := t.Context()
	f, repository, _, _ := prepareManualLyricsCommitFixture(t)
	client := openPublicationRiver(t, f.db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID)
	exec(`UPDATE track_publication_attempt SET phase='queued' WHERE operation_id=?`, f.guard.OperationID)
	exec(`UPDATE operation SET state='queued',stage='queued',started_at=NULL WHERE id=?`, f.guard.OperationID)
	exec(`DELETE FROM river_job WHERE id=?`, f.guard.RiverJobID)

	barrier := &publicationInstallWriteBarrier{match: "UPDATE operation SET river_job_id=", before: func() {
		exec(`UPDATE operation SET safe_error='concurrent diagnostic' WHERE id=?`, f.guard.OperationID)
	}}
	f.db.AddQueryHook(barrier)
	if err := repository.RecoverMissingPublicationDeliveries(ctx, f.guard.RiverJobID, client); err != nil || !barrier.hit {
		t.Fatalf("restore stale delivery = %v, reached checked write: %t", err, barrier.hit)
	}
	var jobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'operation_id'=?`,
		f.guard.OperationID.String()).Scan(ctx, &jobs); err != nil || jobs != 0 {
		t.Fatalf("stale restore left %d replacement jobs: %v", jobs, err)
	}
	op, err := repository.GetOperation(ctx, f.guard.OperationID)
	if err != nil || op == nil || op.RiverJobID == nil || *op.RiverJobID != f.guard.RiverJobID ||
		op.SafeError == nil || *op.SafeError != "concurrent diagnostic" {
		t.Fatalf("stale restore changed operation: %+v, %v", op, err)
	}
	if err := repository.RecoverMissingPublicationDeliveries(ctx, f.guard.RiverJobID, client); err != nil {
		t.Fatalf("restore current delivery: %v", err)
	}
	op, err = repository.GetOperation(ctx, f.guard.OperationID)
	if err != nil || op == nil || op.RiverJobID == nil || *op.RiverJobID == f.guard.RiverJobID {
		t.Fatalf("current restore did not bind replacement: %+v, %v", op, err)
	}
}
