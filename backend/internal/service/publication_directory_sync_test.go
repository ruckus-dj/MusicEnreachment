package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

type publicationSyncProbe struct {
	sourcefs.OutputDirectory
	name  string
	calls *[]string
	err   error
}

func (p publicationSyncProbe) SyncDirectory(context.Context) error {
	*p.calls = append(*p.calls, p.name)
	return p.err
}

func TestPublicationSyncSeparatesAncestorsFromRenameDirectories(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		destination []string
		before      []string
		after       []string
	}{
		{"nested", []string{"root", "artist", "album"}, []string{"artist", "root"}, []string{"candidate", "album"}},
		{"root-level", []string{"root"}, nil, []string{"candidate", "root"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			var chain []recoveryDirectory
			for _, name := range tt.destination {
				chain = append(chain, recoveryDirectory{dir: publicationSyncProbe{name: name, calls: &calls}})
			}
			if err := syncPublicationPinnedAncestors(t.Context(), chain); err != nil || !slices.Equal(calls, tt.before) {
				t.Fatalf("pre-install sync = %v, %v; want %v", calls, err, tt.before)
			}
			calls = nil
			source := publicationSyncProbe{name: "candidate", calls: &calls}
			if err := syncPublicationChangedDirectories(t.Context(), source, chain); err != nil || !slices.Equal(calls, tt.after) {
				t.Fatalf("rename directory sync = %v, %v; want %v", calls, err, tt.after)
			}
		})
	}
}

func TestPublicationSyncPropagatesAncestorFlushFailure(t *testing.T) {
	t.Parallel()

	var calls []string
	failure := errors.New("flush failed")
	chain := []recoveryDirectory{
		{dir: publicationSyncProbe{name: "root", calls: &calls, err: failure}},
		{dir: publicationSyncProbe{name: "album", calls: &calls}},
	}
	if err := syncPublicationPinnedAncestors(t.Context(), chain); !errors.Is(err, failure) || !slices.Equal(calls, []string{"root"}) {
		t.Fatalf("pre-install sync = %v, %v; want only the failed ancestor", calls, err)
	}
}
