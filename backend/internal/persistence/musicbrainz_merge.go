package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

// musicBrainzMerge is a captured observation and exact accepted target witness.
type musicBrainzMerge struct {
	Source                   ProviderSource
	Kind                     string
	OldMBID                  string
	TargetMBID               string
	IssueFetchOrder          int64
	TargetContentRevision    int64
	TargetAcceptedGeneration int64
	TargetPayloadSHA256      []byte
	FreshAfter               time.Time
}

type musicBrainzMergeContext struct {
	Graph                  *musicBrainzGraphCapture
	ProviderSourceID       uuid.UUID
	ProviderID             uuid.UUID
	ConfigurationIdentity  string
	Kind                   string
	OldMBID                string
	TargetMBID             string
	OldProviderEntityID    uuid.UUID
	TargetProviderEntityID uuid.UUID
	OldOwnerID             uuid.UUID
	TargetOwnerID          uuid.UUID
	oldRecordingVersion    string
	targetRecordingVersion string
	releaseBatch           *metadataEdgeBatch
}

type musicBrainzMergeMove func(context.Context, bun.Tx, musicBrainzMergeContext) (string, error)

const musicBrainzMergeWitness = `EXISTS (
	SELECT 1 FROM provider_source_entity e
	JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=e.provider_id
		AND c.cache_key=? || '-lookup:' || e.provider_key
	WHERE e.provider_source_id=? AND e.provider_id=? AND e.entity_kind=? AND e.provider_key=?
		AND (e.entity_kind<>'release' OR e.complete) AND e.authority=3
		AND e.content_revision=? AND c.accepted_generation=?
		AND (?::timestamptz IS NULL OR e.last_successful_check_at>=?::timestamptz)
		AND c.accepted_payload_sha256=? AND lower(c.payload->>'id')=?
		AND c.accepted_configuration_identity=?
		AND e.raw_source=c.payload
		AND EXISTS (SELECT 1 FROM musicbrainz_lookup_issue redirect
			WHERE redirect.provider_source_id=e.provider_source_id AND redirect.configuration_identity=?
				AND redirect.entity_kind=e.entity_kind AND redirect.mbid=?::uuid
				AND redirect.status='replacement_pending' AND redirect.replacement_mbid=?::uuid
				AND redirect.fetch_order=? AND e.last_successful_check_at>=redirect.observed_at)
		AND NOT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue i
			WHERE i.provider_source_id=e.provider_source_id AND i.configuration_identity=?
				AND i.entity_kind=e.entity_kind AND i.mbid=?::uuid)
)`

