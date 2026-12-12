//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestOrdinaryPublicationDeliverySharesEpochButFencesItsClaimPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := NewSetupManagerRepository(db)
	first := newPublicationExecutionFixtureWithDatabase(t, db, "epoch-first")
	second := newPublicationExecutionFixtureWithDatabase(t, db, "epoch-second")
	for _, delivery := range []publicationExecutionFixture{first, second} {
		if outcome, err := repo.ClaimPublicationDelivery(ctx, delivery.guard); err != nil || outcome != PublicationDeliveryAcquired {
			t.Fatalf("claim publication delivery: %v, %v", outcome, err)
		}
	}

	blocker, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if _, _, _, live, err := lockAndValidatePublicationDelivery(ctx, blocker, first.guard, "hold ordinary delivery"); err != nil || !live {
		t.Fatalf("lock first delivery: live=%t, err=%v", live, err)
	}
	// The default guard for an unrelated live delivery must coexist with the
	// first one's epoch and exact row locks.
	check := func(ctx context.Context, fixture publicationExecutionFixture, wantLive bool) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, fixture.guard, "check ordinary delivery")
			if err == nil && live != wantLive {
				err = fmt.Errorf("delivery live=%t, want %t", live, wantLive)
			}
			return err
		})
	}
	checkCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := check(checkCtx, second, true); err != nil {
		t.Fatal(err)
	}

	// A second delivery check for the same key waits, then rejects the
	// claim that was returned while it was waiting.
	result := make(chan error, 1)
	go func() { result <- check(ctx, first, false) }()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, result)
	if _, err := blocker.ExecContext(ctx, `UPDATE publication_execution_claim SET state='quiescent'
		WHERE operation_id=? AND application_attempt=?`, first.guard.OperationID, first.guard.ApplicationAttempt); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestMatchingMoveCandidateEvidenceSharesEpochAndGuardsEndpointsAndClaimPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := preparePublicationResultFixture(t)
	second := preparePublicationResultFixtureWithDatabase(t, first.db, "independent-move-evidence")
	firstOld, firstClaim, firstSource, _ := seedMatchingRecheckMove(t, first, "", true)
	secondOld, secondClaim, secondSource, _ := seedMatchingRecheckMove(t, second, "", true)
	seedMatchingRecheckReceipt(t, first, seedMatchingRecheckBatch(t, first.db, firstSource), firstOld, firstClaim, true)
	seedMatchingRecheckReceipt(t, second, seedMatchingRecheckBatch(t, first.db, secondSource), secondOld, secondClaim, true)
	repo := NewSetupManagerRepository(first.db)
	blocker, _ := beginPublicationNamespaceBlocker(t, ctx, first.db)
	if _, err := blocker.ExecContext(ctx, `SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, firstOld.PositionID); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if _, err := repo.ReadMatchingRecheckPublicationMoveInput(short, first.guard); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("read was not fenced by the predecessor position: %v", err)
	}
	if err := repo.RecordMatchingRecheckMoveCandidate(short, first.guard, firstOld.RelativePath, ""); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("record was not fenced by the predecessor position: %v", err)
	}
	if move, err := repo.ReadMatchingRecheckPublicationMoveInput(short, second.guard); err != nil || move == nil ||
		move.PredecessorPositionID != secondOld.PositionID || !move.SamePath {
		t.Fatalf("read independent same-path move: move=%+v error=%v", move, err)
	}
	// Same-path receipts have no candidate digest field; clearing an absent
	// proof still exercises the same position, membership and claim guards.
	if err := repo.RecordMatchingRecheckMoveCandidate(short, second.guard, secondOld.RelativePath, ""); err != nil {
		t.Fatalf("record independent same-path move: %v", err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if move, err := repo.ReadMatchingRecheckPublicationMoveInput(ctx, first.guard); err != nil || move == nil {
		t.Fatalf("read move after the predecessor was released: move=%+v error=%v", move, err)
	}
	if _, err := first.db.ExecContext(ctx, `DELETE FROM publication_namespace_reservation WHERE namespace_claim_id=? AND position_id=? AND generation=?`,
		secondClaim, second.guard.ExpectedPositionID, second.guard.CandidateGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReadMatchingRecheckPublicationMoveInput(ctx, second.guard); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("read accepted an unreserved destination claim: %v", err)
	}
	if err := repo.RecordMatchingRecheckMoveCandidate(ctx, second.guard, secondOld.RelativePath, ""); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("record accepted an unreserved destination claim: %v", err)
	}
}

func TestSourceRepublishAdmissionSharesEpochButFencesItsPositionPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newFirstAdmissionFixture(t, ctx, db)
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_format','mka')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	republish := seedSourceRepublishAdmissionFixture(t, fixture, "shared-epoch-source-republish")
	callbackCalls := 0
	republish.admission.Prepare = sourceRepublishAdmissionPlanner(t, fixture.selections[0].InstallationID, &callbackCalls, false)
	delivery := newPublicationExecutionFixtureWithDatabase(t, db, "other-epoch-holder")
	if outcome, err := fixture.repo.ClaimPublicationDelivery(ctx, delivery.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim unrelated publication delivery: %v, %v", outcome, err)
	}
	blocker, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	if _, _, _, live, err := lockAndValidatePublicationDelivery(ctx, blocker, delivery.guard, "hold unrelated delivery"); err != nil || !live {
		t.Fatalf("lock unrelated delivery: live=%t, err=%v", live, err)
	}

	admitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	client := newSourceRepublishRiverClient(t, ctx, db)
	operation, err := fixture.repo.AdmitSourceRepublishRetainingSelection(admitCtx, republish.admission, client)
	if err != nil {
		t.Fatalf("typed republish admission while an unrelated delivery holds the epoch: %v", err)
	}
	assertSourceRepublishAdmissionCommitted(t, ctx, db, republish, operation)
	if _, err := fixture.repo.AdmitSourceRepublishRetainingSelection(admitCtx, republish.admission, client); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("typed republish admission duplicated retained position: %v", err)
	}
}
