package persistence

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
)

func (r *ProviderCacheRepository) ReadMedia(ctx context.Context, k mediacache.Key) (mediacache.Entry, bool, error) {
	var entry mediacache.Entry
	err := r.db.NewRaw(`SELECT request, response, checked_at FROM media_provider_cache
 WHERE category=? AND provider_code=? AND digest=?`, k.Category, k.Provider, k.Digest).Scan(ctx, &entry)
	if errors.Is(err, sql.ErrNoRows) {
		return entry, false, nil
	}
	return entry, err == nil, err
}

// Compare the observed success time so late background responses cannot
// overwrite a newer foreground result.
func (r *ProviderCacheRepository) SaveMedia(ctx context.Context, k mediacache.Key, e mediacache.Entry, previous time.Time) error {
	_, err := r.db.NewRaw(`INSERT INTO media_provider_cache AS c
 (category,provider_code,digest,request,response,checked_at) VALUES (?,?,?,?,?,?)
 ON CONFLICT (category,provider_code,digest) DO UPDATE SET
 response=CASE WHEN c.response=excluded.response THEN c.response ELSE excluded.response END,
 checked_at=excluded.checked_at, retry_after=NULL
 WHERE c.checked_at=?`, k.Category, k.Provider, k.Digest, e.Request, e.Response, e.CheckedAt, previous).Exec(ctx)
	return err
}

// Reserving a due row also backs off failures without extending freshness.
func (r *ProviderCacheRepository) ClaimDueMedia(ctx context.Context, category, provider string, cutoff, now time.Time) ([]byte, error) {
	var raw []byte
	err := r.db.NewRaw(`UPDATE media_provider_cache SET retry_after=? WHERE (category,provider_code,digest) IN (
 SELECT category,provider_code,digest FROM media_provider_cache
 WHERE category=? AND provider_code=? AND checked_at<=? AND (retry_after IS NULL OR retry_after<=?)
 ORDER BY checked_at,digest LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING request`, now.Add(15*time.Minute), category, provider, cutoff, now).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}
