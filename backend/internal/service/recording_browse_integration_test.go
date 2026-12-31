//go:build integration

package service

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// The card, its proof and the direct cache compete on one PostgreSQL reservation.
func TestRecordingBrowseAndLookupPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	const key = "recording-lookup:" + recordingMBID
	const genreID = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	const zero = "00000000-0000-0000-0000-000000000000"
	const releases = `[{"id":"` + releaseMBID + `","title":"Album"}]`
	var title string
	transport := MusicBrainzTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fields := fmt.Sprintf(`"id":%q,"title":%q,"length":null,"artist-credit":[],"genres":[{"id":%q,"name":"rock"}],"isrcs":[],"relations":[]`, recordingMBID, title, genreID)
		switch r.URL.Path {
		case "/ws/2/release/" + releaseMBID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Album","media":[{"position":1,"track-count":1,"track-offset":0,
				"tracks":[{"id":%q,"number":"1","position":1,"title":"Track","recording":{"id":%q,"title":"Embedded"}}]}]}`,
				releaseMBID, trackMBID, recordingMBID)
		case "/ws/2/recording":
			_, _ = fmt.Fprintf(w, `{"recording-offset":0,"recording-count":1,"recordings":[{%s}]}`, fields)
		case "/ws/2/recording/" + recordingMBID:
			_, _ = fmt.Fprintf(w, `{%s,"releases":%s}`, fields, releases)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	fetch, config, source := newMusicBrainzFetch(t, db, transport)
	if _, err := fetch.LookupRelease(ctx, releaseMBID); err != nil {
		t.Fatal(err)
	}
	var revision int64
	if err := db.NewRaw(`SELECT content_revision FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=? AND complete`,
		source.ID, releaseMBID).Scan(ctx, &revision); err != nil {
		t.Fatal(err)
	}
	provider, err := fetch.factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	response := func(browse bool, name string, step int64) persistence.ProviderSuccessfulResponse {
		t.Helper()
		ticket, err := fetch.cache.BeginRefresh(ctx, source.ID, key, config.Identity)
		if err != nil {
			t.Fatal(err)
		}
		title = name
		result := persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Unix(step, 0).UTC()}
		if browse {
			items, err := provider.BrowseRecordingsByRelease(ctx, releaseMBID, []string{recordingMBID})
			if err != nil {
				t.Fatal(err)
			}
			item := items[recordingMBID]
			result.Browse = &persistence.RecordingBrowseObservation{Item: item, Revision: revision}
			result.Payload = item.Raw
			result.Graph, err = normalizeBrowsedRecording(item)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			lookup, err := provider.LookupRecording(ctx, recordingMBID)
			if err != nil {
				t.Fatal(err)
			}
			result.Payload = lookup.Raw
			result.Graph, err = NormalizeMusicBrainzRecordingLookup(lookup)
			if err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	save := func(result persistence.ProviderSuccessfulResponse) {
		t.Helper()
		if err := fetch.cache.ApplySuccessfulResponse(ctx, result); err != nil {
			t.Fatal(err)
		}
	}
	reader := persistence.NewSetupManagerRepository(db)
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity}
	readable := func(want bool) {
		t.Helper()
		ready, err := fetch.cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, "recording", recordingMBID)
		if err != nil || ready != want {
			t.Fatalf("SQL recording readiness=%t want=%t err=%v", ready, want, err)
		}
		deps, missing, err := reader.ReadMatchingRequiredRecordingCards(ctx, scope, []string{recordingMBID})
		if err != nil || (len(missing) == 0) != want || (len(deps.Entities) == 1) != want {
			t.Fatalf("want readable=%t, got dependencies=%v missing=%v err=%v", want, deps, missing, err)
		}
	}
	check := func(card persistence.ProviderSuccessfulResponse, version, checked, fetched int64) {
		t.Helper()
		readable(true)
		marker := persistence.DirectRecordingLookupEvidence
		if card.Browse != nil {
			marker = persistence.RecordingBrowseEvidence
		}
		var ok bool
		err := db.NewRaw(`SELECT e.content_revision=? AND e.last_successful_check_at=?
			AND (e.field_evidence->?->>'fetch_order')::bigint=?
			AND e.raw_source=?::jsonb AND e.fields->>'title' = e.raw_source->>'title'
			AND e.fields->'genres'=e.raw_source->'genres'
			AND (e.fields->'releases') IS NOT DISTINCT FROM CASE WHEN ? THEN ?::jsonb END
			AND (c.accepted_generation IS NOT NULL)=?
			AND (c.accepted_generation IS NULL OR c.payload=e.raw_source)
			AND c.fetched_at IS NOT DISTINCT FROM CASE WHEN ? THEN ?::timestamptz END
			FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id
			WHERE e.provider_source_id=? AND e.entity_kind='recording' AND e.provider_key=? AND c.cache_key=?`,
			version, time.Unix(checked, 0).UTC(), marker, card.Ticket.FetchOrder,
			string(card.Payload), fetched != 0, releases, card.Browse == nil,
			fetched != 0, time.Unix(fetched, 0).UTC(), source.ID, recordingMBID, key).Scan(ctx, &ok)
		if err != nil || !ok {
			t.Fatalf("want card %s revision=%d checked=%d cached at=%d: %v", card.Payload, version, checked, fetched, err)
		}
	}

	const browse, direct = true, false
	first := response(browse, "Old", 1)
	save(first)
	check(first, 1, 1, 0)
	old := response(direct, "Old", 2)
	save(old)
	check(old, 2, 2, 2)
	save(response(browse, "Old", 3))
	check(old, 2, 3, 2)

	changed := response(browse, "New", 4)
	save(changed)
	check(changed, 3, 4, 2)
	late := response(browse, "Lost", 6)
	current := response(direct, "New", 5)
	save(current)
	if err := fetch.cache.ApplySuccessfulResponse(ctx, late); err == nil || !strings.Contains(err.Error(), "refresh generation is stale") {
		t.Fatalf("late browse: %v", err)
	}
	check(current, 3, 5, 5)

	// A new reservation must not displace the accepted card, its cache or
	// freshness if either wire evidence or the projected fields are corrupt.
	rejected := response(direct, "Rejected", 6)
	payload := rejected.Payload
	rejected.Payload = []byte(strings.Replace(string(payload), genreID, zero, 1))
	if err := fetch.cache.ApplySuccessfulResponse(ctx, rejected); err == nil || !strings.Contains(err.Error(), "invalid recording lookup") {
		t.Fatalf("invalid genre payload: %v", err)
	}
	rejected.Payload = payload
	entity := &rejected.Graph.Entities[0]
	entity.Fields = []byte(strings.Replace(string(entity.Fields), genreID, zero, 1))
	if err := fetch.cache.ApplySuccessfulResponse(ctx, rejected); err == nil || !strings.Contains(err.Error(), "lookup graph") {
		t.Fatalf("invalid projected genre: %v", err)
	}
	check(current, 3, 5, 5)

	// A cached body alone cannot repair invalid evidence.
	for i, marker := range []string{
		`{"authority":3,"fetch_order":0}`,
		`{"authority":"3","fetch_order":7}`,
		`{"authority":3,"fetch_order":9223372036854775808}`,
	} {
		if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity
			SET field_evidence=jsonb_set(field_evidence, ARRAY[?], ?::jsonb)
			WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
			persistence.DirectRecordingLookupEvidence, marker, source.ID, recordingMBID); err != nil {
			t.Fatal(err)
		}
		readable(false)
		step := int64(7 + i)
		fresh := response(direct, "New", step)
		save(fresh)
		check(fresh, 3, step, step)
	}
}
