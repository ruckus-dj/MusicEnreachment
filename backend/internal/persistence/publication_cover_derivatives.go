package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// PublicationCoverTransformVersion names the native transform that produces an
// embeddable cover PNG. The cached identity is the original binary SHA-256 plus
// this version, so changing libvips parameters or output encoding requires a
// new version rather than overwriting old results.
const PublicationCoverTransformVersion = 1

// Durable publication cover derivative states. A missing row is pending and is
// represented by an empty State, never by one of these values.
const (
	PublicationCoverDerivativeReady    = "ready"
	PublicationCoverDerivativeUnusable = "unusable"
)

var ErrPublicationCoverDerivativeConflict = errors.New("publication cover derivative already has a different result")

// PublicationCoverDerivative is one immutable publication-cover transform
// result. Bytes is populated only when a read requests it; a ready result
// without bytes still carries the exact SHA256 and Size. Unusable results never
// carry bytes.
type PublicationCoverDerivative struct {
	State  string
	Bytes  []byte
	SHA256 []byte
	Size   int64
}

// ReadPublicationCoverDerivative reads the current transform version. A zero
// State means no row exists and the derivative is pending. The query only
// selects png_bytes when includeBytes is true.
func ReadPublicationCoverDerivative(ctx context.Context, database bun.IDB, originalSHA256 []byte, includeBytes bool) (PublicationCoverDerivative, error) {
	return readPublicationCoverDerivativeVersion(ctx, database, originalSHA256, PublicationCoverTransformVersion, includeBytes)
}

// ReadPublicationCoverDerivative reads the current transform version through a
// library repository.
func (repository *LibraryRepository) ReadPublicationCoverDerivative(ctx context.Context, originalSHA256 []byte, includeBytes bool) (PublicationCoverDerivative, error) {
	if repository == nil || repository.db == nil {
		return PublicationCoverDerivative{}, errors.New("read publication cover derivative: library repository is unavailable")
	}
	return ReadPublicationCoverDerivative(ctx, repository.db, originalSHA256, includeBytes)
}

// readPublicationCoverDerivativeVersion is the version-explicit read used by
// receipts that must bind to the transform recorded on the attempt, even after
// the current transform version moves.
func readPublicationCoverDerivativeVersion(ctx context.Context, database bun.IDB, originalSHA256 []byte, version int, includeBytes bool) (PublicationCoverDerivative, error) {
	if err := validatePublicationCoverDerivativeKey(database, originalSHA256, version); err != nil {
		return PublicationCoverDerivative{}, fmt.Errorf("read publication cover derivative: %w", err)
	}
	var (
		state  string
		bytes  []byte
		digest []byte
		size   *int64
		err    error
	)
	if includeBytes {
		err = database.NewRaw(`SELECT state, png_bytes, png_sha256, png_size
			FROM publication_cover_derivative WHERE original_sha256=? AND transform_version=?`,
			originalSHA256, version).Scan(ctx, &state, &bytes, &digest, &size)
	} else {
		err = database.NewRaw(`SELECT state, png_sha256, png_size
			FROM publication_cover_derivative WHERE original_sha256=? AND transform_version=?`,
			originalSHA256, version).Scan(ctx, &state, &digest, &size)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return PublicationCoverDerivative{}, nil
	}
	if err != nil {
		return PublicationCoverDerivative{}, fmt.Errorf("read publication cover derivative: %w", err)
	}
	result := PublicationCoverDerivative{State: state, Bytes: bytes, SHA256: digest}
	if size != nil {
		result.Size = *size
	}
	if err := validatePublicationCoverDerivative(result, includeBytes); err != nil {
		return PublicationCoverDerivative{}, fmt.Errorf("read publication cover derivative: stored result is invalid: %w", err)
	}
	return result, nil
}

// SavePublicationCoverDerivativeReady durably stores the current transform's
// ready PNG. The row is write-once: an existing ready result must describe the
// same bytes, and an existing unusable result is never replaced.
func SavePublicationCoverDerivativeReady(ctx context.Context, database bun.IDB, originalSHA256, png []byte) error {
	return savePublicationCoverDerivativeReadyVersion(ctx, database, originalSHA256, PublicationCoverTransformVersion, png)
}

// SavePublicationCoverDerivativeReady durably stores the current transform's
// ready PNG through a library repository.
func (repository *LibraryRepository) SavePublicationCoverDerivativeReady(ctx context.Context, originalSHA256, png []byte) error {
	if repository == nil || repository.db == nil {
		return errors.New("save publication cover derivative: library repository is unavailable")
	}
	if png == nil {
		return SavePublicationCoverDerivativeReady(ctx, repository.db, originalSHA256, png)
	}
	return repository.SavePublicationCoverDerivativeAndWake(ctx, repository.db, originalSHA256, png)
}

