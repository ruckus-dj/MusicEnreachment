//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func TestFallbackLookupReuseIgnoresReservationAndPreservesReceiptPostgreSQL(t *testing.T) {
	testAutomaticFallbackFiniteFlowWithDatabase(t, false, false, false, false, nil, nil, nil,
		func(t *testing.T, ctx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository,
			_ *service.MatchingAcquisitionService, runID, requestID uuid.UUID, _ int64, _ persistence.MatchingDeliveryClaim) {
			receipt, err := repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if err != nil || receipt == nil {
				t.Fatalf("read receipt: %v", err)
			}
			var cached persistence.ProviderCachedResponse
			if err := db.NewRaw(`SELECT provider_source_id,provider_id,cache_key,payload,fetched_at,revision,generation,fetch_order
				FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, receipt.ProviderSourceID, receipt.CacheKey).Scan(ctx, &cached); err != nil {
				t.Fatal(err)
			}
			cache := persistence.NewProviderCacheRepository(db)
			if _, err := db.NewRaw(`UPDATE operation SET state='running',finished_at=NULL WHERE id=?`, requestID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			fence := persistence.ProviderDeliveryFence{OperationID: requestID, Attempt: receipt.ProviderAttempt,
				RiverJobID: receipt.RiverJobID, ExecutionEpoch: receipt.ExecutionEpoch}
			// A direct observation of linked entities is independent of the
			// original release lookup and must not rewrite its frozen evidence.
			recordingPayload := json.RawMessage(`{"id":"90000000-0000-4000-8000-0000000000f3","title":"Changed Recording","releases":[]}`)
			recordingGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: recordingPayload}})
			if err != nil {
				t.Fatal(err)
			}
			recordingTicket, err := cache.BeginRefresh(ctx, receipt.ProviderSourceID, "recording-lookup:90000000-0000-4000-8000-0000000000f3", receipt.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: recordingTicket, FetchedAt: time.Now().UTC(), Payload: recordingPayload, Graph: recordingGraph}); err != nil {
				t.Fatal(err)
			}
			artistPayload := json.RawMessage(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Changed Artist","sort-name":"Changed Artist"}`)
			artistGraph, err := service.NormalizeMusicBrainzArtistLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: artistPayload}})
			if err != nil {
				t.Fatal(err)
			}
			artistTicket, err := cache.BeginRefresh(ctx, receipt.ProviderSourceID, "artist-lookup:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", receipt.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: artistTicket, FetchedAt: time.Now().UTC(), Payload: artistPayload, Graph: artistGraph}); err != nil {
				t.Fatal(err)
			}
			var recordingTitle, artistName string
			if err := db.NewRaw(`SELECT fields->>'title' FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
				receipt.ProviderSourceID, "90000000-0000-4000-8000-0000000000f3").Scan(ctx, &recordingTitle); err != nil || recordingTitle != "Changed Recording" {
				t.Fatalf("direct recording was not updated: title=%q err=%v", recordingTitle, err)
			}
			if err := db.NewRaw(`SELECT name FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`,
				receipt.ProviderSourceID, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa").Scan(ctx, &artistName); err != nil || artistName != "Changed Artist" {
				t.Fatalf("direct artist was not updated: name=%q err=%v", artistName, err)
			}
			wirePayload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Captured Album","artist-credit":[{"name":"Artist","artist":{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Artist"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":%q,"position":1,"title":"Receipt Track","number":"1","length":180000,"recording":{"id":%q,"title":"Receipt Track","artist-credit":[{"name":"Artist","artist":{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Artist"}}]}}]}]}`,
				"90000000-0000-4000-8000-0000000000f1", "90000000-0000-4000-8000-0000000000f2", "90000000-0000-4000-8000-0000000000f3"))
			replayGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: wirePayload}})
			if err != nil {
				t.Fatal(err)
			}
			replayTicket := persistence.ProviderRefreshTicket{ProviderSourceID: receipt.ProviderSourceID, ProviderID: cached.ProviderID,
				CacheKey: receipt.CacheKey, ConfigurationIdentity: receipt.ConfigurationIdentity,
				Generation: receipt.CacheGeneration, FetchOrder: receipt.FetchOrder}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: replayTicket,
				FetchedAt: time.Now().UTC(), Payload: wirePayload, Graph: replayGraph, Delivery: &fence}); err != nil {
				t.Fatalf("same-ticket replay after linked changes: %v", err)
			}
			after, err := repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if err != nil || after == nil || !bytes.Equal(after.AcceptedProjection, receipt.AcceptedProjection) {
				t.Fatalf("same-ticket replay changed frozen projection: receipt=%+v err=%v", after, err)
			}
			if _, err := cache.BeginRefresh(ctx, receipt.ProviderSourceID, receipt.CacheKey, receipt.ConfigurationIdentity); err != nil {
				t.Fatal(err)
			}
			captured, err := cache.CaptureSuccessfulAutomaticFallbackLookupReuse(ctx, fence, &cached)
			if err != nil || !captured {
				t.Fatalf("reuse after reservation: captured=%v err=%v", captured, err)
			}
			after, err = repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if err != nil || after == nil || !bytes.Equal(after.AcceptedProjection, receipt.AcceptedProjection) {
				t.Fatalf("replay changed frozen projection: receipt=%+v err=%v", after, err)
			}
			changedPayload := json.RawMessage(strings.Replace(string(cached.Payload), "Captured Album", "Changed Album", 1))
			changedGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: changedPayload}})
			if err != nil {
				t.Fatal(err)
			}
			changedTicket, err := cache.BeginRefresh(ctx, receipt.ProviderSourceID, receipt.CacheKey, receipt.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: changedTicket, FetchedAt: time.Now().UTC(), Payload: changedPayload, Graph: changedGraph}); err != nil {
				t.Fatal(err)
			}
			if _, err := cache.CaptureSuccessfulAutomaticFallbackLookupReuse(ctx, fence, &cached); err == nil {
				t.Fatal("reuse accepted a changed cached payload")
			}
			originalGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: cached.Payload}})
			if err != nil {
				t.Fatal(err)
			}
			restoreTicket, err := cache.BeginRefresh(ctx, receipt.ProviderSourceID, receipt.CacheKey, receipt.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: restoreTicket, FetchedAt: time.Now().UTC(), Payload: cached.Payload, Graph: originalGraph}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`, requestID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			after, err = repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if err != nil || after == nil || after.ProjectionSHA256 != receipt.ProjectionSHA256 {
				t.Fatalf("receipt changed: receipt=%+v err=%v", after, err)
			}
		}, false)
}
