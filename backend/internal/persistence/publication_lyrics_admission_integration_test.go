//go:build integration

package persistence

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestLyricsAdmissionReadsMetadataSnapshotWithoutLockingWriter(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, mode := range []string{"manual", "automatic retry"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			f, _, input, _ := prepareManualLyricsCommitFixtureWithDatabase(t, db, uuid.NewString())
			req := PublicationAdmission{PositionID: f.guard.ExpectedPositionID, metadataRevision: input.ManualLyrics.ExpectedMetadataRevision}
			var current TrackPublication
			if err := f.db.NewSelect().Model(&current).Where("position_id=?", req.PositionID).Scan(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "automatic retry" {
				if _, err := f.db.ExecContext(ctx, `UPDATE release_track SET metadata='{}' WHERE id=?`, req.PositionID); err != nil {
					t.Fatal(err)
				}
				assets, err := DecodePublicationAssetOutcomes(current.ActualAssets)
				if err != nil {
					t.Fatal(err)
				}
				input.AutomaticLyricsRetry = &PublicationAutomaticLyricsRetryInput{
					ExpectedMetadataRevision: req.metadataRevision, ConfirmedCurrentGeneration: current.Generation, CurrentAssets: assets,
				}
				input.ManualLyrics = nil
			}
			validate := validateManualLyricsAdmission
			if mode == "automatic retry" {
				validate = validateAutomaticLyricsRetryAdmission
			}
			current.ActualMetadata = []byte(`{"version":1,"tags":{"TITLE":["published title"],"Lyrics":["old lyrics"]}}`)
			input.DesiredTags = map[string][]string{"TITLE": {"caller title"}}
			writer, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			if _, err := writer.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, req.PositionID); err != nil {
				t.Fatal(err)
			}
			check := func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
					return err
				}
				return validate(ctx, tx, req, &input, current)
			}
			if err := f.db.RunInTx(ctx, nil, check); err != nil {
				t.Fatalf("admission did not read the committed baseline alongside a metadata writer: %v", err)
			}
			if want := map[string][]string{"TITLE": {"published title"}}; !reflect.DeepEqual(input.DesiredTags, want) {
				t.Fatalf("rewrite tags = %v; want CURRENT tags without lyrics: %v", input.DesiredTags, want)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := f.db.RunInTx(ctx, nil, check); !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("admission accepted stale metadata revision: %v", err)
			}
		})
	}
}
