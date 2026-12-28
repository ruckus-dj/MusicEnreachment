package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type MetadataSource struct {
	Token  string                  `json:"token"`
	Album  MetadataSourceSelection `json:"album"`
	Tracks []MetadataSourceTrack   `json:"tracks"`
}

type MetadataSourceSelection struct {
	Current  *BoundMetadataEdition  `json:"current,omitempty"`
	Pinned   *uuid.UUID             `json:"pinned,omitempty"`
	Disabled bool                   `json:"disabled"`
	Choices  []MetadataSourceChoice `json:"choices"`
}

type MetadataSourceChoice struct {
	Edition     BoundMetadataEdition `json:"edition"`
	Saved       bool                 `json:"saved" doc:"The catalog is disabled. Its stored edition remains readable."`
	Covered     int                  `json:"covered" doc:"Number of positions with an exact binding in this scope."`
	Unavailable bool                 `json:"unavailable" doc:"Cannot pin in this scope. Partial coverage does not prevent an album pin."`
}

type MetadataSourceTrack struct {
	ID              uuid.UUID `json:"id"`
	Medium          int       `json:"medium"`
	Position        int       `json:"position"`
	DisplayedNumber string    `json:"displayed_number"`
	Title           string    `json:"title"`
	MetadataSourceSelection
}

type metadataSourceRow struct {
	ID              uuid.UUID
	TrackID         uuid.UUID
	RecordingID     *uuid.UUID
	Medium          int
	Position        int
	DisplayedNumber string `json:"-"`
	Title           string `json:"-"`
	Pinned          *uuid.UUID
	PinVersion      string
	PinDecisionID   uuid.UUID
	PinCode         string
	PinTitle        string `json:"-"`
	PinTrackID      uuid.UUID
	AlbumTrackID    uuid.UUID
	CoveredID       *uuid.UUID
	ProviderTrackID *uuid.UUID
}

// Include edges without coverage, hidden decisions and unpublished positions.
// A delete followed by reinsertion of the same pair also invalidates a preview.
const metadataGraphVersionSQL = `encode(sha256(convert_to(jsonb_build_array(
	(SELECT jsonb_agg(jsonb_build_array(b.xmin::text,b.provider_id,b.provider_release_id,b.method,b.decision_origin,b.binding_provider_key)
		ORDER BY b.provider_id) FROM provider_local_release b WHERE b.local_release_id=owner.id),
	(SELECT jsonb_agg(jsonb_build_array(pos.id,pos.track_id,pos.medium,pos.position,t.xmin::text,t.provider_id,
		t.binding_release_id,t.provider_track_id,t.method,t.decision_origin,t.binding_provider_key)
		ORDER BY pos.id,t.provider_id) FROM release_track pos
		LEFT JOIN provider_local_track t ON t.local_track_id=pos.track_id WHERE pos.release_id=owner.id),
	(SELECT jsonb_agg(jsonb_build_array(e.xmin::text,e,m.xmin::text,m) ORDER BY e.position_id,m.position_id)
		FROM metadata_edition e LEFT JOIN metadata_edition_track m ON m.decision_id=e.decision_id
		WHERE e.release_id=owner.id),
	(SELECT jsonb_agg(f ORDER BY f.position_id) FROM metadata_edition_fresh f
		JOIN release_track pos ON pos.id=f.position_id WHERE pos.release_id=owner.id)
	)::text,'UTF8')),'hex')`

// Keep positions without a link. Use the writer's exact predicate, including
// the binding release, even when two editions have the same provider key.
const metadataSourceTracksSQL = `SELECT pos.id,pos.track_id,pos.recording_id,pos.medium,pos.position,pos.displayed_number,track.title,
	pin.provider_release_id AS pinned,COALESCE(pin.xmin::text,'') AS pin_version,
	pin.decision_id AS pin_decision_id,c.code AS pin_code,pr.title AS pin_title,
	exception.provider_track_id AS pin_track_id,inherited.provider_track_id AS album_track_id,
	eligible.provider_release_id AS covered_id,eligible.provider_track_id
	FROM release_track pos JOIN local_track track ON track.id=pos.track_id
	LEFT JOIN metadata_edition pin ON pin.release_id=pos.release_id AND pin.position_id=pos.id AND pin.pinned
	LEFT JOIN provider c ON c.id=pin.provider_id
	LEFT JOIN provider_release pr ON pr.id=pin.provider_release_id
	LEFT JOIN metadata_edition_track exception ON exception.decision_id=pin.decision_id AND exception.position_id=pos.id
	LEFT JOIN metadata_edition album ON album.release_id=pos.release_id AND album.position_id IS NULL
	LEFT JOIN metadata_edition_track inherited ON inherited.decision_id=album.decision_id AND inherited.position_id=pos.id
	LEFT JOIN LATERAL (SELECT p.code,b.provider_release_id,(` + boundPositionTrackSQL + `) AS provider_track_id
		` + boundAlbumEditionsFromSQL + `) eligible ON eligible.provider_track_id IS NOT NULL
	WHERE pos.release_id=? ORDER BY pos.medium,pos.position,pos.id,eligible.code`

