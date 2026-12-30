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
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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

type recordingHandoffObserver struct {
	musicbrainz.DeliveryExecutor
	committed func()
}

func (o recordingHandoffObserver) Retry(ctx context.Context, req musicbrainz.DeliveryRequest, out musicbrainz.DeliveryOutcome, at time.Time) error {
	if err := o.DeliveryExecutor.Retry(ctx, req, out, at); err != nil {
		return err
	}
	o.committed() // Before the provider returns ErrDeliveryDeferred to its caller.
	return nil
}

// Compare committed operations and actual River jobs across a delivery retry.
// Each case starts with the same track layout and no recording cards.
func TestRecordingQueuePostgreSQL(t *testing.T) {
	ids := []string{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", "10000000-0000-4000-8000-000000000003"}
	for _, name := range []string{"browse=false", "browse=true", "forbidden", "enrichment", "restart"} {
		t.Run(name, func(t *testing.T) {
			restart := name == "restart"
			forbidden := name == "forbidden"
			batch, enrichment := name == "browse=true", name == "enrichment" || forbidden || restart
			release := releaseMBID
			if forbidden {
				release = "00000000-0000-4000-8000-000000000002"
			} else if restart {
				release = "00000000-0000-4000-8000-000000000003"
			}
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
			browses, lookups := 0, 0
			outage := false
			response := MusicBrainzTestTransport(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if outage {
					switch r.URL.Path {
					case "/ws/2/recording":
						browses++
					case "/ws/2/recording/" + ids[0]:
						if browses != 1 {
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
				case "/ws/2/release/" + release:
					_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Album","media":[{"position":1,"track-count":4,"track-offset":0,"tracks":[%s]}]}`, release, strings.Join(tracks, ","))
				case "/ws/2/recording":
					browses++
					if r.URL.Query().Get("release") != release {
						t.Errorf("unexpected browse release %q", r.URL.Query().Get("release"))
					}
					if restart {
						start := 0
						if r.URL.Query().Get("offset") == "2" {
							start = 2
						}
						_, _ = fmt.Fprintf(w, `{"recording-count":4,"recording-offset":%d,"recordings":[%s]}`, start, strings.Join(items[start:start+2], ","))
						return
					}
					if forbidden {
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
			})
			var offsets []string
			transport := galleryFlightTransport(func(req *http.Request) (*http.Response, error) {
				if restart && req.URL.Path == "/ws/2/recording" {
					offsets = append(offsets, req.URL.Query().Get("offset"))
					if len(offsets) == 2 {
						return nil, syscall.ECONNRESET
					}
				}
				return response.RoundTrip(req)
			})
			fetch, config, source := newMusicBrainzFetch(t, db, transport)
			if _, err := fetch.LookupRelease(ctx, release); err != nil {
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
				if b.Args.MBID != release || !slices.Equal(b.Args.RecordingIDs, ids) {
					t.Fatalf("browse args=%+v", b.Args)
				}
				if restart {
					scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity}
					root := b.ID
					orders := make([]int64, len(ids))
					// Recreate the service and executor for every physical delivery.
					// Only the database carries page bytes and reservation counters.
					for i := 0; i < 3; i++ {
						if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp(),
							scheduled_at=clock_timestamp() WHERE id=? AND state IN ('available','scheduled');
							UPDATE provider_musicbrainz_delivery SET scheduled_at=clock_timestamp() WHERE job_id=? AND state='pending'`, b.ID, b.ID); err != nil {
							t.Fatal(err)
						}
						row, err := client.JobGet(ctx, b.ID)
						if err != nil {
							t.Fatal(err)
						}
						// Observe the committed handoff from a separate connection before
						// the service can see the signal, then again after a lost ACK.
						successor := func() int64 {
							t.Helper()
							var id int64
							// Bun truncates to microseconds. River's pq.Array preserves
							// nanoseconds, so PostgreSQL may round the same instant up.
							err := db.NewRaw(`SELECT n.id FROM river_job p
								JOIN river_job n ON n.id=(p.metadata->>'mb_successor')::bigint
								JOIN provider_musicbrainz_delivery j ON j.job_id=n.id AND j.obligation=n.metadata->>'mb_scope'
								JOIN provider_musicbrainz_enrichment e ON e.provider_source_id=? AND e.configuration_identity=?
									AND e.predecessor_kind='release' AND e.predecessor_mbid=?
								WHERE p.id=? AND p.state='completed' AND p.finalized_at IS NOT NULL
									AND n.kind=p.kind AND n.args=p.args AND n.state IN ('available','scheduled')
									AND (n.metadata->>'mb_root')::bigint=?
									AND j.state='pending' AND j.attempts=? AND j.reason=?
									AND n.scheduled_at BETWEEN j.scheduled_at AND j.scheduled_at + interval '1 microsecond'
									AND (SELECT count(*) FROM river_job WHERE kind=p.kind AND args=p.args)=?
									AND (SELECT count(*) FROM provider_musicbrainz_delivery WHERE obligation=j.obligation AND state='pending')=1
									AND EXISTS (SELECT 1 FROM provider_musicbrainz_delivery WHERE obligation=j.obligation
										AND job_id=? AND state='complete' AND attempts=1 AND status=200)
									AND (SELECT count(*) FROM jsonb_each(e.outstanding_deliveries) AS refs(k,v)
										WHERE jsonb_exists(n.args->'recording_ids',k) AND v=to_jsonb(n.id))=?`,
								source.ID, config.Identity, release, row.ID, root, i, []string{"continuation", "network_failure"}[i],
								i+2, root, len(ids)).Scan(ctx, &id)
							if err != nil || id == 0 {
								t.Fatalf("delivery %d missing atomic handoff: id=%d err=%v", i, id, err)
							}
							return id
						}
						var next int64
						executor := persistence.NewMusicBrainzDelivery(db, client, row, &b.Args)
						if i < 2 {
							executor = recordingHandoffObserver{executor, func() { next = successor() }}
						}
						options := musicbrainz.DeliveryOptions{Scope: row.Kind}
						delivery := musicbrainz.WithDelivery(ctx, executor, options)
						fetch = NewProviderFetchService(fetch.registry, NewProviderFactory(fetch.registry, nil, nil, &http.Client{Transport: transport}, nil), persistence.NewProviderCacheRepository(db))
						fetch.WithDurableOperations(setup, client)
						result := fetch.ExecuteCatalogEntity(delivery, b.Args)
						if i < 2 {
							// Ignore the result and redeliver the old stamp with fresh in-memory state.
							old := musicbrainz.WithDelivery(ctx, persistence.NewMusicBrainzDelivery(db, client, row, &b.Args), options)
							duplicate := fetch.ExecuteCatalogEntity(old, b.Args)
							if successor() != next || len(offsets) != i+1 || !errors.Is(duplicate, musicbrainz.ErrDeliveryDeferred) {
								t.Fatalf("old delivery %d next=%d offsets=%v err=%v", i, next, offsets, duplicate)
							}
							b.ID = next
						}
						if i < 2 && !errors.Is(result, musicbrainz.ErrDeliveryDeferred) || i == 2 && result != nil {
							t.Fatalf("delivery %d offsets=%v err=%v", i, offsets, result)
						}
						_, missing, err := setup.ReadMatchingRequiredRecordingCards(ctx, scope, ids)
						want := ids
						if i == 2 {
							want = ids[2:] // Conflicting duplicate on the final page.
						}
						if err != nil || !slices.Equal(missing, want) {
							t.Fatalf("delivery %d missing=%v err=%v", i, missing, err)
						}
						for k, id := range ids {
							var generation, order int64
							var browse, direct bool
							err := db.NewRaw(`SELECT c.generation,c.fetch_order,
								COALESCE((e.field_evidence->?->>'fetch_order')::bigint=c.fetch_order,false),
								c.accepted_generation IS NOT NULL OR c.payload IS NOT NULL OR COALESCE(jsonb_exists(e.field_evidence,?),false)
								FROM provider_response_cache c LEFT JOIN provider_source_entity e
								ON e.provider_source_id=c.provider_source_id AND e.entity_kind='recording' AND e.provider_key=?
								WHERE c.provider_source_id=? AND c.cache_key=?`,
								persistence.RecordingBrowseEvidence, persistence.DirectRecordingLookupEvidence, id,
								source.ID, "recording-lookup:"+id).Scan(ctx, &generation, &order, &browse, &direct)
							if i == 0 {
								orders[k] = order
							}
							// Only claimRecordingBrowse consumes a ticket, without replacing its order.
							accepted := i == 2 && k < 2
							wantGeneration := int64(1)
							if accepted {
								wantGeneration++
							}
							if err != nil || generation != wantGeneration || order <= 0 || order != orders[k] || browse != accepted || direct {
								t.Fatalf("delivery %d recording %s generation=%d order=%d original=%d browse=%t direct=%t err=%v",
									i, id, generation, order, orders[k], browse, direct, err)
							}
						}
					}
					if !slices.Equal(offsets, []string{"0", "2", "2"}) || lookups != 0 {
						t.Fatalf("offsets=%v direct=%d", offsets, lookups)
					}
					finish(b.ID, "completed")
					return
				}
				dispatch(0, 1)
				if forbidden {
					stamped := startStampedPublicationTestDelivery(t, ctx, db, b.ID, 1)
					row, err := client.JobGet(ctx, b.ID)
					if err != nil {
						t.Fatal(err)
					}
					executor := persistence.NewMusicBrainzDelivery(db, client, row, &b.Args)
					delivery := musicbrainz.WithDelivery(stamped, executor, musicbrainz.DeliveryOptions{Scope: row.Kind})
					err = fetch.ExecuteCatalogEntity(delivery, b.Args)
					code, status, _ := musicbrainz.FailureDiagnostic(err)
					if !musicbrainz.TerminalRequestFailure(err) || code != "http_status" || status != http.StatusForbidden || browses != 1 || lookups != 0 {
						t.Fatalf("403: browse=%d direct=%d err=%v", browses, lookups, err)
					}
					stamp, _ := deliverydiagnostic.ExecutionStampFromContext(stamped)
					if err := persistence.NewOperationDiagnosticStore(db.DB).RecordOutput(ctx, stamp, deliverydiagnostic.DeliveryOutput{
						Cancelled: true, Facts: deliverydiagnostic.Facts{Reason: code, HTTPStatus: status},
					}); err != nil {
						t.Fatal(err)
					}
					finish(b.ID, "cancelled")
				} else {
					if err := fetch.ExecuteCatalogEntity(ctx, b.Args); err != nil || browses != 1 || lookups != 0 {
						t.Fatalf("incomplete browse=%d direct=%d err=%v", browses, lookups, err)
					}
					finish(b.ID, "completed")
				}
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
				if forbidden {
					// Cancellation leaves only independent direct requests, one at a time.
					direct(dispatch(1, 1)[0], 0, musicbrainz.ErrInvalidResponse, "discarded")
					direct(dispatch(1, 1)[0], 1, nil, "completed")
					direct(dispatch(1, 1)[0], 2, nil, "completed")
				} else {
					direct(dispatch(2, 2)[0], 0, musicbrainz.ErrInvalidResponse, "discarded")
					jobs := dispatch(1, 2)
					direct(jobs[0], 1, nil, "completed")
					direct(jobs[1], 2, nil, "completed")
				}
				dispatch(0, 0)
				var batches int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND jsonb_exists(args,'recording_ids')`,
					b.Args.Kind()).Scan(ctx, &batches); err != nil || batches != 1 || browses != 1 {
					t.Fatalf("browse jobs=%d GET=%d err=%v", batches, browses, err)
				}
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

				// Duplicate deliveries retain the probe reservation across execution stamps.
				outage = true
				jobID := insertManual()
				for _, attempt := range []int{1, 2} {
					delivery := startStampedPublicationTestDelivery(t, ctx, db, jobID, attempt)
					err := fetch.ExecuteCatalogEntity(delivery, args)
					if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || browses != 1 || lookups != 1 {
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
					t.Logf("503 + duplicate delivery: operation=%d river_job=%d browse GET=%d direct GET=%d", operations, jobs, browses, lookups)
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
				// A 503 may land between the transport check and the SQL
				// reservation. Both the probe claim and debit must roll back.
				row, err := client.JobGet(ctx, next)
				if err != nil {
					t.Fatal(err)
				}
				server := [32]byte{1}
				until := time.Now().Add(120 * time.Second).Truncate(time.Microsecond)
				if err := fetch.cache.ExtendMusicBrainzServerCooldown(ctx, server, until); err != nil {
					t.Fatal(err)
				}
				var blocked persistence.RecordingProbe
				wire := persistence.WithRecordingProbeReservation(delivery, scope, true, ids[0], &blocked)
				executor := persistence.NewMusicBrainzDelivery(db, client, row, &args)
				n, err := executor.ReserveAttempt(wire, musicbrainz.DeliveryRequest{
					Fingerprint: strings.Repeat("a", 64), ServerSHA256: server, MaxAttempts: 1,
				})
				var cooldown *musicbrainz.ServerCooldownError
				var untouched bool
				if !errors.As(err, &cooldown) || !cooldown.Until.Equal(until) || n != 0 {
					t.Fatalf("late server deadline: attempt=%d err=%v", n, err)
				}
				if err := db.NewRaw(`SELECT NOT jsonb_exists(metadata,'recording_probe_mbid')
					AND NOT EXISTS (SELECT FROM provider_musicbrainz_delivery WHERE job_id=?) FROM river_job WHERE id=?`,
					next, next).Scan(ctx, &untouched); err != nil || !untouched {
					t.Fatalf("probe consumed during cooldown: untouched=%v err=%v", untouched, err)
				}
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
