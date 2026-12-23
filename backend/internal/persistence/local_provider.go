package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var localProviderID = catalogdb.LocalProviderID

type LocalProviderCredit = catalogdb.Credit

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

// LocalProviderEdition combines saved edition facts with the release graph's
// ordered artist credit and count of present positions.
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

type LocalProviderItem struct {
	ID                uuid.UUID             `json:"id"`
	ProviderID        uuid.UUID             `json:"provider_id"`
	ProviderCode      string                `json:"provider_code"`
	ProviderKey       string                `json:"provider_key"`
	Kind              string                `json:"kind"`
	Name              string                `json:"name,omitempty"`
	SortName          *string               `json:"sort_name,omitempty"`
	Title             string                `json:"title,omitempty"`
	ReleaseGroupTitle string                `json:"release_group_title,omitempty"`
	DurationMS        *int64                `json:"duration_ms,omitempty"`
	PrimaryType       *string               `json:"release_group_primary_type,omitempty"`
	SecondaryTypes    []string              `json:"release_group_secondary_types"`
	Language          *string               `json:"language,omitempty"`
	Script            *string               `json:"script,omitempty"`
	Genres            json.RawMessage       `json:"genres"`
	Tags              []string              `json:"tags"`
	Credits           []LocalProviderCredit `json:"credits"`
	ArtistCredit      string                `json:"artist_credit,omitempty"`
	Tracks            []LocalProviderTrack  `json:"tracks"`
	Edition           *LocalProviderEdition `json:"edition,omitempty"`
}

type LocalProviderList struct {
	Items  []LocalProviderItem `json:"items"`
	Total  int                 `json:"total"`
	Limit  int                 `json:"limit"`
	Offset int                 `json:"offset"`
}

type LocalProviderRepository struct {
	db       *bun.DB
	editable catalogdb.RecordingReader
	readers  map[string]catalogdb.RecordingReader
}

func NewLocalProviderRepository(db *bun.DB, editable catalogdb.RecordingReader, external ...catalogdb.RecordingReader) *LocalProviderRepository {
	readers := map[string]catalogdb.RecordingReader{editable.Code(): editable}
	for _, reader := range external {
		readers[reader.Code()] = reader
	}
	return &LocalProviderRepository{db: db, editable: editable, readers: readers}
}

