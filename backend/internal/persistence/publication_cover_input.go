package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrPublicationCoverDerivativePending reports that a selected cover has not yet
// reached a terminal publication-derivative result. Admission must retry after
// preparation instead of freezing an incomplete receipt.
var ErrPublicationCoverDerivativePending = errors.New("publication cover derivative is pending")

// PublicationAttemptCoverInput is the attempt-owned effective cover receipt.
// Absent receipts are explicit; unknown is represented only by no row on an
// older unfinished attempt. A value receipt binds the exact selected original
// and the immutable derivative transform version used for embedding.
type PublicationAttemptCoverInput struct {
	OperationID uuid.UUID
	PositionID  uuid.UUID
	ReleaseID   uuid.UUID
	Revision    int64
	Mode        string
	State       string
	Generation  *uuid.UUID
	Bytes       []byte
	MIME        *string
	SHA256      []byte
	Size        *int64
	// TransformVersion is the derivative version the receipt was admitted
	// against. It is zero for an absent cover and positive for a value cover.
	TransformVersion int
	// Derivative is the terminal transform result for SHA256. It is loaded for
	// admission, delivery, and recovery; workers never run the native transform.
	Derivative PublicationCoverDerivative
}

func clonePublicationAttemptCoverInput(input PublicationAttemptCoverInput) PublicationAttemptCoverInput {
	result := input
	result.Bytes = append([]byte(nil), input.Bytes...)
	result.SHA256 = append([]byte(nil), input.SHA256...)
	result.Derivative.Bytes = append([]byte(nil), input.Derivative.Bytes...)
	result.Derivative.SHA256 = append([]byte(nil), input.Derivative.SHA256...)
	if input.Generation != nil {
		value := *input.Generation
		result.Generation = &value
	}
	if input.MIME != nil {
		value := *input.MIME
		result.MIME = &value
	}
	if input.Size != nil {
		value := *input.Size
		result.Size = &value
	}
	return result
}

func readEffectiveReleaseCoverSummary(ctx context.Context, database bun.IDB, releaseID uuid.UUID) (EffectiveReleaseCoverSummary, error) {
	result := EffectiveReleaseCoverSummary{State: "absent"}
	err := database.NewRaw(`SELECT revision,mode,selected_generation FROM release_publication_cover WHERE release_id=?`, releaseID).
		Scan(ctx, &result.Revision, &result.Mode, &result.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}, nil
	}
	if err != nil {
		return EffectiveReleaseCoverSummary{}, err
	}
	if result.Generation != nil {
		result.State = "value"
	}
	return result, nil
}

func readEffectiveReleaseCoverInput(ctx context.Context, database bun.IDB, releaseID uuid.UUID, summary EffectiveReleaseCoverSummary) (PublicationAttemptCoverInput, error) {
	cover, err := readReleaseCover(ctx, database, releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		if summary.Revision != 1 || summary.Mode != "automatic" || summary.State != "absent" {
			return PublicationAttemptCoverInput{}, ErrPublicationAdmissionConflict
		}
		return PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: 1, Mode: "automatic", State: "absent"}, nil
	}
	if err != nil {
		return PublicationAttemptCoverInput{}, err
	}
	actual := EffectiveReleaseCoverSummary{Revision: cover.Revision, Mode: cover.Mode, State: "absent"}
	result := PublicationAttemptCoverInput{ReleaseID: releaseID, Revision: cover.Revision, Mode: cover.Mode, State: "absent"}
	if cover.SelectedGeneration != nil {
		generation := *cover.SelectedGeneration
		actual.State, actual.Generation = "value", &generation
		mime := *cover.SelectedMIME
		size := *cover.SelectedSize
		result.State, result.Generation, result.Bytes, result.MIME, result.SHA256, result.Size = "value", &generation, append([]byte(nil), cover.SelectedBytes...), &mime, append([]byte(nil), cover.SelectedSHA256...), &size
		// The derivative cache is keyed by the exact selected original digest and
		// the current transform version. A missing row is pending; it is never
		// inferred from the original bytes and never produced on a read path.
		derivative, err := readPublicationCoverDerivativeVersion(ctx, database, result.SHA256, PublicationCoverTransformVersion, true)
		if err != nil {
			return PublicationAttemptCoverInput{}, fmt.Errorf("read effective release cover derivative: %w", err)
		}
		result.Derivative = derivative
		result.TransformVersion = PublicationCoverTransformVersion
	}
	if actual.Revision != summary.Revision || actual.Mode != summary.Mode || actual.State != summary.State || !sameOptionalUUID(actual.Generation, summary.Generation) {
		return PublicationAttemptCoverInput{}, ErrPublicationAdmissionConflict
	}
	return result, nil
}

