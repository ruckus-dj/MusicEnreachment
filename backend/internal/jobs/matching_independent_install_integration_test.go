//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func assertOptionalReleaseEnrichmentPending(t *testing.T, ctx context.Context, db *bun.DB, sourceID uuid.UUID, mbid string) {
	t.Helper()
	var count int
	err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=? AND settled_at IS NULL`,
		sourceID, mbid).Scan(ctx, &count)
	if err != nil || count != 1 {
		t.Fatalf("accepted release optional enrichment pending=%d err=%v", count, err)
	}
}

// The transform copies actual FLAC bytes; metadata writing and readback remain
// native. This avoids depending on an installed ffmpeg binary.
type independentPublicationCommands struct{}

func (independentPublicationCommands) Run(ctx context.Context, executable string, args ...string) (service.PublicationCommandResult, error) {
	result := service.PublicationCommandResult{QuiescenceEstablished: true}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if slices.Contains(args, "hash") {
		result.Output = []byte("SHA256=" + strings.Repeat("a", 64))
		return result, nil
	}
	if filepath.Base(strings.TrimSuffix(executable, ".exe")) == "ffprobe" {
		result.Output = []byte(`{"format":{"duration":"1.000000"}}`)
		return result, nil
	}
	var input string
	for i, arg := range args {
		if arg == "-i" && i+1 < len(args) {
			input = args[i+1]
		}
	}
	if input == "" || len(args) == 0 {
		return result, fmt.Errorf("unexpected publication command %v", args)
	}
	source, err := os.Open(input)
	if err != nil {
		return result, err
	}
	defer source.Close()
	output, err := os.OpenFile(args[len(args)-1], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	_, copyErr := io.Copy(output, source)
	return result, errors.Join(copyErr, output.Close())
}

func (independentPublicationCommands) RunFile(_ context.Context, request tools.FileCommandRequest) (service.PublicationCommandResult, error) {
	result := service.PublicationCommandResult{QuiescenceEstablished: true}
	if request.Input == nil {
		return result, errors.New("missing probe input")
	}
	result.Output = []byte(`{"format":{"format_name":"flac"},"streams":[` + matchingRecheckAudio + `,{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}]}`)
	return result, nil
}

func installIndependentFirstPublication(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, client persistence.RiverInserter, position uuid.UUID) {
	t.Helper()
	var operationID uuid.UUID
	var jobID int64
	if err := fixture.database.NewRaw(`SELECT attempt.operation_id, job.id
		FROM track_publication_attempt attempt JOIN river_job job ON (job.args->>'operation_id')::uuid=attempt.operation_id
		WHERE attempt.position_id=? AND job.kind=? AND job.queue=?`,
		position, (publication.TrackArgs{}).Kind(), publication.PreparationQueue).Scan(ctx, &operationID, &jobID); err != nil {
		t.Fatal(err)
	}
	executor := service.NewPublicationExecutor(fixture.setup, fixture.registry,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH},
		publication.NewCoordinator(), uuid.New(), independentPublicationCommands{}).WithPreparedCandidateInserter(client)
	deliverIndependentPublication(t, ctx, fixture, executor, operationID, jobID)
	var relative string
	if err := fixture.database.NewRaw(`SELECT relative_path FROM track_publication WHERE position_id=?`, position).Scan(ctx, &relative); err != nil {
		t.Fatalf("read committed CURRENT: %v", err)
	}
	root, ok, err := fixture.registry.GetOutputDirectory(ctx)
	if err != nil || !ok {
		t.Fatalf("output root: %q, %t, %v", root, ok, err)
	}
	path := filepath.Join(root, filepath.FromSlash(relative))
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("committed output %q: %v", relative, err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]string{
		"ALBUM":               {"Fixture Album"},
		"ARTIST":              {"Fixture Artist"},
		"TITLE":               {"Fixture Track"},
		"MUSICBRAINZ_TRACKID": {"66666666-6666-4666-8666-666666666666"},
		"CATALOGNUMBER":       nil, // Only the unselected Local edition supplies this field.
		"MUSICBRAINZ_ALBUMID": nil, // Explicitly cleared before cover preparation.
	} {
		if !slices.Equal(capture.Tags[key], want) {
			t.Fatalf("installed %s=%q, want %q", key, capture.Tags[key], want)
		}
	}
}

func deliverIndependentPublication(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, executor *service.PublicationExecutor, operationID uuid.UUID, jobID int64) {
	t.Helper()
	worker := NewPublicationWorker(executor, nil)
	deliver := func(jobID int64, queue string) {
		t.Helper()
		var started time.Time
		if err := fixture.database.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
			WHERE id=? AND queue=? RETURNING attempted_at`, jobID, queue).Scan(ctx, &started); err != nil {
			t.Fatal(err)
		}
		if err := worker.Work(ctx, &river.Job[publication.TrackArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1, Queue: queue, State: rivertype.JobStateRunning, AttemptedAt: &started},
			Args:   publication.TrackArgs{OperationID: operationID},
		}); err != nil {
			t.Fatalf("deliver %s: %v", queue, err)
		}
	}
	deliver(jobID, publication.PreparationQueue)
	op, err := fixture.setup.GetOperation(ctx, operationID)
	if err != nil || op == nil || op.RiverJobID == nil || *op.RiverJobID == jobID {
		t.Fatalf("read install delivery: %+v err=%v", op, err)
	}
	deliver(*op.RiverJobID, publication.Queue)
}
