package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type LibraryCatalogRequest struct {
	Limit, Offset        int
	Query, Publication   string
	Availability         string
	AvailablePositionIDs []uuid.UUID
	// AvailableSourceVariantIDs carries the source variants confirmed present
	// by the caller's read-only observation, keyed by position. It is separate
	// from AvailablePositionIDs, which preserves the position-level
	// audio_available semantics.
	AvailableSourceVariantIDs map[uuid.UUID]map[domain.MediaVariantID]bool
	ArtistID, ReleaseID       *uuid.UUID
}

type LibraryCatalogSummary struct {
	ArtistCount            int `json:"artist_count"`
	ReleaseCount           int `json:"release_count"`
	PositionCount          int `json:"position_count"`
	PublishedPositionCount int `json:"published_position_count"`
}

type LibraryCatalogProviderLink struct {
	ProviderCode string `json:"provider_code"`
	ProviderKey  string `json:"provider_key"`
	Method       string `json:"method"`
}

type LibraryCatalogArtist struct {
	ID                     uuid.UUID                    `json:"id" bun:"id"`
	Name                   string                       `json:"name" bun:"name"`
	Disambiguation         *string                      `json:"disambiguation" bun:"disambiguation"`
	Genres                 []string                     `json:"genres" bun:"-"`
	ProviderLinks          []LibraryCatalogProviderLink `json:"provider_links" bun:"-"`
	ReleaseCount           int                          `json:"release_count" bun:"release_count"`
	MissingReleaseGroups   int                          `json:"missing_release_groups" bun:"-"`
	DiscographyComplete    bool                         `json:"discography_complete" bun:"-"`
	PositionCount          int                          `json:"position_count" bun:"position_count"`
	PublishedPositionCount int                          `json:"published_position_count" bun:"published_position_count"`
	AvailablePositionCount int                          `json:"available_position_count" bun:"available_position_count"`
	Total                  int                          `json:"-" bun:"total"`
	GenresJSON             string                       `json:"-" bun:"genres"`
}

type LibraryCatalogCredit struct {
	ArtistID   *uuid.UUID `json:"artist_id"`
	ArtistName string     `json:"artist_name"`
	CreditName string     `json:"credit_name"`
	JoinPhrase string     `json:"join_phrase"`
}

type LibraryCatalogEdition struct {
	ReleaseDate         *string  `json:"release_date"`
	OriginalReleaseDate *string  `json:"original_release_date"`
	Country             *string  `json:"country"`
	Labels              []string `json:"labels"`
	CatalogNumbers      []string `json:"catalog_numbers"`
	PrimaryType         *string  `json:"primary_type"`
	SecondaryTypes      []string `json:"secondary_types"`
	Disambiguation      *string  `json:"disambiguation"`
}

type LibraryCatalogCover struct {
	ReleaseID          uuid.UUID  `json:"release_id"`
	Mode               string     `json:"mode"`
	Revision           int64      `json:"revision"`
	SelectedGeneration *uuid.UUID `json:"selected_generation"`
	SelectedMIME       *string    `json:"selected_mime"`
	SelectedSHA256     *string    `json:"selected_sha256"`
	SelectedSize       *int64     `json:"selected_size"`
	PendingGeneration  *uuid.UUID `json:"pending_generation"`
	PendingMIME        *string    `json:"pending_mime"`
	PendingSHA256      *string    `json:"pending_sha256"`
	PendingSize        *int64     `json:"pending_size"`
	Warning            *string    `json:"warning"`
}

type LibraryCatalogReleaseCounts struct {
	PositionCount          int  `json:"position_count"`
	PublishedPositionCount int  `json:"published_position_count"`
	AvailablePositionCount int  `json:"available_position_count"`
	ProviderPositionCount  *int `json:"provider_position_count"`
}

type LibraryCatalogRelease struct {
	ID                       uuid.UUID                    `json:"id" bun:"id"`
	Title                    string                       `json:"title" bun:"title"`
	Artists                  []LibraryCatalogCredit       `json:"artists" bun:"-"`
	Edition                  LibraryCatalogEdition        `json:"edition" bun:"-"`
	ProviderLinks            []LibraryCatalogProviderLink `json:"provider_links" bun:"-"`
	Cover                    LibraryCatalogCover          `json:"cover" bun:"-"`
	Counts                   LibraryCatalogReleaseCounts  `json:"counts" bun:"-"`
	Metadata                 json.RawMessage              `json:"-" bun:"metadata"`
	PositionCountDB          int                          `json:"-" bun:"position_count"`
	PublishedPositionCountDB int                          `json:"-" bun:"published_position_count"`
	AvailablePositionCountDB int                          `json:"-" bun:"available_position_count"`
	Total                    int                          `json:"-" bun:"total"`
}

