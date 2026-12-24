package persistence

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// PublicationCoverEmbeddingProjection records the selected cover and the
// observed derivative for one publication generation. The attempt owns the
// execution witness until settlement.
type PublicationCoverEmbeddingProjection struct {
	Generation          uuid.UUID `json:"generation"`
	ReceiptReleaseID    uuid.UUID `json:"receipt_release_id"`
	ReceiptRevision     int64     `json:"receipt_revision"`
	ReceiptMode         string    `json:"receipt_mode"`
	RequestedGeneration uuid.UUID `json:"requested_generation"`
	RequestedSHA256     string    `json:"requested_sha256"`
	EmbeddedSHA256      string    `json:"embedded_sha256,omitempty"`
	EmbeddedMIME        string    `json:"embedded_mime,omitempty"`
	EmbeddedSize        *int64    `json:"embedded_size,omitempty"`
	Outcome             string    `json:"outcome"`
	WarningCode         string    `json:"warning_code"`
}

func (projection PublicationCoverEmbeddingProjection) Validate() error {
	if projection.Generation == uuid.Nil ||
		projection.ReceiptReleaseID == uuid.Nil || projection.ReceiptRevision < 1 ||
		(projection.ReceiptMode != "automatic" && projection.ReceiptMode != "manual") ||
		projection.RequestedGeneration == uuid.Nil || !publicationSHA256(projection.RequestedSHA256) {
		return errors.New("publication cover embedding projection identity is invalid")
	}
	wantWarning := ""
	switch projection.Outcome {
	case "verified":
	case "preparation_failed":
		if !validRepublishCoverFailure(projection.WarningCode) {
			return errors.New("publication cover preparation failure diagnostic is invalid")
		}
		wantWarning = projection.WarningCode
	case "write_failed":
		wantWarning = "cover_write_failed"
	case "read_failed":
		wantWarning = "cover_read_failed"
	case "mismatch":
		wantWarning = "cover_mismatch"
	case "absent_after_interruption":
		wantWarning = "cover_absent_after_interruption"
	default:
		return fmt.Errorf("unsupported publication cover embedding outcome %q", projection.Outcome)
	}
	if projection.WarningCode != wantWarning {
		return errors.New("publication cover embedding warning does not match outcome")
	}
	if projection.Outcome == "verified" {
		if !publicationSHA256(projection.EmbeddedSHA256) || projection.EmbeddedMIME != "image/png" || projection.EmbeddedSize == nil || *projection.EmbeddedSize <= 0 {
			return errors.New("publication cover derivative facts are invalid")
		}
	} else if projection.EmbeddedSHA256 != "" || projection.EmbeddedMIME != "" || projection.EmbeddedSize != nil {
		return errors.New("unverified publication cover projection contains derivative facts")
	}
	return nil
}

func decodePublicationCoverEmbeddingProjection(raw json.RawMessage) (PublicationCoverEmbeddingProjection, error) {
	var projection PublicationCoverEmbeddingProjection
	if err := decodeStrictJSON(raw, &projection); err != nil {
		return PublicationCoverEmbeddingProjection{}, fmt.Errorf("decode publication cover embedding projection: %w", err)
	}
	if err := projection.Validate(); err != nil {
		return PublicationCoverEmbeddingProjection{}, err
	}
	return projection, nil
}

func validPublicationCoverEmbeddingForReceipt(projection PublicationCoverEmbeddingProjection, receipt PublicationAttemptCoverInput, attempt *TrackPublicationAttempt, assets PublicationAssetOutcomes) bool {
	if receipt.OperationID == uuid.Nil || receipt.OperationID != attempt.OperationID ||
		receipt.PositionID == uuid.Nil || receipt.PositionID != attempt.PositionID ||
		receipt.State != "value" || receipt.TransformVersion < 1 ||
		projection.Validate() != nil || projection.Generation != attempt.CandidateGeneration ||
		projection.ReceiptReleaseID != receipt.ReleaseID || projection.ReceiptRevision != receipt.Revision ||
		projection.ReceiptMode != receipt.Mode || receipt.Generation == nil ||
		projection.RequestedGeneration != *receipt.Generation ||
		projection.RequestedSHA256 != fmt.Sprintf("%x", receipt.SHA256) {
		return false
	}
	switch projection.Outcome {
	case "verified":
		return receipt.Derivative.State == PublicationCoverDerivativeReady &&
			projection.EmbeddedSHA256 == fmt.Sprintf("%x", receipt.Derivative.SHA256) &&
			*projection.EmbeddedSize == receipt.Derivative.Size &&
			assets.Cover.State == PublicationAssetEmbedded && assets.Cover.SHA256 == projection.EmbeddedSHA256 &&
			assets.Cover.MIME == projection.EmbeddedMIME && assets.Cover.SizeBytes != nil &&
			*assets.Cover.SizeBytes == *projection.EmbeddedSize
	case "absent_after_interruption":
		return assets.Cover.State == PublicationAssetAbsent
	default:
		return true
	}
}
