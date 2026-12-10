//go:build integration

package persistence_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func verifyManualAutoPublicationGrant(t *testing.T, db *bun.DB, requestID, releaseID uuid.UUID, confirmed persistence.MatchingConfirmedSource, kind string) {
	t.Helper()
	ctx := t.Context()
	var grants []persistence.PublicationAutoAlbumArgs
	if err := db.NewRaw(`SELECT apply_operation_id,album_delivery AS delivery FROM publication_automatic_album
		WHERE manual_receipt_request_id=? OR local_receipt_request_id=?`, requestID, requestID).Scan(ctx, &grants); err != nil || len(grants) != 1 {
		t.Fatalf("expected one publication grant after receipt replay: %+v, %v", grants, err)
	}
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='publication_auto_album_v1' AND args->>'apply_operation_id'=?`,
		grants[0].ApplyOperationID.String()).Scan(ctx, &jobs); err != nil || jobs != 1 {
		t.Fatalf("expected one publication delivery after receipt replay: %d, %v", jobs, err)
	}
	if _, err := service.NewIncomingGroups(persistence.NewIncomingGroupingRepository(db)).Snapshot(ctx); err != nil {
		t.Fatalf("refresh grouping for publication: %v", err)
	}
	setup := persistence.NewSetupManagerRepository(db)
	request, err := setup.ReadPublicationAutoAlbumDelivery(ctx, grants[0].ApplyOperationID, grants[0].Delivery)
	if err != nil || request == nil || request.ReleaseID != releaseID || request.ConfirmationID != requestID ||
		len(request.Scope) != 1 || request.Scope[0].PositionID != confirmed.PositionID || request.PositionReceiptKind(confirmed.PositionID) != kind {
		t.Fatalf("read exact confirmation publication scope: %+v, %v", request, err)
	}
	position := request.Scope[0]
	if len(position.Sources) != 1 {
		t.Fatalf("unexpected confirmation source count: %+v", position)
	}
	source := position.Sources[0]
	selection := persistence.PublicationSourceSelection{
		WorkID: source.WorkID, LocationID: source.LocationID, MediaVariantID: confirmed.MediaVariantID,
	}
	if !request.AllowsPositionSource(position.PositionID, selection, confirmed.TrackSourceID) ||
		request.AllowsPositionSource(position.PositionID, selection, uuid.New()) {
		t.Fatalf("grant did not preserve the exact source association: %+v", source)
	}
	if err := setup.VerifyAutomaticAlbumPrerequisites(ctx, *request, confirmed.PositionID, selection); err != nil {
		t.Fatalf("verify accepted association: %v", err)
	}
	selection.LocationID = uuid.New()
	if err := setup.VerifyAutomaticAlbumPrerequisites(ctx, *request, confirmed.PositionID, selection); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("verification accepted another location: %v", err)
	}
}
