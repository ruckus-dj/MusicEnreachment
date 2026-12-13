package fileversion

import (
	"testing"
	"time"
)

func TestNormalizeMTimeUsesUTCAndTruncates(t *testing.T) {
	t.Parallel()

	observed := time.Date(2026, 12, 13, 12, 34, 56, 999999999, time.FixedZone("test", 90*60))
	want := time.Date(2026, 12, 13, 11, 4, 56, 999999000, time.UTC)
	if got := NormalizeMTime(observed); got != want {
		t.Fatalf("normalized = %v; want %v", got, want)
	}
}

func TestSameUsesExactObservedVersion(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 13, 11, 4, 56, 123456000, time.UTC)
	for _, tt := range []struct {
		name string
		size int64
		time time.Time
		want bool
	}{
		{name: "same microsecond", size: 12, time: base.Add(999 * time.Nanosecond), want: true},
		{name: "same instant in another zone", size: 12, time: base.In(time.FixedZone("test", 3600)), want: true},
		{name: "next microsecond", size: 12, time: base.Add(time.Microsecond)},
		{name: "previous microsecond", size: 12, time: base.Add(-time.Nanosecond)},
		{name: "different size", size: 13, time: base},
		{name: "missing mtime", size: 12},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Same(12, base, tt.size, tt.time); got != tt.want {
				t.Fatalf("same = %t; want %t", got, tt.want)
			}
		})
	}
	if Same(12, time.Time{}, 12, time.Time{}) {
		t.Fatal("two missing times do not establish a version")
	}
	if Same(-1, base, -1, base) {
		t.Fatal("two invalid sizes do not establish a version")
	}
}
