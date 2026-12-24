package persistence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
)

func TestPublicationCoverEmbeddingProjectionOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		outcome string
		warning string
		valid   bool
	}{
		{name: "rejects missing preparation warning", outcome: "preparation_failed"},
		{name: "rejects mismatched interruption warning", outcome: "absent_after_interruption", warning: "cover_mismatch"},
		{name: "accepts preparation failure", outcome: "preparation_failed", warning: "decode_failed", valid: true},
		{name: "accepts interrupted absence", outcome: "absent_after_interruption", warning: "cover_absent_after_interruption", valid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projection := PublicationCoverEmbeddingProjection{
				Generation:       uuid.New(),
				ReceiptReleaseID: uuid.New(), ReceiptRevision: 1, ReceiptMode: "automatic",
				RequestedGeneration: uuid.New(), RequestedSHA256: testAssetDigest("requested cover"),
				Outcome: test.outcome, WarningCode: test.warning,
			}
			err := projection.Validate()
			if (err == nil) != test.valid {
				t.Fatalf("projection validation error = %v, valid = %t", err, test.valid)
			}
		})
	}
}

func TestVerifiedCoverEmbeddingRequiresExactPreparedPNG(t *testing.T) {
	original, prepared := sha256.Sum256([]byte("original")), sha256.Sum256([]byte("prepared PNG"))
	requested, candidate := uuid.New(), uuid.New()
	receipt := PublicationAttemptCoverInput{
		OperationID: uuid.New(), PositionID: uuid.New(), ReleaseID: uuid.New(), Revision: 5, Mode: "manual", State: "value",
		Generation: &requested, SHA256: original[:], TransformVersion: PublicationCoverTransformVersion,
		Derivative: PublicationCoverDerivative{State: PublicationCoverDerivativeReady, SHA256: prepared[:], Size: 12},
	}
	size := int64(12)
	projection := PublicationCoverEmbeddingProjection{
		Generation:       candidate,
		ReceiptReleaseID: receipt.ReleaseID,
		ReceiptRevision:  receipt.Revision, ReceiptMode: receipt.Mode, RequestedGeneration: requested,
		RequestedSHA256: hex.EncodeToString(original[:]), EmbeddedSHA256: hex.EncodeToString(prepared[:]),
		EmbeddedMIME: "image/png", EmbeddedSize: &size, Outcome: "verified",
	}
	attempt := &TrackPublicationAttempt{OperationID: receipt.OperationID, PositionID: receipt.PositionID, CandidateGeneration: candidate}
	var assets PublicationAssetOutcomes
	assets.Cover.State = PublicationAssetEmbedded
	assets.Cover.SHA256 = projection.EmbeddedSHA256
	assets.Cover.MIME = projection.EmbeddedMIME
	assets.Cover.SizeBytes = &size
	if !validPublicationCoverEmbeddingForReceipt(projection, receipt, attempt, assets) {
		t.Fatal("exact prepared PNG did not verify")
	}
	raw := mustPublicationJSON(projection)
	current, err := decodePublicationCoverEmbeddingProjection(raw)
	if err != nil || bytes.Contains(raw, []byte("receipt_operation_id")) || current.Generation != candidate || current.EmbeddedSHA256 != projection.EmbeddedSHA256 {
		t.Fatalf("current cover projection = %s, %v", raw, err)
	}
	for _, extra := range []string{`"version":1`, `"version":2`, `"receipt_operation_id":"` + receipt.OperationID.String() + `"`} {
		if _, err := decodePublicationCoverEmbeddingProjection(append([]byte("{"+extra+","), raw[1:]...)); err == nil {
			t.Fatalf("unexpected cover field accepted: %s", extra)
		}
	}
	other := *attempt
	other.PositionID = uuid.New()
	if validPublicationCoverEmbeddingForReceipt(current, receipt, &other, assets) {
		t.Fatal("cover receipt authorized a different position")
	}
	other = *attempt
	other.OperationID = uuid.New()
	if validPublicationCoverEmbeddingForReceipt(current, receipt, &other, assets) {
		t.Fatal("current result authorized a new execution")
	}
	projection.EmbeddedSHA256 = testAssetDigest("other PNG")
	assets.Cover.SHA256 = projection.EmbeddedSHA256
	if validPublicationCoverEmbeddingForReceipt(projection, receipt, attempt, assets) {
		t.Fatal("matching projection and observation verified bytes from a different PNG")
	}
}
