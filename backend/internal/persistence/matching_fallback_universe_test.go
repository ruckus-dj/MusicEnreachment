package persistence

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func TestArtistCatalogOutageRequiresExactExhaustedExecution(t *testing.T) {
	start := time.UnixMicro(123456)
	// Only the provider's classified unavailable error (including HTTP 503)
	// writes this marker. Exhausting attempts alone is insufficient.
	job := artistCatalogJob{State: "cancelled", Attempt: 1, AttemptedAt: &start}
	if job.exhaustedOutage(1) {
		t.Fatal("unclassified failure triggered Local")
	}
	job.Outage = json.RawMessage(`{"attempt":1,"started_us":123456,"operation_attempt":1,"sends":1}`)
	if job.exhaustedOutage(1) {
		t.Fatal("single unavailable response triggered Local")
	}
	job.Outage = json.RawMessage(`{"attempt":1,"started_us":123456,"operation_attempt":1,"sends":3}`)
	if !job.exhaustedOutage(1) || job.exhaustedOutage(2) {
		t.Fatal("outage must be scoped to the failed parent attempt")
	}
	job.State = "discarded"
	if job.exhaustedOutage(1) {
		t.Fatal("discarded technical failure triggered Local")
	}
	job.State = "cancelled"
	start = start.Add(time.Microsecond)
	if job.exhaustedOutage(1) {
		t.Fatal("reused attempt number inherited an old outage")
	}
}

