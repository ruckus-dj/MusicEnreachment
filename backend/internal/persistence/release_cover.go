package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/uptrace/bun"
)

var ErrReleaseCoverConflict = errors.New("release cover authority changed")

type ReleaseCover struct {
	FallbackEdition    string `json:"-"`
	ReleaseID          uuid.UUID
	Revision           int64
	Mode               string
	SelectedGeneration *uuid.UUID
	SelectedBytes      []byte
	SelectedMIME       *string
	SelectedSHA256     []byte
	SelectedSize       *int64
	PendingGeneration  *uuid.UUID
	PendingBytes       []byte
	PendingMIME        *string
	PendingSHA256      []byte
	PendingSize        *int64
	AcquisitionOwner   *uuid.UUID
	Warning            *string
}

// SelectedReleaseCover is the effective selected image only. Pending manual
// bytes and unrelated release detail are never loaded for thumbnail reads.
type SelectedReleaseCover struct {
	ReleaseID  uuid.UUID
	Generation *uuid.UUID
	Data       []byte
	MIME       *string
	SHA256     []byte
	Size       *int64
}

// ReadReleaseCover returns an absent-but-uninitialized record without creating
// product state. The automatic/empty baseline is created only on a CAS write.
func (repository *LibraryRepository) ReadReleaseCover(ctx context.Context, releaseID uuid.UUID) (ReleaseCover, error) {
	if releaseID == uuid.Nil {
		return ReleaseCover{}, errors.New("release cover identity is required")
	}
	result, err := readReleaseCover(ctx, repository.db, releaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"}, nil
	}
	if err != nil {
		return ReleaseCover{}, fmt.Errorf("read release cover authority: %w", err)
	}
	if err := result.validate(); err != nil {
		return ReleaseCover{}, fmt.Errorf("read release cover authority: %w", err)
	}
	return result, nil
}

// ReadSelectedReleaseCover reads a matching selected image for a visible
// library release in one query. The generation belongs to the join so a stale
// generation yields no image columns instead of loading the selected bytes. It
// never loads release detail or pending manual bytes.
func (repository *LibraryRepository) ReadSelectedReleaseCover(ctx context.Context, releaseID, generation uuid.UUID) (SelectedReleaseCover, error) {
	if releaseID == uuid.Nil || generation == uuid.Nil {
		return SelectedReleaseCover{}, errors.New("release cover identity and generation are required")
	}
	var result SelectedReleaseCover
	err := repository.db.NewRaw(`SELECT local_release.id,cover.selected_generation,cover.selected_bytes,cover.selected_mime,cover.selected_sha256,cover.selected_size
		FROM local_release
		LEFT JOIN release_publication_cover cover ON cover.release_id=local_release.id AND cover.selected_generation=?
		WHERE local_release.id=?`, generation, releaseID).
		Scan(ctx, &result.ReleaseID, &result.Generation, &result.Data, &result.MIME, &result.SHA256, &result.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return SelectedReleaseCover{}, fmt.Errorf("read selected library release cover: %w", ErrLibraryReleaseNotFound)
	}
	if err != nil {
		return SelectedReleaseCover{}, fmt.Errorf("read selected library release cover: %w", err)
	}
	if err := validateReleaseCoverTuple(result.Generation, result.Data, result.MIME, result.SHA256, result.Size); err != nil {
		return SelectedReleaseCover{}, fmt.Errorf("read selected library release cover: %w", err)
	}
	return result, nil
}

func readReleaseCover(ctx context.Context, database bun.IDB, releaseID uuid.UUID) (ReleaseCover, error) {
	var result ReleaseCover
	err := database.NewRaw(`SELECT release_id,revision,mode,selected_generation,selected_bytes,selected_mime,selected_sha256,selected_size,
		pending_generation,pending_bytes,pending_mime,pending_sha256,pending_size,acquisition_owner,warning,
		CASE WHEN automatic_source_cover->>'version'='2' THEN COALESCE(automatic_source_cover->>'edition_mbid','') ELSE '' END
		FROM release_publication_cover WHERE release_id=?`, releaseID).
		Scan(ctx, &result.ReleaseID, &result.Revision, &result.Mode, &result.SelectedGeneration, &result.SelectedBytes,
			&result.SelectedMIME, &result.SelectedSHA256, &result.SelectedSize, &result.PendingGeneration,
			&result.PendingBytes, &result.PendingMIME, &result.PendingSHA256, &result.PendingSize,
			&result.AcquisitionOwner, &result.Warning, &result.FallbackEdition)
	if err == nil {
		err = result.validate()
	}
	return result, err
}

