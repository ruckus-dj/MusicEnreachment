package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const (
	// CoverArtArchiveResumeTTL bounds how long an interrupted original download
	// may keep its verified prefix. Expired prefixes are ignored on read and
	// removed by the artwork worker's periodic cleanup.
	CoverArtArchiveResumeTTL = 24 * time.Hour

	maxCoverArtArchiveResumeBytes = 64 << 20
)

// CoverArtArchiveResume is a verified prefix of one exact archive.org original.
// It is intentionally separate from cached image rows: it never marks an image
// as downloaded or a front/gallery as ready. ETag is always a strong validator,
// and TotalSizeBytes is the complete size named by Content-Range or a 200
// Content-Length.
type CoverArtArchiveResume struct {
	ImageID        string
	MIME           string
	ETag           string
	TotalSizeBytes int64
	Data           []byte
	UpdatedAt      time.Time
	Generation     uuid.UUID
}

// CoverArtArchiveResumeWitness identifies the exact checkpoint a request read.
type CoverArtArchiveResumeWitness struct {
	ImageID    string
	MIME       string
	Generation uuid.UUID
}

// Witness returns the full checkpoint identity observed by this read.
func (resume CoverArtArchiveResume) Witness() CoverArtArchiveResumeWitness {
	return CoverArtArchiveResumeWitness{ImageID: resume.ImageID, MIME: resume.MIME, Generation: resume.Generation}
}

// ReadCoverArtArchiveResume returns a resumable prefix for the exact release,
// image and MIME. An expired prefix is reported as absent and left for the
// periodic cleanup so a concurrent newer save is never deleted.
func (repository *LibraryRepository) ReadCoverArtArchiveResume(ctx context.Context, releaseMBID, imageID, mime string) (CoverArtArchiveResume, bool, error) {
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return CoverArtArchiveResume{}, false, fmt.Errorf("read cover art archive resume: %w", err)
	}
	id, ok := canonicalCoverArtArchiveImageID(imageID)
	if !ok {
		return CoverArtArchiveResume{}, false, errors.New("read cover art archive resume: image ID is invalid")
	}
	mime, err = canonicalCoverArtArchiveMIME(mime)
	if err != nil {
		return CoverArtArchiveResume{}, false, fmt.Errorf("read cover art archive resume: %w", err)
	}
	var result CoverArtArchiveResume
	// Expired prefixes are filtered here rather than deleted by a bare key, so a
	// concurrent save of newer progress cannot be removed by this read.
	err = repository.db.NewRaw(`SELECT image_id, mime, etag, total_size_bytes, data, updated_at, generation
		FROM cover_art_archive_resume WHERE release_mbid=? AND image_id=? AND mime=?
		AND updated_at >= ?`, mbid, id, mime, time.Now().Add(-CoverArtArchiveResumeTTL)).
		Scan(ctx, &result.ImageID, &result.MIME, &result.ETag, &result.TotalSizeBytes, &result.Data, &result.UpdatedAt, &result.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return CoverArtArchiveResume{}, false, nil
	}
	if err != nil {
		return CoverArtArchiveResume{}, false, fmt.Errorf("read cover art archive resume: %w", err)
	}
	if err := validateCoverArtArchiveResume(result); err != nil {
		// Ignore corrupt bytes. Reading a row is not authority to delete it.
		return CoverArtArchiveResume{}, false, nil
	}
	return result, true, nil
}