func testMatchingFallbackReleaseLookupStageProjectsDirectOutcome(t *testing.T) {
	const id = "10000000-0000-4000-8000-000000000001"
	const otherID = "10000000-0000-4000-8000-000000000002"
	stage := policy.TypedFallbackQueryStage{Kind: "release_id", Query: id, Limit: 10}
	for _, test := range []struct {
		name        string
		payload     json.RawMessage
		wantRelease bool
		wantErr     bool
	}{
		{"direct card", json.RawMessage(`{"id":"` + id + `","title":"Album","media":[]}`), true, false},
		{"not found", MatchingFallbackReleaseLookupMiss(id), false, false},
		{"wrong card", json.RawMessage(`{"id":"` + otherID + `","title":"Album","media":[]}`), false, true},
		{"wrong miss", MatchingFallbackReleaseLookupMiss(otherID), false, true},
		{"partial card", json.RawMessage(`{"id":"` + id + `","title":"Album"}`), false, true},
		{"search instead of lookup", json.RawMessage(`{"count":0,"offset":0,"releases":[]}`), false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fact, err := matchingFallbackStageFact(stage, test.payload)
			if (err != nil) != test.wantErr {
				t.Fatalf("stage fact error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			result := fact.Result
			if fact.Stage != stage || result.Kind != "provider_release_lookup" || result.ReleaseIDs == nil || result.Hits == nil {
				t.Fatalf("invalid direct lookup fact: %+v", fact)
			}
			if test.wantRelease {
				if len(result.ReleaseIDs) != 1 || result.ReleaseIDs[0] != id ||
					len(result.Hits) != 1 || result.Hits[0].ID != id || result.Hits[0].Score != nil {
					t.Fatalf("direct lookup didn't yield exactly the requested edition without a search score: %+v", result)
				}
			} else if len(result.ReleaseIDs) != 0 || len(result.Hits) != 0 {
				t.Fatalf("negative lookup yielded candidates: %+v", result)
			}
		})
	}
}

func TestMatchingFallbackUniverseProjectsSearchHits(t *testing.T) {
	for _, kind := range []string{"release", "recording"} {
		raw := json.RawMessage(`{"count":1,"offset":0,"` + kind + `s":[]}`)
		if _, err := matchingFallbackUniverseFromPayload("provider_"+kind+"_search", raw); err == nil {
			t.Fatalf("accepted contradictory empty %s receipt", kind)
		}
	}
	const key = "abcdef01-2345-4678-9abc-def012345678"
	for _, page := range []string{
		`{"count":1,"offset":0,"releases":[{"id":"x` + key + `y"}]}`,
		`{"count":2,"offset":0,"releases":[{"id":"` + key + `"},{"id":"{` + key + `}"}]}`,
		`{"count":2,"offset":0,"releases":[{"id":"` + key + `"},{"id":" ` + key + ` "}]}`,
		`{"count":0,"offset":0,"releases":[],"error":"failed"}`,
	} {
		if _, err := matchingFallbackUniverseFromPayload("provider_release_search", []byte(page)); err == nil {
			t.Fatal("invalid release search reached the universe")
		}
	}
	for kind, items := range map[string]string{
		"release":   `"releases":[{"id":" \t` + key + ` "}]}`,
		"recording": `"recordings":[{"id":" ` + key + ` ","releases":[{"id":" {` + key + `} "}]}]}`,
	} {
		page := `{"count":1,"offset":0,` + items
		got, err := matchingFallbackUniverseFromPayload("provider_"+kind+"_search", []byte(page))
		if err != nil || len(got.Hits) != 1 || got.Hits[0].ID != key || len(got.ReleaseIDs) != 1 || got.ReleaseIDs[0] != key {
			t.Fatalf("%s search with surrounding whitespace: %+v, %v", kind, got, err)
		}
		if kind == "recording" && (len(got.Hits[0].ReleaseIDs) != 1 || got.Hits[0].ReleaseIDs[0] != key) {
			t.Fatalf("nested release identity: %+v", got.Hits[0])
		}
	}
	t.Run("direct release", testMatchingFallbackReleaseLookupStageProjectsDirectOutcome)

	payload := json.RawMessage(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-0000000000AA","title":"search title must not be authority","score":93,"releases":[{"id":"00000000-0000-4000-8000-000000000002","title":"wrong"},{"id":"00000000-0000-4000-8000-000000000003"}]}]}`)
	for _, rawID := range []string{"00000000-0000-4000-8000-0000000000AA", "00000000-0000-4000-8000-000000000002"} {
		bad := strings.Replace(string(payload), rawID, "x"+rawID+"y", 1)
		if _, err := matchingFallbackUniverseFromPayload("provider_recording_search", []byte(bad)); err == nil {
			t.Fatal("corrupt hit or nested release reached the universe")
		}
	}
	manifest, err := matchingFallbackUniverseFromPayload("provider_recording_search", payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "title") || len(manifest.ReleaseIDs) != 2 || len(manifest.Hits) != 1 ||
		len(manifest.Hits[0].ReleaseIDs) != 2 || manifest.Hits[0].Score == nil || *manifest.Hits[0].Score != 93 {
		t.Fatalf("unexpected universe: %s", raw)
	}
	if manifest.Hits[0].ID != "00000000-0000-4000-8000-0000000000aa" {
		t.Fatalf("hit ID was not canonicalized: %s", manifest.Hits[0].ID)
	}
	broken := json.RawMessage(strings.Replace(string(payload), `"score":93`, `"score":101`, 1))
	if _, err := FallbackSearchReleaseIDs("provider_recording_search", broken); err == nil {
		t.Fatal("invalid fallback search score escaped page validation")
	}
}

func TestMatchingFallbackUniverseRecordingHitCanExpandPastTen(t *testing.T) {
	var releases []string
	for i := 1; i <= 12; i++ {
		releases = append(releases, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i))
	}
	payload := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000100","releases":[%s]}]}`, strings.Join(releases, ",")))
	manifest, err := matchingFallbackUniverseFromPayload("provider_recording_search", payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.ReleaseIDs) != 12 || len(manifest.Hits[0].ReleaseIDs) != 12 || manifest.Hits[0].Score != nil {
		t.Fatalf("unexpected expanded universe: %+v", manifest)
	}
	for i := 13; i <= 105; i++ {
		releases = append(releases, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i))
	}
	const last = "00000000-0000-4000-8000-000000000999"
	payload = json.RawMessage(fmt.Sprintf(`{"count":2,"offset":0,"recordings":[
		{"id":"00000000-0000-4000-8000-000000000201","releases":[%s]},
		{"id":"00000000-0000-4000-8000-000000000202","releases":[{"id":"%s"}]}]}`, strings.Join(releases, ","), last))
	ids, err := FallbackSearchReleaseIDs("provider_recording_search", payload)
	if err != nil || len(ids) != 106 || ids[len(ids)-2] != "00000000-0000-4000-8000-000000000105" || ids[len(ids)-1] != last {
		t.Fatalf("search did not include every nested release: %d IDs, %v", len(ids), err)
	}
	broken := strings.Replace(string(payload), "000000000105", "bad", 1)
	if _, err := FallbackSearchReleaseIDs("provider_recording_search", []byte(broken)); err == nil {
		t.Fatal("invalid nested release escaped validation")
	}
	tooManyHits := strings.Repeat(`{"id":"`+last+`","releases":[]},`, 10) + `{"id":"` + last + `","releases":[]}`
	if _, err := FallbackSearchReleaseIDs("provider_recording_search", json.RawMessage(`{"count":11,"offset":0,"recordings":[`+tooManyHits+`]}`)); err == nil {
		t.Fatal("removing the nested release cap also removed the top-level hit limit")
	}
}