func (cover ReleaseCover) validate() error {
	if cover.Revision < 1 || cover.Mode != "automatic" && cover.Mode != "manual" {
		return errors.New("release cover authority has invalid revision or mode")
	}
	for _, image := range []struct {
		generation *uuid.UUID
		data       []byte
		mime       *string
		digest     []byte
		size       *int64
	}{{cover.SelectedGeneration, cover.SelectedBytes, cover.SelectedMIME, cover.SelectedSHA256, cover.SelectedSize},
		{cover.PendingGeneration, cover.PendingBytes, cover.PendingMIME, cover.PendingSHA256, cover.PendingSize}} {
		if err := validateReleaseCoverTuple(image.generation, image.data, image.mime, image.digest, image.size); err != nil {
			return err
		}
	}
	if cover.PendingGeneration != nil && cover.Mode != "manual" {
		return errors.New("automatic release cover authority contains a pending manual choice")
	}
	if cover.AcquisitionOwner != nil && (cover.Mode != "automatic" || *cover.AcquisitionOwner == uuid.Nil) {
		return errors.New("release cover acquisition owner is invalid for the current mode")
	}
	return nil
}

// SetPendingReleaseCover records a manual choice without changing the effective
// selected image. Applying the pending image is a separate explicit CAS action.
func (repository *LibraryRepository) SetPendingReleaseCover(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, generation uuid.UUID, data []byte, mime string) (ReleaseCover, error) {
	if err := validateNewReleaseCoverImage(generation, data, mime); err != nil {
		return ReleaseCover{}, err
	}
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		digest := sha256.Sum256(data)
		size := int64(len(data))
		return write.update(ctx, `mode='manual',pending_generation=?,pending_bytes=?,pending_mime=?,pending_sha256=?,pending_size=?,acquisition_owner=NULL`, generation, data, mime, digest[:], size)
	})
}

// SetPendingReleaseCoverFromMusicBrainz records a manual choice only while the
// release is still linked to the exact MusicBrainz release MBID used to list
// the selected image. The binding is checked by the revision CAS and
// rechecked before commit.
func (repository *LibraryRepository) SetPendingReleaseCoverFromMusicBrainz(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, releaseMBID string, generation uuid.UUID, data []byte, mime string) (ReleaseCover, error) {
	if releaseMBID == "" {
		return ReleaseCover{}, errors.New("MusicBrainz release identity is required")
	}
	if err := validateNewReleaseCoverImage(generation, data, mime); err != nil {
		return ReleaseCover{}, err
	}
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		write.guardEdition(releaseMBID, ErrReleaseCoverConflict)
		digest := sha256.Sum256(data)
		size := int64(len(data))
		return write.update(ctx, `mode='manual',pending_generation=?,pending_bytes=?,pending_mime=?,pending_sha256=?,pending_size=?,acquisition_owner=NULL`, generation, data, mime, digest[:], size)
	})
}

func (repository *LibraryRepository) ApplyPendingReleaseCover(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, pendingGeneration uuid.UUID) (ReleaseCover, error) {
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		if err := applyPendingReleaseCoverTx(ctx, write.tx, write.current, pendingGeneration); err != nil {
			return err
		}
		write.changed = true
		return nil
	})
}

