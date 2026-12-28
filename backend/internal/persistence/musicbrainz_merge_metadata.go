package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

type mergedMetadataRow struct {
	DecisionID        uuid.UUID
	ReleaseID         uuid.UUID
	ProviderReleaseID uuid.UUID
	Version           string
	Pairs             string
	Fresh             string
}

type mergedMetadataDecision struct {
	mergedMetadataRow
	mapped map[uuid.UUID]uuid.UUID
}

type mergedMetadataSnapshot []mergedMetadataRow

// Detached decisions can change without touching either live binding.
// Include both editions, even when the retiring edition has no owner.
func readMergedMetadata(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (mergedMetadataSnapshot, error) {
	if merge.Kind != "release" || merge.OldProviderEntityID == uuid.Nil {
		return nil, nil
	}
	var guarded bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_source_guard
		WHERE provider_id=? AND edition_id=?)`, merge.ProviderID, merge.OldProviderEntityID).Scan(ctx, &guarded); err != nil {
		return nil, err
	}
	if guarded {
		return nil, errMusicBrainzMergeStale
	}
	var rows mergedMetadataSnapshot
	err := tx.NewRaw(`SELECT decision_id,release_id,provider_release_id,d.xmin::text AS version,
		`+mergedPairsSQL+`::text AS pairs, `+mergedFreshSQL+`::text AS fresh
		FROM metadata_edition d WHERE provider_id=? AND provider_release_id IN (?,?) ORDER BY decision_id`,
		merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID).Scan(ctx, &rows)
	return rows, err
}

// Flush binding changes only after the release and all its tracks. A new
// detached owner must invalidate the plan, never expand an already held scope.
func (snapshot mergedMetadataSnapshot) flush(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) error {
	if merge.Kind != "release" || merge.OldProviderEntityID == uuid.Nil {
		return nil
	}
	scope := metadataEditionScope{Editions: []uuid.UUID{merge.OldProviderEntityID, merge.TargetProviderEntityID}}
	for _, owner := range []uuid.UUID{merge.OldOwnerID, merge.TargetOwnerID} {
		if owner != uuid.Nil {
			scope.Albums = append(scope.Albums, owner)
		}
	}
	for _, row := range snapshot {
		scope.Albums = append(scope.Albums, row.ReleaseID)
	}
	// Fence insertion checks album, edition and track FKs. A deleting
	// writer may already hold those rows and be waiting for this batch.
	if err := withMetadataCAS(ctx, tx, func() error {
		return merge.releaseBatch.flush(ctx, tx, scope)
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "metadata_edition_owner" {
			return errors.Join(errMusicBrainzMergeStale, err)
		}
		return err
	}
	current, err := readMergedMetadata(ctx, tx, merge)
	if err != nil {
		return err
	}
	if !slices.Equal(snapshot, current) {
		return errMusicBrainzMergeStale
	}
	return nil
}

// Prove saved tracks by their own native identity. Local coordinates and
// recordings may now describe a different live edition.
func planMergedMetadata(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext, snapshot mergedMetadataSnapshot) ([]mergedMetadataDecision, string, error) {
	if merge.Kind != "release" || merge.OldProviderEntityID == uuid.Nil {
		return nil, "", nil
	}
	ids := []uuid.UUID{merge.OldProviderEntityID, merge.TargetProviderEntityID}
	var decisions []mergedMetadataDecision
	for _, row := range snapshot {
		if row.ProviderReleaseID == merge.OldProviderEntityID {
			decisions = append(decisions, mergedMetadataDecision{mergedMetadataRow: row})
		}
	}
	owner := merge.OldOwnerID
	if len(decisions) != 0 {
		owner = decisions[0].ReleaseID
	}
	if owner == uuid.Nil {
		return nil, "", nil
	}
	var occupied bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition WHERE provider_id=? AND provider_release_id=? AND release_id<>?
		UNION ALL SELECT FROM provider_local_release WHERE provider_id=? AND provider_release_id=? AND local_release_id<>?
		UNION ALL SELECT FROM provider_local_track t JOIN release_track r ON r.track_id=t.local_track_id
			WHERE t.provider_id=? AND t.binding_release_id=? AND r.release_id<>?)`,
		merge.ProviderID, ids[1], owner, merge.ProviderID, ids[1], owner, merge.ProviderID, ids[1], owner).Scan(ctx, &occupied); err != nil {
		return nil, "", err
	}
	if occupied {
		return nil, "distinct_local_release_owners", nil
	}
	if len(decisions) == 0 {
		return nil, "", nil
	}
	old, err := readMusicBrainzReleaseMergeTracks(ctx, tx, merge.Graph, merge.ProviderSourceID, merge.ProviderID, ids[0], merge.OldMBID)
	if err != nil {
		return nil, "", err
	}
	target, err := readMusicBrainzReleaseMergeTracks(ctx, tx, merge.Graph, merge.ProviderSourceID, merge.ProviderID, ids[1], merge.TargetMBID)
	if err != nil {
		return nil, "", err
	}
	const unverified = "release_positions_unverified"
	if old == nil || target == nil {
		return nil, unverified, nil
	}
	equivalent := make(map[uuid.UUID]uuid.UUID)
	for slot, before := range old {
		after, ok := target[slot]
		if !ok || before.NativeKey != after.NativeKey {
			continue
		}
		if before.RecordingKey != after.RecordingKey {
			same, err := musicBrainzMergedRecordingKeysEqual(ctx, tx, merge.Graph, merge.ProviderID, before.RecordingKey, after.RecordingKey)
			if err != nil {
				return nil, "", err
			}
			if !same {
				continue
			}
		}
		equivalent[before.TrackID] = after.TrackID
	}
	for i := range decisions {
		d := &decisions[i]
		if err := json.Unmarshal([]byte(d.Pairs), &d.mapped); err != nil {
			return nil, "", err
		}
		for position, track := range d.mapped {
			id, ok := equivalent[track]
			if !ok {
				return nil, unverified, nil
			}
			d.mapped[position] = id
		}
	}
	return decisions, "", nil
}