// A frozen cover input is inserted once. Only retirement of its owning attempt
// removes it, through the attempt foreign key.
func insertPublicationAttemptCoverInput(ctx context.Context, tx bun.Tx, input PublicationAttemptCoverInput) error {
	switch input.State {
	case "absent", "value":
		if input.State == "value" && input.Derivative.State == "" {
			return ErrPublicationCoverDerivativePending
		}
		if input.State == "value" && input.TransformVersion != PublicationCoverTransformVersion {
			return errors.New("publication attempt cover input transform version is not current")
		}
		if err := validateAttemptCoverInput(input); err != nil {
			return err
		}
	default:
		return errors.New("publication attempt cover input state is invalid")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO publication_attempt_cover_input
		(operation_id,position_id,release_id,authority_revision,authority_mode,state,generation,image_bytes,image_mime,image_sha256,image_size,cover_transform_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, input.OperationID, input.PositionID, input.ReleaseID, input.Revision, input.Mode, input.State,
		input.Generation, nullableCoverBytes(input), input.MIME, nullableCoverDigest(input), input.Size, nullableCoverTransformVersion(input))
	return err
}

func nullableCoverTransformVersion(input PublicationAttemptCoverInput) *int {
	if input.State == "absent" {
		return nil
	}
	version := input.TransformVersion
	return &version
}

func nullableCoverBytes(input PublicationAttemptCoverInput) []byte {
	if input.State == "absent" {
		return nil
	}
	return input.Bytes
}
func nullableCoverDigest(input PublicationAttemptCoverInput) []byte {
	if input.State == "absent" {
		return nil
	}
	return input.SHA256
}

// PublicationAttemptCoverInputForDelivery exposes only the immutable receipt of
// a currently claimed audio or explicit cover-rewrite attempt.
func (repository *SetupManagerRepository) PublicationAttemptCoverInputForDelivery(ctx context.Context, guard PublicationDeliveryGuard) (PublicationAttemptCoverInput, bool, error) {
	var result PublicationAttemptCoverInput
	valid := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "read publication attempt cover input", true)
		if err != nil || delivery == nil || delivery.Attempt.Phase != "preparing" {
			return err
		}
		attempt := &delivery.Attempt
		if attempt.CurrentFirstScope != nil {
			result, err = currentFirstStartCover(ctx, tx, attempt, true)
			valid = err == nil
			return err
		}
		if start := attempt.ExecutionStart; start != nil && start.Cover != nil {
			result, err = publicationStartCover(ctx, tx, attempt, start.ReleaseID, *start.Cover, true)
			valid = err == nil
			return err
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil {
			return err
		}
		if attempt.IntentKind != "audio" && input.ManualCover == nil {
			return nil
		}
		result, err = scanPublicationAttemptCoverInput(ctx, tx, guard.OperationID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read publication attempt cover input: %w", err)
		}
		if result.State == "value" {
			if result.TransformVersion < 1 {
				return errors.New("publication attempt cover input has no transform version")
			}
			// Bind the worker to the version recorded on the immutable receipt,
			// not to whatever the current transform version happens to be.
			derivative, err := readPublicationCoverDerivativeVersion(ctx, tx, result.SHA256, result.TransformVersion, true)
			if err != nil {
				return fmt.Errorf("read publication attempt cover derivative: %w", err)
			}
			if derivative.State == "" {
				return errors.New("publication attempt cover derivative is missing")
			}
			result.Derivative = derivative
		}
		if result.PositionID != guard.ExpectedPositionID || result.OperationID != guard.OperationID || validateAttemptCoverInput(result) != nil {
			return errors.New("publication attempt cover input is inconsistent")
		}
		if manual := input.ManualCover; manual != nil {
			if result.State != "value" || result.Mode != manual.AuthorityMode || result.ReleaseID != manual.ReleaseID || result.Revision != manual.AuthorityRevision || result.Generation == nil || *result.Generation != manual.SelectedGeneration {
				return errors.New("manual cover receipt conflicts with frozen authority")
			}
			cover, err := readReleaseCover(ctx, tx, manual.ReleaseID)
			if err != nil {
				return err
			}
			if cover.Mode != manual.AuthorityMode || cover.SelectedGeneration == nil || *cover.SelectedGeneration != manual.SelectedGeneration {
				return ErrReleaseCoverConflict
			}
		}
		valid = true
		return nil
	})
	if err != nil {
		return PublicationAttemptCoverInput{}, false, err
	}
	return result, valid, nil
}