// SaveCoverArtArchiveResume stores a verified partial prefix. The exact release,
// image and MIME form the identity. For the same validator and total, the
// longest prefix wins. A canonical original already committed under the release
// lock suppresses the save entirely. It never writes cached image bytes.
func (repository *LibraryRepository) SaveCoverArtArchiveResume(ctx context.Context, releaseMBID string, resume CoverArtArchiveResume) error {
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return fmt.Errorf("save cover art archive resume: %w", err)
	}
	resume, err = canonicalCoverArtArchiveResume(resume)
	if err != nil {
		return fmt.Errorf("save cover art archive resume: %w", err)
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)
			ON CONFLICT (release_mbid) DO UPDATE SET updated_at=now()`, mbid).Exec(ctx); err != nil {
			return fmt.Errorf("save cover art archive resume: ensure release cache: %w", err)
		}
		cached, err := hasCachedCoverArtArchiveOriginal(ctx, tx, mbid, resume.ImageID)
		if err != nil {
			return fmt.Errorf("save cover art archive resume: %w", err)
		}
		if cached {
			return nil
		}
		if _, err := writeCoverArtArchiveResume(ctx, tx, mbid, resume); err != nil {
			return fmt.Errorf("save cover art archive resume: %w", err)
		}
		return nil
	})
}

func canonicalCoverArtArchiveResume(resume CoverArtArchiveResume) (CoverArtArchiveResume, error) {
	id, ok := canonicalCoverArtArchiveImageID(resume.ImageID)
	if !ok {
		return CoverArtArchiveResume{}, errors.New("resume image ID is invalid")
	}
	mime, err := canonicalCoverArtArchiveMIME(resume.MIME)
	if err != nil {
		return CoverArtArchiveResume{}, err
	}
	etag, err := canonicalCoverArtArchiveETag(resume.ETag)
	if err != nil {
		return CoverArtArchiveResume{}, err
	}
	resume = CoverArtArchiveResume{
		ImageID: id, MIME: mime, ETag: etag,
		TotalSizeBytes: resume.TotalSizeBytes, Data: resume.Data,
	}
	if err := validateCoverArtArchiveResume(resume); err != nil {
		return CoverArtArchiveResume{}, err
	}
	return resume, nil
}

// The release row must already be locked, so this cannot race a canonical
// original being committed.
func hasCachedCoverArtArchiveOriginal(ctx context.Context, tx bun.Tx, mbid, id string) (bool, error) {
	var cached int
	err := tx.NewRaw(`SELECT 1 FROM cover_art_archive_image
		WHERE release_mbid=? AND image_id=? AND original_mime IS NOT NULL AND data IS NOT NULL`,
		mbid, id).Scan(ctx, &cached)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect cached original: %w", err)
	}
	return true, nil
}

// writeCoverArtArchiveResume requires the release lock and returns only the
// number of bytes written by this attempt, not the length of a preexisting row.
func writeCoverArtArchiveResume(ctx context.Context, tx bun.Tx, mbid string, resume CoverArtArchiveResume) (int, error) {
	var written int
	err := tx.NewRaw(`INSERT INTO cover_art_archive_resume
		(release_mbid, image_id, mime, etag, total_size_bytes, data, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, clock_timestamp())
		ON CONFLICT (release_mbid, image_id, mime) DO UPDATE SET
			etag=EXCLUDED.etag, total_size_bytes=EXCLUDED.total_size_bytes,
			data=EXCLUDED.data, updated_at=EXCLUDED.updated_at, generation=EXCLUDED.generation
		WHERE cover_art_archive_resume.etag <> EXCLUDED.etag
			OR cover_art_archive_resume.total_size_bytes <> EXCLUDED.total_size_bytes
			OR octet_length(cover_art_archive_resume.data) < octet_length(EXCLUDED.data)
			OR cover_art_archive_resume.updated_at < EXCLUDED.updated_at - (? * interval '1 second')
		RETURNING octet_length(data)`,
		mbid, resume.ImageID, resume.MIME, resume.ETag, resume.TotalSizeBytes, resume.Data,
		int64(CoverArtArchiveResumeTTL/time.Second)).Scan(ctx, &written)
	if err == nil {
		return written, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("store prefix: %w", err)
	}
	// Preserve the legacy TTL refresh for shorter attempts, but that is not
	// payload progress.
	if _, err := tx.NewRaw(`UPDATE cover_art_archive_resume SET updated_at=clock_timestamp(), generation=gen_random_uuid()
		WHERE release_mbid=? AND image_id=? AND mime=?`, mbid, resume.ImageID, resume.MIME).Exec(ctx); err != nil {
		return 0, fmt.Errorf("refresh prefix: %w", err)
	}
	return 0, nil
}

// The release and live claim must already be locked. A missing or superseded
// witness is a no-op, not permission to delete the current checkpoint.
func deleteObservedCoverArtArchiveResume(ctx context.Context, tx bun.Tx, release uuid.UUID, observed *CoverArtArchiveResumeWitness) error {
	if observed == nil {
		return nil
	}
	if _, err := tx.NewRaw(`DELETE FROM cover_art_archive_resume
		WHERE release_mbid=? AND image_id=? AND mime=? AND generation=?`,
		release, observed.ImageID, observed.MIME, observed.Generation).Exec(ctx); err != nil {
		return fmt.Errorf("delete observed resume: %w", err)
	}
	return nil
}

func validateCoverArtArchiveResumeWitness(observed *CoverArtArchiveResumeWitness, imageID, mime string) error {
	if observed == nil {
		return nil
	}
	canonicalMIME, err := canonicalCoverArtArchiveMIME(observed.MIME)
	if err != nil || canonicalMIME != observed.MIME || imageID == "" || observed.ImageID != imageID ||
		mime != "" && mime != observed.MIME || observed.Generation == uuid.Nil {
		return errors.New("resume witness does not match claimed original")
	}
	return nil
}

// DeleteExpiredCoverArtArchiveResumes removes prefixes that can no longer be
// resumed. It is safe to call periodically; it never touches cached images.
func (repository *LibraryRepository) DeleteExpiredCoverArtArchiveResumes(ctx context.Context, before time.Time) error {
	if _, err := repository.db.NewRaw(`DELETE FROM cover_art_archive_resume WHERE updated_at < ?`, before.UTC()).Exec(ctx); err != nil {
		return fmt.Errorf("delete expired cover art archive resumes: %w", err)
	}
	return nil
}

func validateCoverArtArchiveResume(resume CoverArtArchiveResume) error {
	if _, ok := canonicalCoverArtArchiveImageID(resume.ImageID); !ok {
		return errors.New("resume image ID is invalid")
	}
	if _, err := canonicalCoverArtArchiveMIME(resume.MIME); err != nil {
		return err
	}
	if _, err := canonicalCoverArtArchiveETag(resume.ETag); err != nil {
		return err
	}
	if resume.TotalSizeBytes <= 0 || resume.TotalSizeBytes > maxCoverArtArchiveResumeBytes {
		return errors.New("resume total size is invalid")
	}
	if len(resume.Data) == 0 || int64(len(resume.Data)) >= resume.TotalSizeBytes {
		return errors.New("resume prefix is not shorter than the original")
	}
	return nil
}

func canonicalCoverArtArchiveETag(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) < 3 || len(value) > 252 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", errors.New("resume ETag is not a strong validator")
	}
	for index := 1; index < len(value)-1; index++ {
		char := value[index]
		if char < 0x21 || char == 0x7f || char == '"' {
			return "", errors.New("resume ETag is not a strong validator")
		}
	}
	return value, nil
}
