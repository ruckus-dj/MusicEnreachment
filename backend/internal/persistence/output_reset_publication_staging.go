package persistence

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

const RetiredPublicationStagingPageSize = 8

type RetiredPublicationStagingDirectory struct {
	OutputPath    string `json:"output_path"`
	DirectoryName string `json:"directory_name"`
	FileName      string `json:"file_name"`
	MTime         *int64 `json:"mtime"`
	SizeBytes     *int64 `json:"size_bytes"`
}

type RetiredPublicationStaging struct {
	Token       uuid.UUID
	CreatedAt   time.Time
	OldRoot     string
	Directories []RetiredPublicationStagingDirectory `bun:"directories,type:jsonb"`
}

type RetiredPublicationStagingCursor struct {
	CreatedAt time.Time
	Token     uuid.UUID
}

// ListRetiredPublicationStaging reads only the prepared-file metadata transferred
// by committed output resets, not a list of arbitrary former output roots.
func (repository *SetupManagerRepository) ListRetiredPublicationStaging(ctx context.Context) ([]RetiredPublicationStaging, error) {
	return repository.ListRetiredPublicationStagingPage(ctx, nil)
}

// ListRetiredPublicationStagingPage reads one page strictly after the cursor,
// or from the beginning when the cursor is nil.
func (repository *SetupManagerRepository) ListRetiredPublicationStagingPage(ctx context.Context, after *RetiredPublicationStagingCursor) ([]RetiredPublicationStaging, error) {
	var createdAt *time.Time
	var token uuid.UUID
	if after != nil {
		createdAt, token = &after.CreatedAt, after.Token
	}
	var pending []RetiredPublicationStaging
	err := repository.db.NewRaw(`SELECT token,created_at,old_root,cleanup_outcomes->'publication_staging' AS directories
		FROM output_reset_journal
		WHERE state IN ('committed','finished') AND cleanup_outcomes->'publication_staging' IS NOT NULL
			AND (?::timestamptz IS NULL OR (created_at,token) > (?::timestamptz,?::uuid))
		ORDER BY created_at,token LIMIT ?`, createdAt, createdAt, token, RetiredPublicationStagingPageSize).Scan(ctx, &pending)
	if err != nil {
		return nil, fmt.Errorf("list retired publication staging: %w", err)
	}
	return pending, nil
}

func (repository *SetupManagerRepository) FinishRetiredPublicationStaging(ctx context.Context, token uuid.UUID) error {
	if token == uuid.Nil {
		return errors.New("retired publication staging reset token is required")
	}
	_, err := repository.db.NewRaw(`UPDATE output_reset_journal
		SET cleanup_outcomes=cleanup_outcomes-'publication_staging'
		WHERE token=? AND state IN ('committed','finished')`, token).Exec(ctx)
	if err != nil {
		return fmt.Errorf("finish retired publication staging: %w", err)
	}
	return nil
}
