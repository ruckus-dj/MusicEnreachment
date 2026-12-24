package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var ErrLocalProviderInvalid = errors.New("local provider catalog request is invalid")

type LocalProviderStore interface {
	List(context.Context, string, string, string, int, int) (persistence.LocalProviderList, error)
	Read(context.Context, string, uuid.UUID) (persistence.LocalProviderItem, error)
	RunInTx(context.Context, func(context.Context, bun.Tx) error) error
	Save(context.Context, bun.Tx, persistence.LocalProviderItem, bool) (uuid.UUID, error)
	UnhydratedMusicBrainzRecordings(context.Context, []uuid.UUID) ([]persistence.LocalProviderRecordingIdentity, error)
}

// LocalProviderRecordingHydrator resolves the saved MusicBrainz target and
// performs direct recording lookups. ProviderFetchService implements it.
type LocalProviderRecordingHydrator interface {
	ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error)
	LookupRecording(context.Context, string) (musicbrainz.LookupResult, error)
}

// LocalProviderGenreReferences converts catalog entries into the canonical
// genre references stored and returned by the local provider catalog.
func LocalProviderGenreReferences(items []GenreCatalogItem) []librarymetadata.GenreReference {
	references := make([]librarymetadata.GenreReference, 0, len(items))
	for _, item := range items {
		references = append(references, librarymetadata.GenreReference{ID: item.ID, SourceName: item.SourceName, Name: item.Name})
	}
	return references
}

type LocalProviderItem struct {
	ID                uuid.UUID                        `json:"id"`
	ProviderID        uuid.UUID                        `json:"provider_id"`
	ProviderCode      string                           `json:"provider_code"`
	ProviderKey       string                           `json:"provider_key"`
	Kind              string                           `json:"kind"`
	Name              string                           `json:"name,omitempty"`
	SortName          *string                          `json:"sort_name,omitempty"`
	Title             string                           `json:"title,omitempty"`
	ReleaseGroupTitle string                           `json:"release_group_title,omitempty"`
	DurationMS        *int64                           `json:"duration_ms,omitempty"`
	PrimaryType       *string                          `json:"release_group_primary_type,omitempty"`
	SecondaryTypes    []string                         `json:"release_group_secondary_types,omitempty"`
	Language          *string                          `json:"language,omitempty"`
	Script            *string                          `json:"script,omitempty"`
	Genres            []librarymetadata.GenreReference `json:"genres"`
	Tags              []string                         `json:"tags,omitempty"`
	Credits           []LocalProviderCredit            `json:"credits"`
	ArtistCredit      string                           `json:"artist_credit,omitempty"`
	Tracks            []LocalProviderTrack             `json:"tracks"`
	Edition           *LocalProviderEdition            `json:"edition,omitempty"`
}

type LocalProviderEdition struct {
	ArtistCredit   string `json:"artist_credit,omitempty"`
	TrackCount     int    `json:"track_count"`
	ReleaseDate    string `json:"release_date,omitempty"`
	Country        string `json:"country,omitempty"`
	Format         string `json:"format,omitempty"`
	Label          string `json:"label,omitempty"`
	CatalogNumber  string `json:"catalog_number,omitempty"`
	Disambiguation string `json:"disambiguation,omitempty"`
}

type LocalProviderCredit struct {
	ArtistID     uuid.UUID `json:"artist_id"`
	ProviderID   uuid.UUID `json:"provider_id"`
	ProviderCode string    `json:"provider_code"`
	ArtistName   string    `json:"artist_name"`
	Name         string    `json:"credit_name"`
	JoinPhrase   string    `json:"join_phrase"`
}

type LocalProviderTrack struct {
	ID                  uuid.UUID `json:"id"`
	RecordingID         uuid.UUID `json:"recording_id"`
	ProviderID          uuid.UUID `json:"provider_id"`
	ProviderCode        string    `json:"provider_code"`
	RecordingTitle      string    `json:"recording_title"`
	RecordingDurationMS *int64    `json:"recording_duration_ms"`
	Position            int       `json:"position"`
	DisplayedNumber     string    `json:"displayed_number"`
	TitleOverride       *string   `json:"title_override"`
	DurationOverrideMS  *int64    `json:"duration_override_ms"`
}

type LocalProviderPage struct {
	Items  []LocalProviderItem `json:"items"`
	Total  int                 `json:"total"`
	Limit  int                 `json:"limit"`
	Offset int                 `json:"offset"`
}

type LocalProviderGenreReader interface {
	GenreCatalogItems(context.Context) ([]librarymetadata.GenreReference, error)
}

type LocalProviderCatalog struct {
	store      LocalProviderStore
	genres     LocalProviderGenreReader
	recordings LocalProviderRecordingHydrator
}