// The accepted alias authorizes a detached update. Rebuild only proven
// pairs, including hidden album pairs. Gaps remain gaps.
func applyMergedMetadata(ctx context.Context, tx bun.Tx, decisions []mergedMetadataDecision, target uuid.UUID) error {
	type replacement struct {
		Pairs map[uuid.UUID]uuid.UUID `json:"pairs"`
		Fresh json.RawMessage         `json:"fresh"`
	}
	// Finish the decision CAS in observed UUID order before restoring any
	// dependent rows. Position order spans album and per-position decisions.
	replacements := make(map[uuid.UUID]replacement, len(decisions))
	for _, d := range decisions {
		next, err := replaceMetadataEditionAlias(ctx, tx, d.DecisionID, d.ProviderReleaseID, target, []byte(d.Pairs), []byte(d.Fresh))
		if errors.Is(err, sql.ErrNoRows) {
			return errMusicBrainzMergeStale
		}
		if err != nil {
			return err
		}
		replacements[next] = replacement{Pairs: d.mapped, Fresh: json.RawMessage(d.Fresh)}
	}
	data, err := json.Marshal(replacements)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_track
		(decision_id,release_id,provider_id,provider_release_id,scope_position_id,position_id,provider_track_id)
		SELECT d.decision_id,d.release_id,d.provider_id,d.provider_release_id,d.position_id,p.key::uuid,p.value::uuid
		FROM jsonb_each(?::jsonb) m JOIN metadata_edition d ON d.decision_id=m.key::uuid
		CROSS JOIN LATERAL jsonb_each_text(m.value->'pairs') p
		ORDER BY p.key::uuid,d.decision_id`, string(data)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO metadata_edition_fresh(position_id,decision_id)
		SELECT f.value::uuid,m.key::uuid FROM jsonb_each(?::jsonb) m
		CROSS JOIN LATERAL jsonb_array_elements_text(m.value->'fresh') f
		ORDER BY f.value::uuid,m.key::uuid`, string(data))
	return err
}
