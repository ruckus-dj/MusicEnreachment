package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func catalogMatchAccess(ctx context.Context, tx bun.Tx, release uuid.UUID, provider string) error {
	if release == uuid.Nil || (provider != "local" && provider != "musicbrainz") {
		return ErrCatalogMatchInvalid
	}
	if err := CheckCatalogEnabled(ctx, tx, provider); err != nil {
		return err
	}
	var published bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT FROM release_track r
		JOIN track_publication p ON p.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		WHERE r.release_id=?)`, release).Scan(ctx, &published)
	if err == nil && !published {
		return ErrLibraryReleaseNotFound
	}
	return err
}

func (repository *LibraryRepository) WithCatalogMatchLocal(open func(bun.Tx) *LocalProviderRepository) *LibraryRepository {
	repository.catalogMatchLocal = open
	return repository
}

func (repository *LibraryRepository) SearchCatalogMatchLocal(ctx context.Context, release uuid.UUID, query string, offset, limit int) (LocalProviderList, error) {
	var page LocalProviderList
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := catalogMatchAccess(ctx, tx, release, "local"); err != nil {
			return err
		}
		if repository.catalogMatchLocal == nil {
			return ErrCatalogMatchBlocked
		}
		var err error
		page, err = repository.catalogMatchLocal(tx).List(ctx, "releases", query, "local", limit, offset)
		return err
	})
	return page, err
}

func catalogMatchSource(ctx context.Context, tx bun.Tx, release uuid.UUID) (catalogdb.Source, error) {
	if err := catalogMatchAccess(ctx, tx, release, "musicbrainz"); err != nil {
		return catalogdb.Source{}, err
	}
	source, found, err := CatalogMusicBrainzSource(ctx, tx)
	if err == nil && !found {
		return source, ErrCatalogMatchBlocked
	}
	return source, err
}

// The picker reserves a nonzero group for incoming. A library page has no
// group, a server-issued request ID and a release-scoped digest that survives
// cleanup of the live operation.
func catalogMatchPageDigest(release, operation uuid.UUID) []byte {
	digest := sha256.Sum256([]byte("catalog_match/search/" + release.String() + "/" + operation.String()))
	return digest[:]
}

type CatalogMatchFetch struct {
	ReleaseID uuid.UUID
	SearchID  uuid.UUID
	Query     string
	Offset    int
	Limit     int
	Operation *Operation
}

func (repository *SetupManagerRepository) AdmitCatalogMatchFetch(ctx context.Context, client RiverInserter, args river.JobArgs, request CatalogMatchFetch) error {
	op := request.Operation
	if op == nil || op.ID == uuid.Nil || op.ProviderSourceID == nil || op.ProviderConfigurationIdentity == nil ||
		op.ProviderCacheKey == nil || op.RematchAdmission != nil || op.EntityRematchAdmission != nil || op.MusicBrainzReleaseBinding != nil {
		return ErrCatalogMatchInvalid
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		source, err := catalogMatchSource(ctx, tx, request.ReleaseID)
		if err != nil {
			return err
		}
		if source.ID != *op.ProviderSourceID || source.ConfigurationIdentity != *op.ProviderConfigurationIdentity {
			return ErrCatalogMatchStale
		}
		switch op.Kind {
		case "provider_release_lookup":
			var intent struct {
				Release uuid.UUID `json:"catalog_match_release_id"`
				MBID    string    `json:"mbid"`
				Rematch bool      `json:"rematch_candidate"`
			}
			if json.Unmarshal(op.InputSnapshot, &intent) != nil || intent.Release != request.ReleaseID || intent.Rematch ||
				!providerValidMBID(intent.MBID) || *op.ProviderCacheKey != "release-lookup:"+intent.MBID {
				return ErrCatalogMatchInvalid
			}
			if request.SearchID != uuid.Nil {
				if _, err := catalogMatchPage(ctx, tx, source, request.ReleaseID, request.SearchID, intent.MBID); err != nil {
					return err
				}
			}
		case "provider_release_search":
			if request.SearchID != uuid.Nil || request.Query == "" || request.Limit < 1 || request.Limit > 100 || request.Offset < 0 {
				return ErrCatalogMatchInvalid
			}
		default:
			return ErrCatalogMatchInvalid
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, op, client, args, nil); err != nil {
			return err
		}
		if op.Kind == "provider_release_lookup" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO manual_picker_search
			(request_id,group_id,operation_id,search_kind,canonical_digest,query_text,page_offset,page_limit,provider_source_id,configuration_identity,cache_key)
			VALUES (?,?,?,'release_search',?,?,?,?,?,?,?)`, op.ID, uuid.Nil, op.ID, catalogMatchPageDigest(request.ReleaseID, op.ID),
			request.Query, request.Offset, request.Limit, source.ID, source.ConfigurationIdentity, *op.ProviderCacheKey)
		return err
	})
}

type CatalogMatchPage struct {
	Payload json.RawMessage
	Offset  int
	Limit   int
}

func catalogMatchPage(ctx context.Context, tx bun.Tx, source catalogdb.Source, release, operation uuid.UUID, selected string) (CatalogMatchPage, error) {
	var page CatalogMatchPage
	err := tx.NewRaw(`SELECT result.payload,search.page_offset,search.page_limit `+manualPickerPageSQL+`
		AND search.search_kind='release_search' AND search.request_id=search.operation_id
		AND search.canonical_digest=? AND search.provider_source_id=? AND search.configuration_identity=?
		AND (live.id IS NULL OR (live.provider_result_kind='discovery'
			AND live.provider_result_digest=sha256(convert_to(result.payload::text,'UTF8'))))
		AND jsonb_array_length(result.payload->'releases')<=search.page_limit
		AND (?='' OR EXISTS (SELECT FROM jsonb_array_elements(result.payload->'releases') hit
			WHERE lower(hit->>'id')=?))
		AND EXISTS (SELECT FROM (SELECT COALESCE((SELECT setting_value::integer FROM app_setting
			WHERE setting_name=?),?) AS hours) policy WHERE hours BETWEEN ? AND ?
			AND result.accepted_at<=statement_timestamp()
			AND result.accepted_at>statement_timestamp()-hours*interval '1 hour')`,
		uuid.Nil, operation, catalogMatchPageDigest(release, operation), source.ID, source.ConfigurationIdentity,
		selected, selected,
		appsettings.MusicBrainzMetadataTTLHoursKey, appsettings.DefaultMusicBrainzMetadataTTLHours,
		appsettings.MinMusicBrainzMetadataTTLHours, appsettings.MaxMusicBrainzMetadataTTLHours).
		Scan(ctx, &page.Payload, &page.Offset, &page.Limit)
	if errors.Is(err, sql.ErrNoRows) {
		return page, ErrCatalogMatchStale
	}
	if err == nil {
		if _, decodeErr := musicbrainz.DecodeManualPage("release_search", page.Payload, false); decodeErr != nil {
			return CatalogMatchPage{}, ErrCatalogMatchStale
		}
	}
	return page, err
}

func (repository *LibraryRepository) ReadCatalogMatchPage(ctx context.Context, release, operation uuid.UUID) (CatalogMatchPage, error) {
	var page CatalogMatchPage
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		source, err := catalogMatchSource(ctx, tx, release)
		if err != nil {
			return err
		}
		page, err = catalogMatchPage(ctx, tx, source, release, operation, "")
		return err
	})
	return page, err
}
