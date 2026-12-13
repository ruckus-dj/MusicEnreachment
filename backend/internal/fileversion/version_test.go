package fileversion

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestObserveUsesOnlyRegularFileVersions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "candidate")
	if err := os.WriteFile(path, []byte("example"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := Observe(info)
	if !ok || stamp.SizeBytes != 7 || stamp.MTime != NormalizeMTime(info.ModTime()) || !stamp.Matches(info) {
		t.Fatalf("unexpected observation: %+v, valid=%t", stamp, ok)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Observe(dirInfo); ok || stamp.Matches(dirInfo) || stamp.Matches(nil) {
		t.Fatal("only a regular file can match the registered version")
	}
}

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