func (r *LocalProviderRepository) List(ctx context.Context, kind, query, provider string, limit, offset int) (LocalProviderList, error) {
	switch kind {
	case "artist", "artists":
		kind = "artists"
	case "recording", "recordings":
		kind = "recordings"
	case "release", "releases":
		kind = "releases"
	default:
		return LocalProviderList{}, fmt.Errorf("invalid local provider catalog kind")
	}
	if provider == "" {
		provider = "local"
	}
	result := LocalProviderList{Items: []LocalProviderItem{}, Limit: limit, Offset: offset}
	source, found, err := catalogMusicBrainzSource(ctx, r.db)
	if err != nil {
		return LocalProviderList{}, err
	}
	sourceID := uuid.Nil
	if found {
		sourceID = source.ID
	}
	table, titleExpr := providerCatalogTable(kind)
	entityKind := strings.TrimSuffix(kind, "s")
	from := table + ` e JOIN provider p ON p.id=e.provider_id LEFT JOIN LATERAL (
		SELECT NULLIF(s.name,'') AS name,s.fields,s.field_evidence FROM provider_source_entity s
		WHERE s.provider_source_id=? AND s.provider_id=e.provider_id AND s.provider_key=e.provider_key AND s.entity_kind='` + entityKind + `'
	) source_card ON true`
	titleExpr = "CASE WHEN p.code='musicbrainz' THEN COALESCE(source_card.name,'') ELSE e." + titleExpr + " END"
	pattern := "%" + strings.TrimSpace(query) + "%"
	where := "(?='all' OR p.code=?) AND (" + titleExpr + " ILIKE ? OR e.provider_key ILIKE ?)"
	args := []any{provider, provider, pattern, pattern}
	// Local release search matches every whitespace-separated term across the
	// title and the release's ordered artist credits, while provider keys keep
	// matching the whole query.
	if kind == "releases" && provider == "local" && strings.TrimSpace(query) != "" {
		terms := strings.Fields(query)
		matches := make([]string, 0, len(terms))
		args = []any{provider, provider, pattern}
		for _, term := range terms {
			termPattern := "%" + term + "%"
			matches = append(matches, `(e.title ILIKE ? OR EXISTS (SELECT 1 FROM provider_release_artist_credit credit JOIN provider_artist artist ON artist.id=credit.artist_id WHERE credit.provider_id=e.provider_id AND credit.release_id=e.id AND credit.present AND (credit.credit_name ILIKE ? OR artist.name ILIKE ?)))`)
			args = append(args, termPattern, termPattern, termPattern)
		}
		where = "(?='all' OR p.code=?) AND (e.provider_key ILIKE ? OR (" + strings.Join(matches, " AND ") + "))"
	}
	// Recording lookup also matches ordered credit names and stored artist names
	// for the same page. Local credits come from recording metadata; external
	// credits come only from accepted recording projections.
	if kind == "recordings" && strings.TrimSpace(query) != "" {
		terms := strings.Fields(query)
		matches := make([]string, 0, len(terms))
		args = []any{provider, provider, pattern}
		for _, term := range terms {
			termPattern := "%" + term + "%"
			matches = append(matches, `(`+titleExpr+` ILIKE ? OR (p.code='local' AND EXISTS (
				SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.metadata->'credits')='array' THEN e.metadata->'credits' ELSE '[]'::jsonb END) c
				LEFT JOIN provider_artist a ON a.id::text=(c->>'artist_id')
				WHERE c->>'credit_name' ILIKE ? OR a.name ILIKE ?)))`)
			args = append(args, termPattern, termPattern, termPattern)
		}
		where = "(?='all' OR p.code=?) AND (e.provider_key ILIKE ? OR (" + strings.Join(matches, " AND ") + "))"
	}
	where = "(" + where + ") AND " + titleExpr + " <> ''"
	if err := r.db.NewRaw("SELECT count(*) FROM "+from+" WHERE "+where, append([]any{sourceID}, args...)...).Scan(ctx, &result.Total); err != nil {
		return LocalProviderList{}, fmt.Errorf("count local provider catalog: %w", err)
	}
	page := make(map[string][]catalogdb.RecordingRow)
	extra := ""
	if kind == "recordings" {
		extra = `,binding.local_recording_id,COALESCE(source_card.fields->'artist-credit','null'::jsonb),COALESCE(source_card.field_evidence->'artist-credit','null'::jsonb)`
		from += ` LEFT JOIN provider_local_recording binding ON binding.provider_id=e.provider_id AND binding.provider_recording_id=e.id`
	}
	rows, err := r.db.QueryContext(ctx, `SELECT e.id,e.provider_id,e.provider_key,`+titleExpr+`,e.metadata::text,p.code`+extra+` FROM `+from+` WHERE `+where+` ORDER BY `+titleExpr+`,e.id LIMIT ? OFFSET ?`, append(append([]any{sourceID}, args...), limit, offset)...)
	if err != nil {
		return LocalProviderList{}, fmt.Errorf("list local provider catalog: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		item := LocalProviderItem{Genres: json.RawMessage("[]")}
		var metadata string
		var row catalogdb.RecordingRow
		dest := []any{&item.ID, &item.ProviderID, &item.ProviderKey, &item.Title, &metadata, &item.ProviderCode}
		if kind == "recordings" {
			dest = append(dest, &row.Binding, &row.Credits, &row.Evidence)
		}
		if err := rows.Scan(dest...); err != nil {
			return LocalProviderList{}, fmt.Errorf("scan local provider catalog: %w", err)
		}
		item.Kind = entityKind
		if item.Kind == "recording" && r.readers[item.ProviderCode] != nil {
			row.RowID, row.TitleText, row.Data = item.ID, item.Title, json.RawMessage(metadata)
			row.Catalog = domain.CatalogKey{ProviderID: item.ProviderID, Key: item.ProviderKey}
			page[item.ProviderCode] = append(page[item.ProviderCode], row)
			result.Items = append(result.Items, item)
			continue
		}
		if item.Kind == "artist" {
			item.Name, item.Title = item.Title, ""
		}
		if err := decodeLocalProviderMetadata(&item, []byte(metadata)); err != nil {
			return LocalProviderList{}, err
		}
		if item.Kind != "release" {
			item.SecondaryTypes = nil
		}
		if item.Kind == "release" {
			item.Tags = nil
		}
		item.Credits = []LocalProviderCredit{}
		item.Tracks = []LocalProviderTrack{}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return LocalProviderList{}, fmt.Errorf("iterate local provider catalog: %w", err)
	}
	switch kind {
	case "releases":
		if err := r.readReleaseEditions(ctx, result.Items); err != nil {
			return LocalProviderList{}, err
		}
	case "recordings":
		if err := r.readListedRecordings(ctx, result.Items, page); err != nil {
			return LocalProviderList{}, err
		}
	}
	return result, nil
}

// readReleaseEditions projects Local release summaries for the current page.
// A cached external release graph may be partial, so it cannot supply a total.
func (r *LocalProviderRepository) readReleaseEditions(ctx context.Context, items []LocalProviderItem) error {
	ids := make([]uuid.UUID, 0, len(items))
	editions := make(map[uuid.UUID]*LocalProviderEdition, len(items))
	for i := range items {
		if items[i].ProviderCode != "local" {
			continue
		}
		if items[i].Edition == nil {
			items[i].Edition = &LocalProviderEdition{}
		}
		ids = append(ids, items[i].ID)
		editions[items[i].ID] = items[i].Edition
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := r.db.QueryContext(ctx, `
		WITH page_releases AS (
			SELECT id, provider_id FROM provider_release WHERE id IN (?)
		),
		credits AS (
			SELECT c.release_id,
				string_agg(COALESCE(NULLIF(c.credit_name,''), NULLIF(a.name,''), '') || c.name_join_phrase, '' ORDER BY c.position) AS artist_credit
			FROM page_releases page
			JOIN provider_release_artist_credit c ON c.provider_id=page.provider_id AND c.release_id=page.id
			JOIN provider_artist a ON a.id=c.artist_id
			WHERE c.present
			GROUP BY c.release_id
		),
		tracks AS (
			SELECT t.release_id, count(*) AS track_count
			FROM page_releases page
			JOIN provider_release_track t ON t.provider_id=page.provider_id AND t.release_id=page.id
			WHERE t.present
			GROUP BY t.release_id
		)
		SELECT page.id, credits.artist_credit, COALESCE(tracks.track_count, 0)
		FROM page_releases page
		LEFT JOIN credits ON credits.release_id=page.id
		LEFT JOIN tracks ON tracks.release_id=page.id`, bun.List(ids))
	if err != nil {
		return fmt.Errorf("read local provider release editions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id uuid.UUID
		var artistCredit sql.NullString
		var trackCount int
		if err := rows.Scan(&id, &artistCredit, &trackCount); err != nil {
			return fmt.Errorf("scan local provider release edition: %w", err)
		}
		edition, ok := editions[id]
		if !ok {
			continue
		}
		if artistCredit.Valid {
			edition.ArtistCredit = artistCredit.String
		}
		edition.TrackCount = trackCount
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate local provider release editions: %w", err)
	}
	return nil
}

func (r *LocalProviderRepository) Read(ctx context.Context, kind string, id uuid.UUID) (LocalProviderItem, error) {
	if kind == "recording" {
		rec, err := r.editable.ReadRecording(ctx, id, domain.SelectIn)
		if err != nil {
			return LocalProviderItem{}, err
		}
		return recordingItem(rec, r.editable.Code(), true)
	}
	table, titleExpr := providerCatalogTable(kind + "s")
	item := LocalProviderItem{ID: id, Kind: kind, Genres: json.RawMessage("[]"), Tags: []string{}, SecondaryTypes: []string{}, Credits: []LocalProviderCredit{}, Tracks: []LocalProviderTrack{}}
	var metadata string
	err := r.db.NewRaw(`SELECT provider_id,provider_key,`+titleExpr+`,metadata::text FROM `+table+` WHERE id=? AND provider_id=?`, id, localProviderID).Scan(ctx, &item.ProviderID, &item.ProviderKey, &item.Title, &metadata)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LocalProviderItem{}, sql.ErrNoRows
		}
		return LocalProviderItem{}, fmt.Errorf("read local provider catalog item: %w", err)
	}
	if err := decodeLocalProviderMetadata(&item, []byte(metadata)); err != nil {
		return LocalProviderItem{}, err
	}
	if kind != "release" {
		item.SecondaryTypes = nil
	}
	if kind == "release" {
		item.Tags = nil
	}
	if kind == "artist" {
		item.Name, item.Title = item.Title, ""
	}
	if kind == "release" {
		if err := r.readReleaseGraph(ctx, &item); err != nil {
			return LocalProviderItem{}, err
		}
		if item.Edition == nil {
			item.Edition = &LocalProviderEdition{}
		}
		item.Edition.TrackCount = len(item.Tracks)
		item.Edition.ArtistCredit = localCatalogCreditCaption(item.Credits)
	}
	item.ProviderCode = "local"
	return item, nil
}

func localCatalogCreditCaption(credits []LocalProviderCredit) string {
	var caption strings.Builder
	for _, credit := range credits {
		name := credit.Name
		if name == "" {
			name = credit.ArtistName
		}
		caption.WriteString(name)
		caption.WriteString(credit.JoinPhrase)
	}
	return caption.String()
}

func (r *LocalProviderRepository) Save(ctx context.Context, item LocalProviderItem, create bool) (LocalProviderItem, error) {
	if item.Kind != "artist" && item.Kind != "recording" && item.Kind != "release" {
		return LocalProviderItem{}, fmt.Errorf("invalid local provider catalog kind")
	}
	id := item.ID
	if create {
		id = uuid.New()
	} else if id == uuid.Nil {
		return LocalProviderItem{}, fmt.Errorf("local provider catalog item ID is required")
	}
	key := ""
	if !create {
		if err := r.db.NewRaw(`SELECT provider_key FROM `+providerCatalogTableName(item.Kind)+` WHERE id=? AND provider_id=?`, id, localProviderID).Scan(ctx, &key); err != nil {
			return LocalProviderItem{}, err
		}
	} else {
		key = uuid.NewString()
	}
	metadata, err := encodeLocalProviderMetadata(item)
	if err != nil {
		return LocalProviderItem{}, fmt.Errorf("encode local provider metadata: %w", err)
	}
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		now := time.Now().UTC()
		graph := musicBrainzGraphCapture{providerID: localProviderID}
		if err := graph.observe(ctx, tx, item.Kind, key); err != nil {
			return err
		}
		switch item.Kind {
		case "artist":
			err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_artist(id,provider_id,provider_key,name,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET name=EXCLUDED.name,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_artist.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Name, string(metadata), now, localProviderID)
		case "recording":
			if err = validateLocalRecordingCredits(ctx, tx, item.Credits); err != nil {
				return err
			}
			err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_recording.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Title, string(metadata), now, localProviderID)
		case "release":
			err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_release(id,provider_id,provider_key,title,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_release.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Title, string(metadata), now, localProviderID)
			if err == nil {
				err = saveLocalReleaseGraph(ctx, tx, id, item)
			}
		}
		if err != nil {
			return err
		}
		return graph.advanceChanges(ctx, tx)
	})
	if err != nil {
		return LocalProviderItem{}, fmt.Errorf("save local provider catalog item: %w", err)
	}
	item.ID, item.ProviderID, item.ProviderCode, item.ProviderKey = id, localProviderID, "local", key
	return r.Read(ctx, item.Kind, id)
}

