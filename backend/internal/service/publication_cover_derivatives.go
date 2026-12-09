package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/uptrace/bun"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// PublicationCoverDerivatives prepares and durably caches the embeddable PNG for
// one original cover per transform version. Native work is bounded to one local
// slot and one PostgreSQL session advisory lock per original digest; a cache hit
// loads no bytes and performs no native work.
type PublicationCoverDerivatives struct {
	repository *persistence.LibraryRepository
	slots      chan struct{}
	// render is the native conversion boundary. It is a field so tests can count
	// conversions and simulate a poisoned restart without changing production
	// libvips parameters.
	render func(context.Context, []byte, int) ([]byte, error)
}

func NewPublicationCoverDerivatives(repository *persistence.LibraryRepository) *PublicationCoverDerivatives {
	return &PublicationCoverDerivatives{
		repository: repository,
		slots:      make(chan struct{}, 1),
		render:     renderArtworkThumbnail,
	}
}

// Ensure makes a ready derivative durable for data. A nil result means the
// cache is settled: either a ready PNG exists, or the original was durably
// classified unusable and publication must proceed without embedded artwork.
// Transient context, staging, storage, and unclassified native failures return
// an error and are never persisted.
func (service *PublicationCoverDerivatives) Ensure(ctx context.Context, data []byte) error {
	if service == nil || service.repository == nil || service.slots == nil {
		return errors.New("prepare publication cover derivative: service is unavailable")
	}
	if len(data) == 0 {
		return errors.New("prepare publication cover derivative: image bytes are required")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("prepare publication cover derivative: %w", err)
	}
	original := sha256.Sum256(data)
	settled, err := service.settled(ctx, original[:])
	if err != nil || settled {
		return err
	}
	select {
	case service.slots <- struct{}{}:
		defer func() { <-service.slots }()
	case <-ctx.Done():
		return fmt.Errorf("prepare publication cover derivative: %w", ctx.Err())
	}
	// Recheck after waiting for the local slot so another request's completed
	// result is reused without taking the cross-process lock.
	settled, err = service.settled(ctx, original[:])
	if err != nil || settled {
		return err
	}
	// The callback runs on the locked dedicated connection. Using the pooled
	// repository inside it would deadlock under max-open-conns=1.
	return service.repository.WithPublicationCoverDerivativeLock(ctx, original[:], func(ctx context.Context, database bun.IDB) error {
		settled, err := publicationCoverDerivativeSettled(persistence.ReadPublicationCoverDerivative(ctx, database, original[:], false))
		if err != nil || settled {
			return err
		}
		render := service.render
		if render == nil {
			render = renderArtworkThumbnail
		}
		png, err := render(ctx, data, artwork.MaxPublishedDimension)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("prepare publication cover derivative: %w", err)
			}
			if !publicationCoverImageUnusable(err) {
				return fmt.Errorf("prepare publication cover derivative: %w", err)
			}
			if saveErr := service.repository.SavePublicationCoverDerivativeAndWake(ctx, database, original[:], nil); saveErr != nil {
				return fmt.Errorf("prepare publication cover derivative: record unusable result: %w", saveErr)
			}
			return nil
		}
		if err := service.repository.SavePublicationCoverDerivativeAndWake(ctx, database, original[:], png); err != nil {
			return fmt.Errorf("prepare publication cover derivative: %w", err)
		}
		return nil
	})
}

func (service *PublicationCoverDerivatives) settled(ctx context.Context, originalSHA256 []byte) (bool, error) {
	return publicationCoverDerivativeSettled(service.repository.ReadPublicationCoverDerivative(ctx, originalSHA256, false))
}

// publicationCoverDerivativeSettled reports whether a durable read is terminal.
// Ready and unusable are both successful Ensure outcomes; only an absent row
// needs native work.
func publicationCoverDerivativeSettled(derivative persistence.PublicationCoverDerivative, err error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("prepare publication cover derivative: %w", err)
	}
	switch derivative.State {
	case persistence.PublicationCoverDerivativeReady, persistence.PublicationCoverDerivativeUnusable:
		return true, nil
	case "":
		return false, nil
	default:
		return false, fmt.Errorf("prepare publication cover derivative: unexpected derivative state %q", derivative.State)
	}
}

func publicationCoverImageUnusable(err error) bool {
	return errors.Is(err, artwork.ErrThumbnailImageUnusable) || errors.Is(err, artwork.ErrDimensionsExceeded)
}
