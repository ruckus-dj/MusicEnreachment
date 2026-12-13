package service

import (
	"math"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestReleaseCoverGalleryStatusProjection(t *testing.T) {
	const mbid = "f484f5e1-4d15-4930-a111-49943b39ce11"
	for _, status := range []string{"unlisted", "empty"} {
		t.Run(status, func(t *testing.T) {
			got := releaseCoverGalleryStatus(persistence.ReleaseArtworkGallery{State: status, ReleaseMBID: mbid})
			if got.Status != status || got.ReleaseMBID != mbid || got.Items == nil {
				t.Fatalf("gallery = %+v, want status %q, MBID %q and non-nil items", got, status, mbid)
			}
		})
	}

	got := releaseCoverGalleryStatus(persistence.ReleaseArtworkGallery{
		ReleaseMBID: mbid,
		State:       "partial",
		CanRetry:    true,
		Images: []persistence.ReleaseArtworkGalleryImage{
			{ImageID: "8", State: "available", SavedBytes: 78, TotalBytes: new(int64(78)), Reason: new("request_limit"), ExhaustedEpoch: new(int64(6))},
			{ImageID: "9", State: "pending", SavedBytes: 56, TotalBytes: new(int64(78)), Reason: new("claim_expired"), ExhaustedEpoch: new(int64(6))},
			{ImageID: "10", State: "pending", Reason: new("request_limit")},
			{ImageID: "11", State: "exhausted", Reason: new("request_limit"), ExhaustedEpoch: new(int64(9007199254740993))},
			{ImageID: "12", State: "exhausted", Reason: new("no_progress_limit"), ExhaustedEpoch: new(int64(8))},
			{ImageID: "13", State: "exhausted", Reason: new("unexpected upstream detail"), ExhaustedEpoch: new(int64(9))},
			{ImageID: "14", State: "exhausted", Reason: new("request_limit"), ExhaustedEpoch: new(int64(math.MaxInt64))},
		},
	})
	want := []ReleaseCoverGalleryItem{
		{ImageID: "8", Status: "available", SavedBytes: 78, TotalBytes: new(int64(78)), MaxRequests: 30},
		{ImageID: "9", Status: "pending", SavedBytes: 56, TotalBytes: new(int64(78)), Reason: "claim_expired", MaxRequests: 30},
		{ImageID: "10", Status: "pending", MaxRequests: 30},
		{ImageID: "11", Status: "exhausted", Reason: "request_limit", ExhaustedEpoch: "9007199254740993", MaxRequests: 30},
		{ImageID: "12", Status: "exhausted", Reason: "no_progress_limit", ExhaustedEpoch: "8", MaxRequests: 30},
		{ImageID: "13", Status: "exhausted", ExhaustedEpoch: "9", MaxRequests: 30},
		{ImageID: "14", Status: "exhausted", Reason: "request_limit", MaxRequests: 30},
	}
	if !reflect.DeepEqual(got.Items, want) {
		t.Fatalf("items = %+v, want %+v", got.Items, want)
	}
}

func TestReleaseCoverGalleryStatusNoFalseRetry(t *testing.T) {
	got := releaseCoverGalleryStatus(persistence.ReleaseArtworkGallery{
		State: "partial",
		Images: []persistence.ReleaseArtworkGalleryImage{
			{ImageID: "1", State: "exhausted", Reason: new("no_progress_limit"), ExhaustedEpoch: new(int64(6))},
		},
	})
	want := ReleaseCoverGalleryItem{ImageID: "1", Status: "exhausted", Reason: "no_progress_limit", MaxRequests: 30}
	if got.Items[0] != want {
		t.Fatalf("ineligible item = %+v, want %+v", got.Items[0], want)
	}
}