func NewLocalProviderCatalog(store LocalProviderStore, genres LocalProviderGenreReader) *LocalProviderCatalog {
	return &LocalProviderCatalog{store: store, genres: genres}
}

// WithRecordingHydrator fetches independent MusicBrainz cards for
// recording identities that were observed only by search or as release-embedded
// tracks. It is optional so Local-only catalogs keep working unchanged.
func (catalog *LocalProviderCatalog) WithRecordingHydrator(hydrator LocalProviderRecordingHydrator) *LocalProviderCatalog {
	if catalog != nil {
		catalog.recordings = hydrator
	}
	return catalog
}

func (catalog *LocalProviderCatalog) List(ctx context.Context, kind, query, provider string, limit, offset int) (LocalProviderPage, error) {
	if catalog == nil || catalog.store == nil || limit < 1 || limit > 100 || offset < 0 {
		return LocalProviderPage{}, ErrLocalProviderInvalid
	}
	page, err := catalog.store.List(ctx, kind, query, provider, limit, offset)
	if err != nil {
		return LocalProviderPage{}, err
	}
	result := LocalProviderPage{Total: page.Total, Limit: page.Limit, Offset: page.Offset, Items: make([]LocalProviderItem, 0, len(page.Items))}
	for _, item := range page.Items {
		converted, err := localProviderItem(item)
		if err != nil {
			return LocalProviderPage{}, err
		}
		result.Items = append(result.Items, converted)
	}
	return result, nil
}

func (catalog *LocalProviderCatalog) Read(ctx context.Context, kind string, id uuid.UUID) (LocalProviderItem, error) {
	if catalog == nil || catalog.store == nil || id == uuid.Nil || !validLocalProviderKind(kind) {
		return LocalProviderItem{}, ErrLocalProviderInvalid
	}
	item, err := catalog.store.Read(ctx, kind, id)
	if err != nil {
		return LocalProviderItem{}, err
	}
	return localProviderItem(item)
}

func (catalog *LocalProviderCatalog) Create(ctx context.Context, kind string, item LocalProviderItem) (LocalProviderItem, error) {
	item.Kind = kind
	item, err := catalog.validate(ctx, item)
	if err != nil {
		return LocalProviderItem{}, err
	}
	if err := catalog.hydrateReleaseRecordings(ctx, item); err != nil {
		return LocalProviderItem{}, err
	}
	return catalog.save(ctx, item, true)
}

func (catalog *LocalProviderCatalog) Update(ctx context.Context, kind string, id uuid.UUID, item LocalProviderItem) (LocalProviderItem, error) {
	if catalog == nil || catalog.store == nil {
		return LocalProviderItem{}, ErrLocalProviderInvalid
	}
	item.Kind, item.ID = kind, id
	current, err := catalog.store.Read(ctx, kind, id)
	if err != nil {
		return LocalProviderItem{}, err
	}
	item, err = catalog.validate(ctx, item, current.Genres)
	if err != nil {
		return LocalProviderItem{}, err
	}
	if err := catalog.hydrateReleaseRecordings(ctx, item); err != nil {
		return LocalProviderItem{}, err
	}
	return catalog.save(ctx, item, false)
}

func (catalog *LocalProviderCatalog) save(ctx context.Context, item LocalProviderItem, create bool) (LocalProviderItem, error) {
	input := persistenceLocalProviderItem(item)
	var id uuid.UUID
	err := catalog.store.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		var err error
		id, err = catalog.store.Save(ctx, tx, input, create)
		return err
	})
	if err != nil {
		return LocalProviderItem{}, fmt.Errorf("save local provider catalog item: %w", err)
	}
	return catalog.Read(ctx, item.Kind, id)
}

// hydrateReleaseRecordings fills the shared recording metadata that strict
// recording scope withholds from search and release-embedded observations. Only
// identities that belong to the saved MusicBrainz source and still have an empty
// shared title are looked up, so normal Local paths perform no provider I/O.
func (catalog *LocalProviderCatalog) hydrateReleaseRecordings(ctx context.Context, item LocalProviderItem) error {
	if catalog.recordings == nil || item.Kind != "release" || len(item.Tracks) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(item.Tracks))
	seen := make(map[uuid.UUID]struct{}, len(item.Tracks))
	for _, track := range item.Tracks {
		if track.RecordingID == uuid.Nil {
			continue
		}
		if _, ok := seen[track.RecordingID]; ok {
			continue
		}
		seen[track.RecordingID] = struct{}{}
		ids = append(ids, track.RecordingID)
	}
	if len(ids) == 0 {
		return nil
	}
	candidates, err := catalog.store.UnhydratedMusicBrainzRecordings(ctx, ids)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	source, err := catalog.recordings.ResolveCurrentMusicBrainzSource(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		// A Local release remains editable without a MusicBrainz target; only
		// identities already captured for the saved source can be hydrated.
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve MusicBrainz source for local release recording hydration: %w", err)
	}
	for _, candidate := range candidates {
		if candidate.ProviderID != source.ProviderID {
			continue
		}
		if _, err := catalog.recordings.LookupRecording(ctx, candidate.ProviderKey); err != nil {
			return fmt.Errorf("hydrate MusicBrainz recording %s: %w", candidate.ProviderKey, err)
		}
	}
	return nil
}

