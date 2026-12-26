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

func TestGroupListRefreshPartialFailureThenFullRetry(t *testing.T) {
	t.Parallel()
	const size = mbcatalog.ArtistDiscographyPageSize
	m := newGroupRefreshMemory()
	previous := m.verified
	now := previous.Add(24 * time.Hour)
	refresh := groupListRefresh{store: m, registry: m, now: func() time.Time { return now }}
	failure := errors.New("second page unavailable")
	var offsets []int
	var want []string
	refresh.browse = func(_ context.Context, group string, offset, limit int) (musicbrainz.SearchResult, error) {
		offsets = append(offsets, offset)
		if group != m.args.GroupMBID || limit != size || len(offsets) > 4 || offset != (len(offsets)-1)%2*size {
			t.Fatalf("unexpected browse %s limit %d offsets %v", group, limit, offsets)
		}
		if len(offsets) == 2 {
			return musicbrainz.SearchResult{}, failure
		}
		page := musicbrainz.SearchResult{Count: size + 1, Offset: offset}
		for i := offset; i < min(offset+limit, page.Count); i++ {
			id := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", page.Count-i)
			if len(offsets) == 1 {
				id = fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", i)
			} else {
				want = append(want, id)
			}
			page.Items = append(page.Items, musicbrainz.Entity{ID: id})
		}
		return page, nil
	}
	if err := refresh.run(t.Context(), m.args); !errors.Is(err, failure) || m.saves != 0 || !m.verified.Equal(previous) {
		t.Fatalf("partial walk: err=%v saves=%d verified=%v", err, m.saves, m.verified)
	}
	now = now.Add(time.Hour)
	if err := refresh.run(t.Context(), m.args); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if len(want) != size+1 || m.saves != 1 || !m.verified.Equal(now) || !slices.Equal(m.keys, want) {
		t.Fatalf("retry: offsets=%v saves=%d verified=%v keys=%v", offsets, m.saves, m.verified, m.keys)
	}
}

func TestGroupListRefreshTTLAndReenable(t *testing.T) {
	t.Parallel()
	m := newGroupRefreshMemory()
	now := m.verified.Add(24 * time.Hour)
	refresh := groupListRefresh{store: m, registry: m, now: func() time.Time { return now }}
	calls := 0
	refresh.browse = func(context.Context, string, int, int) (musicbrainz.SearchResult, error) {
		calls++
		if calls == 1 {
			m.disabled = true
		}
		return musicbrainz.SearchResult{}, nil
	}
	skip := func(wantCalls int) {
		t.Helper()
		err := refresh.run(t.Context(), m.args)
		if !errors.Is(err, ErrMusicBrainzMetadataFresh) || calls != wantCalls || m.saves != 0 {
			t.Fatalf("err=%v calls=%d saves=%d", err, calls, m.saves)
		}
	}
	m.ttl = 48
	skip(0)
	now = now.Add(24 * time.Hour)
	skip(1) // Disabled while the response was in flight.
	skip(1)
	m.disabled = false
	if err := refresh.run(t.Context(), m.args); err != nil || calls != 2 || m.saves != 1 || len(m.keys) != 0 || !m.verified.Equal(now) {
		t.Fatalf("reenabled: err=%v calls=%d saves=%d keys=%v verified=%v", err, calls, m.saves, m.keys, m.verified)
	}
}
