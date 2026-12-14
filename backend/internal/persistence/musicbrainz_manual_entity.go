package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type LibraryMusicBrainzRematchIntent struct {
	Kind                         string
	LocalID, OldMBID, TargetMBID uuid.UUID
	Source                       AutomaticFallbackProviderSource
	FreshAfter                   time.Time
}

type LibraryMusicBrainzRematchCandidate struct {
	LocalID       uuid.UUID `json:"local_id"`
	OldMBID       uuid.UUID `json:"old_mbid"`
	TargetMBID    uuid.UUID `json:"target_mbid"`
	Label         string    `json:"label"`
	PreviewDigest string    `json:"preview_digest"`
}

// These identifiers are selected exclusively from this allowlist.
func manualEntityTables(kind string) (entity, binding, localColumn, providerColumn, label string, ok bool) {
	switch kind {
	case "artist":
		return "provider_artist", "provider_local_artist", "local_artist_id", "provider_artist_id", "name", true
	case "recording":
		return "provider_recording", "provider_local_recording", "local_recording_id", "provider_recording_id", "title", true
	default:
		return "", "", "", "", "", false
	}
}

func (repository *LibraryRepository) AuthorizeLibraryMusicBrainzRematch(ctx context.Context, kind string, localID, oldMBID uuid.UUID) error {
	return authorizeLibraryMusicBrainzRematchTx(ctx, repository.db, kind, localID, oldMBID, uuid.Nil, "")
}

