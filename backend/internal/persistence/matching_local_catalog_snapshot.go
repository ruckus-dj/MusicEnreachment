package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// The approved shortlist is limited to ten releases. Selection hydration is
// deliberately targeted: callers may request only the small set they ranked,
// never the whole Local catalog.
const matchingLocalSelectionMaximumReleases = 10

// ErrMatchingLocalCatalogLocked reports transient contention with a catalog
// writer. Retry the evidence fence instead of treating its evidence as stale.
var ErrMatchingLocalCatalogLocked = errors.New("matching local catalog evidence is locked")

// MatchingLocalSelectionHeader is the cheap first-read shape of one Local
// release. It contains no recording hydration: PositionCount is the number of
// present release positions, not a tracklist.
type MatchingLocalSelectionHeader struct {
	ProviderID     uuid.UUID                         `json:"provider_id"`
	ReleaseID      uuid.UUID                         `json:"release_id"`
	ProviderKey    string                            `json:"provider_key"`
	Title          string                            `json:"title"`
	Credits        []catalogdb.MatchingReleaseCredit `json:"credits"`
	ReleaseDate    string                            `json:"release_date,omitempty"`
	Disambiguation string                            `json:"disambiguation,omitempty"`
	CatalogNumbers []string                          `json:"catalog_numbers"`
	PositionCount  int                               `json:"position_count"`
}

// MatchingLocalSelectionCatalog is a consistent header-only read of the Local
// catalog. Digest covers the complete header evidence set for later apply
// validation.
type MatchingLocalSelectionCatalog struct {
	Headers []MatchingLocalSelectionHeader `json:"headers"`
	Digest  string                         `json:"digest"`
}

// MatchingLocalSelectionSnapshot is the normalized two-stage matching view of
// explicitly selected Local releases. Releases use zero-based medium/position
// ordinals, matching catalogdb.MatchingRelease.
type MatchingLocalSelectionSnapshot struct {
	Releases []catalogdb.MatchingRelease `json:"releases"`
	Digest   string                      `json:"digest"`
}

// MatchingLocalSelection is the evidence from one catalog snapshot.
type MatchingLocalSelection struct {
	HeaderDigest string
	Layouts      MatchingLocalSelectionSnapshot
}

// MatchingLocalCatalogRepository is a narrow read-only Local selection adapter.
// It never writes, enqueues work, or reads source tags.
type MatchingLocalCatalogRepository struct{ db *bun.DB }

// NewMatchingLocalCatalogRepository returns a read-only Local selection adapter.
func NewMatchingLocalCatalogRepository(db *bun.DB) *MatchingLocalCatalogRepository {
	return &MatchingLocalCatalogRepository{db: db}
}

type matchingLocalSelectionHeaderRow struct {
	ID            uuid.UUID `bun:"id"`
	ProviderID    uuid.UUID `bun:"provider_id"`
	ProviderKey   string    `bun:"provider_key"`
	Title         string    `bun:"title"`
	Metadata      string    `bun:"metadata"`
	PositionCount int       `bun:"position_count"`
}

type matchingLocalSelectionCreditRow struct {
	ReleaseID      uuid.UUID `bun:"release_id"`
	Position       int       `bun:"position"`
	ArtistKey      string    `bun:"artist_key"`
	Name           string    `bun:"name"`
	NameJoinPhrase string    `bun:"name_join_phrase"`
}

// ReadMatchingLocalSelection reads the headers and hydrates only the shortlist
// from the same read-only snapshot. selectReleases must do in-memory ranking only.
func (repository *MatchingLocalCatalogRepository) ReadMatchingLocalSelection(
	ctx context.Context,
	selectReleases func([]MatchingLocalSelectionHeader) ([]uuid.UUID, error),
) (MatchingLocalSelection, error) {
	if repository == nil || repository.db == nil || selectReleases == nil {
		return MatchingLocalSelection{}, errors.New("matching local catalog snapshot is unavailable")
	}
	var result MatchingLocalSelection
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		catalog, err := readMatchingLocalSelectionHeadersTx(ctx, tx)
		if err != nil {
			return err
		}
		releaseIDs, err := selectReleases(catalog.Headers)
		if err != nil {
			return err
		}
		result.HeaderDigest = catalog.Digest
		if len(catalog.Headers) == 0 && len(releaseIDs) == 0 {
			return nil
		}
		ids, err := matchingLocalSelectionIDs(releaseIDs)
		if err != nil {
			return err
		}
		result.Layouts, err = readMatchingLocalSelectionSnapshotTx(ctx, tx, ids)
		return err
	})
	if err != nil {
		return MatchingLocalSelection{}, err
	}
	return result, nil
}

