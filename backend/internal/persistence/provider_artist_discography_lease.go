package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type ArtistDiscographyKey struct {
	ProviderSourceID      uuid.UUID
	ConfigurationIdentity string
	ArtistMBID            string
}

type ArtistDiscographySnapshot struct {
	Key             ArtistDiscographyKey
	ReleaseKeys     []string
	ReleaseHints    []ArtistDiscographyReleaseHint
	ContentRevision int64
	LastVerifiedAt  time.Time
}

type ArtistDiscographyClaim struct {
	Key   ArtistDiscographyKey
	Token uuid.UUID
}

var ErrArtistDiscographyBusy = errors.New("artist discography: lease busy")
var ErrArtistDiscographyClaimStale = errors.New("artist discography: claim is stale")

func validateDiscographyKey(key ArtistDiscographyKey) error {
	id, err := canonicalArtistMBID(key.ArtistMBID)
	if err != nil || id.String() != key.ArtistMBID || key.ProviderSourceID == uuid.Nil || key.ConfigurationIdentity == "" {
		return errors.New("artist discography: invalid key")
	}
	return nil
}

func readDiscographySnapshot(ctx context.Context, db bun.IDB, key ArtistDiscographyKey) (*ArtistDiscographySnapshot, error) {
	var raw, rawHints []byte
	snapshot := &ArtistDiscographySnapshot{Key: key}
	err := db.NewRaw(`SELECT d.release_mbids,d.release_hints,d.content_revision,d.last_verified_at
		FROM provider_artist_discography d JOIN provider_source s ON s.id=d.provider_source_id AND s.provider_id=d.provider_id
		WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid=?
		AND s.configuration_identity=d.configuration_identity AND d.last_verified_at IS NOT NULL`,
		key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID).Scan(ctx, &raw, &rawHints, &snapshot.ContentRevision, &snapshot.LastVerifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read artist discography: %w", err)
	}
	if err := json.Unmarshal(raw, &snapshot.ReleaseKeys); err != nil || snapshot.ReleaseKeys == nil {
		return nil, errors.New("artist discography: invalid snapshot")
	}
	if err := json.Unmarshal(rawHints, &snapshot.ReleaseHints); err != nil || snapshot.ReleaseHints == nil || len(snapshot.ReleaseHints) != len(snapshot.ReleaseKeys) {
		return nil, errors.New("artist discography: invalid snapshot hints")
	}
	for i := range snapshot.ReleaseKeys {
		if snapshot.ReleaseHints[i].ReleaseID != snapshot.ReleaseKeys[i] {
			return nil, errors.New("artist discography: snapshot hints do not match membership")
		}
	}
	return snapshot, nil
}

func (repository *ProviderCacheRepository) ReadArtistDiscography(ctx context.Context, key ArtistDiscographyKey) (*ArtistDiscographySnapshot, error) {
	if err := validateDiscographyKey(key); err != nil {
		return nil, err
	}
	return readDiscographySnapshot(ctx, repository.db, key)
}

// lockDiscographyContext establishes the configuration, owner and source fences
// in the same order used by page and completion writes.
func lockDiscographyContext(ctx context.Context, tx bun.Tx, key ArtistDiscographyKey, owner ArtistDiscographyOwner) error {
	if err := validateDiscographyKey(key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return err
	}
	var identity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
		return err
	}
	if identity != key.ConfigurationIdentity {
		return errors.New("artist discography: configuration changed")
	}
	if err := lockArtistDiscographyOwner(ctx, tx, owner, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID); err != nil {
		return err
	}
	var sourceIdentity, code string
	if err := tx.NewRaw(`SELECT s.configuration_identity,p.code FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR SHARE OF s`, key.ProviderSourceID).Scan(ctx, &sourceIdentity, &code); err != nil {
		return fmt.Errorf("artist discography: read source: %w", err)
	}
	if sourceIdentity != key.ConfigurationIdentity || code != "musicbrainz" {
		return errors.New("artist discography: source configuration changed")
	}
	return nil
}

