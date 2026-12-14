//go:build integration

package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type afterProviderRead struct {
	query string
	run   func()
}

func (*afterProviderRead) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *afterProviderRead) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if hook.run != nil && event.Err == nil && strings.Contains(event.Query, hook.query) {
		run := hook.run
		hook.run = nil
		run()
	}
}

func TestProviderCacheConcurrentIdenticalReceipt(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	ticket, err := repo.BeginRefresh(ctx, source.ID, "other:"+uuid.NewString(), source.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	response := ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: json.RawMessage(`{"value":1}`)}
	var winner []byte
	hook := &afterProviderRead{query: "SELECT generation, fetch_order, accepted_generation", run: func() {
		writer, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		winner, err = repo.ApplySuccessfulResponseWithAcceptedPayload(writer, response)
		if err != nil {
			t.Fatalf("concurrent success: %v", err)
		}
	}}
	other := NewProviderCacheRepository(db.WithQueryHook(hook))
	got, err := other.ApplySuccessfulResponseWithAcceptedPayload(ctx, response)
	if err != nil || len(winner) == 0 || !json.Valid(got) {
		t.Fatalf("concurrent replay: winner=%s replay=%s err=%v", winner, got, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, got); err != nil || !bytes.Equal(compact.Bytes(), winner) {
		t.Fatalf("replayed different content: winner=%s replay=%s err=%v", winner, got, err)
	}
}

// Exercise the conditional writes themselves so the remaining graph readers
// cannot serialize this race before either statement reaches the reservation.
func TestMusicBrainzFirstOutcomeWriteOrder(t *testing.T) {
	for _, issueFirst := range []bool{false, true} {
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("issueFirst=%t/commit=%t", issueFirst, commit), func(t *testing.T) {
				t.Parallel()
				db := testpostgres.OpenMigrated(t)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				repo, source := seedMusicBrainzMergeSource(t, ctx, db)
				ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+uuid.NewString(), source.ConfigurationIdentity)
				if err != nil {
					t.Fatal(err)
				}
				claim := func(tx bun.Tx, issue bool) error {
					if issue {
						ok, err := claimMusicBrainzLookupIssue(ctx, tx, ticket, MusicBrainzLookupIssue{Status: MusicBrainzLookupNotFound})
						if err == nil && !ok {
							return fmt.Errorf("unexpected replay")
						}
						return err
					}
					response := ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: json.RawMessage(`{"name":"artist"}`)}
					digest := sha256.Sum256(response.Payload)
					return claimProviderSuccess(ctx, tx, response, digest[:], false, true)
				}
				first, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = first.Rollback() }()
				var pid int
				if err := first.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
					t.Fatal(err)
				}
				if err := claim(first, issueFirst); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					done <- db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error { return claim(tx, !issueFirst) })
				}()
				waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
				if commit {
					err = first.Commit()
				} else {
					err = first.Rollback()
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := <-done; (err != nil) != commit || (err != nil && !strings.Contains(err.Error(), "stale")) {
					t.Fatalf("second writer after first commit=%t: %v", commit, err)
				}
				var issue, accepted bool
				if err := db.NewRaw(`SELECT lookup_issue_generation IS NOT DISTINCT FROM generation,
					accepted_generation IS NOT DISTINCT FROM generation FROM provider_response_cache
					WHERE provider_source_id=? AND cache_key=?`, source.ID, ticket.CacheKey).Scan(ctx, &issue, &accepted); err != nil {
					t.Fatal(err)
				}
				if issue == accepted || issue != (issueFirst == commit) {
					t.Fatalf("issue=%t accepted=%t", issue, accepted)
				}
			})
		}
	}
}