func validateLocalRecordingCredits(ctx context.Context, tx bun.Tx, credits []LocalProviderCredit) error {
	for _, credit := range credits {
		var exists bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_artist WHERE id=?)`, credit.ArtistID).Scan(ctx, &exists); err != nil {
			return fmt.Errorf("validate local recording credit: %w", err)
		}
		if !exists {
			return fmt.Errorf("local recording credit artist does not exist")
		}
	}
	return nil
}

func providerCatalogTable(kind string) (string, string) {
	if kind == "artists" || kind == "artist" {
		return providerCatalogTableName(kind), "name"
	}
	return providerCatalogTableName(kind), "title"
}

func providerCatalogTableName(kind string) string {
	switch kind {
	case "artists", "artist":
		return "provider_artist"
	case "recordings", "recording":
		return "provider_recording"
	default:
		return "provider_release"
	}
}

func decodeLocalProviderMetadata(item *LocalProviderItem, data []byte) error {
	var fields struct {
		SortName          *string               `json:"sort_name"`
		DurationMS        *int64                `json:"duration_ms"`
		ReleaseGroupTitle string                `json:"release_group_title"`
		PrimaryType       *string               `json:"release_group_primary_type"`
		SecondaryTypes    []string              `json:"release_group_secondary_types"`
		Language          *string               `json:"language"`
		Script            *string               `json:"script"`
		Genres            json.RawMessage       `json:"genres"`
		Tags              []string              `json:"tags"`
		Credits           []LocalProviderCredit `json:"credits"`
		Edition           *LocalProviderEdition `json:"edition"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("decode local provider metadata: %w", err)
	}
	item.SortName, item.DurationMS, item.ReleaseGroupTitle = fields.SortName, fields.DurationMS, fields.ReleaseGroupTitle
	item.PrimaryType, item.SecondaryTypes, item.Language, item.Script = fields.PrimaryType, fields.SecondaryTypes, fields.Language, fields.Script
	if len(fields.Genres) > 0 {
		item.Genres = fields.Genres
	}
	item.Tags = fields.Tags
	item.Credits = fields.Credits
	if item.Kind == "release" {
		item.Edition = fields.Edition
	}
	if item.Tags == nil {
		item.Tags = []string{}
	}
	if item.SecondaryTypes == nil {
		item.SecondaryTypes = []string{}
	}
	return nil
}