func (repository *ProviderCacheRepository) ClaimArtistDiscography(ctx context.Context, key ArtistDiscographyKey, owner ArtistDiscographyOwner, verifiedAfter time.Time) (*ArtistDiscographyClaim, *ArtistDiscographySnapshot, error) {
	var claim *ArtistDiscographyClaim
	var snapshot *ArtistDiscographySnapshot
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockDiscographyContext(ctx, tx, key, owner); err != nil {
			return err
		}
		var err error
		snapshot, err = readDiscographySnapshot(ctx, tx, key)
		if err != nil {
			return err
		}
		if snapshot != nil && (verifiedAfter.IsZero() || !snapshot.LastVerifiedAt.Before(verifiedAfter)) {
			return nil
		}
		snapshot = nil
		kind, id := artistDiscographyOwnerKey(owner)
		token := uuid.New()
		for {
			var previousKind string
			var previousID uuid.UUID
			var expired bool
			err = tx.NewRaw(`SELECT owner_kind,owner_id,expires_at <= clock_timestamp()
				FROM provider_artist_discography_lease WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? FOR UPDATE`,
				key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID).Scan(ctx, &previousKind, &previousID, &expired)
			if errors.Is(err, sql.ErrNoRows) {
				result, err := tx.NewRaw(`INSERT INTO provider_artist_discography_lease
					(provider_source_id,configuration_identity,artist_mbid,token,owner_kind,owner_id,expires_at)
					VALUES (?,?,?,?,?,?,clock_timestamp()+interval '2 minutes')
					ON CONFLICT (provider_source_id,configuration_identity,artist_mbid) DO NOTHING`,
					key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, token, kind, id).Exec(ctx)
				if err != nil {
					return fmt.Errorf("claim artist discography: %w", err)
				}
				inserted, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if inserted == 0 {
					continue
				}
				break
			}
			if err != nil {
				return fmt.Errorf("lock artist discography lease: %w", err)
			}
			if !expired {
				return ErrArtistDiscographyBusy
			}
			if _, err := tx.NewRaw(`UPDATE provider_artist_discography_lease
				SET token=?,owner_kind=?,owner_id=?,expires_at=clock_timestamp()+interval '2 minutes'
				WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
				token, kind, id, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID).Exec(ctx); err != nil {
				return fmt.Errorf("take over artist discography lease: %w", err)
			}
			if previousKind == "inline" && (kind != previousKind || id != previousID) {
				if err := deleteInlineDiscographyCheckpoint(ctx, tx, key, previousID); err != nil {
					return err
				}
			}
			break
		}
		// A prior claimant may have completed while our lease insert waited.
		snapshot, err = readDiscographySnapshot(ctx, tx, key)
		if err != nil {
			return err
		}
		if snapshot != nil && (verifiedAfter.IsZero() || !snapshot.LastVerifiedAt.Before(verifiedAfter)) {
			_, err = tx.NewRaw(`DELETE FROM provider_artist_discography_lease WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND token=?`,
				key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, token).Exec(ctx)
			return err
		}
		snapshot = nil
		claim = &ArtistDiscographyClaim{Key: key, Token: token}
		return nil
	})
	return claim, snapshot, err
}

// ResetArtistDiscographyProgress discards only this owner's checkpoint while
// holding its current claim, allowing a traversal to restart after cursor drift.
func (repository *ProviderCacheRepository) ResetArtistDiscographyProgress(ctx context.Context, claim *ArtistDiscographyClaim, owner ArtistDiscographyOwner) error {
	if claim == nil {
		return ErrArtistDiscographyClaimStale
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockDiscographyContext(ctx, tx, claim.Key, owner); err != nil {
			return err
		}
		if err := lockArtistDiscographyClaim(ctx, tx, claim, owner, claim.Key); err != nil {
			return err
		}
		kind, id := artistDiscographyOwnerKey(owner)
		_, err := tx.NewRaw(`DELETE FROM artist_discography_checkpoint WHERE owner_kind=? AND owner_id=? AND provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
			kind, id, claim.Key.ProviderSourceID, claim.Key.ConfigurationIdentity, claim.Key.ArtistMBID).Exec(ctx)
		return err
	})
}

func lockArtistDiscographyClaim(ctx context.Context, tx bun.Tx, claim *ArtistDiscographyClaim, owner ArtistDiscographyOwner, key ArtistDiscographyKey) error {
	if claim == nil || claim.Token == uuid.Nil || claim.Key != key {
		return ErrArtistDiscographyClaimStale
	}
	kind, id := artistDiscographyOwnerKey(owner)
	var found uuid.UUID
	err := tx.NewRaw(`SELECT token FROM provider_artist_discography_lease WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND token=? AND owner_kind=? AND owner_id=? AND expires_at>clock_timestamp() FOR UPDATE`,
		key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, claim.Token, kind, id).Scan(ctx, &found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrArtistDiscographyClaimStale
	}
	if err != nil {
		return fmt.Errorf("lock artist discography claim: %w", err)
	}
	return nil
}

func (repository *ProviderCacheRepository) RenewArtistDiscographyClaim(ctx context.Context, claim *ArtistDiscographyClaim, owner ArtistDiscographyOwner) error {
	if claim == nil {
		return ErrArtistDiscographyClaimStale
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockDiscographyContext(ctx, tx, claim.Key, owner); err != nil {
			return err
		}
		if err := lockArtistDiscographyClaim(ctx, tx, claim, owner, claim.Key); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE provider_artist_discography_lease SET expires_at=clock_timestamp()+interval '2 minutes' WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND token=?`, claim.Key.ProviderSourceID, claim.Key.ConfigurationIdentity, claim.Key.ArtistMBID, claim.Token).Exec(ctx)
		return err
	})
}

func (repository *ProviderCacheRepository) ReleaseArtistDiscographyClaim(ctx context.Context, claim *ArtistDiscographyClaim) error {
	if claim == nil || claim.Token == uuid.Nil {
		return ErrArtistDiscographyClaimStale
	}
	if err := validateDiscographyKey(claim.Key); err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var kind string
		var ownerID uuid.UUID
		err := tx.NewRaw(`DELETE FROM provider_artist_discography_lease
			WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND token=?
			RETURNING owner_kind,owner_id`, claim.Key.ProviderSourceID, claim.Key.ConfigurationIdentity, claim.Key.ArtistMBID, claim.Token).Scan(ctx, &kind, &ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("release artist discography claim: %w", err)
		}
		if kind == "inline" {
			return deleteInlineDiscographyCheckpoint(ctx, tx, claim.Key, ownerID)
		}
		return nil
	})
}

func deleteInlineDiscographyCheckpoint(ctx context.Context, tx bun.Tx, key ArtistDiscographyKey, ownerID uuid.UUID) error {
	_, err := tx.NewRaw(`DELETE FROM artist_discography_checkpoint
		WHERE owner_kind='inline' AND owner_id=? AND provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
		ownerID, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("discard inline artist discography checkpoint: %w", err)
	}
	return nil
}