// SavePublicationCoverDerivativeUnusable durably records that the current
// transform can never use this original. The row is write-once and never
// replaces an existing ready or unusable result.
func SavePublicationCoverDerivativeUnusable(ctx context.Context, database bun.IDB, originalSHA256 []byte) error {
	return savePublicationCoverDerivativeUnusableVersion(ctx, database, originalSHA256, PublicationCoverTransformVersion)
}

// SavePublicationCoverDerivativeUnusable durably records that the current
// transform can never use this original through a library repository.
func (repository *LibraryRepository) SavePublicationCoverDerivativeUnusable(ctx context.Context, originalSHA256 []byte) error {
	if repository == nil || repository.db == nil {
		return errors.New("save publication cover derivative: library repository is unavailable")
	}
	return repository.SavePublicationCoverDerivativeAndWake(ctx, repository.db, originalSHA256, nil)
}

// SavePublicationCoverDerivativeAndWake applies the same write-once contract
// on the derivative lock's connection and wakes exact selected digests.
func (repository *LibraryRepository) SavePublicationCoverDerivativeAndWake(ctx context.Context, database bun.IDB, originalSHA256, png []byte) error {
	return database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if png == nil {
			err = SavePublicationCoverDerivativeUnusable(ctx, tx, originalSHA256)
		} else {
			err = SavePublicationCoverDerivativeReady(ctx, tx, originalSHA256, png)
		}
		if err != nil {
			return err
		}
		return repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{digest: originalSHA256})
	})
}

