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

type Release struct {
	id, binding uuid.UUID
	key         domain.CatalogKey
	title       string
	metadata    json.RawMessage
	groupLoaded bool
	group       domain.ReleaseGroup
	credits     []domain.ArtistCredit
	tracks      []domain.Track
	providers   map[uuid.UUID]string
}

func (r *Release) ID() uuid.UUID                             { return r.id }
func (r *Release) LocalID() uuid.UUID                        { return r.binding }
func (r *Release) Key() domain.CatalogKey                    { return r.key }
func (r *Release) Title() string                             { return r.title }
func (r *Release) Metadata() json.RawMessage                 { return r.metadata }
func (r *Release) RecordingProviderCode(id uuid.UUID) string { return r.providers[id] }

func (r *Release) Group() (domain.ReleaseGroup, error) {
	if !r.groupLoaded {
		return nil, domain.ErrNotLoaded
	}
	return r.group, nil
}

func (r *Release) ArtistCredits() ([]domain.ArtistCredit, error) {
	if r.credits == nil {
		return nil, domain.ErrNotLoaded
	}
	return r.credits, nil
}

func (r *Release) Tracks() ([]domain.Track, error) {
	if r.tracks == nil {
		return nil, domain.ErrNotLoaded
	}
	return r.tracks, nil
}

// Local stores a group title inline without a separate group identity.
type ReleaseGroup string

func (g ReleaseGroup) Key() domain.CatalogKey { return domain.CatalogKey{} }
func (g ReleaseGroup) Title() string          { return string(g) }

// A release can reference a recording from any catalog. The edit query
// joins only its identity, stored title and duration.
type joinedRecording struct {
	id, binding uuid.UUID
	key         domain.CatalogKey
	title       string
	durationMS  *int64
}

func (r joinedRecording) ID() uuid.UUID          { return r.id }
func (r joinedRecording) LocalID() uuid.UUID     { return r.binding }
func (r joinedRecording) Key() domain.CatalogKey { return r.key }
func (r joinedRecording) Title() string          { return r.title }
func (r joinedRecording) Metadata() domain.RecordingMetadata {
	return domain.RecordingMetadata{DurationMS: r.durationMS}
}
func (joinedRecording) ArtistCredits() ([]domain.ArtistCredit, error) {
	return nil, domain.ErrNotLoaded
}

type Track struct {
	id        uuid.UUID
	position  domain.TrackPosition
	overrides domain.TrackOverrides
	recording domain.Recording
}

func (t *Track) ID() uuid.UUID                    { return t.id }
func (t *Track) Position() domain.TrackPosition   { return t.position }
func (t *Track) Overrides() domain.TrackOverrides { return t.overrides }
func (t *Track) Recording() (domain.Recording, error) {
	if t.recording == nil {
		return nil, domain.ErrNotLoaded
	}
	return t.recording, nil
}

func (repo *Repository) ReadRelease(
	ctx context.Context, id uuid.UUID, profile domain.ReleaseProfile,
) (catalogdb.EditableRelease, error) {
	if err := profile.ValidateGraph(); err != nil {
		return nil, err
	}
	r := &Release{id: id, key: domain.CatalogKey{ProviderID: catalogdb.LocalProviderID}}
	fields := []any{&r.key.Key, &r.title, &r.metadata, &r.binding}
	var groupTitle string
	groupColumn := ""
	if profile.Group == domain.Joined {
		groupColumn = ",COALESCE(r.metadata->>'release_group_title','')"
		fields = append(fields, &groupTitle)
		r.groupLoaded = true
	}
	err := repo.db.NewRaw(`SELECT r.provider_key,r.title,r.metadata,b.local_release_id`+groupColumn+`
 FROM provider_release r LEFT JOIN provider_local_release b ON b.provider_id=r.provider_id AND b.provider_release_id=r.id
 WHERE r.id=? AND r.provider_id=?`, id, r.key.ProviderID).Scan(ctx, fields...)
	if err != nil {
		return nil, err
	}
	if groupTitle != "" {
		r.group = ReleaseGroup(groupTitle)
	}
	if profile.Credits == domain.SelectIn {
		if err := repo.readReleaseCredits(ctx, r); err != nil {
			return nil, fmt.Errorf("read local release credits: %w", err)
		}
	}
	if profile.Tracks == domain.SelectIn {
		if err := repo.readReleaseTracks(ctx, r, profile.Recording); err != nil {
			return nil, fmt.Errorf("read local release tracks: %w", err)
		}
	}
	return r, nil
}

