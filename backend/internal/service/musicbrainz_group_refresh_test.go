package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type groupRefreshMemory struct {
	args     persistence.MusicBrainzGroupArgs
	verified time.Time
	ttl      int
	disabled bool
	saves    int
	keys     []string
}

func newGroupRefreshMemory() *groupRefreshMemory {
	return &groupRefreshMemory{
		args: persistence.MusicBrainzGroupArgs{
			SourceID:              uuid.MustParse("11111111-1111-4111-8111-111111111111"),
			ConfigurationIdentity: "fixed",
			GroupMBID:             "22222222-2222-4222-8222-222222222222",
		},
		verified: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ttl:      24,
		keys:     []string{"33333333-3333-4333-8333-333333333333"},
	}
}

func (m *groupRefreshMemory) GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error) {
	return settings.MusicBrainzConfig{Identity: m.args.ConfigurationIdentity}, nil
}

func (m *groupRefreshMemory) GetMusicBrainzMetadataTTLHours(context.Context) (int, error) {
	return m.ttl, nil
}

func (m *groupRefreshMemory) RequiredMusicBrainzWorkReady(context.Context) (bool, error) {
	return false, nil
}

func (m *groupRefreshMemory) GroupDue(_ context.Context, args persistence.MusicBrainzGroupArgs, cutoff time.Time) (time.Time, bool, error) {
	return m.verified, args == m.args && !m.disabled && !m.verified.After(cutoff), nil
}

func (m *groupRefreshMemory) SaveGroupList(_ context.Context, args persistence.MusicBrainzGroupArgs, previous, checked time.Time, keys []string) error {
	if args != m.args || !previous.Equal(m.verified) {
		return errors.New("unexpected group, source or previous verification")
	}
	m.saves++
	m.keys, m.verified = slices.Clone(keys), checked
	return nil
}

func TestGroupListRefresh(t *testing.T) {
	const size = mbcatalog.ArtistDiscographyPageSize
	failure := errors.New("second page unavailable")
	var partial, complete []string
	for i := range size + 1 {
		partial = append(partial, fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", i))
		complete = append(complete, fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", size+1-i))
	}
	type step struct {
		name          string
		hours         int
		keys          []string
		secondPageErr error
		disableDuring bool
		reenable      bool
		wantOffsets   []int
		wantErr       error
	}
	for _, test := range []struct {
		name  string
		ttl   int
		steps []step
	}{
		{"PartialFailureThenFullRetry", 24, []step{
			{name: "partial walk", hours: 24, keys: partial, secondPageErr: failure, wantOffsets: []int{0, size}, wantErr: failure},
			{name: "retry", hours: 25, keys: complete, wantOffsets: []int{0, size}},
		}},
		{"TTLAndReenable", 48, []step{
			{name: "fresh", hours: 24, wantErr: ErrMusicBrainzMetadataFresh},
			{name: "disabled in flight", hours: 48, disableDuring: true, wantOffsets: []int{0}, wantErr: ErrMusicBrainzMetadataFresh},
			{name: "disabled", hours: 48, wantErr: ErrMusicBrainzMetadataFresh},
			{name: "reenabled", hours: 48, reenable: true, wantOffsets: []int{0}},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			m := newGroupRefreshMemory()
			m.ttl = test.ttl
			start := m.verified
			now := start
			refresh := groupListRefresh{store: m, registry: m, now: func() time.Time { return now }}
			for _, step := range test.steps {
				now = start.Add(time.Duration(step.hours) * time.Hour)
				if step.reenable {
					m.disabled = false
				}
				var offsets []int
				refresh.browse = func(_ context.Context, group string, offset, limit int) (musicbrainz.SearchResult, error) {
					offsets = append(offsets, offset)
					if group != m.args.GroupMBID || limit != size || len(offsets) > len(step.wantOffsets) || offset != step.wantOffsets[len(offsets)-1] {
						t.Fatalf("%s: unexpected browse %s limit %d offsets %v", step.name, group, limit, offsets)
					}
					if step.disableDuring {
						m.disabled = true
					}
					if offset == size && step.secondPageErr != nil {
						return musicbrainz.SearchResult{}, step.secondPageErr
					}
					page := musicbrainz.SearchResult{Count: len(step.keys), Offset: offset}
					for _, id := range step.keys[offset:min(offset+limit, len(step.keys))] {
						page.Items = append(page.Items, musicbrainz.Entity{ID: id})
					}
					return page, nil
				}
				wantSaves, wantVerified, wantKeys := m.saves, m.verified, slices.Clone(m.keys)
				if step.wantErr == nil {
					wantSaves++
					wantVerified, wantKeys = now, slices.Clone(step.keys)
					slices.Sort(wantKeys)
				}
				err := refresh.run(t.Context(), m.args)
				if !errors.Is(err, step.wantErr) || !slices.Equal(offsets, step.wantOffsets) || m.saves != wantSaves ||
					!m.verified.Equal(wantVerified) || !slices.Equal(m.keys, wantKeys) {
					t.Fatalf("%s: err=%v offsets=%v saves=%d verified=%v keys=%v", step.name, err, offsets, m.saves, m.verified, m.keys)
				}
			}
		})
	}
}