func (repository *SetupManagerRepository) ReadMetadataSource(ctx context.Context, releaseID uuid.UUID) (MetadataSource, error) {
	var result MetadataSource
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = readMetadataSource(ctx, tx, releaseID)
		return err
	})
	if err != nil {
		return MetadataSource{}, fmt.Errorf("read metadata source: %w", err)
	}
	return result, nil
}

func readMetadataSource(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (MetadataSource, error) {
	var snapshot metadataSourceSnapshot
	return snapshot.read(ctx, tx, releaseID)
}

type metadataSourceSnapshot struct {
	album    metadataEditionSnapshot
	policies []CatalogPolicy
	rows     []metadataSourceRow
}

func (snapshot *metadataSourceSnapshot) read(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (MetadataSource, error) {
	album := &snapshot.album
	if err := album.read(ctx, tx, releaseID, uuid.Nil); err != nil {
		return MetadataSource{}, err
	}
	policies, err := readCatalogPolicies(ctx, tx)
	if err != nil {
		return MetadataSource{}, err
	}
	var rows []metadataSourceRow
	if err := tx.NewRaw(metadataSourceTracksSQL, bun.Ident("pos.id"), releaseID, releaseID).Scan(ctx, &rows); err != nil {
		return MetadataSource{}, err
	}
	snapshot.policies, snapshot.rows = policies, rows
	token, err := metadataSourceToken(releaseID, *album, policies, rows)
	if err != nil {
		return MetadataSource{}, err
	}
	result := buildMetadataSource(*album, policies, rows)
	result.Token = token
	return result, nil
}

// Inputs are ordered by the reader. Include row versions to distinguish a
// renewed pin on the same edition, but ignore display text and search intervals.
func metadataSourceToken(releaseID uuid.UUID, album metadataEditionSnapshot, policies []CatalogPolicy, rows []metadataSourceRow) (string, error) {
	editions := make([]uuid.UUID, len(album.Editions))
	for i, edition := range album.Editions {
		editions[i] = edition.ProviderReleaseID
	}
	raw, err := json.Marshal(struct {
		ReleaseID    uuid.UUID
		Editions     []uuid.UUID
		Selected     *uuid.UUID
		Pinned       *uuid.UUID
		Admitted     bool
		AlbumVersion string
		DecisionID   uuid.UUID
		EdgeVersion  string
		Policies     []CatalogPolicy
		Tracks       []metadataSourceRow
	}{releaseID, editions, album.Selected, album.AlbumPin, album.Admitted, album.AlbumVersion, album.DecisionID, album.EdgeVersion, policies, rows})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func buildMetadataSource(settings metadataEditionSnapshot, policies []CatalogPolicy, rows []metadataSourceRow) MetadataSource {
	album := MetadataSourceSelection{
		Current: settings.Current, Pinned: settings.AlbumPin, Disabled: settings.Disabled,
		Choices: make([]MetadataSourceChoice, len(settings.Editions)),
	}
	for i, edition := range settings.Editions {
		album.Choices[i].Edition = edition
		if settings.Selected != nil && *settings.Selected == edition.ProviderReleaseID {
			album.Current = &album.Choices[i].Edition
		}
		for _, policy := range policies {
			if policy.Code == edition.Code {
				album.Choices[i].Saved = !policy.Enabled
			}
		}
	}

	tracks := make([]MetadataSourceTrack, 0, len(rows))
	for _, row := range rows {
		if len(tracks) == 0 || tracks[len(tracks)-1].ID != row.ID {
			tracks = append(tracks, newMetadataSourceTrack(album, row))
		}
		if row.CoveredID == nil {
			continue
		}
		track := &tracks[len(tracks)-1]
		for i := range track.Choices {
			if track.Choices[i].Edition.ProviderReleaseID == *row.CoveredID {
				track.Choices[i].Unavailable = false
				track.Choices[i].Covered = 1
				album.Choices[i].Covered++
			}
		}
	}
	return MetadataSource{Album: album, Tracks: tracks}
}

func newMetadataSourceTrack(album MetadataSourceSelection, row metadataSourceRow) MetadataSourceTrack {
	// Inheritance is independent of coverage. A pin can also outlive a track link.
	selection := MetadataSourceSelection{
		Current: album.Current, Pinned: row.Pinned, Disabled: album.Disabled,
		Choices: make([]MetadataSourceChoice, len(album.Choices)),
	}
	if row.Pinned != nil {
		selection.Current = &BoundMetadataEdition{Code: row.PinCode, ProviderReleaseID: *row.Pinned, Title: row.PinTitle}
		selection.Disabled = false
	}
	for i, choice := range album.Choices {
		selection.Choices[i] = MetadataSourceChoice{Edition: choice.Edition, Saved: choice.Saved, Unavailable: true}
		if row.Pinned != nil && *row.Pinned == choice.Edition.ProviderReleaseID {
			selection.Current = &selection.Choices[i].Edition
		}
	}
	return MetadataSourceTrack{
		ID: row.ID, Medium: row.Medium + 1, Position: row.Position + 1, DisplayedNumber: row.DisplayedNumber,
		Title: row.Title, MetadataSourceSelection: selection,
	}
}
