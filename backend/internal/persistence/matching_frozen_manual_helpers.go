package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// materializeFrozenManualArtistCredits uses only the accepted-projection values
// frozen into the manual proposal. Database reads here resolve provider
// identities and existing local mappings; mutable provider-source projections
// are deliberately not consulted.
func materializeFrozenManualArtistCredits(ctx context.Context, tx bun.Tx, providerID, sourceID, parentID uuid.UUID, relation string, credits []FrozenArtistCredit, projectionRevision string, bindings matchingBindingChanges) error {
	parentColumn := map[string]string{"release_artist": "release_id", "recording_artist": "recording_id", "track_artist": "track_id"}[relation]
	if parentColumn == "" {
		return fmt.Errorf("manual matching: invalid frozen artist relation")
	}
	for _, credit := range credits {
		providerKey := strings.ToLower(strings.TrimSpace(credit.ArtistProviderKey))
		if providerKey == "" {
			return ErrIncomingMatchConflict
		}
		var providerArtistID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, providerID, providerKey).Scan(ctx, &providerArtistID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			return fmt.Errorf("manual matching: resolve frozen artist identity: %w", err)
		}
		providerArtistID, err := resolveMatchingAlias(ctx, tx, providerID, providerArtistID, "artist")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "frozen-apply-artist:"+providerID.String()+":"+providerArtistID.String()); err != nil {
			return fmt.Errorf("manual matching: lock frozen artist identity: %w", err)
		}

		var localArtistID uuid.UUID
		err = tx.NewRaw(`SELECT local_artist_id FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? FOR UPDATE`, providerID, providerArtistID).Scan(ctx, &localArtistID)
		if errors.Is(err, sql.ErrNoRows) {
			canonicalName := credit.ArtistName
			nameSource := credit.ArtistNameSource
			if strings.TrimSpace(canonicalName) == "" {
				canonicalName = credit.Name
				nameSource = nil
			}
			if strings.TrimSpace(canonicalName) == "" {
				return ErrIncomingMatchConflict
			}

			sourceKind, sourceKey, field := "release", providerKey, "artist-credit"
			var evidence catalogdb.FieldEvidence
			if nameSource != nil {
				sourceKind, sourceKey, field = nameSource.EntityKind, nameSource.ProviderKey, nameSource.Field
				evidence = catalogdb.FieldEvidence{Authority: nameSource.Authority, FetchOrder: nameSource.FetchOrder}
			} else if credit.Source != nil {
				sourceKind, sourceKey, field = credit.Source.EntityKind, credit.Source.ProviderKey, credit.Source.Field
				evidence = catalogdb.FieldEvidence{Authority: credit.Source.Authority, FetchOrder: credit.Source.FetchOrder}
			}
			if sourceKind == "" {
				sourceKind = "release"
			}
			if sourceKey == "" {
				sourceKey = providerKey
			}
			if field == "" {
				field = "artist-credit"
			}
			metadata, err := encodeMatchedArtistMetadata(map[string]any{"manual_matching": map[string]any{
				"source_id": sourceID, "provider_id": providerID, "provider_artist_id": providerArtistID,
				"projection_revision": projectionRevision, "decision_origin": nil,
				"source_entity_id": sourceKey, "field_evidence": map[string]catalogdb.FieldEvidence{field: evidence},
				"name_source": field, "provider_fields_reference": map[string]any{
					"entity_kind": sourceKind, "provider_key": sourceKey, "fields": []string{field},
				},
			}}, credit.ArtistSortName, "sort-name", providerKey)
			if err != nil {
				return fmt.Errorf("manual matching: encode frozen artist provenance: %w", err)
			}
			localArtistID = uuid.New()
			if err := writeLocalLibraryOwner(ctx, tx, "artist", `INSERT INTO local_artist(id,name,metadata) VALUES (?,?,?::jsonb)`, localArtistID, canonicalName, string(metadata)); err != nil {
				return fmt.Errorf("manual matching: create frozen artist: %w", err)
			}
			if err := insertMatchingBinding(ctx, tx, "artist", providerID, providerArtistID, localArtistID, "manual", nil); err != nil {
				return fmt.Errorf("manual matching: map frozen artist: %w", err)
			}
			bindings.add("artist", providerID, localArtistID, providerArtistID)
		} else if err != nil {
			return fmt.Errorf("manual matching: read frozen artist mapping: %w", err)
		}
		if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET catalog_visible=true WHERE id=? AND catalog_visible IS NOT TRUE`, localArtistID); err != nil {
			return fmt.Errorf("manual matching: reactivate frozen artist: %w", err)
		}
		if err := writeLocalLibraryCredit(ctx, tx, parentColumn, `INSERT INTO `+relation+`(`+parentColumn+`,position,artist_id,name,name_join_phrase) VALUES (?,?,?,?,?) ON CONFLICT DO NOTHING`, parentID, credit.Position, localArtistID, credit.Name, credit.JoinPhrase); err != nil {
			return fmt.Errorf("manual matching: add frozen %s credit: %w", relation, err)
		}
	}
	return nil
}
