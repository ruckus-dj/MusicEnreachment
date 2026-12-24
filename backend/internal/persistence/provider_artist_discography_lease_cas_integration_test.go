//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// The competing transaction runs immediately before the conditional write, on
// a separate connection. A timeout also detects an earlier blocking owner read.
type discographyCASRaceHook struct {
	target      string
	change      func(context.Context) error
	fired       bool
	err         error
	lockingRead string
}

func (h *discographyCASRaceHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "FROM OPERATION") &&
		(strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") ||
			strings.Contains(q, "FOR NO KEY UPDATE") || strings.Contains(q, "FOR KEY SHARE")) {
		h.lockingRead = event.Query
	}
	if !h.fired && strings.HasPrefix(strings.TrimPrefix(q, "WITH OPERATION_WRITE AS ("), h.target) {
		h.fired = true
		changeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.err = h.change(changeCtx)
	}
	return ctx
}

func (*discographyCASRaceHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestArtistDiscographyClaimCASPostgreSQL(t *testing.T) {
	// Only the provider configuration is shared. Each race has its own artist,
	// operation and River job, with a separate transaction for the competing write.
	db := testpostgres.OpenMigratedWithRiver(t)

	provider, source := uuid.New(), uuid.New()
	exec := func(t *testing.T, ctx context.Context, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, t.Context(), `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','current')`)
	exec(t, t.Context(), `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(t, t.Context(), `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'musicbrainz','https://musicbrainz.test','current')`, source, provider)
	for _, action := range []string{"claim", "renew", "takeover"} {
		for _, replacement := range []string{"owner", "lease"} {
			if action == "claim" && replacement == "lease" {
				continue
			}
			for _, commit := range []bool{true, false} {
				name := action + "/" + replacement + "/rollback"
				if commit {
					name = action + "/" + replacement + "/commit"
				}
				t.Run(name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					artist, op := uuid.New(), uuid.New()
					var job int64
					if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
						VALUES ('provider_fetch_v1',?,'{}','running',1,now()) RETURNING id`, MusicBrainzFetchQueue).Scan(ctx, &job); err != nil {
						t.Fatal(err)
					}
					exec(t, ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
						VALUES (?,'provider_artist_release_browse','running','running','{}',1,?,7,?,'current',?)`,
						op, job, source, "artist-discography:"+artist.String())
					key := ArtistDiscographyKey{ProviderSourceID: source, ConfigurationIdentity: "current", ArtistMBID: artist.String()}
					owner := ArtistDiscographyOwner{Operation: &ProviderDeliveryFence{OperationID: op, Attempt: 1, RiverJobID: job, ExecutionEpoch: 7}}
					plain := NewProviderCacheRepository(db)
					var claim *ArtistDiscographyClaim
					if action != "claim" {
						var err error
						claim, _, err = plain.ClaimArtistDiscography(ctx, key, owner, time.Time{})
						if err != nil || claim == nil {
							t.Fatalf("initial claim: %v, %v", claim, err)
						}
						if action == "takeover" {
							exec(t, ctx, `UPDATE provider_artist_discography_lease SET expires_at=now()-interval '1 second' WHERE token=?`, claim.Token)
						}
					}
					newToken := uuid.New()
					hook := &discographyCASRaceHook{target: "UPDATE OPERATION SET UPDATED_AT"}
					if replacement == "lease" {
						hook.target = "UPDATE PROVIDER_ARTIST_DISCOGRAPHY_LEASE SET EXPIRES_AT"
						if action == "takeover" {
							hook.target = "UPDATE PROVIDER_ARTIST_DISCOGRAPHY_LEASE SET TOKEN"
						}
					}
					hook.change = func(changeCtx context.Context) error {
						tx, err := db.BeginTx(changeCtx, nil)
						if err != nil {
							return err
						}
						defer func() { _ = tx.Rollback() }()
						if replacement == "owner" {
							_, err = tx.ExecContext(changeCtx, `UPDATE operation SET provider_execution_epoch=8 WHERE id=?`, op)
						} else {
							_, err = tx.ExecContext(changeCtx, `UPDATE provider_artist_discography_lease SET token=? WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`, newToken, source, "current", artist.String())
						}
						if err != nil {
							return err
						}
						if commit {
							return tx.Commit()
						}
						return tx.Rollback()
					}
					// Compare complete rows so stale attempts cannot silently change timestamps
					// or other fields. For committed replacements, capture the winner's row.
					var beforeOp, beforeLease string
					readRows := func() (string, string) {
						t.Helper()
						var operation, lease string
						if err := db.NewRaw(`SELECT row_to_json(o)::text FROM operation o WHERE id=?`, op).Scan(ctx, &operation); err != nil {
							t.Fatal(err)
						}
						if err := db.NewRaw(`SELECT COALESCE((SELECT row_to_json(l)::text FROM provider_artist_discography_lease l WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?),'')`, source, "current", artist.String()).Scan(ctx, &lease); err != nil {
							t.Fatal(err)
						}
						return operation, lease
					}
					beforeOp, beforeLease = readRows()
					originalChange := hook.change
					hook.change = func(c context.Context) error {
						if err := originalChange(c); err != nil {
							return err
						}
						beforeOp, beforeLease = readRows()
						return nil
					}
					repo := NewProviderCacheRepository(db.WithQueryHook(hook))
					var err error
					if action != "renew" {
						var snapshot *ArtistDiscographySnapshot
						claim, snapshot, err = repo.ClaimArtistDiscography(ctx, key, owner, time.Time{})
						if snapshot != nil || (commit && claim != nil) || (!commit && claim == nil) {
							t.Errorf("claim=%v snapshot=%v", claim, snapshot)
						}
					} else {
						err = repo.RenewArtistDiscographyClaim(ctx, claim, owner)
					}
					if !hook.fired || hook.err != nil || hook.lockingRead != "" {
						t.Fatalf("race fired=%v error=%v locking owner read=%q", hook.fired, hook.err, hook.lockingRead)
					}
					if commit {
						want := ErrArtistDiscographyOwnerStale
						if replacement == "lease" {
							want = ErrArtistDiscographyClaimStale
							if action == "takeover" {
								want = ErrArtistDiscographyBusy
							}
						}
						if !errors.Is(err, want) {
							t.Fatalf("error=%v, want %v", err, want)
						}
						afterOp, afterLease := readRows()
						if beforeOp != afterOp || beforeLease != afterLease {
							t.Fatalf("stale attempt mutated rows: operation %s -> %s; lease %s -> %s", beforeOp, afterOp, beforeLease, afterLease)
						}
						var checkpoints, snapshots int
						if err := db.NewRaw(`SELECT (SELECT count(*) FROM artist_discography_checkpoint WHERE provider_source_id=?), (SELECT count(*) FROM provider_artist_discography WHERE provider_source_id=?)`, source, source).Scan(ctx, &checkpoints, &snapshots); err != nil {
							t.Fatal(err)
						}
						if checkpoints != 0 || snapshots != 0 {
							t.Fatalf("stale attempt wrote checkpoints=%d snapshots=%d", checkpoints, snapshots)
						}
					} else {
						if err != nil {
							t.Fatalf("rollback winner did not progress: %v", err)
						}
						_, afterLease := readRows()
						if afterLease == "" || afterLease == beforeLease {
							t.Fatalf("rollback winner did not write lease: before=%s after=%s", beforeLease, afterLease)
						}
					}
				})
			}
		}
	}
}