func (catalog *LocalProviderCatalog) validate(ctx context.Context, item LocalProviderItem, previousJSON ...json.RawMessage) (LocalProviderItem, error) {
	if catalog == nil || catalog.store == nil || !validLocalProviderKind(item.Kind) {
		return item, ErrLocalProviderInvalid
	}
	if (item.Kind == "artist" && strings.TrimSpace(item.Name) == "") || (item.Kind != "artist" && strings.TrimSpace(item.Title) == "") {
		return item, ErrLocalProviderInvalid
	}
	if item.Kind == "release" && strings.TrimSpace(item.ReleaseGroupTitle) == "" {
		return item, ErrLocalProviderInvalid
	}
	if edition := item.Edition; edition != nil {
		if item.Kind != "release" {
			return item, ErrLocalProviderInvalid
		}
		item.Edition = &LocalProviderEdition{
			ReleaseDate:    strings.TrimSpace(edition.ReleaseDate),
			Country:        strings.TrimSpace(edition.Country),
			Format:         strings.TrimSpace(edition.Format),
			Label:          strings.TrimSpace(edition.Label),
			CatalogNumber:  strings.TrimSpace(edition.CatalogNumber),
			Disambiguation: strings.TrimSpace(edition.Disambiguation),
		}
		if item.Edition.ReleaseDate != "" && !librarymetadata.ValidPartialDate(item.Edition.ReleaseDate) {
			return item, ErrLocalProviderInvalid
		}
	}
	switch item.Kind {
	case "artist":
		if item.DurationMS != nil || item.ReleaseGroupTitle != "" || item.Title != "" || item.PrimaryType != nil || len(item.SecondaryTypes) > 0 || item.Language != nil || item.Script != nil || len(item.Credits) > 0 || len(item.Tracks) > 0 {
			return item, ErrLocalProviderInvalid
		}
	case "recording":
		if item.SortName != nil || item.ReleaseGroupTitle != "" || item.PrimaryType != nil || len(item.SecondaryTypes) > 0 || item.Language != nil || item.Script != nil || len(item.Tracks) > 0 {
			return item, ErrLocalProviderInvalid
		}
	case "release":
		if item.SortName != nil || item.DurationMS != nil || len(item.Tags) > 0 {
			return item, ErrLocalProviderInvalid
		}
	}
	if item.DurationMS != nil && *item.DurationMS < 0 {
		return item, ErrLocalProviderInvalid
	}
	seenTrackIDs := make(map[uuid.UUID]struct{}, len(item.Tracks))
	for _, track := range item.Tracks {
		if track.RecordingID == uuid.Nil || track.DurationOverrideMS != nil && *track.DurationOverrideMS < 0 {
			return item, ErrLocalProviderInvalid
		}
		if track.ID != uuid.Nil {
			if _, exists := seenTrackIDs[track.ID]; exists {
				return item, ErrLocalProviderInvalid
			}
			seenTrackIDs[track.ID] = struct{}{}
		}
	}
	for _, credit := range item.Credits {
		if credit.ArtistID == uuid.Nil {
			return item, ErrLocalProviderInvalid
		}
	}
	if item.Genres == nil {
		item.Genres = []librarymetadata.GenreReference{}
	}
	if item.Tags == nil {
		item.Tags = []string{}
	}
	if item.SecondaryTypes == nil {
		item.SecondaryTypes = []string{}
	}
	if item.Credits == nil {
		item.Credits = []LocalProviderCredit{}
	}
	if item.Tracks == nil {
		item.Tracks = []LocalProviderTrack{}
	}
	requested := item.Genres
	if len(requested) > 0 {
		byID := make(map[string]librarymetadata.GenreReference)
		if len(previousJSON) > 0 && len(previousJSON[0]) > 0 {
			var previous []librarymetadata.GenreReference
			if err := json.Unmarshal(previousJSON[0], &previous); err != nil {
				return item, fmt.Errorf("decode previous local provider genres: %w", err)
			}
			for _, genre := range previous {
				byID[strings.ToLower(genre.ID)] = genre
			}
		}
		needCatalog := false
		for _, genre := range requested {
			if _, ok := byID[strings.ToLower(genre.ID)]; !ok {
				needCatalog = true
				break
			}
		}
		if needCatalog {
			if catalog.genres == nil {
				return item, ErrLocalProviderInvalid
			}
			available, err := catalog.genres.GenreCatalogItems(ctx)
			if err != nil {
				return item, fmt.Errorf("read MusicBrainz genre catalog: %w", err)
			}
			for _, genre := range available {
				key := strings.ToLower(genre.ID)
				if _, exists := byID[key]; !exists {
					byID[key] = genre
				}
			}
		}
		for i := range requested {
			canonical, ok := byID[strings.ToLower(requested[i].ID)]
			if !ok {
				return item, ErrLocalProviderInvalid
			}
			requested[i] = canonical
		}
		item.Genres = requested
	}
	return item, nil
}