func readMatchingLocalSelectionHeadersTx(ctx context.Context, tx bun.Tx) (MatchingLocalSelectionCatalog, error) {
	rows := make([]matchingLocalSelectionHeaderRow, 0)
	if err := tx.NewRaw(`SELECT r.id, r.provider_id, r.provider_key, r.title, r.metadata::text AS metadata,
		(SELECT count(*) FROM provider_release_track t
			WHERE t.provider_id=r.provider_id AND t.release_id=r.id AND t.present) AS position_count
		FROM provider_release r
		WHERE r.provider_id=?
		ORDER BY r.id`, localProviderID).Scan(ctx, &rows); err != nil {
		return MatchingLocalSelectionCatalog{}, fmt.Errorf("list matching local selection headers: %w", err)
	}
	credits := make([]matchingLocalSelectionCreditRow, 0)
	if len(rows) != 0 {
		if err := tx.NewRaw(`SELECT c.release_id, c.position, a.provider_key AS artist_key,
			COALESCE(NULLIF(c.credit_name,''), NULLIF(a.name,''), '') AS name,
			c.name_join_phrase
			FROM provider_release_artist_credit c
			JOIN provider_artist a ON a.id=c.artist_id
			WHERE c.provider_id=? AND c.present
			ORDER BY c.release_id, c.position`, localProviderID).Scan(ctx, &credits); err != nil {
			return MatchingLocalSelectionCatalog{}, fmt.Errorf("list matching local selection credits: %w", err)
		}
	}
	creditsByRelease := make(map[uuid.UUID][]catalogdb.MatchingReleaseCredit, len(rows))
	for _, row := range credits {
		creditsByRelease[row.ReleaseID] = append(creditsByRelease[row.ReleaseID], catalogdb.MatchingReleaseCredit{
			Position:          row.Position,
			ArtistProviderKey: row.ArtistKey,
			Name:              row.Name,
			NameJoinPhrase:    row.NameJoinPhrase,
		})
	}
	headers := make([]MatchingLocalSelectionHeader, 0, len(rows))
	for _, row := range rows {
		if row.ProviderKey == "" {
			return MatchingLocalSelectionCatalog{}, fmt.Errorf("list matching local selection headers: release %s has no provider key", row.ID)
		}
		releaseDate, catalogNumbers, disambiguation, err := matchingLocalSelectionEdition(row.Metadata)
		if err != nil {
			return MatchingLocalSelectionCatalog{}, fmt.Errorf("list matching local selection headers: %w", err)
		}
		headerCredits := creditsByRelease[row.ID]
		if headerCredits == nil {
			headerCredits = []catalogdb.MatchingReleaseCredit{}
		}
		headers = append(headers, MatchingLocalSelectionHeader{
			ProviderID:     row.ProviderID,
			ReleaseID:      row.ID,
			ProviderKey:    row.ProviderKey,
			Title:          row.Title,
			Credits:        headerCredits,
			ReleaseDate:    releaseDate,
			Disambiguation: disambiguation,
			CatalogNumbers: catalogNumbers,
			PositionCount:  row.PositionCount,
		})
	}
	sort.Slice(headers, func(i, j int) bool {
		return headers[i].ReleaseID.String() < headers[j].ReleaseID.String()
	})
	digest, err := matchingLocalSelectionDigest(headers)
	if err != nil {
		return MatchingLocalSelectionCatalog{}, fmt.Errorf("digest matching local selection headers: %w", err)
	}
	return MatchingLocalSelectionCatalog{Headers: headers, Digest: digest}, nil
}

