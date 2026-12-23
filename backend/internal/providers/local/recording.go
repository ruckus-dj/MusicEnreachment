package local

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type RecordingRepository struct{ db bun.IDB }

func NewRecordingRepository(db bun.IDB) *RecordingRepository { return &RecordingRepository{db} }
func (*RecordingRepository) Code() string                    { return "local" }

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
	row := catalogdb.RecordingRow{RowID: id, Catalog: domain.CatalogKey{ProviderID: catalogdb.LocalProviderID}}
	err := repo.db.NewRaw(`SELECT r.provider_key,r.title,r.metadata,b.local_recording_id
 FROM provider_recording r LEFT JOIN provider_local_recording b ON b.provider_id=r.provider_id AND b.provider_recording_id=r.id
 WHERE r.id=? AND r.provider_id=?`, id, row.Catalog.ProviderID).Scan(ctx, &row.Catalog.Key, &row.TitleText, &row.Data, &row.Binding)
	if err != nil {
		return nil, err
	}
	recordings, err := repo.LoadRecordings(ctx, []catalogdb.RecordingRow{row}, load)
	if err != nil {
		return nil, err
	}
	return recordings[0], nil
}

func (repo *RecordingRepository) LoadRecordings(ctx context.Context, rows []catalogdb.RecordingRow, load domain.Load) ([]domain.Recording, error) {
	result := make([]domain.Recording, 0, len(rows))
	refs := make(map[uuid.UUID][]*domain.ArtistCredit)
	for _, row := range rows {
		var fields struct {
			domain.RecordingMetadata
			Credits []catalogdb.Credit `json:"credits"`
		}
		var target any = &fields.RecordingMetadata
		if load == domain.SelectIn {
			target = &fields
		}
		if err := json.Unmarshal(row.Data, target); err != nil {
			return nil, fmt.Errorf("decode local recording: %w", err)
		}
		rec := &Recording{RecordingRow: row, metadata: fields.RecordingMetadata}
		result = append(result, rec)
		if load != domain.SelectIn {
			continue
		}
		rec.credits = make([]domain.ArtistCredit, len(fields.Credits))
		for i, c := range fields.Credits {
			artist := Artist{catalogdb.ArtistRow{RowID: c.ArtistID, ArtistName: c.ArtistName, Code: c.ProviderCode, Catalog: domain.CatalogKey{ProviderID: c.ProviderID}}}
			rec.credits[i] = domain.ArtistCredit{Artist: artist, Name: c.Name, JoinPhrase: c.JoinPhrase}
			if c.ArtistID != uuid.Nil {
				refs[c.ArtistID] = append(refs[c.ArtistID], &rec.credits[i])
			}
		}
	}
	if len(refs) == 0 {
		return result, nil
	}
	ids := make([]uuid.UUID, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	artists, err := repo.db.QueryContext(ctx, `SELECT a.id,a.provider_id,a.provider_key,p.code,a.name,b.local_artist_id
 FROM provider_artist a JOIN provider p ON p.id=a.provider_id
 LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
 WHERE a.id IN (?)`, bun.List(ids))
	if err != nil {
		return nil, fmt.Errorf("read local recording artists: %w", err)
	}
	defer func() { _ = artists.Close() }()
	for artists.Next() {
		var a Artist
		if err := artists.Scan(&a.RowID, &a.Catalog.ProviderID, &a.Catalog.Key, &a.Code, &a.ArtistName, &a.Binding); err != nil {
			return nil, err
		}
		for _, credit := range refs[a.RowID] {
			credit.Artist = a
		}
	}
	if err := artists.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
