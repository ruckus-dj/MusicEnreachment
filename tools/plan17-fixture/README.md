# Plan 17 M06 MusicBrainz fixture

Test-only in-memory provider, not an application, database, or second stand. It does not open files, make upstream calls, log requests or store headers, queries, credentials or music. Events contain only endpoint category, direct-lookup MBID, status and timing. Use it only on a trusted local Docker network: its unauthenticated control API and all interfaces inside the container are intentionally exposed to network peers. Do not configure any credentials for it.

## Run with the existing stand (only when authorized)

From the repository root, with the **existing** `melotrove-go-test-stand` network already present:

```sh
docker run --rm --name plan17-mb-fixture --network melotrove-go-test-stand_default \
  -p 127.0.0.1:8788:8788 -v "$PWD/tools/plan17-fixture:/fixture:ro" \
  node:22-alpine node /fixture/server.mjs
```

This only starts a disposable provider container on the existing network; it does not start, copy or reset the stand. Stop it with Ctrl-C after testing. In the existing app's MusicBrainz settings choose **self-hosted**, website base `http://plan17-mb-fixture:8788` (not `/ws/2`), and no basic auth. `localhost` inside app refers to the app container, not the host. The fixture answers the app's fixed connectivity probe. Change and restore saved settings only with owner authorization; provider configuration identity/cache effects are real. Configure self-hosted throttling deliberately for measurements and record it; the fixture has no rate limit. Published host port is loopback-only; never expose it publicly. For a host-native app use `http://127.0.0.1:8788` instead.

## Corpus and behavior

Cold scan candidate: `/downloads/music/кис-кис/2025 - Классики` (three MP3s: счастливый человек, классики, спасибо; 2025-09-29). The fixture's synthetic MBIDs are not tags in these files: use search/manual matching to bind them; no AcoustID fixture is provided. Input remains read-only. Track lengths are rounded milliseconds from local metadata. Names are Unicode-normalized for matching. All IDs are synthetic and should never be submitted to a real MusicBrainz server.

- artist `11111111-1111-4111-8111-111111111111`
- release `22222222-2222-4222-8222-222222222222`
- recordings `33333333-3333-4333-8333-333333333331` through `33333333-3333-4333-8333-333333333333`
- replacement artist `aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa`, release `bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb`, recording `cccccccc-cccc-4ccc-8ccc-cccccccccccc` (third recording), and recording `dddddddd-dddd-4ddd-8ddd-dddddddddddd` (first recording)

Supports `/ws/2/{artist,release,recording}/{id}` lookups, artist/release/recording search, paginated artist release browse, and an empty genre catalog. Search returns the fixed corpus irrespective of query, not a Lucene implementation. Browse only recognizes the fixture artist. Unknown lookup IDs return 404. Replacement entities are available independently, with the corresponding original data but a new top-level ID. The first and third recordings can redirect to their replacements, `dddd...` and `cccc...` respectively; the second has no separate replacement. Nested credits continue to reference original entities, so this is not a full merged graph. This allows preparing replacement/conflict conditions in the app, but does not itself create those conditions.

Set mode and exact direct-lookup target atomically (all three fields required):

```sh
curl -sS -X POST http://127.0.0.1:8788/__fixture/config \
  -d '{"mode":"same-path","target":"release:22222222-2222-4222-8222-222222222222","delayMs":0}'
curl -sS http://127.0.0.1:8788/__fixture/state
curl -sS -X POST http://127.0.0.1:8788/__fixture/reset
```

Modes: `stable` (baseline), `same-path` (adds release disambiguation `fixture edition` only; raw release and track titles unchanged), `changed-path` (release title changes), `503` (all provider requests), `404` and `redirect` (only selected direct lookup). The changed snapshots apply consistently to searches, browse and lookups; target only selects the fault/redirect entity, not snapshot scope. For `404` choose `artist:<artist id>`, `release:<release id>`, or `recording:<one of three recording ids>`. A `redirect` is a same-origin HTTP 301 to the corresponding replacement and only accepts entities with a replacement. `delayMs` is 0–30000 and delays every provider request. Once the direct release refresh is accepted and provider metadata is authoritative, `same-path` can change the app's ALBUM tag from `классики` to `классики (fixture edition)` without changing the raw path title or depending on genre mapping. This is not a guarantee of republishing: local overrides, path template, accepted refresh and versioning determine actual outcomes.

`redirect-conflict` is available for recording targets only. It points at a different recording on the same fixture release. Once both positions have local recording bindings, this exercises a redirect whose target already has a different local owner.

State reports per-category counts and per-request UTC start/status/elapsed milliseconds (including configured delay, excluding app network/queue/DB); reset clears measurements without changing configuration. Counts include connectivity and genre requests; reset after setup and distinguish retries by entity. In-flight events have status 0 until response. State exists only for this process and grows with requests; reset between bounded experiments. Control requests themselves are not counted. Do not put credentials in URLs or control bodies. For acceptance record app queue/DB measurements separately, and do not infer them from these HTTP timings.

Run isolated tests without the stand: `node --test tools/plan17-fixture/server.test.mjs`.