func readMatchingLocalSelectionSnapshotTx(ctx context.Context, tx bun.Tx, ids []uuid.UUID) (MatchingLocalSelectionSnapshot, error) {
	graph, err := loadMatchingProviderReleases(ctx, tx, ids, false)
	if err != nil {
		return MatchingLocalSelectionSnapshot{}, fmt.Errorf("hydrate matching local selection: %w", err)
	}
	localReleases := make([]MatchingLocalRelease, 0, len(ids))
	releases := make([]catalogdb.MatchingRelease, 0, len(ids))
	for _, id := range ids {
		local := graph.releases[id]
		if local == nil {
			return MatchingLocalSelectionSnapshot{}, fmt.Errorf("hydrate matching local selection: release %s is unavailable", id)
		}
		if graph.releaseKeys[id] == "" {
			return MatchingLocalSelectionSnapshot{}, fmt.Errorf("hydrate matching local selection: release %s has no provider key", id)
		}
		for _, credit := range local.Artists {
			if credit.ProviderArtistID == uuid.Nil {
				return MatchingLocalSelectionSnapshot{}, errors.New("matching local selection related identity is invalid")
			}
		}
		for _, track := range local.Tracks {
			if track.RecordingID == uuid.Nil {
				return MatchingLocalSelectionSnapshot{}, errors.New("matching local selection related identity is invalid")
			}
		}
		localReleases = append(localReleases, *local)
		release, err := matchingLocalSelectionLayout(*local, graph.releaseKeys[id], graph.artistKeys, graph.recordingKeys)
		if err != nil {
			return MatchingLocalSelectionSnapshot{}, fmt.Errorf("hydrate matching local selection: %w", err)
		}
		releases = append(releases, release)
	}
	sort.Slice(releases, func(i, j int) bool {
		return releases[i].ProviderKey < releases[j].ProviderKey
	})
	// The normalized scorer view reduces recording credits to display text.
	// Bind the underlying identities as well: changing to a different artist
	// with the same name changes materialization even if the score is identical.
	digest, err := matchingLocalSelectionDigest(struct {
		Layouts []catalogdb.MatchingRelease
		Graph   []MatchingLocalRelease
	}{releases, localReleases})
	if err != nil {
		return MatchingLocalSelectionSnapshot{}, fmt.Errorf("digest matching local selection layouts: %w", err)
	}
	return MatchingLocalSelectionSnapshot{Releases: releases, Digest: digest}, nil
}

// ValidateMatchingLocalLayoutEvidenceTx re-reads the complete Local header set
// and the explicitly shortlisted release layouts inside the caller's apply
// transaction. Header evidence covers every Local release, including a release
// that appeared after the decision (a phantom candidate). Layout evidence
// covers only the requested shortlist. Either digest changing means the frozen
// decision is stale and ErrIncomingMatchConflict is returned.
//
// The caller must use READ COMMITTED and take its output/source gates and any
// necessary provider_source row locks before calling. The additional catalog
// locks are acquired without waiting: refresh owns its source before graph writes.
// Contention acquiring the catalog fence is a transaction error, not stale
// evidence; retry the whole transaction. No pooled reads or network I/O belong
// under the fence.
//
// An empty releaseIDs selection is the stage caller's proved negative for an
// empty Local catalog: expectedLayoutDigest must be empty, no hydration is
// performed, and the locked header read must still be empty.
func ValidateMatchingLocalLayoutEvidenceTx(ctx context.Context, tx bun.Tx, expectedHeaderDigest string, releaseIDs []uuid.UUID, expectedLayoutDigest string) error {
	if err := requireMatchingLayoutEvidenceReadCommitted(ctx, tx); err != nil {
		return err
	}
	if expectedHeaderDigest == "" {
		return errors.New("matching local header evidence digest is required")
	}
	emptySelection := len(releaseIDs) == 0
	if emptySelection {
		if expectedLayoutDigest != "" {
			return errors.New("matching local layout evidence digest requires selected releases")
		}
	} else if expectedLayoutDigest == "" {
		return errors.New("matching local layout evidence digest is required")
	}
	var ids []uuid.UUID
	if !emptySelection {
		var err error
		ids, err = matchingLocalSelectionIDs(releaseIDs)
		if err != nil {
			return err
		}
	}
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, ids, true); err != nil {
		return err
	}
	catalog, err := readMatchingLocalSelectionHeadersTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("validate matching local layout evidence: %w", err)
	}
	if catalog.Digest != expectedHeaderDigest {
		return fmt.Errorf("validate matching local layout evidence: local header evidence changed: %w", ErrIncomingMatchConflict)
	}
	if emptySelection {
		if len(catalog.Headers) != 0 {
			return fmt.Errorf("validate matching local layout evidence: local catalog is not empty: %w", ErrIncomingMatchConflict)
		}
		return nil
	}
	snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, ids)
	if err != nil {
		return fmt.Errorf("validate matching local layout evidence: %w", err)
	}
	if snapshot.Digest != expectedLayoutDigest {
		return fmt.Errorf("validate matching local layout evidence: shortlisted layout evidence changed: %w", ErrIncomingMatchConflict)
	}
	return nil
}