func scanPublicationAttemptCoverInput(ctx context.Context, tx bun.IDB, operationID uuid.UUID) (PublicationAttemptCoverInput, error) {
	var input PublicationAttemptCoverInput
	err := tx.NewRaw(`SELECT operation_id,position_id,release_id,authority_revision,authority_mode,state,generation,image_bytes,image_mime,image_sha256,image_size,COALESCE(cover_transform_version,0)
		FROM publication_attempt_cover_input WHERE operation_id=?`, operationID).Scan(ctx, &input.OperationID, &input.PositionID,
		&input.ReleaseID, &input.Revision, &input.Mode, &input.State, &input.Generation, &input.Bytes, &input.MIME, &input.SHA256, &input.Size, &input.TransformVersion)
	return input, err
}

func validateAttemptCoverInput(input PublicationAttemptCoverInput) error {
	if input.OperationID == uuid.Nil || input.PositionID == uuid.Nil || input.ReleaseID == uuid.Nil || input.Revision < 1 || (input.Mode != "automatic" && input.Mode != "manual") {
		return errors.New("publication attempt cover input identity is invalid")
	}
	if input.State == "absent" {
		if input.Generation != nil || len(input.Bytes) != 0 || input.MIME != nil || len(input.SHA256) != 0 || input.Size != nil ||
			input.TransformVersion != 0 || input.Derivative.State != "" || len(input.Derivative.Bytes) != 0 || len(input.Derivative.SHA256) != 0 || input.Derivative.Size != 0 {
			return errors.New("absent publication attempt cover input contains image data")
		}
		return nil
	}
	if input.State != "value" || input.Generation == nil || *input.Generation == uuid.Nil || input.MIME == nil || input.Size == nil || *input.Size != int64(len(input.Bytes)) || len(input.Bytes) == 0 {
		return errors.New("value publication attempt cover input is incomplete")
	}
	if input.TransformVersion < 1 {
		return errors.New("value publication attempt cover input has no transform version")
	}
	if err := validatePublicationCoverDerivative(input.Derivative, true); err != nil {
		return fmt.Errorf("value publication attempt cover input derivative is invalid: %w", err)
	}
	digest := sha256.Sum256(input.Bytes)
	if string(digest[:]) != string(input.SHA256) {
		return errors.New("publication attempt cover input digest does not match bytes")
	}
	return validateReleaseCoverImage(*input.Generation, input.Bytes, *input.MIME)
}
