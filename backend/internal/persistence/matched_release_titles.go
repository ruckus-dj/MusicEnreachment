package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

const matchedTitleOwnerSQL = `l.metadata#>'{local_metadata,desired,title}' IS NULL
	AND COALESCE(l.metadata->'automatic_matching',l.metadata->'manual_matching')
		@> jsonb_build_object('source_id',e.provider_source_id,'source_entity_id',e.provider_key)`

// Refresh only a title still owned by this exact matched edition. The old
// accepted fields let us replace or remove a suffix without parsing titles.
func refreshMatchedReleaseTitle(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, key string, oldTitle, newTitle *string) error {
	if newTitle == nil || *oldTitle == *newTitle {
		return nil
	}
	return writeLocalLibraryOwner(ctx, tx, "release", `UPDATE local_release l SET title=?,metadata_revision=l.metadata_revision+1,updated_at=now()
		FROM provider_local_release b
		JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
		JOIN provider_source_entity e ON e.provider_id=r.provider_id AND e.provider_key=r.provider_key AND e.entity_kind='release'
		WHERE b.local_release_id=l.id AND e.provider_source_id=? AND e.provider_id=? AND e.provider_key=?
		  AND l.title=? AND `+matchedTitleOwnerSQL, *newTitle, ticket.ProviderSourceID, ticket.ProviderID, key, *oldTitle)
}

// RestoreMatchedReleaseTitles upgrades names materialized before matching used
// edition comments. Only the original source, exact binding and unchanged base
// title qualify. Local creations and explicit title overrides stay untouched.
func RestoreMatchedReleaseTitles(ctx context.Context, db *bun.DB) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var rows []struct {
			ID             uuid.UUID
			Title, Comment string
		}
		if err := tx.NewRaw(`SELECT l.id,l.title,e.fields->>'disambiguation' AS comment
			FROM local_release l
			JOIN provider_local_release b ON b.local_release_id=l.id
			JOIN provider p ON p.id=b.provider_id AND p.code='musicbrainz'
			JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
			JOIN provider_source_entity e ON e.provider_id=r.provider_id AND e.provider_key=r.provider_key AND e.entity_kind='release'
			WHERE l.title=e.fields->>'title' AND jsonb_typeof(e.fields->'disambiguation')='string'
			  AND e.fields->>'disambiguation'<>''
			  AND jsonb_exists_all(e.field_evidence,ARRAY['title','disambiguation'])
			  AND `+matchedTitleOwnerSQL+`
			ORDER BY l.id FOR UPDATE OF l`).Scan(ctx, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			title := domain.ReleaseTitle(row.Title, row.Comment)
			if title != row.Title {
				if err := writeLocalLibraryOwner(ctx, tx, "release", `UPDATE local_release SET title=?,metadata_revision=metadata_revision+1,updated_at=now() WHERE id=?`, title, row.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