func TestMusicBrainzFirstOutcomeConcurrentPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "first-outcome", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "first-outcome"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?) ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	reserve := func() ProviderRefreshTicket {
		t.Helper()
		ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+id, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	ticket := reserve()
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Concurrent","sort-name":"Concurrent"}`, id))
	response := ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: body}
	issue := MusicBrainzLookupIssue{Status: MusicBrainzLookupNotFound, ObservedAt: time.Now().UTC()}
	start := make(chan struct{})
	successResult, issueResult := make(chan error, 1), make(chan error, 1)
	go func() { <-start; successResult <- repo.ApplySuccessfulResponse(ctx, response) }()
	go func() { <-start; issueResult <- repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue) }()
	close(start)
	successErr, issueErr := <-successResult, <-issueResult
	if (successErr == nil) == (issueErr == nil) {
		t.Fatalf("want exactly one outcome: success=%v issue=%v", successErr, issueErr)
	}
	loser := successErr
	if loser == nil {
		loser = issueErr
	}
	if message := loser.Error(); !strings.Contains(message, "stale") && !strings.Contains(message, "settled") && !strings.Contains(message, "conflicting") {
		t.Fatalf("unexpected losing outcome error: %v", loser)
	}
	found, err := repo.GetMusicBrainzLookupIssue(ctx, source.ID, source.ConfigurationIdentity, "artist", id)
	if err != nil {
		t.Fatal(err)
	}
	if (found != nil) != (issueErr == nil) {
		t.Fatalf("issue state inconsistent with winner: issue=%+v success=%v issueErr=%v", found, successErr, issueErr)
	}
	if issueErr == nil {
		if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
			t.Fatalf("exact issue replay: %v", err)
		}
	}
	// A later reservation is independent of either old outcome. The stale issue
	// must not overwrite it or erase its newly accepted payload.
	fresh := reserve()
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err == nil {
		t.Fatal("old issue accepted after fresh reservation")
	}
	response.Ticket = fresh
	if err := repo.ApplySuccessfulResponse(ctx, response); err != nil {
		t.Fatalf("fresh success: %v", err)
	}
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err == nil {
		t.Fatal("old issue accepted after fresh success")
	}
	cached, err := repo.GetCachedResponse(ctx, source.ID, ticket.CacheKey)
	if err != nil || cached == nil {
		t.Fatalf("fresh cached response: %+v, %v", cached, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, cached.Payload); err != nil || compact.String() != string(body) {
		t.Fatalf("fresh payload changed: %s, %v", cached.Payload, err)
	}
}

func TestMusicBrainzFirstOutcomeReplayAfterMergePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "first-merge", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "first-merge"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?) ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	old, target := uuid.NewString(), uuid.NewString()
	hash := bytes.Repeat([]byte{1}, 32)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'target')`, uuid.New(), source.ProviderID, target)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'artist',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`, source.ID, source.ProviderID, target, target)
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`, source.ID, source.ProviderID, "artist-lookup:"+target, target, hash, source.ConfigurationIdentity)
	ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+old, source.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	issue := MusicBrainzLookupIssue{Status: MusicBrainzLookupReplacementPending, ReplacementMBID: target, ObservedAt: time.Now().UTC()}
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
		t.Fatalf("exact replay before merge: %v", err)
	}
	exec(`UPDATE provider_source_entity SET last_successful_check_at=clock_timestamp() WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, target)
	merge := musicBrainzMerge{Source: source, Kind: "artist", OldMBID: old, TargetMBID: target, IssueFetchOrder: ticket.FetchOrder, TargetContentRevision: 1, TargetAcceptedGeneration: 1, TargetPayloadSHA256: hash}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzArtistBinding); err != nil || conflict != "" {
		t.Fatalf("accept merge: conflict=%q err=%v", conflict, err)
	}
	found, err := repo.GetMusicBrainzLookupIssue(ctx, source.ID, source.ConfigurationIdentity, "artist", old)
	if err != nil || found != nil {
		t.Fatalf("merge did not delete redirect: %+v, %v", found, err)
	}
	// The receipt survives issue removal. A replay is idempotent and a
	// contradictory result cannot take over the consumed reservation.
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
		t.Fatalf("replay consumed redirect: %v", err)
	}
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, MusicBrainzLookupIssue{
		Status: MusicBrainzLookupNotFound, ObservedAt: time.Now(),
	}); err == nil {
		t.Fatal("not-found replaced a consumed redirect")
	}
	if err := repo.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now(),
		Payload: json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Old","sort-name":"Old"}`, old)),
	}); err == nil || !strings.Contains(err.Error(), "settled") {
		t.Fatalf("success after consumed redirect: %v", err)
	}
	found, err = repo.GetMusicBrainzLookupIssue(ctx, source.ID, source.ConfigurationIdentity, "artist", old)
	if err != nil || found != nil {
		t.Fatalf("replay recreated consumed redirect: %+v, %v", found, err)
	}
}