type LibraryCatalogPositionRelease struct {
	ID      uuid.UUID              `json:"id"`
	Title   string                 `json:"title"`
	Artists []LibraryCatalogCredit `json:"artists"`
}

type LibraryCatalogPublicationAudio struct {
	StreamIndex              int    `json:"stream_index"`
	Codec                    string `json:"codec"`
	Lossless                 *bool  `json:"lossless"`
	Channels                 *int   `json:"channels,omitempty"`
	Bitrate                  *int   `json:"bitrate,omitempty"`
	BitDepth                 *int   `json:"bit_depth,omitempty"`
	SampleRate               *int   `json:"sample_rate,omitempty"`
	Container                string `json:"container"`
	SupportedSourceContainer bool   `json:"supported_source_container"`
	ALACCapabilitiesVerified bool   `json:"alac_capabilities_verified"`
}

type LibraryCatalogPublication struct {
	Epoch              uuid.UUID                      `json:"epoch"`
	Generation         uuid.UUID                      `json:"generation"`
	RelativePath       string                         `json:"relative_path"`
	ValidatedAt        string                         `json:"validated_at"`
	MatchingConfidence *float64                       `json:"matching_confidence"`
	Audio              LibraryCatalogPublicationAudio `json:"audio"`
}

type LibraryCatalogPosition struct {
	ID                 uuid.UUID                     `json:"id" bun:"id"`
	LocalTrackID       uuid.UUID                     `json:"local_track_id" bun:"track_id"`
	RecordingID        *uuid.UUID                    `json:"recording_id" bun:"recording_id"`
	Release            LibraryCatalogPositionRelease `json:"release" bun:"-"`
	Medium             int                           `json:"medium" bun:"medium"`
	Position           int                           `json:"position" bun:"position"`
	DisplayedNumber    string                        `json:"displayed_number" bun:"displayed_number"`
	Title              string                        `json:"title" bun:"title"`
	Artists            []LibraryCatalogCredit        `json:"artists" bun:"-"`
	ProviderDurationMS *int64                        `json:"provider_duration_ms" bun:"-"`
	SourceVariantCount int                           `json:"source_variant_count" bun:"-"`
	// AvailableSourceVariantCount is optional because the shared position shape
	// is also used where the caller does not observe source variants.
	AvailableSourceVariantCount *int                   `json:"available_source_variant_count" bun:"-"`
	SelectedMediaVariantID      *domain.MediaVariantID `json:"selected_media_variant_id" bun:"-"`
	// SelectedSourceLocations carries the stored locations of the selected
	// source for callers decoding its fresh probe observation. It is internal
	// and never serialized.
	SelectedSourceLocations []LibrarySourceLocationDetail `json:"-" bun:"-"`
	Publication             *LibraryCatalogPublication    `json:"publication" bun:"-"`
	RecordingProviderLinks  []LibraryCatalogProviderLink  `json:"recording_provider_links" bun:"-"`
	AudioAvailable          bool                          `json:"audio_available" bun:"audio_available"`
	ReleaseID               uuid.UUID                     `json:"-" bun:"release_id"`
	ReleaseTitle            string                        `json:"-" bun:"release_title"`
	Total                   int                           `json:"-" bun:"total"`
}

type LibraryCatalogArtistPage struct {
	Items   []LibraryCatalogArtist
	Total   int
	Summary LibraryCatalogSummary
}
type LibraryCatalogReleasePage struct {
	Items   []LibraryCatalogReleaseItem
	Total   int
	Summary LibraryCatalogSummary
}
type LibraryCatalogPositionPage struct {
	Items   []LibraryCatalogPosition
	Total   int
	Summary LibraryCatalogSummary
}

// LibrarySelectionRequest selects real local release positions by parent
// identity. ArtistIDs match release-level catalog credits only; ReleaseIDs
// match concrete local releases exactly. Selectors are distinct.
type LibrarySelectionRequest struct {
	ArtistIDs    []uuid.UUID
	ReleaseIDs   []uuid.UUID
	MaxPositions int
}

type LibrarySelectionPosition struct {
	ReleaseID    uuid.UUID
	PositionID   uuid.UUID
	Title        string
	ReleaseTitle string
	ArtistIDs    []uuid.UUID
}

type LibrarySelectionResolution struct {
	Positions []LibrarySelectionPosition
}

var (
	ErrLibrarySelectionArtistNotFound  = errors.New("library selection artist not found")
	ErrLibrarySelectionReleaseNotFound = errors.New("library selection release not found")
	ErrLibrarySelectionTooBroad        = errors.New("library selection resolves too many positions")
)

