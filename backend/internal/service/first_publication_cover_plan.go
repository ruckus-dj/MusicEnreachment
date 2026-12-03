package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// FirstPublicationCoverPlan is a read-only projection of the effective cover
// authority and its already prepared embeddable derivative. It never produces a
// derivative, reads the original image on a preview path, or changes CURRENT.
type FirstPublicationCoverPlan struct {
	AuthorityRevision   int64                       `json:"authority_revision"`
	AuthorityMode       string                      `json:"authority_mode"`
	AuthorityGeneration string                      `json:"authority_generation,omitempty"`
	ReleaseID           string                      `json:"release_id"`
	Original            *FirstPublicationCoverFacts `json:"original,omitempty"`
	Derivative          *FirstPublicationCoverFacts `json:"derivative,omitempty"`
	Derivation          string                      `json:"derivation"`
	FailureReason       string                      `json:"failure_reason,omitempty"`
	DerivativeBytes     []byte                      `json:"-"`
}

type FirstPublicationCoverFacts struct {
	SHA256 string `json:"sha256"`
	MIME   string `json:"mime"`
	Size   int64  `json:"size"`
}

// planFirstPublicationCover projects the cover receipt without native work. A
// selected cover whose derivative has not reached a terminal state is reported
// as "pending"; callers must block publication and prepare it explicitly.
func planFirstPublicationCover(ctx context.Context, input persistence.PublicationAttemptCoverInput) (FirstPublicationCoverPlan, error) {
	if err := ctx.Err(); err != nil {
		return FirstPublicationCoverPlan{}, err
	}
	if input.ReleaseID == [16]byte{} || input.Revision < 1 || (input.Mode != "automatic" && input.Mode != "manual") {
		return FirstPublicationCoverPlan{}, errors.New("first publication cover authority is incomplete")
	}
	plan := FirstPublicationCoverPlan{AuthorityRevision: input.Revision, AuthorityMode: input.Mode, ReleaseID: input.ReleaseID.String()}
	switch input.State {
	case "absent":
		if len(input.Bytes) != 0 || input.MIME != nil || len(input.SHA256) != 0 || input.Size != nil || input.Generation != nil {
			return FirstPublicationCoverPlan{}, errors.New("first publication absent cover contains image data")
		}
		plan.Derivation = "absent"
		return plan, nil
	case "value":
		if input.MIME == nil || input.Size == nil || *input.Size != int64(len(input.Bytes)) || len(input.Bytes) == 0 {
			return FirstPublicationCoverPlan{}, errors.New("first publication cover snapshot is incomplete")
		}
		digest := sha256.Sum256(input.Bytes)
		if !bytes.Equal(digest[:], input.SHA256) {
			return FirstPublicationCoverPlan{}, errors.New("first publication cover snapshot digest is invalid")
		}
		plan.Original = &FirstPublicationCoverFacts{SHA256: hex.EncodeToString(digest[:]), MIME: *input.MIME, Size: *input.Size}
		if input.Generation == nil || *input.Generation == [16]byte{} {
			return FirstPublicationCoverPlan{}, errors.New("first publication cover authority generation is incomplete")
		}
		plan.AuthorityGeneration = input.Generation.String()
	default:
		return FirstPublicationCoverPlan{}, errors.New("first publication cover snapshot state is invalid")
	}
	switch input.Derivative.State {
	case "":
		plan.Derivation = "pending"
		return plan, nil
	case persistence.PublicationCoverDerivativeReady:
		if input.Derivative.Size <= 0 || len(input.Derivative.SHA256) != sha256.Size || len(input.Derivative.Bytes) == 0 ||
			int64(len(input.Derivative.Bytes)) != input.Derivative.Size {
			return FirstPublicationCoverPlan{}, errors.New("first publication cover derivative facts are incomplete")
		}
		derivativeDigest := sha256.Sum256(input.Derivative.Bytes)
		if !bytes.Equal(derivativeDigest[:], input.Derivative.SHA256) {
			return FirstPublicationCoverPlan{}, errors.New("first publication cover derivative digest is invalid")
		}
		plan.Derivative = &FirstPublicationCoverFacts{
			SHA256: hex.EncodeToString(derivativeDigest[:]), MIME: "image/png", Size: input.Derivative.Size,
		}
		plan.DerivativeBytes = append([]byte(nil), input.Derivative.Bytes...)
		plan.Derivation = "ready"
		return plan, nil
	case persistence.PublicationCoverDerivativeUnusable:
		if len(input.Derivative.Bytes) != 0 || len(input.Derivative.SHA256) != 0 || input.Derivative.Size != 0 {
			return FirstPublicationCoverPlan{}, errors.New("unusable first publication cover derivative contains image data")
		}
		plan.Derivation, plan.FailureReason = "optional_failure", "selected cover could not be converted to a publication derivative"
		return plan, nil
	default:
		return FirstPublicationCoverPlan{}, errors.New("first publication cover derivative state is invalid")
	}
}