func encodeLocalProviderMetadata(item LocalProviderItem) ([]byte, error) {
	fields := map[string]any{"genres": item.Genres}
	switch item.Kind {
	case "artist":
		fields["tags"] = item.Tags
		if item.SortName != nil {
			fields["sort_name"] = item.SortName
		}
	case "recording":
		fields["tags"] = item.Tags
		if item.DurationMS != nil {
			fields["duration_ms"] = item.DurationMS
		}
		credits := make([]map[string]any, 0, len(item.Credits))
		for _, credit := range item.Credits {
			credits = append(credits, map[string]any{"artist_id": credit.ArtistID, "credit_name": credit.Name, "join_phrase": credit.JoinPhrase})
		}
		fields["credits"] = credits
	case "release":
		fields["release_group_title"] = item.ReleaseGroupTitle
		fields["release_group_secondary_types"] = item.SecondaryTypes
		if item.PrimaryType != nil {
			fields["release_group_primary_type"] = item.PrimaryType
		}
		if item.Language != nil {
			fields["language"] = item.Language
		}
		if item.Script != nil {
			fields["script"] = item.Script
		}
		if edition := item.Edition; edition != nil {
			values := map[string]string{}
			for key, value := range map[string]string{
				"release_date":   edition.ReleaseDate,
				"country":        edition.Country,
				"format":         edition.Format,
				"label":          edition.Label,
				"catalog_number": edition.CatalogNumber,
				"disambiguation": edition.Disambiguation,
			} {
				if value != "" {
					values[key] = value
				}
			}
			if len(values) > 0 {
				fields["edition"] = values
			}
		}
	default:
		return nil, fmt.Errorf("invalid local provider catalog kind")
	}
	return json.Marshal(fields)
}

