package musicbrainz

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type SourceResolver func(context.Context, bun.IDB) (catalogdb.Source, bool, error)
type RecordingRepository struct {
	db     bun.IDB
	source SourceResolver
}

func NewRecordingRepository(db bun.IDB, source SourceResolver) *RecordingRepository {
	return &RecordingRepository{db, source}
}
func (*RecordingRepository) Code() string { return "musicbrainz" }

type Recording struct {
	catalogdb.RecordingRow
	metadata domain.RecordingMetadata
	credits  []domain.ArtistCredit
}
type Artist struct{ catalogdb.ArtistRow }

func (r *Recording) Metadata() domain.RecordingMetadata { return r.metadata }
func (r *Recording) ArtistCredits() ([]domain.ArtistCredit, error) {
	if r.credits == nil {
		return nil, domain.ErrNotLoaded
	}
	return r.credits, nil
}

func (repo *RecordingRepository) ReadRecording(ctx context.Context, id uuid.UUID, load domain.Load) (domain.Recording, error) {
	source, found, err := repo.source(ctx, repo.db)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, sql.ErrNoRows
	}
	row := catalogdb.RecordingRow{RowID: id, Catalog: domain.CatalogKey{ProviderID: source.ProviderID}}
	err = repo.db.NewRaw(`SELECT r.provider_key,e.name,r.metadata,b.local_recording_id,
 COALESCE(e.fields->'artist-credit','null'::jsonb),COALESCE(e.field_evidence->'artist-credit','null'::jsonb)
 FROM provider_recording r JOIN provider_source_entity e ON e.provider_id=r.provider_id AND e.provider_key=r.provider_key AND e.provider_source_id=? AND e.entity_kind='recording'
 LEFT JOIN provider_local_recording b ON b.provider_id=r.provider_id AND b.provider_recording_id=r.id
 WHERE r.id=? AND r.provider_id=? AND e.name<>''`, source.ID, id, source.ProviderID).Scan(ctx, &row.Catalog.Key, &row.TitleText, &row.Data, &row.Binding, &row.Credits, &row.Evidence)
	if err != nil {
		return nil, err
	}
	recordings, err := repo.LoadRecordings(ctx, []catalogdb.RecordingRow{row}, load)
	if err != nil {
		return nil, err
	}
	return recordings[0], nil
}

type sourceCredit struct {
	Name       string `json:"name"`
	JoinPhrase string `json:"joinphrase"`
	Artist     struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"artist"`
}

func acceptedCredits(row catalogdb.RecordingRow) ([]sourceCredit, error) {
	if len(row.Evidence) == 0 {
		return nil, nil
	}
	var evidence *catalogdb.FieldEvidence
	if err := json.Unmarshal(row.Evidence, &evidence); err != nil {
		return nil, fmt.Errorf("decode recording field evidence: %w", err)
	}
	if evidence == nil || len(row.Credits) == 0 {
		return nil, nil
	}
	var credits []sourceCredit
	if err := json.Unmarshal(row.Credits, &credits); err != nil {
		return nil, fmt.Errorf("decode recording credits: %w", err)
	}
	return credits, nil
}

func (repo *RecordingRepository) LoadRecordings(ctx context.Context, rows []catalogdb.RecordingRow, load domain.Load) ([]domain.Recording, error) {
	result := make([]domain.Recording, 0, len(rows))
	refs := make(map[string][]*Artist)
	for _, row := range rows {
		rec := &Recording{RecordingRow: row}
		if err := json.Unmarshal(row.Data, &rec.metadata); err != nil {
			return nil, fmt.Errorf("decode recording metadata: %w", err)
		}
		result = append(result, rec)
		if load != domain.SelectIn {
			continue
		}
		credits, err := acceptedCredits(row)
		if err != nil {
			return nil, err
		}
		rec.credits = make([]domain.ArtistCredit, len(credits))
		for i, c := range credits {
			if c.Artist.ID == "" && c.Artist.Name == "" {
				rec.credits[i] = domain.ArtistCredit{Name: c.Name, JoinPhrase: c.JoinPhrase}
				continue
			}
			a := &Artist{catalogdb.ArtistRow{ArtistName: c.Artist.Name, Code: repo.Code(), Catalog: domain.CatalogKey{ProviderID: row.Catalog.ProviderID}}}
			if id, err := uuid.Parse(c.Artist.ID); err == nil {
				a.Catalog.Key = id.String()
				refs[a.Catalog.Key] = append(refs[a.Catalog.Key], a)
			}
			rec.credits[i] = domain.ArtistCredit{Artist: a, Name: c.Name, EmbeddedName: c.Artist.Name, JoinPhrase: c.JoinPhrase}
		}
	}
	if len(refs) == 0 {
		return result, nil
	}
	keys := make([]string, 0, len(refs))
	for key := range refs {
		keys = append(keys, key)
	}
	artists, err := repo.db.QueryContext(ctx, `SELECT a.id,a.provider_key,a.name,b.local_artist_id
 FROM provider_artist a LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
 WHERE a.provider_id=? AND a.provider_key IN (?)`, rows[0].Catalog.ProviderID, bun.List(keys))
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz recording artists: %w", err)
	}
	defer func() { _ = artists.Close() }()
	for artists.Next() {
		var id, binding uuid.UUID
		var key, name string
		if err := artists.Scan(&id, &key, &name, &binding); err != nil {
			return nil, err
		}
		for _, a := range refs[key] {
			a.RowID, a.Binding, a.ArtistName = id, binding, name
		}
	}
	if err := artists.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
