//go:build integration

package persistence

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestRegisterPublicationWorkspacePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	root := filepath.Join(t.TempDir(), "output")
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		edit func(*PublicationDeliveryGuard, *PublicationWorkspaceKind, *string)
	}{
		{"stale claim", func(g *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, _ *string) { g.ClaimUUID = uuid.New() }},
		{"stale River attempt", func(g *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, _ *string) { g.RiverAttempt++ }},
		{"stale epoch", func(g *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, _ *string) { g.Epoch = uuid.New() }},
		{"stale root", func(_ *PublicationDeliveryGuard, _ *PublicationWorkspaceKind, root *string) {
			*root = filepath.Join(filepath.Dir(*root), "previous")
		}},
		{"invalid kind", func(_ *PublicationDeliveryGuard, kind *PublicationWorkspaceKind, _ *string) { *kind = "unknown" }},
		{"ineligible preparation", func(_ *PublicationDeliveryGuard, kind *PublicationWorkspaceKind, _ *string) {
			*kind = PublicationWorkspacePrepared
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			guard, kind, expectedRoot := f.guard, PublicationWorkspaceOrdinary, root
			tt.edit(&guard, &kind, &expectedRoot)
			if workspace, err := repository.RegisterPublicationWorkspace(ctx, guard, kind, expectedRoot); workspace != (PublicationWorkspace{}) ||
				!errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("register = %#v, %v; want no workspace and an admission conflict", workspace, err)
			}
		})
	}
	assertPublicationWorkspaceCount(t, f, 0)

	// An operation change committed while the River write waits must
	// invalidate the registration and roll back its delivery marker.
	blocker, pid := beginPublicationNamespaceBlocker(t, ctx, f.db)
	if _, err := blocker.ExecContext(ctx, `UPDATE river_job SET metadata=metadata || '{"external":true}'::jsonb WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `UPDATE operation SET updated_at=updated_at+interval '1 second' WHERE id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := repository.RegisterPublicationWorkspace(ctx, f.guard, PublicationWorkspaceOrdinary, root)
		done <- err
	}()
	waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, done)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("register after concurrent operation change = %v; want conflict", err)
	}
	assertPublicationWorkspaceCount(t, f, 0)
	var milestone string
	if err := f.db.NewRaw(`SELECT metadata #>> '{melotrove_publication_delivery,milestone}' FROM river_job WHERE id=?`, f.guard.RiverJobID).Scan(ctx, &milestone); err != nil || milestone != "claimed" {
		t.Fatalf("delivery milestone after conflict = %q, %v", milestone, err)
	}

	input := publicationInputsFixture(t, "audio")
	input.SourceAuthorityMode = "manual"
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`,
		string(mustJSON(input)), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	var registrations []PublicationWorkspace
	seen := make(map[uuid.UUID]bool)
	for _, tt := range []struct {
		kind       PublicationWorkspaceKind
		parent     string
		leafPrefix string
	}{
		{PublicationWorkspaceOrdinary, "album", ".publication-delivery-"},
		{PublicationWorkspacePrepared, "analysis/.publication-staging", ""},
	} {
		t.Run(string(tt.kind), func(t *testing.T) {
			for range 2 {
				workspace, err := repository.RegisterPublicationWorkspace(ctx, f.guard, tt.kind, root)
				if err != nil {
					t.Fatal(err)
				}
				if workspace.ID == uuid.Nil || seen[workspace.ID] || workspace.RootPath != root ||
					workspace.RelativePath != path.Join(tt.parent, tt.leafPrefix+workspace.ID.String()) {
					t.Fatalf("unexpected or reused workspace: %#v", workspace)
				}
				seen[workspace.ID] = true
				registrations = append(registrations, workspace)
				var matches bool
				err = f.db.NewRaw(`SELECT root_path=? AND relative_path=? AND kind=? AND operation_id=?
					AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=?
					AND epoch=? AND position_id=? AND candidate_generation=? FROM publication_workspace WHERE id=?`,
					workspace.RootPath, workspace.RelativePath, tt.kind, f.guard.OperationID, f.guard.ApplicationAttempt,
					f.guard.RiverJobID, f.guard.RiverAttempt, f.guard.ClaimUUID, f.guard.Epoch,
					f.guard.ExpectedPositionID, f.guard.CandidateGeneration, workspace.ID).Scan(ctx, &matches)
				if err != nil || !matches {
					t.Fatalf("committed workspace provenance matches = %t, %v", matches, err)
				}
			}
		})
	}

	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET attempt=2 WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	retry := f.guard
	retry.RiverAttempt = 2
	retry.ClaimUUID, retry.BootUUID, retry.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	if outcome, err := repository.ClaimPublicationDelivery(ctx, retry); outcome != PublicationDeliveryInterrupted || err != nil {
		t.Fatalf("retry claim = %q, %v", outcome, err)
	}
	if _, err := repository.RegisterPublicationWorkspace(ctx, f.guard, PublicationWorkspacePrepared, root); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("replaced claim register = %v; want conflict", err)
	}
	workspace, err := repository.RegisterPublicationWorkspace(ctx, retry, PublicationWorkspacePrepared, root)
	if err != nil || workspace.ID == uuid.Nil || seen[workspace.ID] {
		t.Fatalf("retry workspace not fresh: %#v, %v", workspace, err)
	}
	registrations = append(registrations, workspace)

	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET prepared_candidate=?::jsonb WHERE operation_id=?`,
		string(mustJSON(validPreparedCandidateForTest(t))), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []PublicationWorkspaceKind{PublicationWorkspaceOrdinary, PublicationWorkspacePrepared} {
		if workspace, err := repository.RegisterPublicationWorkspace(ctx, retry, kind, root); workspace != (PublicationWorkspace{}) ||
			!errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("register %s after preparation = %#v, %v; want conflict", kind, workspace, err)
		}
	}

	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, query := range []string{
			`DELETE FROM publication_execution_claim WHERE operation_id=?`,
			`DELETE FROM track_publication_attempt WHERE operation_id=?`,
			`DELETE FROM operation WHERE id=?`,
		} {
			if _, err := tx.ExecContext(ctx, query, f.guard.OperationID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertPublicationWorkspaceCount(t, f, len(registrations))

	wrongPath := registrations[0]
	wrongPath.RelativePath = registrations[1].RelativePath
	if err := repository.RetirePublicationWorkspace(ctx, wrongPath); err != nil {
		t.Fatal(err)
	}
	assertPublicationWorkspaceCount(t, f, len(registrations))
	for _, workspace := range registrations {
		for range 2 { // Retiring a safely absent workspace is idempotent.
			if err := repository.RetirePublicationWorkspace(ctx, workspace); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertPublicationWorkspaceCount(t, f, 0)
}

func assertPublicationWorkspaceCount(t *testing.T, f publicationExecutionFixture, want int) {
	t.Helper()
	var count int
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_workspace`).Scan(t.Context(), &count); err != nil || count != want {
		t.Fatalf("workspace count = %d, %v; want %d", count, err, want)
	}
}
