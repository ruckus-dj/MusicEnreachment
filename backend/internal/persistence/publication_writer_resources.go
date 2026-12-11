package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// ReadPublicationFileCanonicalKey identifies the exact reserved native name
// for process-local fencing. Callers must still validate ownership in their
// settlement transaction; this lookup grants no authority to modify a file.
func (repository *SetupManagerRepository) ReadPublicationFileCanonicalKey(ctx context.Context, epoch, positionID, generation uuid.UUID, relativePath string) (string, error) {
	var key string
	err := repository.db.NewRaw(`SELECT min(c.canonical_key) FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND c.node_kind='file' AND c.relative_path=? AND r.position_id=? AND r.generation=?
		HAVING count(*)=1`,
		epoch, relativePath, positionID, generation).Scan(ctx, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}