func saveLocalReleaseGraph(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, item LocalProviderItem) error {
	if _, err := tx.NewRaw(`UPDATE provider_release_artist_credit SET present=false WHERE provider_id=? AND release_id=?`, localProviderID, releaseID).Exec(ctx); err != nil {
		return err
	}
	for i, credit := range item.Credits {
		if _, err := tx.NewRaw(`INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id,credit_name,name_join_phrase,present,authority,fetch_order) VALUES(?,?,?,?,?,?,true,0,0) ON CONFLICT (provider_id,release_id,position) DO UPDATE SET artist_id=EXCLUDED.artist_id,credit_name=EXCLUDED.credit_name,name_join_phrase=EXCLUDED.name_join_phrase,present=true`, localProviderID, releaseID, i, credit.ArtistID, credit.Name, credit.JoinPhrase).Exec(ctx); err != nil {
			return fmt.Errorf("save local release credit: %w", err)
		}
	}
	if _, err := writeCatalogEdges(ctx, tx, providerTrackMutation, `UPDATE provider_release_track SET present=false,medium=NULL,position=NULL WHERE provider_id=? AND release_id=? AND present`, localProviderID, releaseID); err != nil {
		return fmt.Errorf("retire local release tracks: %w", err)
	}
	for i, track := range item.Tracks {
		trackID := track.ID
		if trackID == uuid.Nil {
			trackID = uuid.New()
		}
		data, err := json.Marshal(map[string]any{"title_override": track.TitleOverride, "duration_override_ms": track.DurationOverrideMS})
		if err != nil {
			return err
		}
		changed, err := writeCatalogEdges(ctx, tx, providerTrackMutation, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,present,authority,fetch_order,metadata) VALUES(?,?,?,?,0,?,?,true,0,0,?::jsonb) ON CONFLICT (id) DO UPDATE SET recording_id=EXCLUDED.recording_id,medium=0,position=EXCLUDED.position,displayed_number=EXCLUDED.displayed_number,present=true,metadata=EXCLUDED.metadata WHERE provider_release_track.provider_id=? AND provider_release_track.release_id=?`, trackID, localProviderID, releaseID, track.RecordingID, i, fmt.Sprint(i+1), string(data), localProviderID, releaseID)
		if err != nil {
			return fmt.Errorf("save local release track: %w", err)
		}
		if len(changed) != 1 {
			return fmt.Errorf("local release track does not belong to this release")
		}
	}
	return nil
}

// LocalProviderRecordingIdentity identifies an unhydrated MusicBrainz recording
// selected by a Local release.
type LocalProviderRecordingIdentity struct {
	ProviderID  uuid.UUID `json:"provider_id"`
	ProviderKey string    `json:"provider_key"`
}

// UnhydratedMusicBrainzRecordings returns the selected recording identities that
// belong to MusicBrainz and still have no direct observation. Search hits and
// release-embedded tracks create identity-only rows, so linking one into a Local
// release must hydrate its shared title before the release graph is saved.
func (r *LocalProviderRepository) UnhydratedMusicBrainzRecordings(ctx context.Context, recordingIDs []uuid.UUID) ([]LocalProviderRecordingIdentity, error) {
	if len(recordingIDs) == 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT r.provider_id,r.provider_key FROM provider_recording r JOIN provider p ON p.id=r.provider_id WHERE p.code='musicbrainz' AND r.title='' AND r.id IN (?) ORDER BY r.provider_id,r.provider_key`, bun.List(recordingIDs))
	if err != nil {
		return nil, fmt.Errorf("read unhydrated local release MusicBrainz recordings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	identities := make([]LocalProviderRecordingIdentity, 0, len(recordingIDs))
	for rows.Next() {
		var identity LocalProviderRecordingIdentity
		if err := rows.Scan(&identity.ProviderID, &identity.ProviderKey); err != nil {
			return nil, fmt.Errorf("scan unhydrated local release MusicBrainz recording: %w", err)
		}
		identities = append(identities, identity)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unhydrated local release MusicBrainz recordings: %w", err)
	}
	return identities, nil
}

func (r *LocalProviderRepository) readReleaseGraph(ctx context.Context, item *LocalProviderItem) error {
	rows, err := r.db.QueryContext(ctx, `SELECT c.artist_id,a.provider_id,p.code,a.name,c.credit_name,c.name_join_phrase FROM provider_release_artist_credit c JOIN provider_artist a ON a.id=c.artist_id JOIN provider p ON p.id=a.provider_id WHERE c.provider_id=? AND c.release_id=? AND c.present ORDER BY c.position`, localProviderID, item.ID)
	if err != nil {
		return fmt.Errorf("read local release credits: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var credit LocalProviderCredit
		if err := rows.Scan(&credit.ArtistID, &credit.ProviderID, &credit.ProviderCode, &credit.ArtistName, &credit.Name, &credit.JoinPhrase); err != nil {
			return err
		}
		item.Credits = append(item.Credits, credit)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	tracks, err := r.db.QueryContext(ctx, `SELECT t.id,t.recording_id,r.provider_id,p.code,r.title,NULLIF(r.metadata->>'duration_ms','')::bigint,t.position,t.displayed_number,t.metadata->>'title_override',NULLIF(t.metadata->>'duration_override_ms','')::bigint FROM provider_release_track t JOIN provider_recording r ON r.id=t.recording_id JOIN provider p ON p.id=r.provider_id WHERE t.provider_id=? AND t.release_id=? AND t.present ORDER BY t.position`, localProviderID, item.ID)
	if err != nil {
		return fmt.Errorf("read local release tracks: %w", err)
	}
	defer func() { _ = tracks.Close() }()
	for tracks.Next() {
		var track LocalProviderTrack
		if err := tracks.Scan(&track.ID, &track.RecordingID, &track.ProviderID, &track.ProviderCode, &track.RecordingTitle, &track.RecordingDurationMS, &track.Position, &track.DisplayedNumber, &track.TitleOverride, &track.DurationOverrideMS); err != nil {
			return err
		}
		item.Tracks = append(item.Tracks, track)
	}
	return tracks.Err()
}