// acceptMusicBrainzMerge returns a persisted conflict reason or an empty string
// on acceptance/replay. A nil move fails closed, even when no binding exists.
func (repository *ProviderCacheRepository) acceptMusicBrainzMerge(ctx context.Context, input musicBrainzMerge, move musicBrainzMergeMove) (string, error) {
	oldKind, _, oldOK := musicBrainzDirectLookupKey(input.Kind + "-lookup:" + input.OldMBID)
	targetKind, _, targetOK := musicBrainzDirectLookupKey(input.Kind + "-lookup:" + input.TargetMBID)
	source := input.Source
	if !oldOK || !targetOK || oldKind != input.Kind || targetKind != input.Kind ||
		input.OldMBID == input.TargetMBID || source.ID == uuid.Nil || source.ProviderID == uuid.Nil ||
		source.ConfigurationIdentity == "" || source.Endpoint == "" || source.Namespace == "" ||
		input.IssueFetchOrder < 1 || input.TargetContentRevision < 1 ||
		input.TargetAcceptedGeneration < 1 || len(input.TargetPayloadSHA256) != 32 || move == nil {
		return "", errors.New("accept MusicBrainz merge: invalid capture or missing binding handler")
	}
	var conflict string
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		evidence := musicBrainzGraphCapture{sourceID: source.ID}
		if err := evidence.observe(ctx, tx, input.Kind, input.OldMBID, input.TargetMBID); err != nil {
			return err
		}
		var valid bool
		err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_source s JOIN provider p ON p.id=s.provider_id
			JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
			WHERE s.id=? AND s.provider_id=? AND s.namespace=? AND s.endpoint=?
			  AND s.configuration_identity=? AND p.code='musicbrainz'
		)`, source.ID, source.ProviderID, source.Namespace, source.Endpoint, source.ConfigurationIdentity).Scan(ctx, &valid)
		if err != nil {
			return fmt.Errorf("validate source configuration: %w", err)
		}
		if !valid {
			return fmt.Errorf("source configuration changed: %w", errMusicBrainzMergeStale)
		}
		var existing, existingIdentity string
		var existingSource uuid.UUID
		var existingOrder int64
		var newer bool
		err = tx.NewRaw(`SELECT issue_target_mbid::text,provider_source_id,configuration_identity,issue_fetch_order,
			EXISTS (SELECT 1 FROM musicbrainz_lookup_issue
				WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?)
			FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid=?`,
			source.ID, source.ConfigurationIdentity, input.Kind, input.OldMBID, source.ProviderID, input.Kind, input.OldMBID).
			Scan(ctx, &existing, &existingSource, &existingIdentity, &existingOrder, &newer)
		if err == nil {
			if existing != input.TargetMBID || newer || existingSource != source.ID ||
				existingIdentity != source.ConfigurationIdentity || existingOrder != input.IssueFetchOrder {
				return fmt.Errorf("alias differs or has a newer observation: %w", errMusicBrainzMergeStale)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		graph := musicBrainzGraphCapture{providerID: source.ProviderID}
		if err := graph.observe(ctx, tx, input.Kind, input.OldMBID, input.TargetMBID); err != nil {
			return err
		}
		var witness bool
		witnessArgs := []any{input.Kind, source.ID, source.ProviderID, input.Kind, input.TargetMBID,
			input.TargetContentRevision, input.TargetAcceptedGeneration, mergeFreshAfter(input.FreshAfter), mergeFreshAfter(input.FreshAfter), input.TargetPayloadSHA256,
			input.TargetMBID, source.ConfigurationIdentity, source.ConfigurationIdentity, input.OldMBID,
			input.TargetMBID, input.IssueFetchOrder, source.ConfigurationIdentity, input.TargetMBID}
		err = tx.NewRaw(`SELECT `+musicBrainzMergeWitness, witnessArgs...).Scan(ctx, &witness)
		if err != nil {
			return fmt.Errorf("read target witness: %w", err)
		}
		if !witness {
			return fmt.Errorf("target witness is not current: %w", errMusicBrainzMergeStale)
		}
		if input.Kind == "release" {
			var oldRetired, targetRetired bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=? AND previous.provider_key=?), EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=? AND previous.provider_key=?)`,
				source.ProviderID, input.OldMBID, source.ProviderID, input.TargetMBID).Scan(ctx, &oldRetired, &targetRetired); err != nil {
				return fmt.Errorf("check manually retired MusicBrainz release: %w", err)
			}
			if oldRetired || targetRetired {
				return fmt.Errorf("release was manually retired: %w", errMusicBrainzMergeStale)
			}
		}
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias
			WHERE provider_id=? AND entity_kind=? AND old_mbid=?)`, source.ProviderID, input.Kind, input.TargetMBID).Scan(ctx, &valid); err != nil {
			return err
		}
		var before []uuid.UUID
		var predecessors []string
		var compatibilityScope musicBrainzMergeCompatibilityScope
		var recordingCapture *musicBrainzMergeContext
		validate := func() error {
			if err := compatibilityScope.advance(ctx, tx); err != nil {
				return err
			}
			if err := graph.advance(ctx, tx); err != nil {
				return err
			}
			return evidence.advance(ctx, tx)
		}
		var metadata []mergedMetadataDecision
		if valid {
			conflict = "target_is_alias_or_cycle"
		} else {
			merge, err := readMusicBrainzMergeBindings(ctx, tx, input)
			if err != nil {
				return err
			}
			merge.Graph = &graph
			if input.Kind == "recording" {
				recordingCapture = &merge
			}
			if input.Kind != "release" {
				var retired bool
				if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 `+musicBrainzRetiredEntityFrom+`
					AND receipt.provider_id=? AND receipt.entity_kind=? AND receipt.old_provider_entity_id IN (?,?))`,
					source.ProviderID, input.Kind, merge.OldProviderEntityID, merge.TargetProviderEntityID).Scan(ctx, &retired); err != nil {
					return fmt.Errorf("check manually retired MusicBrainz entity: %w", err)
				}
				if retired {
					return fmt.Errorf("entity was manually retired: %w", errMusicBrainzMergeStale)
				}
			}
			predecessors, err = readMusicBrainzMergePredecessors(ctx, tx, merge)
			if err != nil {
				return err
			}
			compatibilityScope, err = observeMusicBrainzMergeCompatibilityScope(ctx, tx, merge)
			if err != nil {
				return err
			}
			if merge.OldOwnerID != uuid.Nil && merge.TargetOwnerID != uuid.Nil && merge.OldOwnerID != merge.TargetOwnerID {
				conflict = "distinct_local_" + input.Kind + "_owners"
			} else {
				snapshot, err := readMergedMetadata(ctx, tx, merge)
				if err != nil {
					return err
				}
				metadata, conflict, err = planMergedMetadata(ctx, tx, merge, snapshot)
				if err != nil {
					return err
				}
				before, err = readMusicBrainzMergeBindingPositions(ctx, tx, merge)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `SAVEPOINT musicbrainz_merge_move`); err != nil {
					return err
				}
				var batch metadataEdgeBatch
				merge.releaseBatch = &batch
				if conflict == "" {
					conflict, err = move(ctx, tx, merge)
					if err != nil {
						return err
					}
				}
				if conflict != "" {
					if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT musicbrainz_merge_move`); err != nil {
						return err
					}
					batch = metadataEdgeBatch{}
				}
				if err := snapshot.flush(ctx, tx, merge); err != nil {
					return err
				}
				if conflict == "" && merge.OldOwnerID != uuid.Nil {
					switch merge.Kind {
					case "artist":
						err = enqueueRematchedArtistPhotoTx(ctx, tx, repository.libraryArtwork, merge.OldOwnerID, merge.TargetMBID)
					case "release":
						err = enqueueLibraryReleaseArtworkTx(ctx, tx, repository.libraryArtwork, merge.OldOwnerID)
					}
					if err != nil {
						return fmt.Errorf("enqueue artwork for accepted MusicBrainz binding: %w", err)
					}
				}
				if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT musicbrainz_merge_move`); err != nil {
					return err
				}
			}
		}
		// Finish binding CAS after any savepoint rollback, before taking
		// issue, alias or publication resources that a binding move may need.
		if recordingCapture != nil {
			if err := recordingCapture.validateUnmovedRecordings(ctx, tx, conflict != ""); err != nil {
				return err
			}
		}
		if conflict != "" {
			args := []any{conflict, input.IssueFetchOrder, source.ID, source.ConfigurationIdentity, input.Kind, input.OldMBID, input.IssueFetchOrder, input.TargetMBID}
			result, err := tx.ExecContext(ctx, `UPDATE musicbrainz_lookup_issue SET merge_conflict_reason=?, merge_conflict_fetch_order=?
				WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=? AND fetch_order=?
					AND status='replacement_pending' AND replacement_mbid=? AND `+musicBrainzMergeWitness, append(args, witnessArgs...)...)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return errors.Join(err, errMusicBrainzMergeStale)
			}
			if err := notifyMusicBrainzLookupIssueChange(ctx, tx, source.ProviderID, input.Kind, input.OldMBID); err != nil {
				return err
			}
			// A conflict based on obsolete topology must not be persisted.
			return validate()
		}
		merged, err := readMusicBrainzMergeBindings(ctx, tx, input)
		if err != nil {
			return err
		}
		if merged.OldOwnerID != uuid.Nil {
			return fmt.Errorf("binding still owns the retiring MusicBrainz key: %w", errMusicBrainzMergeStale)
		}
		if recordingCapture != nil {
			// Exact DML moves the old owner if present; otherwise the target's
			// original owner must still be observed.
			expectedOwner := recordingCapture.OldOwnerID
			if expectedOwner == uuid.Nil {
				expectedOwner = recordingCapture.TargetOwnerID
			}
			if merged.TargetProviderEntityID != recordingCapture.TargetProviderEntityID || merged.TargetOwnerID != expectedOwner {
				return fmt.Errorf("target recording binding changed during merge: %w", errMusicBrainzMergeStale)
			}
		}
		if len(predecessors) != 0 {
			result, err := bindingidentity.RetargetAliases(ctx, tx, source.ProviderID, input.Kind, input.OldMBID, input.TargetMBID, predecessors)
			if err != nil {
				return fmt.Errorf("flatten accepted MusicBrainz aliases: %w", err)
			}
			if n, err := result.RowsAffected(); err != nil || n != int64(len(predecessors)) {
				return errors.Join(err, errMusicBrainzMergeStale)
			}
		}
		args := []any{source.ProviderID, input.Kind, input.OldMBID, input.TargetMBID,
			input.TargetMBID, source.ID, source.ConfigurationIdentity, input.IssueFetchOrder}
		inserted, err := tx.ExecContext(ctx, bindingidentity.InsertAliasSQL(`INSERT INTO musicbrainz_accepted_alias
			(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
			SELECT ?::uuid,?,?::uuid,?::uuid,?::uuid,?::uuid,?,?::bigint
			WHERE `+musicBrainzMergeWitness+`
			ON CONFLICT (provider_id,entity_kind,old_mbid) DO NOTHING`), append(args, witnessArgs...)...)
		if err != nil {
			return fmt.Errorf("insert accepted MusicBrainz alias: %w", err)
		}
		if n, err := inserted.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, errMusicBrainzMergeStale)
		}
		if len(metadata) != 0 {
			// Restoring pairs can need position FK locks after the edition
			// fence. Bound that wait against a concurrent position deletion.
			if err := withMetadataCAS(ctx, tx, func() error {
				return applyMergedMetadata(ctx, tx, metadata, merged.TargetProviderEntityID)
			}); err != nil {
				return fmt.Errorf("transfer accepted MusicBrainz edition: %w", err)
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM musicbrainz_lookup_issue
			WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=? AND fetch_order=?
				AND status='replacement_pending' AND replacement_mbid=?`,
			source.ID, source.ConfigurationIdentity, input.Kind, input.OldMBID, input.IssueFetchOrder, input.TargetMBID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, errMusicBrainzMergeStale)
		}
		after, err := readMusicBrainzMergeBindingPositions(ctx, tx, merged)
		if err != nil {
			return err
		}
		if err := requestPublicationBindingChanges(ctx, tx, append(before, after...), nil); err != nil {
			return err
		}
		if err := notifyMusicBrainzLookupIssueChange(ctx, tx, source.ProviderID, input.Kind, input.TargetMBID); err != nil {
			return err
		}
		// Leave revision CAS until the end: a loser rolls back the move, aliases,
		// issue removal, and transactional publication and notification effects.
		return validate()
	})
	if err != nil {
		return "", fmt.Errorf("accept MusicBrainz merge: %w", musicBrainzMergeLockError(err))
	}
	return conflict, nil
}

// Capture the edges this merge intends to change. Source/Local compatibility
// readers can still depend on predecessor graph keys; the edge rows themselves
// are protected by conditional DML and the database eligibility constraints.
func readMusicBrainzMergePredecessors(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]string, error) {
	var inbound []struct {
		OldMBID, TargetMBID string
	}
	if err := tx.NewRaw(`SELECT old_mbid::text AS old_mbid,target_mbid::text AS target_mbid
		FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND target_mbid IN (?::uuid,?::uuid)
		ORDER BY old_mbid::uuid`,
		merge.ProviderID, merge.Kind, merge.OldMBID, merge.TargetMBID).Scan(ctx, &inbound); err != nil {
		return nil, fmt.Errorf("read inbound MusicBrainz aliases: %w", err)
	}
	identities := make([]string, 0, len(inbound))
	var predecessors []string
	for _, alias := range inbound {
		identities = append(identities, alias.OldMBID)
		if alias.TargetMBID == merge.OldMBID {
			predecessors = append(predecessors, alias.OldMBID)
		}
	}
	if merge.Graph != nil {
		if err := merge.Graph.observe(ctx, tx, merge.Kind, identities...); err != nil {
			return nil, err
		}
	}
	return predecessors, nil
}

func moveMusicBrainzArtistBinding(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
	if merge.OldOwnerID == uuid.Nil {
		return "", nil
	}
	var result sql.Result
	var err error
	if merge.TargetOwnerID == merge.OldOwnerID {
		result, err = tx.ExecContext(ctx, `DELETE FROM provider_local_artist
			WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?`,
			merge.ProviderID, merge.OldProviderEntityID, merge.OldOwnerID)
	} else {
		result, err = tx.ExecContext(ctx, bindingidentity.MoveSQL("artist", "",
			`provider_id=? AND provider_artist_id=? AND local_artist_id=?`),
			merge.TargetProviderEntityID, merge.ProviderID, merge.OldProviderEntityID, merge.OldOwnerID)
	}
	if err != nil {
		return "", err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", errors.Join(err, errMusicBrainzMergeStale)
	}
	return "", notifyProviderLocalBindings(ctx, tx, "artist", merge.OldOwnerID)
}

func readMusicBrainzMergeBindings(ctx context.Context, tx bun.Tx, input musicBrainzMerge) (musicBrainzMergeContext, error) {
	result := musicBrainzMergeContext{
		ProviderSourceID: input.Source.ID, ProviderID: input.Source.ProviderID,
		ConfigurationIdentity: input.Source.ConfigurationIdentity, Kind: input.Kind,
		OldMBID: input.OldMBID, TargetMBID: input.TargetMBID,
	}
	// All identifiers here are selected from fixed SQL, never caller input.
	var query string
	switch input.Kind {
	case "artist":
		query = `SELECT p.id,b.local_artist_id FROM provider_artist p LEFT JOIN provider_local_artist b ON b.provider_id=p.provider_id AND b.provider_artist_id=p.id WHERE p.provider_id=? AND p.provider_key=?`
	case "release":
		query = `SELECT p.id,b.local_release_id FROM provider_release p LEFT JOIN provider_local_release b ON b.provider_id=p.provider_id AND b.provider_release_id=p.id WHERE p.provider_id=? AND p.provider_key=?`
	case "recording":
		// Method-only promotions do not advance catalog edges. Capture the
		// tuple version for the move or final CAS in this transaction.
		query = `SELECT p.id,b.local_recording_id,COALESCE(b.xmin::text,'') FROM provider_recording p
			LEFT JOIN provider_local_recording b ON b.provider_id=p.provider_id AND b.provider_recording_id=p.id
			WHERE p.provider_id=? AND p.provider_key=?`
	default:
		return result, errors.New("unsupported merge kind")
	}
	versions := []*string{&result.oldRecordingVersion, &result.targetRecordingVersion}
	for i, item := range []struct {
		key   string
		id    *uuid.UUID
		owner *uuid.UUID
	}{{input.OldMBID, &result.OldProviderEntityID, &result.OldOwnerID}, {input.TargetMBID, &result.TargetProviderEntityID, &result.TargetOwnerID}} {
		var id, owner uuid.NullUUID
		dest := []any{&id, &owner}
		if input.Kind == "recording" {
			dest = append(dest, versions[i])
		}
		err := tx.NewRaw(query, input.Source.ProviderID, item.key).Scan(ctx, dest...)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
		if id.Valid {
			*item.id = id.UUID
		}
		if owner.Valid {
			*item.owner = owner.UUID
		}
	}
	if result.TargetProviderEntityID == uuid.Nil {
		return result, fmt.Errorf("target provider entity missing: %w", errMusicBrainzMergeStale)
	}
	return result, nil
}