func savePublicationCoverDerivativeReadyVersion(ctx context.Context, database bun.IDB, originalSHA256 []byte, version int, png []byte) error {
	if err := validatePublicationCoverDerivativeKey(database, originalSHA256, version); err != nil {
		return fmt.Errorf("save publication cover derivative: %w", err)
	}
	if len(png) == 0 {
		return errors.New("save publication cover derivative: PNG bytes are required")
	}
	digest := sha256.Sum256(png)
	result, err := database.NewRaw(`WITH guard AS MATERIALIZED (
		SELECT pg_advisory_xact_lock(hashtextextended(?, 0))
	)
		INSERT INTO publication_cover_derivative
		(original_sha256, transform_version, state, png_bytes, png_sha256, png_size)
		SELECT ?, ?, 'ready', ?, ?, ? FROM guard
		ON CONFLICT (original_sha256, transform_version) DO NOTHING`,
		publicationCoverDerivativeWriteKey(originalSHA256, version), originalSHA256, version, png, digest[:], int64(len(png))).Exec(ctx)
	if err != nil {
		return fmt.Errorf("save publication cover derivative: insert ready result: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("save publication cover derivative: inspect insert: %w", err)
	}
	if affected == 1 {
		return nil
	}
	existing, err := readPublicationCoverDerivativeVersion(ctx, database, originalSHA256, version, false)
	if err != nil {
		return fmt.Errorf("save publication cover derivative: %w", err)
	}
	if existing.State != PublicationCoverDerivativeReady || !bytes.Equal(existing.SHA256, digest[:]) || existing.Size != int64(len(png)) {
		return fmt.Errorf("save publication cover derivative: %w", ErrPublicationCoverDerivativeConflict)
	}
	return nil
}

func savePublicationCoverDerivativeUnusableVersion(ctx context.Context, database bun.IDB, originalSHA256 []byte, version int) error {
	if err := validatePublicationCoverDerivativeKey(database, originalSHA256, version); err != nil {
		return fmt.Errorf("save publication cover derivative: %w", err)
	}
	result, err := database.NewRaw(`WITH guard AS MATERIALIZED (
		SELECT pg_advisory_xact_lock(hashtextextended(?, 0))
	)
		INSERT INTO publication_cover_derivative
		(original_sha256, transform_version, state)
		SELECT ?, ?, 'unusable' FROM guard
		ON CONFLICT (original_sha256, transform_version) DO NOTHING`,
		publicationCoverDerivativeWriteKey(originalSHA256, version), originalSHA256, version).Exec(ctx)
	if err != nil {
		return fmt.Errorf("save publication cover derivative: insert unusable result: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("save publication cover derivative: inspect insert: %w", err)
	}
	if affected == 1 {
		return nil
	}
	existing, err := readPublicationCoverDerivativeVersion(ctx, database, originalSHA256, version, false)
	if err != nil {
		return fmt.Errorf("save publication cover derivative: %w", err)
	}
	if existing.State != PublicationCoverDerivativeUnusable {
		return fmt.Errorf("save publication cover derivative: %w", ErrPublicationCoverDerivativeConflict)
	}
	return nil
}

// This guards committed evidence, not the separate lease used to coalesce
// native transforms. A consumer can also protect the absence of the row
// without waiting for unrelated writes or blocking until a transform finishes.
func publicationCoverDerivativeWriteKey(originalSHA256 []byte, version int) string {
	return fmt.Sprintf("publication-cover-evidence:%d:%s", version, hex.EncodeToString(originalSHA256))
}

// WithPublicationCoverDerivativeLock holds a per-digest PostgreSQL session
// advisory lock across callback, so cross-process cache misses for the same
// original cannot run the native transform at the same time. The callback runs
// on the locked dedicated connection so max-open-conns=1 cannot deadlock and
// so identical jobs do not compete for a second pool connection. It does not
// hold a transaction or any publication/output domain lock.
func (repository *LibraryRepository) WithPublicationCoverDerivativeLock(ctx context.Context, originalSHA256 []byte, callback func(context.Context, bun.IDB) error) (resultErr error) {
	if repository == nil || repository.db == nil {
		return errors.New("lock publication cover derivative: library repository is unavailable")
	}
	if err := validatePublicationCoverDerivativeKey(repository.db, originalSHA256, PublicationCoverTransformVersion); err != nil {
		return fmt.Errorf("lock publication cover derivative: %w", err)
	}
	if callback == nil {
		return errors.New("lock publication cover derivative: callback is required")
	}
	database, ok := repository.db.(*bun.DB)
	if !ok {
		return errors.New("lock publication cover derivative: library repository is not backed by a database pool")
	}
	conn, err := database.Conn(ctx)
	if err != nil {
		return fmt.Errorf("lock publication cover derivative: acquire connection: %w", err)
	}
	lockKey := "publication-cover-derivative:" + hex.EncodeToString(originalSHA256)
	locked := false
	defer func() {
		if locked {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			var unlocked bool
			unlockErr := conn.QueryRowContext(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended(?, 0))`, lockKey).Scan(&unlocked)
			cancel()
			if unlockErr != nil || !unlocked {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				if resultErr == nil {
					resultErr = fmt.Errorf("lock publication cover derivative: release session lock: %w",
						errors.Join(unlockErr, errors.New("session lock was not held")))
				}
			}
		}
		if closeErr := conn.Close(); closeErr != nil && resultErr == nil {
			resultErr = fmt.Errorf("lock publication cover derivative: close connection: %w", closeErr)
		}
	}()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended(?, 0))`, lockKey); err != nil {
		// The command may have acquired the session lock before the client saw
		// the error. Discard the connection so the pool cannot reuse a session
		// that still owns the lock.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return fmt.Errorf("lock publication cover derivative: acquire session lock: %w", err)
	}
	locked = true
	return callback(ctx, conn)
}

func validatePublicationCoverDerivativeKey(database bun.IDB, originalSHA256 []byte, version int) error {
	if database == nil {
		return errors.New("database is required")
	}
	if len(originalSHA256) != sha256.Size {
		return fmt.Errorf("original SHA-256 must be %d bytes", sha256.Size)
	}
	if version < 1 {
		return errors.New("transform version must be positive")
	}
	return nil
}

func validatePublicationCoverDerivative(derivative PublicationCoverDerivative, includeBytes bool) error {
	switch derivative.State {
	case PublicationCoverDerivativeReady:
		if derivative.Size <= 0 || len(derivative.SHA256) != sha256.Size {
			return errors.New("ready derivative tuple is incomplete")
		}
		if !includeBytes {
			return nil
		}
		if len(derivative.Bytes) == 0 || int64(len(derivative.Bytes)) != derivative.Size {
			return errors.New("ready derivative size does not match its bytes")
		}
		digest := sha256.Sum256(derivative.Bytes)
		if !bytes.Equal(digest[:], derivative.SHA256) {
			return errors.New("ready derivative digest does not match its bytes")
		}
	case PublicationCoverDerivativeUnusable:
		if len(derivative.Bytes) != 0 || len(derivative.SHA256) != 0 || derivative.Size != 0 {
			return errors.New("unusable derivative contains image data")
		}
	default:
		return errors.New("derivative state is invalid")
	}
	return nil
}
