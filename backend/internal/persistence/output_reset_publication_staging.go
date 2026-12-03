package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

type RetiredPublicationStagingDirectory struct {
	DirectoryName     string                       `json:"directory_name"`
	OutputIdentity    PublicationDirectoryIdentity `json:"output_identity"`
	DirectoryIdentity PublicationDirectoryIdentity `json:"directory_identity"`
}

type RetiredPublicationStaging struct {
	Token       uuid.UUID
	OldRoot     string
	Directories []RetiredPublicationStagingDirectory `bun:"directories,type:jsonb"`
}

// ListRetiredPublicationStaging reads only the native identities transferred
// by committed output resets, not a list of arbitrary former output roots.
func (repository *SetupManagerRepository) ListRetiredPublicationStaging(ctx context.Context) ([]RetiredPublicationStaging, error) {
	var pending []RetiredPublicationStaging
	err := repository.db.NewRaw(`SELECT token,old_root,cleanup_outcomes->'publication_staging' AS directories
		FROM output_reset_journal
		WHERE state IN ('committed','finished') AND cleanup_outcomes->'publication_staging' IS NOT NULL
		ORDER BY created_at,token LIMIT 8`).Scan(ctx, &pending)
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