func validLocalProviderKind(kind string) bool {
	return kind == "artist" || kind == "recording" || kind == "release"
}

func localProviderItem(item persistence.LocalProviderItem) (LocalProviderItem, error) {
	result := LocalProviderItem{ID: item.ID, ProviderID: item.ProviderID, ProviderCode: item.ProviderCode, ProviderKey: item.ProviderKey, Kind: item.Kind, Name: item.Name, SortName: item.SortName, Title: item.Title, ReleaseGroupTitle: item.ReleaseGroupTitle, DurationMS: item.DurationMS, PrimaryType: item.PrimaryType, SecondaryTypes: item.SecondaryTypes, Language: item.Language, Script: item.Script, Tags: item.Tags, Credits: make([]LocalProviderCredit, 0, len(item.Credits)), Tracks: make([]LocalProviderTrack, 0, len(item.Tracks))}
	result.ArtistCredit = item.ArtistCredit
	if item.Edition != nil {
		edition := LocalProviderEdition(*item.Edition)
		result.Edition = &edition
	}
	if err := json.Unmarshal(item.Genres, &result.Genres); err != nil {
		return LocalProviderItem{}, fmt.Errorf("decode local provider genres: %w", err)
	}
	for _, credit := range item.Credits {
		result.Credits = append(result.Credits, LocalProviderCredit{ArtistID: credit.ArtistID, ProviderID: credit.ProviderID, ProviderCode: credit.ProviderCode, ArtistName: credit.ArtistName, Name: credit.Name, JoinPhrase: credit.JoinPhrase})
	}
	for _, track := range item.Tracks {
		result.Tracks = append(result.Tracks, LocalProviderTrack{ID: track.ID, RecordingID: track.RecordingID, ProviderID: track.ProviderID, ProviderCode: track.ProviderCode, RecordingTitle: track.RecordingTitle, RecordingDurationMS: track.RecordingDurationMS, Position: track.Position, DisplayedNumber: track.DisplayedNumber, TitleOverride: track.TitleOverride, DurationOverrideMS: track.DurationOverrideMS})
	}
	return result, nil
}

func persistenceLocalProviderItem(item LocalProviderItem) persistence.LocalProviderItem {
	genres, _ := json.Marshal(item.Genres)
	result := persistence.LocalProviderItem{ID: item.ID, ProviderID: item.ProviderID, ProviderCode: item.ProviderCode, ProviderKey: item.ProviderKey, Kind: item.Kind, Name: item.Name, SortName: item.SortName, Title: item.Title, ReleaseGroupTitle: item.ReleaseGroupTitle, DurationMS: item.DurationMS, PrimaryType: item.PrimaryType, SecondaryTypes: item.SecondaryTypes, Language: item.Language, Script: item.Script, Genres: genres, Tags: item.Tags}
	if item.Edition != nil {
		edition := persistence.LocalProviderEdition(*item.Edition)
		result.Edition = &edition
	}
	// The editor submits a complete replacement, including empty lists.
	result.Credits = make([]catalogdb.Credit, 0, len(item.Credits))
	result.Tracks = make([]persistence.LocalProviderTrack, 0, len(item.Tracks))
	for _, credit := range item.Credits {
		result.Credits = append(result.Credits, catalogdb.Credit{ArtistID: credit.ArtistID, ProviderID: credit.ProviderID, ProviderCode: credit.ProviderCode, ArtistName: credit.ArtistName, Name: credit.Name, JoinPhrase: credit.JoinPhrase})
	}
	for _, track := range item.Tracks {
		result.Tracks = append(result.Tracks, persistence.LocalProviderTrack{ID: track.ID, RecordingID: track.RecordingID, ProviderID: track.ProviderID, ProviderCode: track.ProviderCode, RecordingTitle: track.RecordingTitle, RecordingDurationMS: track.RecordingDurationMS, Position: track.Position, DisplayedNumber: track.DisplayedNumber, TitleOverride: track.TitleOverride, DurationOverrideMS: track.DurationOverrideMS})
	}
	return result
}
