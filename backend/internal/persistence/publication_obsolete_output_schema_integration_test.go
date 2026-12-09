//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
)

// This exercises the database boundary directly: application validation is not
// sufficient because cleanup authority may be written by future maintenance
// code or a broken transaction path.
func TestObsoletePublicationOutputCleanupSchemaRejectsMalformedAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	db := f.db
	// The result fixture supplies the position and delivery, not namespace rows.
	// Establish real claim/reservation authority before testing malformed values.
	position, epoch, generation, claim := f.guard.ExpectedPositionID, f.guard.Epoch, f.guard.CandidateGeneration, uuid.New()
	const relative = "track.flac"
	digest := sha256.Sum256([]byte(relative))
	if _, err := db.NewInsert().Model(&PublicationNamespaceClaim{
		ID: claim, Epoch: epoch, KeyDigest: digest[:], CanonicalKey: relative,
		RelativePath: relative, NodeKind: "file", OwnerPositionID: &position,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewInsert().Model(&PublicationNamespaceReservation{
		NamespaceClaimID: claim, PositionID: position, Generation: generation,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	operationID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,?,'queued','queued',jsonb_build_object('operation_id',?::text))`, operationID, ObsoletePublicationOutputCleanupOperationKind, operationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	valid := `INSERT INTO obsolete_publication_output_cleanup
	(operation_id,epoch,position_id,generation,relative_path,native_path,namespace_claim_id,file_size,modified_at,state)
	VALUES (?,?,?,?,?,?,?,0,now(),'queued')`
	args := []any{operationID, epoch, position, generation, relative, "/music/track.flac", claim}
	if _, err := db.NewRaw(valid, args...).Exec(ctx); err != nil {
		t.Fatalf("valid baseline authority rejected: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE publication_namespace_claim SET relative_path='rebound.flac' WHERE id=?`, claim).Exec(ctx); err == nil {
		t.Fatal("cleanup-owned namespace claim was rebound through SQL")
	}
	if _, err := db.NewRaw(`DELETE FROM obsolete_publication_output_cleanup WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// Each rejection is attempted in its own transaction after the valid row is
	// established, proving malformed variants are not merely failing on an
	// absent parent fixture.
	cases := []struct {
		name, relative, native string
		size                   int64
	}{
		{"absolute relative path", "/track.flac", "/music/track.flac", 0},
		{"traversal", "../track.flac", "/music/track.flac", 0},
		{"non-native absolute path", relative, "track.flac", 0},
		{"negative size", relative, "/music/track.flac", -1},
		{"wrong claimed path", "unrelated.flac", "/music/unrelated.flac", 0},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,?,'queued','queued',jsonb_build_object('operation_id',?::text))`, id, ObsoletePublicationOutputCleanupOperationKind, id).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			query := `INSERT INTO obsolete_publication_output_cleanup
			(operation_id,epoch,position_id,generation,relative_path,native_path,namespace_claim_id,file_size,modified_at,state)
			VALUES (?,?,?,?,?,?,?,?,now(),'queued')`
			_, err := db.NewRaw(query, id, epoch, position, generation, tc.relative, tc.native, claim, tc.size).Exec(ctx)
			if err == nil {
				_, _ = db.NewRaw(`DELETE FROM obsolete_publication_output_cleanup WHERE operation_id=?`, id).Exec(ctx)
				t.Fatalf("case %d: malformed authority accepted", i)
			}
		})
	}
}