func (repository *LibraryRepository) ReadLibraryArtists(ctx context.Context, request LibraryCatalogRequest) (LibraryCatalogArtistPage, error) {
	request = normalizeCatalogAvailability(request)
	var page LibraryCatalogArtistPage
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := readLibraryCatalogSummary(ctx, tx, &page.Summary); err != nil {
			return err
		}
		missingReleaseCounts, err := readLibraryMissingReleaseGroupCounts(ctx, tx)
		if err != nil {
			return err
		}
		missingArtistIDs := make([]uuid.UUID, 0, len(missingReleaseCounts))
		for artistID := range missingReleaseCounts {
			missingArtistIDs = append(missingArtistIDs, artistID)
		}
		rows := make([]LibraryCatalogArtist, 0)
		query := `WITH artist_rows AS (
 SELECT a.id,a.name,a.catalog_visible,NULLIF(a.metadata->>'disambiguation','') AS disambiguation,
 COALESCE((SELECT jsonb_agg(x->>'name' ORDER BY n) FROM jsonb_array_elements(COALESCE(a.metadata->'genres','[]'::jsonb)) WITH ORDINALITY g(x,n)), '[]'::jsonb) AS genres,
				(SELECT count(DISTINCT ra.release_id) FROM release_artist ra WHERE ra.artist_id=a.id) AS release_count,
				(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id) AS position_count,
				(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id JOIN track_publication tp ON tp.position_id=rt.id WHERE ra.artist_id=a.id) AS published_position_count,
				(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id AND rt.id IN (?)) AS available_position_count
 FROM local_artist a
)
 SELECT id,name,disambiguation,genres::text AS genres,release_count,position_count,published_position_count,available_position_count,
 count(*) OVER() AS total FROM artist_rows
			WHERE catalog_visible IS TRUE AND (EXISTS(SELECT 1 FROM release_artist ra WHERE ra.artist_id=artist_rows.id) OR artist_rows.id IN (?))
				AND (?='' OR strpos(lower(btrim(regexp_replace(normalize(name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE((SELECT metadata->'genres' FROM local_artist WHERE id=artist_rows.id),'[]'::jsonb)) g WHERE strpos(lower(btrim(regexp_replace(normalize(g->>'name',NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0))
				AND (?='all' OR (?='published' AND published_position_count>0) OR (?='unpublished' AND position_count>published_position_count) OR (?='unpublished' AND id IN (?)))
				AND (?='all' OR (?='available' AND available_position_count>0) OR (?='missing' AND available_position_count<position_count) OR (?='missing' AND id IN (?)))
				ORDER BY lower(btrim(regexp_replace(normalize(name,NFKC),'[[:space:]]+',' ','g'))),id LIMIT ? OFFSET ?`
		if err := tx.NewRaw(query, bun.List(availabilityPositionIDs(request)), bun.List(missingArtistIDs), request.Query, request.Query, request.Query, request.Publication, request.Publication, request.Publication, request.Publication, bun.List(missingArtistIDs), request.Availability, request.Availability, request.Availability, request.Availability, bun.List(missingArtistIDs), request.Limit, request.Offset).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("read library artist page: %w", err)
		}
		if err := tx.NewRaw(`SELECT count(*) FROM (SELECT a.id,
			(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id) AS positions,
			(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id JOIN track_publication tp ON tp.position_id=rt.id WHERE ra.artist_id=a.id) AS published,
			(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id AND rt.id IN (?)) AS available
				FROM local_artist a WHERE catalog_visible IS TRUE AND (EXISTS(SELECT 1 FROM release_artist ra WHERE ra.artist_id=a.id) OR a.id IN (?))
				AND (?='' OR strpos(lower(btrim(regexp_replace(normalize(a.name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(a.metadata->'genres','[]'::jsonb)) g WHERE strpos(lower(btrim(regexp_replace(normalize(g->>'name',NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0))
			AND (?='all' OR (?='published' AND (SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id JOIN track_publication tp ON tp.position_id=rt.id WHERE ra.artist_id=a.id)>0)
			OR (?='unpublished' AND (SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id)>(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id JOIN track_publication tp ON tp.position_id=rt.id WHERE ra.artist_id=a.id)) OR (?='unpublished' AND a.id IN (?)))
			AND (?='all' OR (?='available' AND (SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id AND rt.id IN (?))>0)
				OR (?='missing' AND (SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id AND rt.id IN (?))<(SELECT count(DISTINCT rt.id) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id)) OR (?='missing' AND a.id IN (?)))) matches`, bun.List(availabilityPositionIDs(request)), bun.List(missingArtistIDs), request.Query, request.Query, request.Query, request.Publication, request.Publication, request.Publication, request.Publication, bun.List(missingArtistIDs), request.Availability, request.Availability, bun.List(availabilityPositionIDs(request)), request.Availability, bun.List(availabilityPositionIDs(request)), request.Availability, bun.List(missingArtistIDs)).Scan(ctx, &page.Total); err != nil {
			return fmt.Errorf("count library artists: %w", err)
		}
		for i := range rows {
			rows[i].MissingReleaseGroups = missingReleaseCounts[rows[i].ID]
			rows[i].ReleaseCount += rows[i].MissingReleaseGroups
			if err := json.Unmarshal([]byte(rows[i].GenresJSON), &rows[i].Genres); err != nil {
				return fmt.Errorf("decode local artist genres: %w", err)
			}
			rows[i].Genres = nonNilStrings(rows[i].Genres)
			rows[i].ProviderLinks = make([]LibraryCatalogProviderLink, 0)
		}
		if err := readArtistProviderLinksBatch(ctx, tx, rows); err != nil {
			return err
		}
		page.Items = rows
		if page.Items == nil {
			page.Items = []LibraryCatalogArtist{}
		}
		return nil
	})
	return page, err
}