// applyPendingReleaseCoverTx promotes the selected pending image in a caller's
// transaction so publication admission can make the authority change atomic
// with its publication attempts and River jobs.
func applyPendingReleaseCoverTx(ctx context.Context, tx bun.Tx, current ReleaseCover, pendingGeneration uuid.UUID) error {
	if current.Mode != "manual" || current.PendingGeneration == nil || *current.PendingGeneration != pendingGeneration || current.AcquisitionOwner != nil {
		return ErrReleaseCoverConflict
	}
	result, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,
		selected_generation=pending_generation,selected_bytes=pending_bytes,selected_mime=pending_mime,selected_sha256=pending_sha256,selected_size=pending_size,
		pending_generation=NULL,pending_bytes=NULL,pending_mime=NULL,pending_sha256=NULL,pending_size=NULL,acquisition_owner=NULL,warning=NULL,updated_at=now()
		WHERE release_id=? AND revision=? AND mode='manual' AND pending_generation=?`, current.ReleaseID, current.Revision, pendingGeneration)
	return requireOneReleaseCoverRow(result, err)
}

func (repository *LibraryRepository) ReturnReleaseCoverToAutomatic(ctx context.Context, releaseID uuid.UUID, expectedRevision int64) (ReleaseCover, error) {
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		return write.update(ctx, `mode='automatic',pending_generation=NULL,pending_bytes=NULL,pending_mime=NULL,pending_sha256=NULL,pending_size=NULL,acquisition_owner=NULL`)
	})
}

// ClaimReleaseCoverAcquisition installs one durable owner; completion and
// failure must present this same token. This slice does not start acquisitions.
func (repository *LibraryRepository) ClaimReleaseCoverAcquisition(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, owner uuid.UUID) (ReleaseCover, error) {
	if owner == uuid.Nil {
		return ReleaseCover{}, errors.New("release cover acquisition owner is required")
	}
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		if write.current.Mode != "automatic" || write.current.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		return write.update(ctx, `acquisition_owner=?`, owner)
	})
}

func (repository *LibraryRepository) FinishReleaseCoverAcquisition(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, owner uuid.UUID, data []byte, mime string) (ReleaseCover, error) {
	if err := validateNewReleaseCoverImage(uuid.New(), data, mime); err != nil {
		return ReleaseCover{}, err
	}
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		current := write.current
		if current.AcquisitionOwner == nil || *current.AcquisitionOwner != owner || current.Mode != "automatic" {
			return ErrReleaseCoverConflict
		}
		digest := sha256.Sum256(data)
		size := int64(len(data))
		return write.update(ctx, `selected_generation=?,selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,acquisition_owner=NULL,warning=NULL`, uuid.New(), data, mime, digest[:], size)
	})
}

func (repository *LibraryRepository) FailReleaseCoverAcquisition(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, owner uuid.UUID, warning string) (ReleaseCover, error) {
	if warning == "" {
		return ReleaseCover{}, errors.New("release cover warning is required")
	}
	return repository.mutateReleaseCover(ctx, releaseID, expectedRevision, func(write *releaseCoverMutation) error {
		current := write.current
		if current.AcquisitionOwner == nil || *current.AcquisitionOwner != owner || current.Mode != "automatic" {
			return ErrReleaseCoverConflict
		}
		return write.update(ctx, `acquisition_owner=NULL,warning=?`, warning)
	})
}

type releaseCoverMutation struct {
	tx      bun.Tx
	current ReleaseCover
	guards  []releaseCoverMutationGuard
	changed bool
}

type releaseCoverMutationGuard struct {
	predicate string
	args      []any
	conflict  error
}

// Guards are trusted SQL predicates checked in the write statement and again
// after any waits in that statement or its transactional side effects.
func (write *releaseCoverMutation) guard(conflict error, predicate string, args ...any) {
	write.guards = append(write.guards, releaseCoverMutationGuard{predicate, args, conflict})
}

func (write *releaseCoverMutation) guardEdition(mbid string, conflict error) {
	write.guard(conflict, `COALESCE((`+releaseMusicBrainzEditionQuery+`?), '')=?`, write.current.ReleaseID, mbid)
}

func (write *releaseCoverMutation) check(ctx context.Context, revision int64) error {
	queries := []string{`EXISTS (SELECT 1 FROM release_publication_cover WHERE release_id=? AND revision=?)`}
	args := []any{write.current.ReleaseID, revision}
	valid := make([]bool, 1+len(write.guards))
	dest := []any{&valid[0]}
	for i, guard := range write.guards {
		queries = append(queries, guard.predicate)
		args = append(args, guard.args...)
		dest = append(dest, &valid[i+1])
	}
	if err := write.tx.NewRaw(`SELECT `+strings.Join(queries, `, `), args...).Scan(ctx, dest...); err != nil {
		return err
	}
	if !valid[0] {
		return ErrReleaseCoverConflict
	}
	for i, guard := range write.guards {
		if !valid[i+1] {
			return guard.conflict
		}
	}
	return nil
}

func (write *releaseCoverMutation) update(ctx context.Context, assignments string, args ...any) error {
	query := `UPDATE release_publication_cover SET revision=revision+1,updated_at=now(),` + assignments +
		` WHERE release_id=? AND revision=?`
	args = append(args, write.current.ReleaseID, write.current.Revision)
	for _, guard := range write.guards {
		query += ` AND (` + guard.predicate + `)`
		args = append(args, guard.args...)
	}
	result, err := write.tx.ExecContext(ctx, query, args...)
	if err := requireOneReleaseCoverRow(result, err); err != nil {
		if errors.Is(err, ErrReleaseCoverConflict) {
			if cause := write.check(ctx, write.current.Revision); cause != nil {
				return cause
			}
		}
		return err
	}
	write.changed = true
	return nil
}

func (repository *LibraryRepository) mutateReleaseCover(ctx context.Context, releaseID uuid.UUID, expectedRevision int64, mutate func(*releaseCoverMutation) error) (ReleaseCover, error) {
	if releaseID == uuid.Nil || expectedRevision < 1 {
		return ReleaseCover{}, errors.New("invalid release cover identity or revision")
	}
	var result ReleaseCover
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		current, err := readReleaseCover(ctx, tx, releaseID)
		if errors.Is(err, sql.ErrNoRows) && expectedRevision == 1 {
			if err := ensureReleaseCoverRow(ctx, tx, releaseID); err != nil {
				return err
			}
			current, err = readReleaseCover(ctx, tx, releaseID)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReleaseCoverConflict
		}
		if err != nil {
			return err
		}
		if current.Revision != expectedRevision {
			return ErrReleaseCoverConflict
		}
		write := releaseCoverMutation{tx: tx, current: current}
		if err := mutate(&write); err != nil {
			return err
		}
		result = current
		if write.changed {
			result, err = readReleaseCover(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			if err := notifyLibraryTargetQuery(ctx, tx, true, false, `SELECT 'release'::text,?::uuid`, releaseID); err != nil {
				return err
			}
		}
		if result.Mode != current.Mode || !sameOptionalUUID(result.SelectedGeneration, current.SelectedGeneration) {
			if err := repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: releaseID}); err != nil {
				return err
			}
		}
		return write.check(ctx, result.Revision)
	})
	if err != nil {
		if errors.Is(err, ErrReleaseCoverConflict) {
			return ReleaseCover{}, err
		}
		return ReleaseCover{}, fmt.Errorf("update release cover authority: %w", err)
	}
	return result, nil
}

func ensureReleaseCoverRow(ctx context.Context, tx bun.IDB, releaseID uuid.UUID) error {
	return writeLocalLibraryTargets(ctx, tx, true,
		`INSERT INTO release_publication_cover(release_id) VALUES (?) ON CONFLICT (release_id) DO NOTHING`,
		`release_id`, `SELECT 'release'::text,release_id FROM changed`, releaseID)
}

func requireOneReleaseCoverRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrReleaseCoverConflict
	}
	return nil
}

func validateReleaseCoverTuple(generation *uuid.UUID, data []byte, mime *string, digest []byte, size *int64) error {
	empty := generation == nil && len(data) == 0 && mime == nil && len(digest) == 0 && size == nil
	if empty {
		return nil
	}
	if generation == nil || *generation == uuid.Nil || len(data) == 0 || mime == nil || len(digest) != sha256.Size || size == nil || *size != int64(len(data)) {
		return errors.New("release cover authority has an incomplete image tuple")
	}
	if err := validateReleaseCoverImage(*generation, data, *mime); err != nil {
		return fmt.Errorf("release cover authority image is invalid: %w", err)
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], digest) {
		return errors.New("release cover authority image digest does not match its bytes")
	}
	return nil
}

func validateReleaseCoverImage(generation uuid.UUID, data []byte, mime string) error {
	if generation == uuid.Nil || len(data) == 0 {
		return errors.New("release cover image is invalid")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || format != strings.TrimPrefix(mime, "image/") {
		return errors.New("release cover image bytes do not match their declared MIME type")
	}
	if err := artwork.ValidateEncoding(data, format); err != nil {
		return errors.New("release cover image bytes do not match their declared MIME type")
	}
	return nil
}

func validateNewReleaseCoverImage(generation uuid.UUID, data []byte, mime string) error {
	if err := validateReleaseCoverImage(generation, data, mime); err != nil {
		return err
	}
	if _, _, _, err := artwork.Inspect(data); err != nil {
		return fmt.Errorf("release cover image dimensions are invalid: %w", err)
	}
	return nil
}