func lockMatchingLocalCatalogEvidenceTx(ctx context.Context, tx bun.Tx, ids []uuid.UUID, allHeaders bool) error {
	lock := func(label, query string, args ...any) error {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return mapMatchingLocalCatalogLockError(fmt.Errorf("lock matching local catalog evidence: guard %s: %w", label, err))
		}
		return nil
	}

	// Preserve negative header evidence as well: release inserts take a foreign
	// key lock on the Local provider, and new edges take one on their release.
	releaseScope, edgeScope, args := "", "", []any{localProviderID}
	if allHeaders {
		if err := lock("local provider", `SELECT id FROM provider WHERE id=? FOR UPDATE NOWAIT`, localProviderID); err != nil {
			return err
		}
	} else {
		if len(ids) == 0 {
			return errors.New("matching local catalog scope requires selected releases")
		}
		releaseScope, edgeScope = " AND id IN (?)", " AND release_id IN (?)"
		args = append(args, bun.List(ids))
	}
	if err := lock("local releases", `SELECT id FROM provider_release WHERE provider_id=?`+releaseScope+
		` ORDER BY id FOR UPDATE NOWAIT`, args...); err != nil {
		return err
	}
	// The separate statements see any inserts committed before their parent
	// lock. Lock even absent edges: an existing inactive row can become present.
	if err := lock("local release credits", `SELECT release_id FROM provider_release_artist_credit
		WHERE provider_id=?`+edgeScope+` ORDER BY release_id,position FOR SHARE NOWAIT`, args...); err != nil {
		return err
	}
	if err := lock("local release tracks", `SELECT id FROM provider_release_track
		WHERE provider_id=?`+edgeScope+` ORDER BY id FOR SHARE NOWAIT`, args...); err != nil {
		return err
	}
	if err := lock("header artists", `SELECT a.id FROM provider_artist a WHERE EXISTS (
		SELECT 1 FROM provider_release_artist_credit c WHERE c.provider_id=? AND c.present AND c.artist_id=a.id`+edgeScope+`
	) ORDER BY a.id FOR SHARE NOWAIT`, args...); err != nil || len(ids) == 0 {
		return err
	}

	if err := lock("shortlisted recordings", `SELECT r.id FROM provider_recording r WHERE EXISTS (
		SELECT 1 FROM provider_release_track t WHERE t.provider_id=? AND t.release_id IN (?) AND t.present AND t.recording_id=r.id
	) ORDER BY r.id FOR SHARE NOWAIT`, localProviderID, bun.List(ids)); err != nil {
		return err
	}
	// Recording projections select across sources; prevent a new source from
	// becoming a better witness. Recording rows and track edges are now stable.
	const shortlistedRecordingProviders = `SELECT r.provider_id FROM provider_recording r
		JOIN provider_release_track t ON t.recording_id=r.id
		WHERE t.provider_id=? AND t.release_id IN (?) AND t.present`
	var membershipLocks []bool
	if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(hashtext(?),hashtext(providers.provider_id::text))
		FROM (`+shortlistedRecordingProviders+` GROUP BY r.provider_id) providers ORDER BY providers.provider_id`,
		"provider-projection-membership", localProviderID, bun.List(ids)).Scan(ctx, &membershipLocks); err != nil {
		return fmt.Errorf("lock matching local provider projection membership: %w", err)
	}
	for _, locked := range membershipLocks {
		if !locked {
			return ErrMatchingLocalCatalogLocked
		}
	}
	if err := lock("shortlisted recording sources", `SELECT id FROM provider_source
		WHERE provider_id IN (`+shortlistedRecordingProviders+`) ORDER BY id FOR SHARE NOWAIT`, localProviderID, bun.List(ids)); err != nil {
		return err
	}

	// Release credit names can come from any release/recording in the configured
	// MusicBrainz source, not only from projections already mentioning the artist.
	var creditProviders []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT p.id FROM provider_release_artist_credit c JOIN provider_artist a ON a.id=c.artist_id
		JOIN provider p ON p.id=a.provider_id WHERE c.provider_id=? AND c.release_id IN (?) AND c.present AND p.code='musicbrainz'
		ORDER BY p.id`, localProviderID, bun.List(ids)).Scan(ctx, &creditProviders); err != nil {
		return fmt.Errorf("read shortlisted MusicBrainz credits: %w", err)
	}
	if len(creditProviders) != 0 {
		var locked bool
		if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config").Scan(ctx, &locked); err != nil {
			return fmt.Errorf("lock shortlisted MusicBrainz configuration: %w", err)
		}
		if !locked {
			return ErrMatchingLocalCatalogLocked
		}
		if err := tryLockProviderProjectionMembership(ctx, tx, creditProviders[0]); err != nil {
			return err
		}
		source, found, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		if found {
			if err := lock("shortlisted MusicBrainz credit source", `SELECT id FROM provider_source
				WHERE id=? FOR SHARE NOWAIT`, source.ID); err != nil {
				return err
			}
		}
	}

	// Credits in Local recording metadata may name a cross-provider
	// artist. Accepted recording projections' artist writes use the source locks
	// above; unlike projected credits, these metadata credits need row locks.
	return lock("shortlisted recording credit artists", `SELECT a.id FROM provider_artist a WHERE a.id IN (
		SELECT (c.credit->>'artist_id')::uuid FROM provider_release_track t JOIN provider_recording r ON r.id=t.recording_id
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(r.metadata->'credits')='array'
			THEN r.metadata->'credits' ELSE '[]'::jsonb END) AS c(credit)
		WHERE t.provider_id=? AND r.provider_id=t.provider_id AND t.release_id IN (?) AND t.present AND c.credit->>'artist_id' IS NOT NULL
	) ORDER BY a.id FOR SHARE NOWAIT`, localProviderID, bun.List(ids))
}