func (repository *LibraryRepository) ReadLibraryArtist(ctx context.Context, id uuid.UUID) (*LibraryCatalogArtist, error) {
	var result LibraryCatalogArtist
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var genres string
		err := tx.NewRaw(`SELECT a.id,a.name,NULLIF(a.metadata->>'disambiguation',''),COALESCE((SELECT jsonb_agg(g->>'name') FROM jsonb_array_elements(COALESCE(a.metadata->'genres','[]'::jsonb)) g),'[]'::jsonb)::text,
			(SELECT count(DISTINCT ra.release_id) FROM release_artist ra WHERE ra.artist_id=a.id),
			(SELECT count(*) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id WHERE ra.artist_id=a.id),
			(SELECT count(*) FROM release_track rt JOIN release_artist ra ON ra.release_id=rt.release_id JOIN track_publication tp ON tp.position_id=rt.id WHERE ra.artist_id=a.id)
			FROM local_artist a WHERE a.id=? AND a.catalog_visible IS TRUE`, id).Scan(ctx, &result.ID, &result.Name, &result.Disambiguation, &genres, &result.ReleaseCount, &result.PositionCount, &result.PublishedPositionCount)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(genres), &result.Genres); err != nil {
			return err
		}
		result.Genres = nonNilStrings(result.Genres)
		missingReleaseCounts, err := readLibraryMissingReleaseGroupCounts(ctx, tx)
		if err != nil {
			return err
		}
		result.MissingReleaseGroups = missingReleaseCounts[result.ID]
		result.ReleaseCount += result.MissingReleaseGroups
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_local_artist binding
			JOIN provider_artist artist ON artist.id=binding.provider_artist_id AND artist.provider_id=binding.provider_id
			JOIN provider ON provider.id=artist.provider_id AND provider.code='musicbrainz'
			JOIN provider_artist_discography catalog ON catalog.provider_id=artist.provider_id AND catalog.artist_mbid::text=artist.provider_key
			JOIN provider_source source ON source.id=catalog.provider_source_id AND source.configuration_identity=catalog.configuration_identity
			JOIN app_setting config ON config.setting_name='musicbrainz_config_identity' AND config.setting_value=catalog.configuration_identity
			WHERE binding.local_artist_id=? AND catalog.release_mbids IS NOT NULL AND catalog.content_revision IS NOT NULL
		)`, result.ID).Scan(ctx, &result.DiscographyComplete); err != nil {
			return fmt.Errorf("read artist discography state: %w", err)
		}
		result.ProviderLinks = make([]LibraryCatalogProviderLink, 0)
		return readArtistProviderLinksBatch(ctx, tx, []LibraryCatalogArtist{result}, &result)
	})
	if err != nil {
		return nil, fmt.Errorf("read library artist: %w", err)
	}
	if result.ID == uuid.Nil {
		return nil, nil
	}
	return &result, nil
}

func (repository *LibraryRepository) ReadLibraryReleases(ctx context.Context, request LibraryCatalogRequest) (LibraryCatalogReleasePage, error) {
	request = normalizeCatalogAvailability(request)
	page := LibraryCatalogReleasePage{Items: []LibraryCatalogReleaseItem{}}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := readLibraryCatalogSummary(ctx, tx, &page.Summary); err != nil {
			return err
		}
		return readMixedLibraryReleasePage(ctx, tx, request, &page)
	})
	return page, err
}

func (repository *LibraryRepository) ReadLibraryPositions(ctx context.Context, request LibraryCatalogRequest) (LibraryCatalogPositionPage, error) {
	request = normalizeCatalogAvailability(request)
	var page LibraryCatalogPositionPage
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := readLibraryCatalogSummary(ctx, tx, &page.Summary); err != nil {
			return err
		}
		// Selection, filtering and pagination are performed in SQL; enrich the selected page in batches below.
		rows := make([]LibraryCatalogPosition, 0)
		query := `WITH rows AS (SELECT rt.id,rt.track_id,rt.recording_id,r.id AS release_id,r.title AS release_title,rt.medium,rt.position,rt.displayed_number,t.title,
	EXISTS(SELECT 1 FROM track_publication tp WHERE tp.position_id=rt.id) AS published,
	(rt.id IN (?)) AS audio_available
	FROM release_track rt JOIN local_release r ON r.id=rt.release_id JOIN local_track t ON t.id=rt.track_id
	WHERE (?::uuid IS NULL OR r.id=?) AND (?::uuid IS NULL OR (EXISTS(SELECT 1 FROM release_artist ra WHERE ra.release_id=r.id AND ra.artist_id=?) AND EXISTS(SELECT 1 FROM local_artist requested_artist WHERE requested_artist.id=? AND requested_artist.catalog_visible IS TRUE)))
	 AND (?='' OR strpos(lower(btrim(regexp_replace(normalize(t.title,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(rt.displayed_number,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(r.title,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR EXISTS(SELECT 1 FROM track_artist ta LEFT JOIN local_artist a ON a.id=ta.artist_id WHERE ta.track_id=rt.track_id AND (strpos(lower(btrim(regexp_replace(normalize(ta.name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(a.name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0)))
	 ) SELECT id,track_id,recording_id,release_id,release_title,medium,position,displayed_number,title,audio_available,count(*) OVER() AS total FROM rows WHERE (?='all' OR (?='published' AND published) OR (?='unpublished' AND NOT published)) AND (?='all' OR (?='available' AND audio_available) OR (?='missing' AND NOT audio_available)) ORDER BY lower(btrim(regexp_replace(normalize(release_title,NFKC),'[[:space:]]+',' ','g'))),release_id,medium,position,id LIMIT ? OFFSET ?`
		if err := tx.NewRaw(query, bun.List(availabilityPositionIDs(request)), request.ReleaseID, request.ReleaseID, request.ArtistID, request.ArtistID, request.ArtistID, request.Query, request.Query, request.Query, request.Query, request.Query, request.Query, request.Publication, request.Publication, request.Publication, request.Availability, request.Availability, request.Availability, request.Limit, request.Offset).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("read library position page: %w", err)
		}
		if err := tx.NewRaw(`SELECT count(*) FROM release_track rt JOIN local_release r ON r.id=rt.release_id JOIN local_track t ON t.id=rt.track_id
			WHERE (?::uuid IS NULL OR r.id=?) AND (?::uuid IS NULL OR (EXISTS(SELECT 1 FROM release_artist ra WHERE ra.release_id=r.id AND ra.artist_id=?) AND EXISTS(SELECT 1 FROM local_artist requested_artist WHERE requested_artist.id=? AND requested_artist.catalog_visible IS TRUE)))
			AND (?='' OR strpos(lower(btrim(regexp_replace(normalize(t.title,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(rt.displayed_number,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(r.title,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR EXISTS(SELECT 1 FROM track_artist ta LEFT JOIN local_artist a ON a.id=ta.artist_id WHERE ta.track_id=rt.track_id AND (strpos(lower(btrim(regexp_replace(normalize(ta.name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0 OR strpos(lower(btrim(regexp_replace(normalize(a.name,NFKC),'[[:space:]]+',' ','g'))),lower(btrim(regexp_replace(normalize(?::text,NFKC),'[[:space:]]+',' ','g'))))>0)))
			AND (?='all' OR (?='published' AND EXISTS(SELECT 1 FROM track_publication tp WHERE tp.position_id=rt.id)) OR (?='unpublished' AND NOT EXISTS(SELECT 1 FROM track_publication tp WHERE tp.position_id=rt.id)))
			AND (?='all' OR (?='available' AND rt.id IN (?)) OR (?='missing' AND rt.id NOT IN (?)))`, request.ReleaseID, request.ReleaseID, request.ArtistID, request.ArtistID, request.ArtistID, request.Query, request.Query, request.Query, request.Query, request.Query, request.Query, request.Publication, request.Publication, request.Publication, request.Availability, request.Availability, bun.List(availabilityPositionIDs(request)), request.Availability, bun.List(availabilityPositionIDs(request))).Scan(ctx, &page.Total); err != nil {
			return fmt.Errorf("count library positions: %w", err)
		}
		trackIDs := make([]uuid.UUID, 0, len(rows))
		releaseIDs := make([]uuid.UUID, 0, len(rows))
		positionIDs := make([]uuid.UUID, 0, len(rows))
		for i := range rows {
			rows[i].Release = LibraryCatalogPositionRelease{ID: rows[i].ReleaseID, Title: rows[i].ReleaseTitle, Artists: make([]LibraryCatalogCredit, 0)}
			rows[i].Medium++
			rows[i].Position++
			rows[i].Artists = make([]LibraryCatalogCredit, 0)
			rows[i].Release.Artists = make([]LibraryCatalogCredit, 0)
			if request.AvailableSourceVariantIDs != nil {
				count := 0
				rows[i].AvailableSourceVariantCount = &count
			}
			trackIDs = append(trackIDs, rows[i].LocalTrackID)
			releaseIDs = append(releaseIDs, rows[i].ReleaseID)
			positionIDs = append(positionIDs, rows[i].ID)
		}
		if len(rows) > 0 {
			type credit struct {
				TrackID uuid.UUID `bun:"track_id"`
				LibraryCatalogCredit
			}
			var credits []credit
			if err := tx.NewRaw(`SELECT ta.track_id,ta.artist_id,a.name AS artist_name,ta.name AS credit_name,ta.name_join_phrase AS join_phrase FROM track_artist ta LEFT JOIN local_artist a ON a.id=ta.artist_id WHERE ta.track_id IN (?) ORDER BY ta.track_id,ta.position`, bun.List(trackIDs)).Scan(ctx, &credits); err != nil {
				return fmt.Errorf("read library position credits: %w", err)
			}
			trackIndex := map[uuid.UUID][]int{}
			releaseIndex := map[uuid.UUID][]int{}
			for i := range rows {
				trackIndex[rows[i].LocalTrackID] = append(trackIndex[rows[i].LocalTrackID], i)
				releaseIndex[rows[i].ReleaseID] = append(releaseIndex[rows[i].ReleaseID], i)
			}
			for _, credit := range credits {
				for _, i := range trackIndex[credit.TrackID] {
					rows[i].Artists = append(rows[i].Artists, credit.LibraryCatalogCredit)
				}
			}
			type releaseCredit struct {
				ReleaseID uuid.UUID `bun:"release_id"`
				LibraryCatalogCredit
			}
			var releaseCredits []releaseCredit
			if err := tx.NewRaw(`SELECT ra.release_id,ra.artist_id,a.name AS artist_name,ra.name AS credit_name,ra.name_join_phrase AS join_phrase FROM release_artist ra LEFT JOIN local_artist a ON a.id=ra.artist_id WHERE ra.release_id IN (?) ORDER BY ra.release_id,ra.position`, bun.List(releaseIDs)).Scan(ctx, &releaseCredits); err != nil {
				return fmt.Errorf("read library position release credits: %w", err)
			}
			for _, credit := range releaseCredits {
				for _, i := range releaseIndex[credit.ReleaseID] {
					rows[i].Release.Artists = append(rows[i].Release.Artists, credit.LibraryCatalogCredit)
				}
			}
			type positionData struct {
				PositionID       uuid.UUID              `bun:"position_id"`
				SourceCount      int                    `bun:"source_variant_count"`
				SourceVariantIDs json.RawMessage        `bun:"source_variant_ids"`
				SelectedID       *domain.MediaVariantID `bun:"selected_media_variant_id"`
				Publication      json.RawMessage        `bun:"publication"`
			}
			var data []positionData
			if err := tx.NewRaw(`SELECT rt.id AS position_id,(SELECT count(*) FROM track_source ts WHERE ts.track_id=rt.track_id) AS source_variant_count,
				CASE WHEN ? THEN (SELECT jsonb_agg(encode(ts.media_variant_id,'hex')) FROM track_source ts WHERE ts.track_id=rt.track_id) END AS source_variant_ids,
				(SELECT mv.source_sha256 FROM track_source ts JOIN media_variant mv ON mv.source_sha256=ts.media_variant_id WHERE ts.track_id=rt.track_id AND ts.selected ORDER BY mv.source_sha256 LIMIT 1) AS selected_media_variant_id,
				(SELECT jsonb_build_object('epoch',tp.epoch,'generation',tp.generation,'relative_path',tp.relative_path,'validated_at',tp.validated_at,'matching_confidence',tp.matching_confidence,'audio',tp.actual_audio->'facts') FROM track_publication tp WHERE tp.position_id=rt.id) AS publication
				FROM release_track rt WHERE rt.id IN (?)`, request.AvailableSourceVariantIDs != nil, bun.List(positionIDs)).Scan(ctx, &data); err != nil {
				return fmt.Errorf("read library position availability: %w", err)
			}
			positionIndex := make(map[uuid.UUID]int, len(rows))
			for i := range rows {
				positionIndex[rows[i].ID] = i
			}
			selectedVariantIDs := make([]domain.MediaVariantID, 0, len(data))
			seenSelected := make(map[domain.MediaVariantID]struct{}, len(data))
			for _, value := range data {
				i, ok := positionIndex[value.PositionID]
				if !ok {
					continue
				}
				rows[i].SourceVariantCount = value.SourceCount
				if rows[i].AvailableSourceVariantCount != nil {
					// Intersect the caller's live observation with the page
					// snapshot so a link replaced between observation and read
					// cannot inflate the count or exceed source_variant_count.
					var sourceVariantIDs []domain.MediaVariantID
					if len(value.SourceVariantIDs) > 0 && string(value.SourceVariantIDs) != "null" {
						if err := json.Unmarshal(value.SourceVariantIDs, &sourceVariantIDs); err != nil {
							return fmt.Errorf("decode library position source variants: %w", err)
						}
					}
					count := 0
					for _, variantID := range sourceVariantIDs {
						if request.AvailableSourceVariantIDs[value.PositionID][variantID] {
							count++
						}
					}
					rows[i].AvailableSourceVariantCount = &count
				}
				rows[i].SelectedMediaVariantID = value.SelectedID
				if value.SelectedID != nil {
					if _, exists := seenSelected[*value.SelectedID]; !exists {
						seenSelected[*value.SelectedID] = struct{}{}
						selectedVariantIDs = append(selectedVariantIDs, *value.SelectedID)
					}
				}
				if len(value.Publication) > 0 && string(value.Publication) != "null" {
					var publication LibraryCatalogPublication
					if err := json.Unmarshal(value.Publication, &publication); err != nil {
						return fmt.Errorf("decode library publication: %w", err)
					}
					rows[i].Publication = &publication
				}
			}
			locationsByVariant, err := readLibrarySourceLocations(ctx, tx, selectedVariantIDs, selectedVariantIDs)
			if err != nil {
				return err
			}
			for i := range rows {
				if rows[i].SelectedMediaVariantID == nil {
					continue
				}
				rows[i].SelectedSourceLocations = locationsByVariant[*rows[i].SelectedMediaVariantID]
			}
		}
		if err := enrichLibraryCatalogPositionProvider(ctx, tx, rows); err != nil {
			return err
		}
		if err := enrichLibraryCatalogPositionRecordingLinks(ctx, tx, rows); err != nil {
			return err
		}
		page.Items = rows
		if page.Items == nil {
			page.Items = []LibraryCatalogPosition{}
		}
		return nil
	})
	return page, err
}

// ResolveLibrarySelection reads the real release positions owned by the given
// parent selectors in one repeatable-read transaction. Artist ownership uses
// release-level credits only; a position's ArtistIDs therefore lists only
// requested artists that actually credit its release.
func (repository *LibraryRepository) ResolveLibrarySelection(ctx context.Context, request LibrarySelectionRequest) (LibrarySelectionResolution, error) {
	artists := distinctSelectionIDs(request.ArtistIDs)
	releases := distinctSelectionIDs(request.ReleaseIDs)
	if request.MaxPositions < 1 {
		return LibrarySelectionResolution{}, errors.New("library selection position limit is required")
	}
	resolution := LibrarySelectionResolution{Positions: []LibrarySelectionPosition{}}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if len(artists) > 0 {
			var found int
			if err := tx.NewRaw(`SELECT count(*) FROM local_artist WHERE id IN (?) AND catalog_visible IS TRUE`, bun.List(artists)).Scan(ctx, &found); err != nil {
				return fmt.Errorf("validate library selection artists: %w", err)
			}
			if found != len(artists) {
				return ErrLibrarySelectionArtistNotFound
			}
		}
		if len(releases) > 0 {
			var found int
			if err := tx.NewRaw(`SELECT count(*) FROM local_release WHERE id IN (?)`, bun.List(releases)).Scan(ctx, &found); err != nil {
				return fmt.Errorf("validate library selection releases: %w", err)
			}
			if found != len(releases) {
				return ErrLibrarySelectionReleaseNotFound
			}
		}
		rows := make([]LibrarySelectionPosition, 0, request.MaxPositions)
		query := `WITH selected_releases AS (
			SELECT ra.release_id FROM release_artist ra WHERE ra.artist_id IN (?)
			UNION
			SELECT r.id FROM local_release r WHERE r.id IN (?)
		)
		SELECT rt.id AS position_id,rt.release_id,t.title,r.title AS release_title
		FROM release_track rt
		JOIN local_release r ON r.id=rt.release_id
		JOIN local_track t ON t.id=rt.track_id
		WHERE rt.release_id IN (SELECT release_id FROM selected_releases)
		ORDER BY r.id,rt.medium,rt.position,rt.id
		LIMIT ?`
		if err := tx.NewRaw(query, bun.List(artists), bun.List(releases), request.MaxPositions+1).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("resolve library selection positions: %w", err)
		}
		if len(rows) > request.MaxPositions {
			return ErrLibrarySelectionTooBroad
		}
		if len(rows) == 0 {
			return nil
		}
		releaseIDs := make([]uuid.UUID, 0, len(rows))
		seenReleases := make(map[uuid.UUID]struct{}, len(rows))
		for _, row := range rows {
			if _, ok := seenReleases[row.ReleaseID]; ok {
				continue
			}
			seenReleases[row.ReleaseID] = struct{}{}
			releaseIDs = append(releaseIDs, row.ReleaseID)
		}
		owners := make(map[uuid.UUID][]uuid.UUID, len(releaseIDs))
		if len(artists) > 0 {
			type releaseOwner struct {
				ReleaseID uuid.UUID `bun:"release_id"`
				ArtistID  uuid.UUID `bun:"artist_id"`
			}
			var credits []releaseOwner
			if err := tx.NewRaw(`SELECT DISTINCT ra.release_id,ra.artist_id FROM release_artist ra WHERE ra.release_id IN (?) AND ra.artist_id IN (?) ORDER BY ra.release_id,ra.artist_id`, bun.List(releaseIDs), bun.List(artists)).Scan(ctx, &credits); err != nil {
				return fmt.Errorf("resolve library selection artists: %w", err)
			}
			for _, credit := range credits {
				owners[credit.ReleaseID] = append(owners[credit.ReleaseID], credit.ArtistID)
			}
		}
		for i := range rows {
			owned := owners[rows[i].ReleaseID]
			if owned == nil {
				owned = []uuid.UUID{}
			}
			rows[i].ArtistIDs = append([]uuid.UUID{}, owned...)
		}
		resolution.Positions = rows
		return nil
	})
	if err != nil {
		return LibrarySelectionResolution{}, err
	}
	return resolution, nil
}

func distinctSelectionIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	distinct := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		distinct = append(distinct, id)
	}
	return distinct
}

func readLibraryCatalogSummary(ctx context.Context, tx bun.Tx, summary *LibraryCatalogSummary) error {
	return tx.NewRaw(`SELECT (SELECT count(*) FROM local_artist WHERE catalog_visible IS TRUE),(SELECT count(*) FROM local_release),(SELECT count(*) FROM release_track),(SELECT count(*) FROM track_publication)`).Scan(ctx, &summary.ArtistCount, &summary.ReleaseCount, &summary.PositionCount, &summary.PublishedPositionCount)
}

func readArtistProviderLinks(ctx context.Context, tx bun.Tx, id uuid.UUID, links *[]LibraryCatalogProviderLink) error {
	return tx.NewRaw(`SELECT p.code AS provider_code,pa.provider_key,pla.method FROM provider_local_artist pla JOIN provider_artist pa ON pa.id=pla.provider_artist_id AND pa.provider_id=pla.provider_id JOIN provider p ON p.id=pla.provider_id WHERE pla.local_artist_id=? ORDER BY p.code,pa.provider_key`, id).Scan(ctx, links)
}

func readArtistProviderLinksBatch(ctx context.Context, tx bun.Tx, artists []LibraryCatalogArtist, single ...*LibraryCatalogArtist) error {
	if len(single) > 0 {
		return readArtistProviderLinks(ctx, tx, single[0].ID, &single[0].ProviderLinks)
	}
	if len(artists) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(artists))
	index := make(map[uuid.UUID]int, len(artists))
	for i := range artists {
		ids = append(ids, artists[i].ID)
		index[artists[i].ID] = i
	}
	type link struct {
		ArtistID uuid.UUID `bun:"local_artist_id"`
		LibraryCatalogProviderLink
	}
	var links []link
	if err := tx.NewRaw(`SELECT pla.local_artist_id,p.code AS provider_code,pa.provider_key,pla.method FROM provider_local_artist pla JOIN provider_artist pa ON pa.id=pla.provider_artist_id AND pa.provider_id=pla.provider_id JOIN provider p ON p.id=pla.provider_id WHERE pla.local_artist_id IN (?) ORDER BY pla.local_artist_id,p.code,pa.provider_key`, bun.List(ids)).Scan(ctx, &links); err != nil {
		return err
	}
	for _, value := range links {
		i := index[value.ArtistID]
		artists[i].ProviderLinks = append(artists[i].ProviderLinks, value.LibraryCatalogProviderLink)
	}
	return nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
