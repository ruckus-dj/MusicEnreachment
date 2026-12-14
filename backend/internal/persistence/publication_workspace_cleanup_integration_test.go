//go:build integration

package persistence

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

func assertPublicationWorkspacePayload(t *testing.T, db *bun.DB, workspace PublicationWorkspace, leaf string, identity PublicationFileIdentity) {
	t.Helper()
	var name, digest string
	var size int64
	var mtime time.Time
	err := db.NewRaw(`SELECT payload_file_name,payload_size_bytes,payload_mtime,payload_sha256 FROM publication_workspace
		WHERE id=? AND root_path=? AND relative_path=?`, workspace.ID, workspace.RootPath, workspace.RelativePath).
		Scan(t.Context(), &name, &size, &mtime, &digest)
	if err != nil || name != leaf || size != *identity.SizeBytes || mtime.UnixMicro() != *identity.MTime || digest != identity.SHA256 {
		t.Fatalf("retained receipt = %q, %d, %v, %q, err=%v; want %q, %+v", name, size, mtime, digest, err, leaf, identity)
	}
}

func assertNoPublicationWorkspacePayload(t *testing.T, db *bun.DB, workspace PublicationWorkspace) {
	t.Helper()
	var absent bool
	if err := db.NewRaw(`SELECT payload_file_name IS NULL FROM publication_workspace WHERE id=?`, workspace.ID).
		Scan(t.Context(), &absent); err != nil || !absent {
		t.Fatalf("receipt escaped a rolled-back handoff: absent=%t, err=%v", absent, err)
	}
}

func TestPublicationWorkspaceCleanupPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	root := t.TempDir()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root)
	register := func(kind PublicationWorkspaceKind) PublicationWorkspace {
		t.Helper()
		w, err := repository.RegisterPublicationWorkspace(ctx, f.guard, kind, root)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	target := register(PublicationWorkspaceOrdinary)
	other := register(PublicationWorkspaceOrdinary)
	stamp := fileversion.Stamp{SizeBytes: 36, MTime: time.Unix(1_700_000_000, 123_456_000).UTC()}
	if err := repository.ConfirmPublicationWorkspaceDirectory(ctx, f.guard, PublicationWorkspaceOrdinary, target); err != nil {
		t.Fatal(err)
	}
	if err := repository.ConfirmPublicationWorkspaceMarker(ctx, f.guard, PublicationWorkspaceOrdinary, target, stamp); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	exec(`UPDATE publication_workspace SET payload_file_name='payload.mka',payload_size_bytes=65,payload_mtime=?,payload_sha256=? WHERE id=?`,
		stamp.MTime, digest, target.ID)

	first, err := repository.ListPublicationWorkspaceCleanupPage(ctx, PublicationWorkspaceOrdinary, uuid.Nil, 1)
	if err != nil || len(first) != 1 {
		t.Fatalf("first page = %v, %v", first, err)
	}
	second, err := repository.ListPublicationWorkspaceCleanupPage(ctx, PublicationWorkspaceOrdinary, first[0].ID, 1)
	if err != nil || len(second) != 1 || second[0] == first[0] ||
		(first[0] != target && second[0] != target) || (first[0] != other && second[0] != other) {
		t.Fatalf("pages = %v, %v, %v", first, second, err)
	}
	if page, err := repository.ListPublicationWorkspaceCleanupPage(ctx, PublicationWorkspacePrepared, uuid.Nil, 2); err != nil || len(page) != 0 {
		t.Fatalf("prepared page contains ordinary registrations: %v, %v", page, err)
	}
	assertBlocked := func(w PublicationWorkspace) {
		t.Helper()
		called, err := repository.WithPublicationWorkspaceCleanup(ctx, w, func(context.Context, PublicationWorkspaceCleanupRow, PublicationWorkspaceCleanupJournal) error {
			return errors.New("ineligible workspace reached callback")
		})
		if called || err != nil {
			t.Fatalf("ineligible workspace called = %v, %v", called, err)
		}
	}
	assertBlocked(target) // Live claim and live River job.
	exec(`UPDATE operation SET state='failed',finished_at=now(),safe_error='fixture failure' WHERE id=?`, f.guard.OperationID)
	assertBlocked(target) // A terminal application state does not end a live job.
	exec(`UPDATE operation SET state='running',finished_at=NULL,safe_error=NULL WHERE id=?`, f.guard.OperationID)
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, f.guard.RiverJobID)
	assertBlocked(target) // The active operation still has the exact claim.
	exec(`UPDATE operation SET state='failed',finished_at=now(),safe_error='fixture failure' WHERE id=?`, f.guard.OperationID)
	resetToken := uuid.New()
	exec(`INSERT INTO output_reset_journal(token,state,old_root,new_root) VALUES (?,'preparing',?,?)`,
		resetToken, root, root+"-new")
	assertBlocked(target)
	exec(`DELETE FROM output_reset_journal WHERE token=?`, resetToken)
	wrong := target
	wrong.RelativePath = other.RelativePath
	assertBlocked(wrong)

	ran, err := repository.WithPublicationWorkspaceCleanup(ctx, other, func(ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal) error {
		if row.Payload != nil {
			t.Fatalf("unexpected payload in the initial cleanup snapshot: %+v", row.Payload)
		}
		identity := validPreparedCandidateForTest(t).Result.InstalledOwnership.Identity
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return retainPublicationWorkspacePayload(ctx, tx, f.guard, PublicationWorkspaceOrdinary, other, "late.mka", identity)
		}); err != nil {
			return err
		}
		if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhaseMarkerUnlink); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("advance against a changed cleanup snapshot = %v", err)
		}
		if err := j.Retire(ctx); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("retire against a changed cleanup snapshot = %v", err)
		}
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("late payload retention callback = %t, %v", ran, err)
	}

	interrupted := errors.New("injected interruption")
	ran, err = repository.WithPublicationWorkspaceCleanup(ctx, target, func(ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal) error {
		if row.Workspace != target || row.Kind != PublicationWorkspaceOrdinary || !row.Bootstrap.DirectoryCreated ||
			row.Bootstrap.Marker == nil || *row.Bootstrap.Marker != stamp || row.Phase != PublicationWorkspaceCleanupPhasePending ||
			row.Payload == nil || row.Payload.FileName != "payload.mka" || row.Payload.SHA256 != digest ||
			row.Payload.Stamp.SizeBytes != 65 || !row.Payload.Stamp.MTime.Equal(stamp.MTime) {
			t.Fatalf("incorrect cleanup receipt: %+v", row)
		}
		assertBlocked(target) // Session lock, not an open transaction, excludes another janitor.
		var check bool
		if err := f.db.NewRaw(`SELECT true FROM publication_workspace WHERE id=? FOR UPDATE NOWAIT`, target.ID).Scan(ctx, &check); err != nil || !check {
			t.Fatalf("workspace row remains transaction-locked during callback: %t, %v", check, err)
		}
		if err := f.db.NewRaw(`SELECT pg_try_advisory_xact_lock(?,?)`, toolsCoordinationNamespace, outputAdmissionGateKey).Scan(ctx, &check); err != nil || check {
			t.Fatalf("exclusive reset gate during callback: %t, %v", check, err)
		}
		if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhasePending); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("invalid phase transition: %v", err)
		}
		if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhasePayloadUnlink); err != nil {
			return err
		}
		return interrupted
	})
	if !ran || !errors.Is(err, interrupted) {
		t.Fatalf("interrupted callback = %t, %v", ran, err)
	}
	if err := repository.RetirePublicationWorkspace(ctx, target); err != nil {
		t.Fatal(err)
	}
	ran, err = repository.WithPublicationWorkspaceCleanup(ctx, target, func(ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal) error {
		if row.Phase != PublicationWorkspaceCleanupPhasePayloadUnlink || row.Payload == nil {
			t.Fatalf("payload intent did not survive interruption: %+v", row)
		}
		if err := j.Advance(ctx, PublicationWorkspaceCleanupPhasePending, PublicationWorkspaceCleanupPhaseMarkerUnlink); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("stale phase advance = %v", err)
		}
		if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhaseMarkerUnlink); err != nil {
			return err
		}
		return j.Retire(ctx)
	})
	if !ran || err != nil {
		t.Fatalf("resumed and retired callback = %t, %v", ran, err)
	}
	assertBlocked(target)
	assertPublicationWorkspaceCount(t, f, 1)

	for _, tt := range []struct {
		name  string
		phase PublicationWorkspaceCleanupPhase
	}{
		{"unconfirmed absent", PublicationWorkspaceCleanupPhasePending},
		{"absent while resuming payload intent", PublicationWorkspaceCleanupPhasePayloadUnlink},
	} {
		t.Run(tt.name, func(t *testing.T) {
			replay := other
			if tt.phase != PublicationWorkspaceCleanupPhasePending {
				replay.ID = uuid.New()
				replay.RelativePath = path.Join(path.Dir(other.RelativePath), ".publication-delivery-"+replay.ID.String())
				exec(`INSERT INTO publication_workspace
					(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation,
					 cleanup_phase,payload_file_name,payload_size_bytes,payload_mtime,payload_sha256)
					VALUES (?,?,?,'ordinary',?,?,?,?,?,?,?,?,'payload_unlink','payload.mka',65,?,?)`, replay.ID, replay.RootPath,
					replay.RelativePath, f.guard.OperationID, f.guard.ApplicationAttempt, f.guard.RiverJobID, f.guard.RiverAttempt,
					f.guard.ClaimUUID, f.guard.Epoch, f.guard.ExpectedPositionID, f.guard.CandidateGeneration, stamp.MTime, digest)
			}
			ran, err := repository.WithPublicationWorkspaceCleanup(ctx, replay, func(ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal) error {
				if row.Phase != tt.phase || row.Workspace != replay {
					t.Fatalf("absence recovery received wrong row: %+v", row)
				}
				return j.Retire(ctx)
			})
			if !ran || err != nil {
				t.Fatalf("retire absent registration = %t, %v", ran, err)
			}
			assertBlocked(replay)
		})
	}
	assertPublicationWorkspaceCount(t, f, 0)
}