// Runtime source registration participates in this provider-specific fence.
// Unlike locking the provider FK parent, it does not also block unrelated
// provider catalog inserts during a selected-release proof.
func lockProviderProjectionMembership(ctx context.Context, tx bun.Tx, providerID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?),hashtext(?))`,
		"provider-projection-membership", providerID.String()); err != nil {
		return fmt.Errorf("lock provider projection membership: %w", err)
	}
	return nil
}

func tryLockProviderProjectionMembership(ctx context.Context, tx bun.Tx, providerID uuid.UUID) error {
	var locked bool
	if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(hashtext(?),hashtext(?))`,
		"provider-projection-membership", providerID.String()).Scan(ctx, &locked); err != nil {
		return fmt.Errorf("lock matching local provider projection membership: %w", err)
	}
	if !locked {
		return ErrMatchingLocalCatalogLocked
	}
	return nil
}

func mapMatchingLocalCatalogLockError(err error) error {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && postgresError.Code == "55P03" { // lock_not_available
		return errors.Join(ErrMatchingLocalCatalogLocked, err)
	}
	return err
}

func matchingLocalSelectionIDs(values []uuid.UUID) ([]uuid.UUID, error) {
	if len(values) == 0 || len(values) > matchingLocalSelectionMaximumReleases {
		return nil, fmt.Errorf("matching local selection requires between 1 and %d release ids", matchingLocalSelectionMaximumReleases)
	}
	seen := make(map[uuid.UUID]struct{}, len(values))
	ids := make([]uuid.UUID, 0, len(values))
	for _, value := range values {
		if value == uuid.Nil {
			return nil, errors.New("matching local selection release id is invalid")
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, errors.New("matching local selection release ids must be unique")
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids, nil
}

// matchingLocalSelectionLayout normalizes the existing Local release graph for
// two-stage matching. The provider-track identity is preserved, positions are
// converted to the zero-based ordinals used by catalogdb.MatchingRelease, and a track
// title/duration override falls back to the recording value.
func matchingLocalSelectionLayout(local MatchingLocalRelease, providerKey string, artistKeys, recordingKeys map[uuid.UUID]string) (catalogdb.MatchingRelease, error) {
	if local.ID == uuid.Nil || providerKey == "" {
		return catalogdb.MatchingRelease{}, errors.New("matching local selection release identity is invalid")
	}
	release := catalogdb.MatchingRelease{
		ID: local.ID, CatalogID: localProviderID,
		ProviderKey:   providerKey,
		Name:          local.Title,
		Fields:        json.RawMessage(`{}`),
		FieldEvidence: map[string]catalogdb.FieldEvidence{},
		RawSource:     json.RawMessage(`{}`),
		Complete:      true,
		Credits:       make([]catalogdb.MatchingReleaseCredit, 0, len(local.Artists)),
		Tracks:        make([]catalogdb.MatchingReleaseTrack, 0, len(local.Tracks)),
	}
	for _, credit := range local.Artists {
		artistKey := artistKeys[credit.ProviderArtistID]
		if artistKey == "" {
			return catalogdb.MatchingRelease{}, fmt.Errorf("release credit artist %s is unavailable", credit.ProviderArtistID)
		}
		name := credit.Name
		if name == "" {
			name = credit.ArtistName
		}
		release.Credits = append(release.Credits, catalogdb.MatchingReleaseCredit{
			Position:          credit.Position,
			ArtistProviderKey: artistKey,
			Artist:            &catalogdb.ArtistRow{RowID: credit.ProviderArtistID, ArtistName: credit.ArtistName, Catalog: domain.CatalogKey{ProviderID: credit.ProviderID, Key: artistKey}},
			Name:              name,
			NameJoinPhrase:    credit.JoinPhrase,
		})
	}
	for _, track := range local.Tracks {
		if track.ProviderTrackID == uuid.Nil || track.Medium < 1 || track.Position < 1 {
			return catalogdb.MatchingRelease{}, errors.New("matching local selection release layout is invalid")
		}
		recordingKey := recordingKeys[track.RecordingID]
		if recordingKey == "" {
			return catalogdb.MatchingRelease{}, fmt.Errorf("release recording %s is unavailable", track.RecordingID)
		}
		duration := track.DurationOverrideMS
		if duration == nil {
			duration = track.RecordingDurationMS
		}
		// Keep the signed projection display-only, but preserve full credits
		// for the in-memory recording even across catalog boundaries.
		credits := make([]domain.ArtistCredit, 0, len(track.creditParts))
		artists := make([]string, 0, len(track.creditParts))
		for _, credit := range track.creditParts {
			part := domain.ArtistCredit{Name: credit.Name, JoinPhrase: credit.JoinPhrase, EmbeddedName: credit.ArtistName}
			if credit.ProviderArtistID != uuid.Nil {
				part.Artist = catalogdb.ArtistRow{RowID: credit.ProviderArtistID, ArtistName: credit.ArtistName, Catalog: domain.CatalogKey{ProviderID: credit.ProviderID, Key: credit.ArtistKey}}
			}
			credits = append(credits, part)
			if name := part.DisplayName(); name != "" {
				artists = append(artists, name)
			}
		}
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: track.ProviderTrackID,
			Local: &catalogdb.LocalTrackFacts{
				ID: track.RecordingID, ProviderID: track.RecordingProviderID, Credits: credits,
				Title: track.RecordingTitle, DurationMS: track.RecordingDurationMS,
				TitleOverride: track.TitleOverride, DurationOverrideMS: track.DurationOverrideMS,
			},
			Medium:               track.Medium - 1,
			Position:             track.Position - 1,
			DisplayedNumber:      track.DisplayedNumber,
			RecordingProviderKey: recordingKey,
			RecordingTitle:       track.Title,
			RecordingArtists:     artists,
			RecordingLengthMS:    duration,
			ReleaseLengthMS:      duration,
		})
	}
	return release, nil
}

func matchingLocalSelectionEdition(raw string) (string, []string, string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", []string{}, "", nil
	}
	var metadata struct {
		Edition LocalProviderEdition `json:"edition"`
	}
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return "", nil, "", fmt.Errorf("decode local release metadata: %w", err)
	}
	edition := metadata.Edition
	catalogNumbers := []string{}
	if catalogNumber := strings.TrimSpace(edition.CatalogNumber); catalogNumber != "" {
		catalogNumbers = append(catalogNumbers, catalogNumber)
	}
	return strings.TrimSpace(edition.ReleaseDate), catalogNumbers, strings.TrimSpace(edition.Disambiguation), nil
}

func matchingLocalSelectionDigest(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
