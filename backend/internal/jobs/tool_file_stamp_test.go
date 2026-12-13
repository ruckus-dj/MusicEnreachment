package jobs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

type toolStampFileInfo struct {
	os.FileInfo
	mtime time.Time
}

func (i toolStampFileInfo) ModTime() time.Time { return i.mtime }

func TestToolFileStampUsesStoragePrecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "executable")
	if err := os.WriteFile(path, []byte("tool"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Epoch is a valid observation, including when its normalized UnixNano is 0.
	mtime := time.Unix(0, 0)
	stamp := observeToolFile(toolStampFileInfo{FileInfo: info, mtime: mtime.Add(999 * time.Nanosecond)})
	if stamp.MTime != 0 {
		t.Fatalf("observed mtime = %d ns, want normalized epoch", stamp.MTime)
	}
	for _, tc := range []struct {
		name  string
		mtime time.Time
		match bool
	}{
		{name: "epoch", mtime: mtime, match: true},
		{name: "same microsecond", mtime: mtime.Add(time.Nanosecond), match: true},
		{name: "next microsecond", mtime: mtime.Add(time.Microsecond)},
		{name: "missing mtime", mtime: time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stamp.matches(toolStampFileInfo{FileInfo: info, mtime: tc.mtime}); got != tc.match {
				t.Errorf("matches(%s) = %t, want %t", tc.mtime, got, tc.match)
			}
			if !tc.mtime.IsZero() {
				recorded := toolFileStamp{Size: info.Size(), MTime: tc.mtime.UnixNano(), Type: info.Mode().Type()}
				if got := stamp.sameVersion(&recorded); got != tc.match {
					t.Errorf("sameVersion(%+v) = %t, want %t", recorded, got, tc.match)
				}
			}
		})
	}
}
