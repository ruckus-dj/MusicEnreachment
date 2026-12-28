package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var ErrMatchingLocalCreateInvalid = errors.New("invalid Local release draft")

// MatchingLocalCreateIntent contains resolved draft values in display order.
// FileMemberID moves with its track, independently of the original file order.
type MatchingLocalCreateIntent struct {
	ExpectedGroupRevision     string                           `json:"expected_group_revision"`
	ExpectedAuthorityRevision int64                            `json:"expected_authority_revision"`
	Title                     string                           `json:"title"`
	ReleaseGroupTitle         string                           `json:"release_group_title"`
	Artist                    string                           `json:"artist"`
	PrimaryType               *string                          `json:"release_group_primary_type"`
	SecondaryTypes            []string                         `json:"release_group_secondary_types"`
	Language                  *string                          `json:"language"`
	Script                    *string                          `json:"script"`
	Genres                    []librarymetadata.GenreReference `json:"genres"`
	Edition                   LocalProviderEdition             `json:"edition"`
	Tracks                    []MatchingLocalCreateTrack       `json:"tracks"`
}

type MatchingLocalCreateTrack struct {
	FileMemberID domain.MediaVariantID `json:"file_member_id"`
	Title        string                `json:"title"`
	DurationMS   *int64                `json:"duration_ms"`
	Artists      []string              `json:"artists"`
}

type MatchingLocalCreator struct {
	Matching *IncomingMatchCandidateRepository
	Catalog  *LocalProviderRepository
}

func (c MatchingLocalCreator) CreateMatchingLocalRelease(
	ctx context.Context, groupID uuid.UUID, draft MatchingLocalCreateIntent, requestID uuid.UUID,
) (MatchingLocalPreview, error) {
	if c.Matching == nil || c.Catalog == nil || c.Catalog.editable == nil {
		return MatchingLocalPreview{}, errors.New("incomplete Local release creation command")
	}
	if groupID == uuid.Nil || requestID == uuid.Nil {
		return MatchingLocalPreview{}, ErrMatchingLocalCreateInvalid
	}
	hash, err := matchingLocalSelectionDigest(struct {
		Command string
		Group   uuid.UUID
		Draft   MatchingLocalCreateIntent
	}{"create-local-release", groupID, draft})
	if err != nil {
		return MatchingLocalPreview{}, err
	}
	prepare := func(ctx context.Context, tx bun.Tx) (MatchingLocalPreview, error) {
		intent, err := c.Catalog.saveMatchingLocalDraft(ctx, tx, draft)
		if err != nil {
			return MatchingLocalPreview{}, err
		}
		preview, err := previewMatchingLocalTx(ctx, tx, groupID, intent, true)
		if err != nil {
			return MatchingLocalPreview{}, err
		}
		if preview.LocalReleaseID != nil || len(preview.OmittedFileMemberIDs) != 0 || len(preview.Sources) != len(draft.Tracks) {
			return MatchingLocalPreview{}, ErrIncomingMatchConflict
		}
		return preview, guardLocalCreationAlbums(ctx, tx, preview)
	}
	afterManual := func(ctx context.Context, tx bun.Tx, localID, providerReleaseID uuid.UUID) error {
		if err := pinMetadataEdition(ctx, tx, localID, uuid.Nil, providerReleaseID); err != nil {
			return err
		}
		return requestLocalEditionMatchingTx(ctx, tx, providerReleaseID, groupID)
	}
	result, err := c.Matching.confirmMatchingLocal(ctx, groupID, requestID, hash, prepare, afterManual)
	if err != nil {
		return MatchingLocalPreview{}, err
	}
	return result, nil
}