func (repo *Repository) readReleaseCredits(ctx context.Context, r *Release) error {
	rows, err := repo.db.QueryContext(ctx, `SELECT a.id,a.provider_id,a.provider_key,p.code,a.name,b.local_artist_id,
 c.credit_name,c.name_join_phrase
 FROM provider_release_artist_credit c JOIN provider_artist a ON a.id=c.artist_id
 JOIN provider p ON p.id=a.provider_id
 LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
 WHERE c.provider_id=? AND c.release_id=? AND c.present ORDER BY c.position`, r.key.ProviderID, r.id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	r.credits = []domain.ArtistCredit{}
	for rows.Next() {
		var a Artist
		var c domain.ArtistCredit
		if err := rows.Scan(&a.RowID, &a.Catalog.ProviderID, &a.Catalog.Key, &a.Code, &a.ArtistName, &a.Binding,
			&c.Name, &c.JoinPhrase); err != nil {
			return err
		}
		c.Artist = a
		r.credits = append(r.credits, c)
	}
	return rows.Err()
}

func (repo *Repository) readReleaseTracks(ctx context.Context, r *Release, load domain.Load) error {
	columns, joins := "", ""
	if load == domain.Joined {
		columns = `,rec.id,rec.provider_id,rec.provider_key,p.code,rec.title,b.local_recording_id,
 NULLIF(rec.metadata->>'duration_ms','')::bigint`
		joins = ` JOIN provider_recording rec ON rec.id=t.recording_id JOIN provider p ON p.id=rec.provider_id
 LEFT JOIN provider_local_recording b ON b.provider_id=rec.provider_id AND b.provider_recording_id=rec.id`
		r.providers = make(map[uuid.UUID]string)
	}
	rows, err := repo.db.QueryContext(ctx, `SELECT t.id,t.medium,t.position,t.displayed_number,
 t.metadata->>'title_override',NULLIF(t.metadata->>'duration_override_ms','')::bigint`+columns+`
 FROM provider_release_track t`+joins+`
 WHERE t.provider_id=? AND t.release_id=? AND t.present ORDER BY t.medium,t.position`, r.key.ProviderID, r.id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	r.tracks = []domain.Track{}
	for rows.Next() {
		var t Track
		pos := &t.position
		fields := []any{&t.id, &pos.Medium, &pos.Ordinal, &pos.DisplayedNumber, &t.overrides.Title, &t.overrides.DurationMS}
		var rec joinedRecording
		var code string
		if load == domain.Joined {
			fields = append(fields, &rec.id, &rec.key.ProviderID, &rec.key.Key, &code, &rec.title, &rec.binding, &rec.durationMS)
		}
		if err := rows.Scan(fields...); err != nil {
			return err
		}
		pos.DiscNumber, pos.Number = new(pos.Medium+1), new(pos.Ordinal+1)
		if load == domain.Joined {
			t.recording = &rec
			r.providers[rec.key.ProviderID] = code
		}
		r.tracks = append(r.tracks, &t)
	}
	return rows.Err()
}

func (repo *Repository) LoadReleaseSummaries(
	ctx context.Context, ids []uuid.UUID, profile domain.ReleaseProfile,
) (map[uuid.UUID]catalogdb.ReleaseSummary, error) {
	if profile != domain.ReleaseList() {
		return nil, fmt.Errorf("unsupported local release list profile: %+v", profile)
	}
	summaries := make(map[uuid.UUID]catalogdb.ReleaseSummary, len(ids))
	if len(ids) == 0 {
		return summaries, nil
	}
	rows, err := repo.db.QueryContext(ctx, `
		WITH page_releases AS (
			SELECT id, provider_id FROM provider_release WHERE provider_id=? AND id IN (?)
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
		LEFT JOIN tracks ON tracks.release_id=page.id`, catalogdb.LocalProviderID, bun.List(ids))

	if err != nil {
		return nil, fmt.Errorf("read local provider release editions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id uuid.UUID
		var summary catalogdb.ReleaseSummary
		if err := rows.Scan(&id, &summary.ArtistCredit, &summary.TrackCount); err != nil {
			return nil, fmt.Errorf("scan local provider release edition: %w", err)
		}
		summaries[id] = summary
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate local provider release editions: %w", err)
	}
	return summaries, nil
}