func TestPublicationWorkspaceCleanupPreparedAndPermitCustodyPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	root := t.TempDir()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.New()
	w := PublicationWorkspace{ID: id, RootPath: root, RelativePath: path.Join("analysis", ".publication-staging", id.String())}
	g := f.guard
	exec(`INSERT INTO publication_workspace
		(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation)
		VALUES (?,?,?,'prepared',?,?,?,?,?,?,?,?)`, w.ID, w.RootPath, w.RelativePath, g.OperationID,
		g.ApplicationAttempt, g.RiverJobID, g.RiverAttempt, g.ClaimUUID, g.Epoch, g.ExpectedPositionID, g.CandidateGeneration)
	exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, g.RiverJobID)
	exec(`DELETE FROM publication_execution_claim WHERE operation_id=?`, g.OperationID)

	assertEligibility := func(w PublicationWorkspace, want bool) {
		t.Helper()
		called, err := repository.WithPublicationWorkspaceCleanup(ctx, w, func(context.Context, PublicationWorkspaceCleanupRow, PublicationWorkspaceCleanupJournal) error {
			return nil
		})
		if called != want || err != nil {
			t.Fatalf("cleanup eligibility = %t, %v; want %t", called, err, want)
		}
	}
	assertEligibility(w, true)
	candidate := validPreparedCandidateForTest(t)
	candidate.OutputPath, candidate.DirectoryName = w.RootPath, w.ID.String()
	exec(`UPDATE track_publication_attempt SET phase='queued',prepared_candidate=?::jsonb WHERE operation_id=?`, string(mustPublicationJSON(candidate)), g.OperationID)
	var successor int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state) VALUES ('publish_track_v1',jsonb_build_object('operation_id',?::text),'available') RETURNING id`,
		g.OperationID).Scan(ctx, &successor); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE operation SET state='queued',river_job_id=? WHERE id=?`, successor, g.OperationID)
	assertEligibility(w, false)
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, successor)
	exec(`UPDATE operation SET state='failed',finished_at=now(),safe_error='fixture failure' WHERE id=?`, g.OperationID)
	assertEligibility(w, false) // Explicit retry still owns the same prepared path.
	exec(`UPDATE track_publication_attempt SET prepared_candidate=NULL WHERE operation_id=?`, g.OperationID)
	assertEligibility(w, true)

	for _, tt := range []struct {
		name, insert, remove string
	}{
		{
			"ordinary",
			`INSERT INTO publication_ordinary_install_permit
				(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
				 claim_uuid,boot_uuid,delivery_token,relative_path,receipt,install_scope)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,'unrelated','{}','{"Target":{"CanonicalKey":"unrelated","RelativePath":"unrelated"}}')`,
			`DELETE FROM publication_ordinary_install_permit WHERE operation_id=?`,
		},
		{
			"prepared",
			`INSERT INTO publication_prepared_install_permit
				(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
				 claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,false,'{}','{}','{"Target":{"CanonicalKey":"unrelated","RelativePath":"unrelated"}}')`,
			`DELETE FROM publication_prepared_install_permit WHERE operation_id=?`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec(tt.insert, uuid.New(), g.OperationID, g.ExpectedPositionID, g.Epoch, g.CandidateGeneration, 2, successor, g.RiverAttempt,
				uuid.New(), g.BootUUID, g.DeliveryToken)
			assertEligibility(w, false)
			exec(tt.remove, g.OperationID)
			assertEligibility(w, true)
		})
	}

	resetToken := uuid.New()
	exec(`INSERT INTO output_reset_journal(token,state,old_root,new_root,cleanup_outcomes)
		VALUES (?,'finished',?,?,jsonb_build_object('publication_staging',jsonb_build_array(jsonb_build_object('directory_name',?::text))))`,
		resetToken, root, root+"-new", id)
	assertEligibility(w, false)
	exec(`UPDATE output_reset_journal SET old_root=? WHERE token=?`, root+"-unrelated", resetToken)
	assertEligibility(w, true) // Same leaf under a different root is not the reset's path.
}

func TestPreparedPublicationWorkspaceAbortPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	root := t.TempDir()
	g := f.guard
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root)
	input := publicationInputsFixture(t, "audio")
	input.SourceAuthorityMode = "manual"
	exec(`UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`, string(mustPublicationJSON(input)), g.OperationID)
	register := func() PublicationWorkspace {
		t.Helper()
		w, err := repository.RegisterPublicationWorkspace(ctx, g, PublicationWorkspacePrepared, root)
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.ConfirmPublicationWorkspaceDirectory(ctx, g, PublicationWorkspacePrepared, w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	w, markerOnly := register(), register()
	candidate := validPreparedCandidateForTest(t)
	candidate.OutputPath, candidate.DirectoryName = w.RootPath, w.ID.String()
	marker := fileversion.Stamp{SizeBytes: 0, MTime: time.Unix(1_700_000_000, 123_456_000).UTC()}
	conflict := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("want admission conflict, got %v", err)
		}
	}
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate)) // Directory alone is insufficient.
	for _, registered := range []PublicationWorkspace{w, markerOnly} {
		if err := repository.ConfirmPublicationWorkspaceMarker(ctx, g, PublicationWorkspacePrepared, registered, marker); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*PublicationDeliveryGuard, *PublicationPreparedCandidate)
	}{
		{"wrong workspace", func(_ *PublicationDeliveryGuard, c *PublicationPreparedCandidate) { c.DirectoryName = uuid.NewString() }},
		{"wrong root", func(_ *PublicationDeliveryGuard, c *PublicationPreparedCandidate) { c.OutputPath += "-other" }},
		{"wrong claim", func(g *PublicationDeliveryGuard, _ *PublicationPreparedCandidate) { g.ClaimUUID = uuid.New() }},
		{"wrong River attempt", func(g *PublicationDeliveryGuard, _ *PublicationPreparedCandidate) { g.RiverAttempt++ }},
		{"invalid payload", func(_ *PublicationDeliveryGuard, c *PublicationPreparedCandidate) {
			c.Result.Observation.PayloadSHA256 = ""
		}},
		{"marker as payload", func(_ *PublicationDeliveryGuard, c *PublicationPreparedCandidate) { c.FileName = ".writer" }},
		{"unnamed payload", func(_ *PublicationDeliveryGuard, c *PublicationPreparedCandidate) { c.FileName = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrongGuard, wrongCandidate := g, candidate
			tc.edit(&wrongGuard, &wrongCandidate)
			conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, wrongGuard, wrongCandidate))
		})
	}
	assertBlocked := func(w PublicationWorkspace) {
		t.Helper()
		called, err := repository.WithPublicationWorkspaceCleanup(ctx, w, func(context.Context, PublicationWorkspaceCleanupRow, PublicationWorkspaceCleanupJournal) error {
			return errors.New("ineligible workspace reached callback")
		})
		if called || err != nil {
			t.Fatalf("ineligible workspace callback = %t, %v", called, err)
		}
	}
	assertBlocked(w)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, root+"-other")
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate))
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, root)
	exec(`UPDATE publication_namespace_state SET output_epoch=? WHERE singleton`, uuid.New())
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate))
	exec(`UPDATE publication_namespace_state SET output_epoch=? WHERE singleton`, g.Epoch)
	exec(`UPDATE track_publication_attempt SET prepared_candidate=?::jsonb WHERE operation_id=?`, string(mustPublicationJSON(candidate)), g.OperationID)
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate))
	exec(`UPDATE track_publication_attempt SET prepared_candidate=NULL WHERE operation_id=?`, g.OperationID)
	holdPermit := func() {
		t.Helper()
		exec(`INSERT INTO publication_prepared_install_permit
			(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
			 claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,false,'{}','{}','{"Target":{"CanonicalKey":"unrelated","RelativePath":"unrelated"}}')`,
			uuid.New(), g.OperationID, g.ExpectedPositionID, g.Epoch, g.CandidateGeneration, g.ApplicationAttempt, g.RiverJobID,
			g.RiverAttempt, g.ClaimUUID, g.BootUUID, g.DeliveryToken)
	}
	holdPermit()
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate))
	exec(`DELETE FROM publication_prepared_install_permit WHERE operation_id=?`, g.OperationID)
	resetToken := uuid.New()
	exec(`INSERT INTO output_reset_journal(token,state,old_root,new_root) VALUES (?,'preparing',?,?)`,
		resetToken, root, root+"-new")
	conflict(t, repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, candidate))
	exec(`DELETE FROM output_reset_journal WHERE token=?`, resetToken)
	assertNoPublicationWorkspacePayload(t, f.db, w)

	// The operation can have moved on by the time the producer learns the
	// handoff was rolled back. The original workspace still belongs to it.
	exec(`DELETE FROM publication_execution_claim WHERE operation_id=?`, g.OperationID)
	assertBlocked(w) // River is still running.
	// Recording evidence, unlike native cleanup, takes no output gate.
	if err := WithExclusiveOutputAdmissionSession(ctx, f.db, func(*OutputResetSession) error {
		markCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return repository.MarkPreparedPublicationWorkspaceAborted(markCtx, g, candidate)
	}); err != nil {
		t.Fatalf("record abort with the output gate held elsewhere: %v", err)
	}
	identity := candidate.Result.InstalledOwnership.Identity
	assertPublicationWorkspacePayload(t, f.db, w, candidate.FileName, identity)
	if err := repository.MarkPreparedPublicationWorkspaceAborted(ctx, g, PublicationPreparedCandidate{
		OutputPath: markerOnly.RootPath, DirectoryName: markerOnly.ID.String(),
	}); err != nil {
		t.Fatal(err)
	}
	assertNoPublicationWorkspacePayload(t, f.db, markerOnly)
	// A marker-only abort must itself prevent a late handoff (the null
	// payload field alone would not block retention).
	conflict(t, f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return retainPublicationWorkspacePayload(ctx, tx, g, PublicationWorkspacePrepared, markerOnly, candidate.FileName, identity)
	}))
	if err := repository.RetirePublicationWorkspace(ctx, markerOnly); err != nil {
		t.Fatal(err)
	}

	exec(`UPDATE track_publication_attempt SET prepared_candidate=?::jsonb WHERE operation_id=?`, string(mustPublicationJSON(candidate)), g.OperationID)
	assertBlocked(w)
	exec(`UPDATE track_publication_attempt SET prepared_candidate=NULL WHERE operation_id=?`, g.OperationID)
	holdPermit()
	assertBlocked(w)
	exec(`DELETE FROM publication_prepared_install_permit WHERE operation_id=?`, g.OperationID)
	exec(`INSERT INTO output_reset_journal(token,state,old_root,new_root) VALUES (?,'preparing',?,?)`,
		resetToken, root, root+"-new")
	assertBlocked(w)
	exec(`DELETE FROM output_reset_journal WHERE token=?`, resetToken)

	interrupted := errors.New("injected interrupt after journaling")
	called, err := repository.WithPublicationWorkspaceCleanup(ctx, w, func(ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal) error {
		if row.Phase != PublicationWorkspaceCleanupPhasePending || row.Bootstrap.Marker == nil || *row.Bootstrap.Marker != marker ||
			row.Payload == nil || row.Payload.FileName != candidate.FileName || row.Payload.SHA256 != identity.SHA256 ||
			row.Payload.Stamp.SizeBytes != *identity.SizeBytes || row.Payload.Stamp.MTime.UnixMicro() != *identity.MTime {
			t.Fatalf("incorrect abort cleanup evidence: %+v", row)
		}
		if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhasePayloadUnlink); err != nil {
			return err
		}
		return interrupted
	})
	if !called || !errors.Is(err, interrupted) {
		t.Fatalf("interrupted cleanup = %t, %v", called, err)
	}
	for _, registered := range []PublicationWorkspace{w, markerOnly} {
		called, err := NewSetupManagerRepository(f.db).WithPublicationWorkspaceCleanup(ctx, registered, func(
			ctx context.Context, row PublicationWorkspaceCleanupRow, j PublicationWorkspaceCleanupJournal,
		) error {
			if registered == w {
				if row.Phase != PublicationWorkspaceCleanupPhasePayloadUnlink || row.Payload == nil {
					t.Fatalf("payload intent did not survive interruption: %+v", row)
				}
			} else {
				if row.Phase != PublicationWorkspaceCleanupPhasePending || row.Payload != nil {
					t.Fatalf("marker-only abort carried payload authority: %+v", row)
				}
				conflict(t, j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhasePayloadUnlink))
			}
			if err := j.Advance(ctx, row.Phase, PublicationWorkspaceCleanupPhaseMarkerUnlink); err != nil {
				return err
			}
			return j.Retire(ctx)
		})
		if !called || err != nil {
			t.Fatalf("cleanup with live River job = %t, %v", called, err)
		}
		assertBlocked(registered)
	}
}