func (r *LocalProviderRepository) saveMatchingLocalDraft(ctx context.Context, tx bun.Tx, draft MatchingLocalCreateIntent) (MatchingLocalIntent, error) {
	intent := MatchingLocalIntent{
		ExpectedGroupRevision:     draft.ExpectedGroupRevision,
		ExpectedAuthorityRevision: draft.ExpectedAuthorityRevision,
	}
	title, artist := strings.TrimSpace(draft.Title), strings.TrimSpace(draft.Artist)
	edition := draft.Edition
	edition.ReleaseDate = strings.TrimSpace(edition.ReleaseDate)
	edition.Country = strings.TrimSpace(edition.Country)
	edition.Label = strings.TrimSpace(edition.Label)
	edition.CatalogNumber = strings.TrimSpace(edition.CatalogNumber)
	edition.Disambiguation = strings.TrimSpace(edition.Disambiguation)
	edition.Format = strings.TrimSpace(edition.Format)
	if title == "" || artist == "" || len(draft.Tracks) == 0 || strings.TrimSpace(draft.ExpectedGroupRevision) == "" ||
		draft.ExpectedAuthorityRevision < 0 || edition.ReleaseDate != "" && !librarymetadata.ValidPartialDate(edition.ReleaseDate) {
		return intent, ErrMatchingLocalCreateInvalid
	}
	artists := map[string]uuid.UUID{artist: uuid.Nil}
	seen := make(map[domain.MediaVariantID]bool)
	for _, track := range draft.Tracks {
		if seen[track.FileMemberID] {
			return intent, ErrIncomingMatchConflict
		}
		seen[track.FileMemberID] = true
		if strings.TrimSpace(track.Title) == "" || track.DurationMS != nil && *track.DurationMS < 0 {
			return intent, ErrMatchingLocalCreateInvalid
		}
		for _, value := range track.Artists {
			name := strings.TrimSpace(value)
			if name == "" {
				return intent, ErrMatchingLocalCreateInvalid
			}
			artists[name] = uuid.Nil
		}
	}
	// Resolve names only after the receipt lookup. A replay uses the original draft.
	genres := make([]librarymetadata.GenreReference, len(draft.Genres))
	if len(genres) > 0 {
		available, err := readGenreCatalogItems(ctx, tx)
		if err != nil {
			return intent, err
		}
		byID := make(map[string]librarymetadata.GenreReference, len(available))
		for _, genre := range available {
			byID[strings.ToLower(genre.ID)] = genre
		}
		for i, requested := range draft.Genres {
			genre, ok := byID[strings.ToLower(requested.ID)]
			if !ok {
				return intent, ErrMatchingLocalCreateInvalid
			}
			genres[i] = genre
		}
	}
	encodedGenres, err := json.Marshal(genres)
	if err != nil {
		return intent, err
	}
	// Names identify artists only within this draft, never across catalog entries.
	for name := range artists {
		id, err := r.save(ctx, tx, LocalProviderItem{Kind: "artist", Name: name, Genres: json.RawMessage("[]")}, true)
		if err != nil {
			return intent, err
		}
		artists[name] = id
	}
	credits := func(names []string) []catalogdb.Credit {
		result := make([]catalogdb.Credit, len(names))
		for i, value := range names {
			name := strings.TrimSpace(value)
			result[i] = catalogdb.Credit{ArtistID: artists[name], Name: name}
			if i+1 < len(names) {
				result[i].JoinPhrase = ", "
			}
		}
		return result
	}
	release := LocalProviderItem{
		Kind: "release", Title: title, ReleaseGroupTitle: strings.TrimSpace(draft.ReleaseGroupTitle),
		Credits: credits([]string{artist}), Edition: &edition, Genres: encodedGenres,
		PrimaryType: draft.PrimaryType, SecondaryTypes: draft.SecondaryTypes,
		Language: draft.Language, Script: draft.Script,
	}
	if release.SecondaryTypes == nil {
		release.SecondaryTypes = []string{}
	}
	if release.ReleaseGroupTitle == "" {
		release.ReleaseGroupTitle = title
	}
	for _, track := range draft.Tracks {
		trackTitle := strings.TrimSpace(track.Title)
		recording, err := r.save(ctx, tx, LocalProviderItem{
			Kind: "recording", Title: trackTitle, DurationMS: track.DurationMS,
			Credits: credits(track.Artists), Genres: json.RawMessage("[]"),
		}, true)
		if err != nil {
			return intent, err
		}
		id := uuid.New()
		release.Tracks = append(release.Tracks, LocalProviderTrack{
			ID: id, RecordingID: recording, TitleOverride: &trackTitle, DurationOverrideMS: track.DurationMS,
		})
		intent.Assignments = append(intent.Assignments, MatchingLocalAssignment{FileMemberID: track.FileMemberID, ProviderTrackID: id})
	}
	id, err := r.save(ctx, tx, release, true)
	intent.ProviderReleaseID = id
	return intent, err
}

// Include dormant links and CURRENT audio whose original link was removed.
// Publication of any sibling position protects the entire incumbent album.
func guardLocalCreationAlbums(ctx context.Context, tx bun.Tx, preview MatchingLocalPreview) error {
	var variants []domain.MediaVariantID
	seen := make(map[domain.MediaVariantID]bool)
	for _, source := range preview.Sources {
		for _, id := range source.MediaIDs {
			if seen[id] {
				return ErrIncomingMatchConflict
			}
			seen[id] = true
			variants = append(variants, id)
		}
	}
	var albums []uuid.UUID
	if err := tx.NewRaw(`WITH sources AS (
		SELECT unnest(ARRAY[?]::bytea[]) AS media_variant_id
	)
	SELECT r.release_id FROM release_track r JOIN track_source s ON s.track_id=r.track_id
		JOIN sources ON sources.media_variant_id=s.media_variant_id
	UNION
	SELECT r.release_id FROM release_track r JOIN track_publication p ON p.position_id=r.id
		JOIN sources ON sources.media_variant_id=p.source_sha256
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
	ORDER BY release_id`, bun.List(variants)).Scan(ctx, &albums); err != nil {
		return err
	}
	if len(albums) != 0 {
		if err := lockMatchingAlbumRows(ctx, tx, albums); err != nil {
			return err
		}
		if err := rejectPublishedAlbums(ctx, tx, albums); err != nil {
			return err
		}
	}
	for _, source := range preview.Sources {
		if len(source.CurrentLocalTrackIDs) != 0 {
			return ErrIncomingMatchConflict
		}
	}
	return nil
}
