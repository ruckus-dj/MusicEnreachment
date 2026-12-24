package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestMatchingLocalRecheckSameHeldFileUsesStoragePrecision(t *testing.T) {
	t.Parallel()

	variantID, analysisID := uuid.New(), uuid.New()
	incumbent := IncomingGroupingCapture{
		VariantID: variantID, MediaVariantID: &variantID, CaptureAnalysisID: &analysisID, Ready: true,
		WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "a.flac",
		SizeBytes: 123, Mtime: time.Unix(1, 123456000).UTC(), SourceSHA256: &domain.MediaVariantID{1},
	}
	for _, tt := range []struct {
		name   string
		change func(*IncomingGroupingCapture)
		want   bool
	}{
		{
			name: "same microsecond",
			change: func(c *IncomingGroupingCapture) {
				c.Mtime = c.Mtime.Add(999 * time.Nanosecond).In(time.FixedZone("inventory", -5*60*60))
			},
			want: true,
		},
		{name: "next microsecond", change: func(c *IncomingGroupingCapture) { c.Mtime = c.Mtime.Add(time.Microsecond) }},
		{name: "different size", change: func(c *IncomingGroupingCapture) { c.SizeBytes++ }},
		{name: "different digest", change: func(c *IncomingGroupingCapture) { c.SourceSHA256 = &domain.MediaVariantID{2} }},
		{name: "different logical source", change: func(c *IncomingGroupingCapture) { c.WorkID = uuid.New() }},
		{name: "missing mtime", change: func(c *IncomingGroupingCapture) { c.Mtime = time.Time{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			current := incumbent
			tt.change(&current)
			if got := matchingLocalRecheckSameHeldFile(current, incumbent); got != tt.want {
				t.Fatalf("matchingLocalRecheckSameHeldFile = %t; want %t", got, tt.want)
			}
		})
	}
}