func authorizeLibraryMusicBrainzRematchTx(ctx context.Context, db bun.IDB, kind string, localID, oldMBID, sourceID uuid.UUID, configurationIdentity string) error {
	entity, binding, localColumn, providerColumn, _, ok := manualEntityTables(kind)
	if !ok {
		return ErrLibraryReleaseNotFound
	}
	query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 %s
		JOIN %s old ON old.provider_id=source.provider_id AND old.provider_key=issue.mbid::text
		JOIN %s b ON b.provider_id=old.provider_id AND b.%s=old.id
		WHERE issue.entity_kind=? AND b.%s=? AND issue.mbid=?
		AND (NOT ? OR (source.id=? AND issue.configuration_identity=?))
		AND %s)`, libraryMusicBrainzIssueSource, entity, binding, providerColumn, localColumn, libraryMusicBrainzRematchAllowed)
	var exists bool
	if err := db.NewRaw(query, kind, localID, oldMBID, sourceID != uuid.Nil, sourceID, configurationIdentity).Scan(ctx, &exists); err != nil {
		return fmt.Errorf("authorize manual musicbrainz entity rematch: %w", err)
	}
	if !exists {
		return ErrLibraryReleaseNotFound
	}
	return nil
}

type musicBrainzManualEntityState struct {
	Intent           LibraryMusicBrainzRematchIntent
	Scope            musicBrainzManualReleaseState
	OldProviderID    uuid.UUID
	TargetProviderID uuid.UUID
	IssueFetchOrder  int64
	TargetRevision   int64
	TargetGeneration int64
	TargetSHA256     []byte
	Label            string
}

func lockMusicBrainzManualEntityScope(ctx context.Context, tx bun.Tx, intent LibraryMusicBrainzRematchIntent) (musicBrainzManualReleaseState, error) {
	var state musicBrainzManualReleaseState
	_, _, _, _, _, ok := manualEntityTables(intent.Kind)
	if !ok || !validMusicBrainzManualRematch(intent.LocalID, intent.OldMBID, intent.TargetMBID, intent.FreshAfter) {
		return state, ErrLibraryReleaseRematchConflict
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return state, err
	}
	// This scope has no exact position fences. Keep the compatibility gate
	// against Local recheck receipt admission and source-side catalog writers.
	if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
		return state, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return state, err
	}
	source := intent.Source
	err := tx.NewRaw(musicBrainzManualRematchSourceSQL+` FOR SHARE OF s`,
		source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity).Scan(ctx, &state.SourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrLibraryReleaseRematchConflict
	}
	if err != nil {
		return state, fmt.Errorf("lock source for manual musicbrainz entity rematch: %w", err)
	}
	if err := lockMusicBrainzBindingScope(ctx, tx, source.ProviderID, intent.Kind, intent.OldMBID.String(), intent.TargetMBID.String()); err != nil {
		return state, fmt.Errorf("lock manual musicbrainz entity bindings: %w", err)
	}
	state.Configuration, state.LocalID = source.ConfigurationIdentity, intent.LocalID
	if err := tx.NewRaw(musicBrainzManualRematchOutputEpochSQL).Scan(ctx, &state.OutputEpoch); err != nil {
		return state, fmt.Errorf("read publication namespace for manual musicbrainz entity rematch: %w", err)
	}
	return state, nil
}

func readMusicBrainzManualEntityState(ctx context.Context, tx bun.Tx, intent LibraryMusicBrainzRematchIntent, scope musicBrainzManualReleaseState) (musicBrainzManualEntityState, error) {
	state := musicBrainzManualEntityState{Intent: intent, Scope: scope}
	entity, binding, localColumn, providerColumn, label, ok := manualEntityTables(intent.Kind)
	if !ok {
		return state, ErrLibraryReleaseRematchConflict
	}
	query := fmt.Sprintf(`SELECT old.id,issue.fetch_order %s
		JOIN %s old ON old.provider_id=source.provider_id AND old.provider_key=issue.mbid::text
		JOIN %s b ON b.provider_id=old.provider_id AND b.%s=old.id
		WHERE source.id=? AND issue.configuration_identity=? AND issue.entity_kind=? AND issue.mbid=?
		AND b.provider_id=? AND b.%s=? AND %s`,
		libraryMusicBrainzIssueSource, entity, binding, providerColumn, localColumn, libraryMusicBrainzRematchAllowed)
	err := tx.NewRaw(query, intent.Source.ID, intent.Source.ConfigurationIdentity, intent.Kind, intent.OldMBID,
		intent.Source.ProviderID, intent.LocalID).Scan(ctx, &state.OldProviderID, &state.IssueFetchOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrLibraryReleaseRematchConflict
	}
	if err != nil {
		return state, fmt.Errorf("read incumbent for manual musicbrainz entity rematch: %w", err)
	}
	query = fmt.Sprintf(`SELECT p.id,c.payload->>?,e.content_revision,c.accepted_generation,c.accepted_payload_sha256
		FROM %s p
		JOIN provider_source_entity e ON e.provider_source_id=? AND e.provider_id=p.provider_id
			AND e.entity_kind=? AND e.provider_key=p.provider_key
		JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=p.provider_id
			AND c.cache_key=? || '-lookup:' || p.provider_key
		WHERE p.provider_id=? AND p.provider_key=? AND e.authority=3
			AND e.content_revision IS NOT NULL AND e.last_successful_check_at>=?
			AND c.accepted_generation IS NOT NULL AND c.accepted_payload_sha256 IS NOT NULL
			AND c.accepted_configuration_identity=? AND lower(c.payload->>'id')=p.provider_key AND e.raw_source=c.payload
			AND NOT EXISTS (SELECT 1 FROM %s bound WHERE bound.provider_id=p.provider_id AND bound.%s=p.id)
		AND NOT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=p.provider_id AND a.entity_kind=? AND a.old_mbid=?::uuid)
			AND NOT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue i WHERE i.provider_source_id=e.provider_source_id
				AND i.configuration_identity=c.accepted_configuration_identity AND i.entity_kind=? AND i.mbid=?::uuid)`,
		entity, binding, providerColumn)
	err = tx.NewRaw(query, label, intent.Source.ID, intent.Kind, intent.Kind, intent.Source.ProviderID, intent.TargetMBID.String(),
		intent.FreshAfter, intent.Source.ConfigurationIdentity, intent.Kind, intent.TargetMBID,
		intent.Kind, intent.TargetMBID).Scan(ctx, &state.TargetProviderID, &state.Label, &state.TargetRevision, &state.TargetGeneration, &state.TargetSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrLibraryReleaseRematchConflict
	}
	if err != nil {
		return state, fmt.Errorf("read target for manual musicbrainz entity rematch: %w", err)
	}
	move := state.bindingScope()
	if intent.Kind == "recording" {
		incompatible, err := musicBrainzRecordingBindingIncompatible(ctx, tx, move)
		if err != nil || incompatible {
			return state, errors.Join(err, ErrLibraryReleaseRematchConflict)
		}
	}
	if blocked, err := musicBrainzMergePublicationBlocked(ctx, tx, move); err != nil || blocked {
		return state, errors.Join(err, ErrLibraryReleaseRematchConflict)
	}
	return state, nil
}

func (state musicBrainzManualEntityState) bindingScope() musicBrainzMergeContext {
	intent := state.Intent
	return musicBrainzMergeContext{
		ProviderID: intent.Source.ProviderID, ProviderSourceID: intent.Source.ID, Kind: intent.Kind,
		OldMBID: intent.OldMBID.String(), TargetMBID: intent.TargetMBID.String(),
		OldOwnerID: intent.LocalID, OldProviderEntityID: state.OldProviderID, TargetProviderEntityID: state.TargetProviderID,
	}
}

func (repository *LibraryRepository) ReadLibraryMusicBrainzRematchCandidate(ctx context.Context, intent LibraryMusicBrainzRematchIntent) (LibraryMusicBrainzRematchCandidate, error) {
	result := LibraryMusicBrainzRematchCandidate{LocalID: intent.LocalID, OldMBID: intent.OldMBID, TargetMBID: intent.TargetMBID}
	_, _, _, _, _, ok := manualEntityTables(intent.Kind)
	if !ok || !validMusicBrainzManualRematch(intent.LocalID, intent.OldMBID, intent.TargetMBID, intent.FreshAfter) {
		return result, ErrLibraryReleaseRematchConflict
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		scope, err := readMusicBrainzManualRematchScope(ctx, tx, intent.Source, intent.LocalID)
		if err != nil {
			return err
		}
		state, err := readMusicBrainzManualEntityState(ctx, tx, intent, scope)
		if err != nil {
			return err
		}
		result.Label = state.Label
		result.PreviewDigest, err = musicBrainzManualReleaseDigestEntity(state)
		return err
	})
	return result, err
}

func musicBrainzManualReleaseDigestEntity(state musicBrainzManualEntityState) (string, error) {
	// FreshAfter is checked live. It is not part of the selected binding
	// because separate preview and confirmation requests have different clocks.
	state.Intent.FreshAfter = time.Time{}
	raw, err := json.Marshal(state)
	if err != nil {
		return "", fmt.Errorf("encode musicbrainz entity rematch witness: %w", err)
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

func (repository *LibraryRepository) ConfirmLibraryMusicBrainzRematch(ctx context.Context, intent LibraryMusicBrainzRematchIntent, digest string) error {
	if len(digest) != 64 {
		return ErrLibraryReleaseRematchConflict
	}
	selection := intent
	selection.FreshAfter = time.Time{}
	encoded, err := json.Marshal(selection)
	if err != nil {
		return fmt.Errorf("encode musicbrainz entity rematch intent: %w", err)
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		replay := func() (bool, error) {
			var same bool
			err := tx.NewRaw(`SELECT intent=?::jsonb FROM musicbrainz_manual_entity_receipt WHERE preview_digest=?`, string(encoded), digest).Scan(ctx, &same)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("read musicbrainz entity rematch receipt: %w", err)
			}
			if !same {
				return false, ErrLibraryReleaseRematchConflict
			}
			return true, nil
		}
		if done, err := replay(); done || err != nil {
			return err
		}
		// Take the same serialization locks before testing replay again.
		scope, err := lockMusicBrainzManualEntityScope(ctx, tx, intent)
		if err != nil {
			return err
		}
		if done, err := replay(); done || err != nil {
			return err
		}
		state, err := readMusicBrainzManualEntityState(ctx, tx, intent, scope)
		if err != nil {
			return err
		}
		actual, err := musicBrainzManualReleaseDigestEntity(state)
		if err != nil {
			return err
		}
		if actual != digest {
			return ErrLibraryReleaseRematchConflict
		}
		before, err := readMusicBrainzMergeBindingPositions(ctx, tx, state.bindingScope())
		if err != nil {
			return err
		}
		_, binding, localColumn, providerColumn, _, _ := manualEntityTables(intent.Kind)
		query := fmt.Sprintf(`UPDATE %s SET %s=?, method='manual', policy_version=NULL
			WHERE provider_id=? AND %s=? AND %s=?`, binding, providerColumn, providerColumn, localColumn)
		result, err := tx.ExecContext(ctx, query, state.TargetProviderID, intent.Source.ProviderID, state.OldProviderID, intent.LocalID)
		if err != nil {
			return fmt.Errorf("move explicit musicbrainz entity binding: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, ErrLibraryReleaseRematchConflict)
		}
		after, err := readMusicBrainzMergeBindingPositions(ctx, tx, state.bindingScope())
		if err != nil {
			return err
		}
		if err := requestPublicationBindingChanges(ctx, tx, append(before, after...), nil); err != nil {
			return err
		}
		if intent.Kind == "artist" {
			if err := enqueueRematchedArtistPhotoTx(ctx, tx, repository.artistPhotoJobs, intent.LocalID, intent.TargetMBID.String()); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO musicbrainz_manual_entity_receipt
			(preview_digest,provider_id,entity_kind,old_provider_entity_id,intent) VALUES (?,?,?,?,?::jsonb)`,
			digest, intent.Source.ProviderID, intent.Kind, state.OldProviderID, string(encoded)); err != nil {
			return fmt.Errorf("save musicbrainz entity rematch receipt: %w", err)
		}
		return notifyMusicBrainzLookupIssueChange(ctx, tx, intent.Source.ProviderID, intent.Kind, intent.TargetMBID.String())
	})
	if isMusicBrainzEligibilityViolation(err) || isMusicBrainzBindingKeyConflict(err) || isMatchingWriteContention(err) {
		return errors.Join(ErrLibraryReleaseRematchConflict, err)
	}
	return err
}
