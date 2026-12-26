//go:build integration

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type interruptedRecordingAdmission struct {
	*persistence.SetupManagerRepository
}

func (interruptedRecordingAdmission) StartOrReuseActiveProviderOperation(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs) (*persistence.Operation, error) {
	return nil, context.Canceled
}

// Compare committed operations and actual River jobs across a delivery retry.
// Each case starts with the same accepted release and no recording cards.
func TestRecordingQueuePostgreSQL(t *testing.T) {
	ids := []string{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003"}
	for _, name := range []string{"browse=false", "browse=true", "enrichment"} {
		t.Run(name, func(t *testing.T) {
			batch, enrichment := name == "browse=true", name == "enrichment"
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			var tracks, items []string
			for i, id := range []string{ids[0], ids[1], ids[2], ids[2]} {
				tracks = append(tracks, fmt.Sprintf(`{"id":"30000000-0000-4000-8000-%012d","number":"%d","position":%d,"title":"Track","recording":{"id":%q,"title":"Embedded"}}`, i+1, i+1, i+1, id))
				items = append(items, fmt.Sprintf(`{"id":%q,"title":"Song %d","artist-credit":[],"length":null,"genres":[],"relations":[],"isrcs":[]}`, id, i))
			}
			const exhaustedBrowse = 1 + 5 // Initial GET and all transport retries.
			browses, lookups := 0, 0
			outage := false
			fetch, config, source := newMusicBrainzFetch(t, db, MusicBrainzTestTransport(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if outage {
					switch r.URL.Path {
					case "/ws/2/recording":
						browses++
					case "/ws/2/recording/" + ids[0]:
						if browses != exhaustedBrowse {
							t.Errorf("probe after %d browse GETs", browses)
						}
						lookups++
					default:
						t.Errorf("unexpected GET during outage: %s", r.URL.Path)
					}
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				switch r.URL.Path {
				case "/ws/2/release/" + releaseMBID:
					_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Album","media":[{"position":1,"track-count":4,"track-offset":0,"tracks":[%s]}]}`, releaseMBID, strings.Join(tracks, ","))
				case "/ws/2/recording":
					browses++
					if enrichment && browses == 1 {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					page := items
					if enrichment {
						page = items[:2]
					}
					_, _ = fmt.Fprintf(w, `{"recording-count":%d,"recording-offset":0,"recordings":[%s]}`, len(page), strings.Join(page, ","))
				default:
					for i, id := range ids {
						if path.Base(r.URL.Path) == id && (!batch || i == 2) {
							lookups++
							if enrichment && i == 0 {
								_, _ = fmt.Fprint(w, `{}`)
								return
							}
							_, _ = fmt.Fprint(w, strings.TrimSuffix(items[i], "}")+`,"releases":[]}`)
							return
						}
					}
					t.Errorf("unexpected GET %s", r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			if _, err := fetch.LookupRelease(ctx, releaseMBID); err != nil {
				t.Fatal(err)
			}
			setup := persistence.NewSetupManagerRepository(db)
			fetch.WithDurableOperations(setup, client)
			if enrichment {
				type job struct {
					ID   int64
					Args persistence.MusicBrainzCatalogEntityArgs `bun:"args,type:jsonb"`
				}
				dispatch := func(inserted, active int) []job {
					t.Helper()
					n, err := fetch.cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
					if err != nil || n != inserted {
						t.Fatalf("inserted=%d want=%d err=%v", n, inserted, err)
					}
					var jobs []job
					if err := db.NewRaw(`SELECT id,args FROM river_job WHERE kind=? AND state='available' ORDER BY id`, (persistence.MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &jobs); err != nil || len(jobs) != active {
						t.Fatalf("jobs=%v want=%d err=%v", jobs, active, err)
					}
					return jobs
				}
				finish := func(id int64, state string) {
					t.Helper()
					if _, err := db.ExecContext(ctx, `UPDATE river_job SET state=?,finalized_at=now() WHERE id=?`, state, id); err != nil {
						t.Fatal(err)
					}
				}
				b := dispatch(1, 1)[0]
				if b.Args.MBID != releaseMBID || !slices.Equal(b.Args.RecordingIDs, ids) {
					t.Fatalf("browse args=%+v", b.Args)
				}
				if err := fetch.ExecuteCatalogEntity(ctx, b.Args); err == nil || browses != 1 || lookups != 0 {
					t.Fatalf("403: browse=%d direct=%d err=%v", browses, lookups, err)
				}
				dispatch(0, 1)
				if err := fetch.ExecuteCatalogEntity(ctx, b.Args); err != nil || browses != 2 || lookups != 0 {
					t.Fatalf("incomplete browse=%d direct=%d err=%v", browses, lookups, err)
				}
				finish(b.ID, "completed")
				direct := func(d job, i int, want error, state string) {
					t.Helper()
					if d.Args.MBID != ids[i] || len(d.Args.RecordingIDs) != 0 {
						t.Fatalf("direct args=%+v want=%s", d.Args, ids[i])
					}
					if err := fetch.ExecuteCatalogEntity(ctx, d.Args); !errors.Is(err, want) || lookups != i+1 {
						t.Fatalf("direct %s GET=%d err=%v want=%v", ids[i], lookups, err, want)
					}
					finish(d.ID, state)
				}
				direct(dispatch(2, 2)[0], 0, musicbrainz.ErrInvalidResponse, "discarded")
				jobs := dispatch(1, 2)
				direct(jobs[0], 1, nil, "completed")
				direct(jobs[1], 2, nil, "completed")
				dispatch(0, 0)
				_, missing, err := setup.ReadMatchingRequiredRecordingCards(ctx, persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity}, ids)
				if err != nil || !slices.Equal(missing, ids[:1]) {
					t.Fatalf("missing=%v err=%v", missing, err)
				}
				return
			}
			wantD, wantB := 3, 0
			if batch {
				wantD, wantB = 1, 1
				args := persistence.MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: config.Identity, EntityKind: "recording", MBID: releaseMBID, RecordingIDs: ids, Manual: true}
				opts := args.InsertOpts()
				opts.Priority = 1
				insertManual := func() int64 {
					t.Helper()
					result, err := client.Insert(ctx, args, &opts)
					if err != nil || result.UniqueSkippedAsDuplicate {
						t.Fatalf("insert manual batch: result=%v err=%v", result, err)
					}
					return result.Job.ID
				}
				remove := func(id int64) {
					t.Helper()
					if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, id); err != nil {
						t.Fatal(err)
					}
				}

				// River retries retain the probe reservation across execution stamps.
				outage = true
				jobID := insertManual()
				for _, attempt := range []int{1, 2} {
					delivery := startStampedPublicationTestDelivery(t, ctx, db, jobID, attempt)
					err := fetch.ExecuteCatalogEntity(delivery, args)
					if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || browses != exhaustedBrowse || lookups != 1 {
						t.Fatalf("attempt=%d browse=%d direct=%d err=%v", attempt, browses, lookups, err)
					}
				}
				checkNoFanOut := func(wantJobs int) {
					t.Helper()
					var operations, jobs int
					if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation WHERE kind='provider_recording_lookup'),
						(SELECT count(*) FROM river_job WHERE queue=?)`, persistence.MusicBrainzFetchQueue).Scan(ctx, &operations, &jobs); err != nil {
						t.Fatal(err)
					}
					t.Logf("503 + retry: operation=%d river_job=%d browse GET=%d direct GET=%d", operations, jobs, browses, lookups)
					if operations != 0 || jobs != wantJobs {
						t.Fatalf("failed probe triggered fan-out: operation=%d river_job=%d want=%d", operations, jobs, wantJobs)
					}
				}
				checkNoFanOut(1)
				// Only one job with these args can be active in River's unique index.
				setActive := func(id int64, active bool) {
					t.Helper()
					query := `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`
					if active {
						query = `UPDATE river_job SET state='available',finalized_at=NULL WHERE id=?`
					}
					if _, err := db.ExecContext(ctx, query, id); err != nil {
						t.Fatal(err)
					}
				}
				setActive(jobID, false)

				// A new explicit request gets one probe, even with competing claims.
				next := insertManual()
				delivery := startStampedPublicationTestDelivery(t, ctx, db, next, 1)
				scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity}
				var wg sync.WaitGroup
				var claimed [2]bool
				var probes [2]string
				for i := range claimed {
					wg.Go(func() {
						claim, won, err := fetch.cache.RecordingProbe(delivery, scope, true, ids[i])
						id := claim.MBID
						if err != nil || won && id != ids[i] {
							t.Errorf("claim %s: probe=%s won=%t err=%v", ids[i], id, won, err)
						}
						probes[i], claimed[i] = id, won
					})
				}
				wg.Wait()
				if next == jobID || claimed[0] == claimed[1] || probes[0] != probes[1] {
					t.Fatalf("jobs=%d/%d claims=%v probes=%v", jobID, next, claimed, probes)
				}
				remove(next)

				outage, browses, lookups = false, 0, 0
				external := insertManual()
				externalCtx := startStampedPublicationTestDelivery(t, ctx, db, external, 1)
				fetch.WithDurableOperations(interruptedRecordingAdmission{setup}, client)
				if err := fetch.ExecuteCatalogEntity(externalCtx, args); !errors.Is(err, context.Canceled) {
					t.Fatalf("expected interruption: %v", err)
				}
				fetch.WithDurableOperations(setup, client)
				// An independent browse filling the same card cannot turn the
				// failed probe into permission to enqueue the remaining lookup.
				_, missing, err := setup.ReadMatchingRequiredRecordingCards(ctx, scope, ids)
				if err != nil || !slices.Equal(missing, ids[2:]) {
					t.Fatalf("after independent browse: missing=%v err=%v", missing, err)
				}
				setActive(external, false)
				setActive(jobID, true)
				retry := startStampedPublicationTestDelivery(t, ctx, db, jobID, 3)
				if err := fetch.ExecuteCatalogEntity(externalCtx, args); err == nil || browses != 1 || lookups != 0 {
					t.Fatalf("obsolete delivery admitted work: browse=%d direct=%d err=%v", browses, lookups, err)
				}
				if err := fetch.ExecuteCatalogEntity(retry, args); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || browses != 1 || lookups != 0 {
					t.Fatalf("retry after independent browse: browse=%d direct=%d err=%v", browses, lookups, err)
				}
				checkNoFanOut(2)
				remove(jobID)
				setActive(external, true)
				externalCtx = startStampedPublicationTestDelivery(t, ctx, db, external, 2)
				if err := fetch.ExecuteCatalogEntity(externalCtx, args); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, id := range ids {
					if _, err := fetch.StartProviderOperation(ctx, "recording_lookup", id, 0, 0, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			var ops []struct {
				ID         uuid.UUID
				RiverJobID int64
			}
			if err := db.NewRaw(`SELECT id,river_job_id FROM operation WHERE kind='provider_recording_lookup'`).Scan(ctx, &ops); err != nil {
				t.Fatal(err)
			}
			var jobs int
			if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE queue=? AND kind IN ('provider_fetch_v1','musicbrainz_catalog_entity_v1')`, persistence.MusicBrainzFetchQueue).Scan(ctx, &jobs); err != nil {
				t.Fatal(err)
			}
			operations := NewOperationsWithRiver(setup, client)
			for _, op := range ops {
				if err := fetch.ExecuteDurableOperationDelivery(ctx, operations, op.ID, op.RiverJobID, 1, 3); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("operation=%d river_job=%d browse GET=%d direct GET=%d", len(ops), jobs, browses, lookups)
			if len(ops) != wantD || jobs != wantD+wantB || browses != wantB || lookups != wantD {
				t.Fatal("unexpected delivery counts")
			}
			_, missing, err := setup.ReadMatchingRequiredRecordingCards(ctx, persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity}, ids)
			if err != nil || len(missing) != 0 {
				t.Fatalf("missing=%v err=%v", missing, err)
			}
		})
	}
}
