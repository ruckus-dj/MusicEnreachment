package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
)

func TestPublicationCoverEmbeddingProjectionVersionedOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		version int
		outcome string
		warning string
		valid   bool
	}{
		{name: "legacy rejects preparation failure", version: PublicationCoverEmbeddingProjectionVersion, outcome: "preparation_failed", warning: "decode_failed"},
		{name: "legacy rejects interrupted absence", version: PublicationCoverEmbeddingProjectionVersion, outcome: "absent_after_interruption", warning: "cover_absent_after_interruption"},
		{name: "derivative accepts preparation failure", version: PublicationCoverEmbeddingDerivativeProjectionVersion, outcome: "preparation_failed", warning: "decode_failed", valid: true},
		{name: "derivative accepts interrupted absence", version: PublicationCoverEmbeddingDerivativeProjectionVersion, outcome: "absent_after_interruption", warning: "cover_absent_after_interruption", valid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projection := PublicationCoverEmbeddingProjection{
				Version: test.version, Generation: uuid.New(), ReceiptOperationID: uuid.New(),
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
		OperationID: uuid.New(), ReleaseID: uuid.New(), Revision: 5, Mode: "manual", State: "value",
		Generation: &requested, SHA256: original[:], TransformVersion: PublicationCoverTransformVersion,
		Derivative: PublicationCoverDerivative{State: PublicationCoverDerivativeReady, SHA256: prepared[:], Size: 12},
	}
	size := int64(12)
	projection := PublicationCoverEmbeddingProjection{
		Version: PublicationCoverEmbeddingDerivativeProjectionVersion, Generation: candidate,
		ReceiptOperationID: receipt.OperationID, ReceiptReleaseID: receipt.ReleaseID,
		ReceiptRevision: receipt.Revision, ReceiptMode: receipt.Mode, RequestedGeneration: requested,
		RequestedSHA256: hex.EncodeToString(original[:]), EmbeddedSHA256: hex.EncodeToString(prepared[:]),
		EmbeddedMIME: "image/png", EmbeddedSize: &size, Outcome: "verified",
	}
	var assets PublicationAssetOutcomes
	assets.Cover.State = PublicationAssetEmbedded
	assets.Cover.SHA256 = projection.EmbeddedSHA256
	assets.Cover.MIME = projection.EmbeddedMIME
	assets.Cover.SizeBytes = &size
	if !validPublicationCoverEmbeddingForReceipt(projection, receipt, candidate, assets) {
		t.Fatal("exact prepared PNG did not verify")
	}
	projection.EmbeddedSHA256 = testAssetDigest("other PNG")
	assets.Cover.SHA256 = projection.EmbeddedSHA256
	if validPublicationCoverEmbeddingForReceipt(projection, receipt, candidate, assets) {
		t.Fatal("matching projection and observation verified bytes from a different PNG")
	}
}
