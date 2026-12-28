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
	Credits           []catalogdb.Credit    `json:"credits"`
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
	db       bun.IDB
	editable catalogdb.EditableCatalog
	readers  map[string]catalogdb.RecordingReader
}

func NewLocalProviderRepository(db bun.IDB, editable catalogdb.EditableCatalog, external ...catalogdb.RecordingReader) *LocalProviderRepository {
	readers := map[string]catalogdb.RecordingReader{editable.Code(): editable}
	for _, reader := range external {
		code := reader.Code()
		if _, exists := readers[code]; exists {
			panic(fmt.Sprintf("duplicate recording reader for provider %q", code))
		}
		readers[code] = reader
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
	source, found, err := CatalogMusicBrainzSource(ctx, r.db)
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
	// Match all terms on the same release. Keep whole-query provider key
	// substring matching and allow exact IDs alongside other terms.
	if kind == "releases" && provider == "local" && strings.TrimSpace(query) != "" {
		terms := strings.Fields(query)
		matches := make([]string, 0, len(terms))
		args = []any{provider, provider, pattern}
		for _, term := range terms {
			termPattern := "%" + term + "%"
			matches = append(matches, `(e.title ILIKE ? OR e.metadata->>'release_group_title' ILIKE ?
				OR left(e.metadata->'edition'->>'release_date', 4) = ?
				OR e.id::text = lower(?) OR e.provider_key = lower(?)
				OR EXISTS (
					SELECT 1 FROM provider_release_artist_credit credit JOIN provider_artist artist ON artist.id=credit.artist_id
					WHERE credit.provider_id=e.provider_id AND credit.release_id=e.id AND credit.present
						AND (credit.credit_name ILIKE ? OR artist.name ILIKE ?))
				OR EXISTS (
					SELECT 1 FROM provider_release_track track JOIN provider_recording recording ON recording.id=track.recording_id
					WHERE track.provider_id=e.provider_id AND track.release_id=e.id AND track.present
						AND CASE WHEN jsonb_typeof(track.metadata->'title_override')='string'
							THEN track.metadata->>'title_override' ELSE recording.title END ILIKE ?))`)
			args = append(args, termPattern, termPattern, term, term, term, termPattern, termPattern, termPattern)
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
		if item.Kind == "recording" {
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
		item.Credits = []catalogdb.Credit{}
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
	summaries, err := r.editable.LoadReleaseSummaries(ctx, ids, domain.ReleaseList())
	if err != nil {
		return err
	}
	for id, edition := range editions {
		summary := summaries[id]
		if summary.ArtistCredit != nil {
			edition.ArtistCredit = *summary.ArtistCredit
		}
		edition.TrackCount = summary.TrackCount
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
	if kind == "release" {
		release, err := r.editable.ReadRelease(ctx, id, domain.ReleaseEdit())
		if err != nil {
			return LocalProviderItem{}, err
		}
		return releaseItem(release, r.editable.Code())
	}
	table, titleExpr := providerCatalogTable(kind + "s")
	item := LocalProviderItem{ID: id, Kind: kind, Genres: json.RawMessage("[]"), Tags: []string{}, SecondaryTypes: []string{}, Credits: []catalogdb.Credit{}, Tracks: []LocalProviderTrack{}}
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
	item.SecondaryTypes = nil
	if kind == "artist" {
		item.Name, item.Title = item.Title, ""
	}
	item.ProviderCode = "local"
	return item, nil
}

func releaseItem(release catalogdb.EditableRelease, code string) (LocalProviderItem, error) {
	item := LocalProviderItem{
		ID: release.ID(), Kind: "release", ProviderCode: code, ProviderID: release.Key().ProviderID,
		ProviderKey: release.Key().Key, Title: release.Title(), Genres: json.RawMessage("[]"),
	}
	if err := decodeLocalProviderMetadata(&item, release.Metadata()); err != nil {
		return LocalProviderItem{}, err
	}
	item.Tags = nil
	group, err := release.Group()
	if err != nil {
		return LocalProviderItem{}, err
	}
	if group != nil {
		item.ReleaseGroupTitle = group.Title()
	}
	credits, err := release.ArtistCredits()
	if err != nil {
		return LocalProviderItem{}, err
	}
	tracks, err := release.Tracks()
	if err != nil {
		return LocalProviderItem{}, err
	}
	item.Tracks = make([]LocalProviderTrack, 0, len(tracks))
	for _, track := range tracks {
		rec, err := track.Recording()
		if err != nil {
			return LocalProviderItem{}, err
		}
		pos, overrides := track.Position(), track.Overrides()
		item.Tracks = append(item.Tracks, LocalProviderTrack{
			ID: track.ID(), RecordingID: rec.ID(), ProviderID: rec.Key().ProviderID,
			ProviderCode:   release.RecordingProviderCode(rec.Key().ProviderID),
			RecordingTitle: rec.Title(), RecordingDurationMS: rec.Metadata().DurationMS,
			Position: pos.Ordinal, DisplayedNumber: pos.DisplayedNumber,
			TitleOverride: overrides.Title, DurationOverrideMS: overrides.DurationMS,
		})
	}
	if item.Edition == nil {
		item.Edition = &LocalProviderEdition{}
	}
	item.Edition.TrackCount = len(tracks)
	item.Edition.ArtistCredit, item.Credits = catalogCredits(credits, true)
	return item, nil
}

func (r *LocalProviderRepository) RunInTx(ctx context.Context, fn func(context.Context, bun.Tx) error) error {
	return r.db.RunInTx(ctx, nil, fn)
}

// Save writes a Local item in the caller's transaction. Nil release relations
// are untouched. A non-nil empty slice explicitly removes all members.
func (r *LocalProviderRepository) Save(ctx context.Context, tx bun.Tx, item LocalProviderItem, create bool) (uuid.UUID, error) {
	if item.Kind != "release" {
		return r.save(ctx, tx, item, create)
	}

	var before string
	if !create && item.ID != uuid.Nil {
		// Take the writer lock before reading relations in a fresh statement.
		// A concurrent editor may have replaced them while we waited.
		if err := tx.NewRaw(`SELECT id FROM provider_release WHERE id=? AND provider_id=? FOR NO KEY UPDATE`,
			item.ID, localProviderID).Scan(ctx, &item.ID); err != nil {
			return uuid.Nil, err
		}
		if err := tx.NewRaw(`SELECT (`+localEditionContentSQL+`)::text`, item.ID).Scan(ctx, &before); err != nil {
			return uuid.Nil, fmt.Errorf("read Local edition before save: %w", err)
		}
	}

	id, err := r.save(ctx, tx, item, create)
	if err != nil {
		return uuid.Nil, err
	}
	if !create {
		var unchanged bool
		if err := tx.NewRaw(`SELECT (`+localEditionContentSQL+`) = ?::jsonb`, id, before).Scan(ctx, &unchanged); err != nil {
			return uuid.Nil, fmt.Errorf("compare saved Local edition: %w", err)
		}
		if unchanged {
			return id, nil
		}
	}
	if err := requestLocalEditionMatchingTx(ctx, tx, id, uuid.Nil); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// save leaves registration to the caller so creation from an incoming group
// can bind the edition first and exclude that group in the same transaction.
func (r *LocalProviderRepository) save(ctx context.Context, tx bun.Tx, item LocalProviderItem, create bool) (uuid.UUID, error) {
	if item.Kind != "artist" && item.Kind != "recording" && item.Kind != "release" {
		return uuid.Nil, fmt.Errorf("invalid local provider catalog kind")
	}
	id := item.ID
	if create {
		id = uuid.New()
	} else if id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("local provider catalog item ID is required")
	}
	key := ""
	if !create {
		if err := tx.NewRaw(`SELECT provider_key FROM `+providerCatalogTableName(item.Kind)+` WHERE id=? AND provider_id=?`, id, localProviderID).Scan(ctx, &key); err != nil {
			return uuid.Nil, err
		}
	} else {
		key = uuid.NewString()
	}
	metadata, err := encodeLocalProviderMetadata(item)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode local provider metadata: %w", err)
	}
	now := time.Now().UTC()
	graph := musicBrainzGraphCapture{providerID: localProviderID}
	if err := graph.observe(ctx, tx, item.Kind, key); err != nil {
		return uuid.Nil, err
	}
	switch item.Kind {
	case "artist":
		err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_artist(id,provider_id,provider_key,name,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET name=EXCLUDED.name,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_artist.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Name, string(metadata), now, localProviderID)
	case "recording":
		if err = validateLocalRecordingCredits(ctx, tx, item.Credits); err != nil {
			return uuid.Nil, err
		}
		err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_recording.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Title, string(metadata), now, localProviderID)
	case "release":
		err = graph.writeRegistry(ctx, tx, item.Kind, key, id, `INSERT INTO provider_release(id,provider_id,provider_key,title,metadata,raw_source,updated_at) VALUES(?,?,?, ?,?::jsonb,'{}',?) ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title,metadata=EXCLUDED.metadata,updated_at=EXCLUDED.updated_at WHERE provider_release.provider_id=? RETURNING old.id IS NULL`, id, localProviderID, key, item.Title, string(metadata), now, localProviderID)
		if err == nil {
			err = r.replaceReleaseRelations(ctx, tx, id, item)
		}
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := graph.advanceChanges(ctx, tx); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func validateLocalRecordingCredits(ctx context.Context, tx bun.Tx, credits []catalogdb.Credit) error {
	if len(credits) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(credits))
	for i, c := range credits {
		ids[i] = c.ArtistID
	}
	var missing bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT FROM unnest(ARRAY[?]::uuid[]) AS c(id)
		WHERE NOT EXISTS(SELECT FROM provider_artist a WHERE a.id=c.id))`, bun.List(ids)).Scan(ctx, &missing); err != nil {
		return fmt.Errorf("validate local recording credit: %w", err)
	}
	if missing {
		return fmt.Errorf("local recording credit artist does not exist")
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
		ReleaseGroupTitle string                `json:"release_group_title"`
		PrimaryType       *string               `json:"release_group_primary_type"`
		SecondaryTypes    []string              `json:"release_group_secondary_types"`
		Language          *string               `json:"language"`
		Script            *string               `json:"script"`
		Genres            json.RawMessage       `json:"genres"`
		Tags              []string              `json:"tags"`
		Edition           *LocalProviderEdition `json:"edition"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("decode local provider metadata: %w", err)
	}
	item.SortName, item.ReleaseGroupTitle = fields.SortName, fields.ReleaseGroupTitle
	item.PrimaryType, item.SecondaryTypes, item.Language, item.Script = fields.PrimaryType, fields.SecondaryTypes, fields.Language, fields.Script
	if len(fields.Genres) > 0 {
		item.Genres = fields.Genres
	}
	item.Tags = fields.Tags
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

func (r *LocalProviderRepository) replaceReleaseRelations(ctx context.Context, tx bun.Tx, id uuid.UUID, item LocalProviderItem) error {
	if item.Credits != nil {
		credits := make([]catalogdb.ReleaseCreditWrite, len(item.Credits))
		for i, c := range item.Credits {
			credits[i] = catalogdb.ReleaseCreditWrite{ArtistID: c.ArtistID, Name: c.Name, JoinPhrase: c.JoinPhrase}
		}
		if err := r.editable.ReplaceReleaseCredits(ctx, tx, id, credits); err != nil {
			return err
		}
	}
	if item.Tracks == nil {
		return nil
	}
	tracks := make([]catalogdb.ReleaseTrackWrite, len(item.Tracks))
	for i, t := range item.Tracks {
		if t.ID == uuid.Nil {
			t.ID = uuid.New()
		}
		tracks[i] = catalogdb.ReleaseTrackWrite{ID: t.ID, RecordingID: t.RecordingID, TitleOverride: t.TitleOverride, DurationOverrideMS: t.DurationOverrideMS}
	}
	return r.editable.ReplaceReleaseTracks(ctx, tx, id, tracks, writeLocalTracks)
}

func writeLocalTracks(ctx context.Context, tx bun.Tx, statement string, args ...any) ([]uuid.UUID, error) {
	return writeCatalogEdges(ctx, tx, providerTrackMutation, statement, args...)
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
