package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type publishedCatalogStub struct {
	code       string
	candidates catalog.Candidates
	err        error
}

func (p publishedCatalogStub) Code() string { return p.code }
func (p publishedCatalogStub) Name() string { return p.code }
func (p publishedCatalogStub) Candidates(_ context.Context, members []domain.CatalogMember, mode domain.CatalogMode) (catalog.Candidates, error) {
	if len(members) != 2 || members[0].WorkID != uuid.Nil || members[0].CaptureAnalysisID == nil || mode != domain.Default {
		return catalog.Candidates{}, errors.New("expected original CURRENT analyses without source locations")
	}
	if p.err != nil {
		return catalog.Candidates{}, p.err
	}
	return p.candidates.Prepare(p, uuid.New())
}

func TestPublishedSearchFromCurrent(t *testing.T) {
	if publishedSearchError(errPublishedSearchYield) != errPublishedSearchYield {
		t.Fatal("priority yield acknowledged without retaining the delivery")
	}
	for _, stale := range []error{persistence.ErrIncomingMatchConflict, persistence.ErrMatchingAlbumReview} {
		if err := publishedSearchError(stale); err != nil {
			t.Fatalf("stale delivery retried: %v", err)
		}
		busy := errors.Join(stale, testSQLStateError("55P03"))
		if publishedSearchError(busy) != busy {
			t.Fatalf("lost NOWAIT conflict wrapped with %v", stale)
		}
	}
	for _, outcome := range []error{persistence.ErrEditionOutcomeWrite, persistence.ErrEditionScoreBlocked} {
		if err := publishedSearchError(errors.Join(outcome, persistence.ErrIncomingMatchConflict)); !errors.Is(err, outcome) {
			t.Fatalf("hidden scoring outcome: %v", err)
		}
	}
	first, second := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	album := persistence.PublishedAlbum{
		Positions: map[uuid.UUID]domain.MediaVariantID{uuid.New(): first, uuid.New(): second},
		Captures: []persistence.IncomingGroupingCapture{
			matchingLayoutIncomingCapture(first, uuid.Nil, 1),
			matchingLayoutIncomingCapture(second, uuid.Nil, 2),
		},
		Threshold: .7,
	}
	for i := range album.Captures {
		c := &album.Captures[i]
		c.LocationID, c.WorkID = uuid.Nil, uuid.Nil
	}
	ctx := t.Context()
	card := matchingLayoutIncomingRelease("a", 2, "{}")
	other := matchingLayoutIncomingRelease("b", 2, "{}")
	provider := publishedCatalogStub{code: "local", candidates: catalog.Candidates{
		Shortlist: []string{"a"}, Layouts: []catalogdb.MatchingRelease{card},
		Local: domain.LocalSelectionEvidence{HeaderDigest: "headers", LayoutDigest: "layout", ReleaseIDs: []uuid.UUID{card.ID}},
	}}
	album.Captures[0].Fingerprint = nil
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, catalog.ErrIncomplete) {
		t.Fatalf("missing fingerprint = %v", err)
	}
	album.Snapshot.Releases = []catalogdb.MatchingRelease{other}
	if _, err := scorePublishedChanges(ctx, "local", album); !errors.Is(err, persistence.ErrMatchingAlbumReview) {
		t.Fatalf("changed edition without source evidence = %v", err)
	}
	album.Captures[0].Fingerprint = new("fp")
	firstPair := persistence.MatchingLayoutDecisionAssignment{FileMemberID: first, ProviderTrackID: other.Tracks[0].ID}
	secondPair := persistence.MatchingLayoutDecisionAssignment{FileMemberID: second, ProviderTrackID: other.Tracks[1].ID}
	album.Snapshot.Releases[0].Tracks = slices.Clone(other.Tracks)
	track := &album.Snapshot.Releases[0].Tracks[1]
	for _, code := range []string{"local", "musicbrainz"} {
		track.TrackTitle = "ZZZZZZZ"
		change, err := scorePublishedChanges(ctx, code, album)
		if err != nil || change.Target != other.ID || len(change.Pairs) != 1 || change.Pairs[0] != firstPair {
			t.Fatalf("%s before title correction = %+v, %v", code, change, err)
		}
		track.TrackTitle = "Track 2"
		change, err = scorePublishedChanges(ctx, code, album)
		if err != nil || change.Target != other.ID || len(change.Pairs) != 2 ||
			!slices.Contains(change.Pairs, firstPair) || !slices.Contains(change.Pairs, secondPair) {
			t.Fatalf("%s after title correction = %+v, %v", code, change, err)
		}
	}
	album.AdmitEdition = func(string) error { return persistence.ErrEditionScoreBlocked }
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, persistence.ErrEditionScoreBlocked) {
		t.Fatalf("scheduled search bypassed admission: %v", err)
	}
	album.AdmitEdition = nil
	result, err := searchWithoutSchedule(ctx, album, provider)
	if err != nil || result.Target != card.ID || len(result.Pairs) != 2 || result.Local.LayoutDigest != "layout" {
		t.Fatalf("local result=%+v err=%v", result, err)
	}
	empty := matchingLayoutIncomingRelease("empty", 0, "{}")
	album.AdmitEdition = func(string) error { return persistence.ErrEditionScoreBlocked }
	provider.candidates.Shortlist = []string{"empty"}
	provider.candidates.Layouts = []catalogdb.MatchingRelease{empty}
	if result, err := searchWithoutSchedule(ctx, album, provider); err != nil || result.Target != uuid.Nil || result.Local.LayoutDigest != "layout" {
		t.Fatalf("empty Local edition entered scoring or lost evidence: %+v %v", result, err)
	}
	provider.candidates.Layouts[0].Complete = false
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, catalog.ErrIncomplete) {
		t.Fatalf("incomplete Local edition completed as empty: %v", err)
	}
	album.AdmitEdition = nil
	provider.candidates.Shortlist = []string{"empty", "a"}
	provider.candidates.Layouts = []catalogdb.MatchingRelease{empty, card}
	if result, err := searchWithoutSchedule(ctx, album, provider); err != nil || result.Target != card.ID {
		t.Fatalf("empty Local edition hid the winner: %+v %v", result, err)
	}
	provider.candidates.Shortlist = []string{"a"}
	provider.candidates.Layouts = []catalogdb.MatchingRelease{card}
	provider.code = "musicbrainz"
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, catalog.ErrIncomplete) {
		t.Fatalf("accepted no MusicBrainz evidence: %v", err)
	}
	source := uuid.New()
	provider.candidates.Evidence = []domain.MatchingProviderLayoutEvidence{{ProviderSourceID: source}}
	result, err = searchWithoutSchedule(ctx, album, provider)
	if err != nil || result.Target != card.ID || len(result.Evidence) != 1 || result.Evidence[0].ProviderSourceID != source {
		t.Fatalf("MusicBrainz result=%+v err=%v", result, err)
	}
	provider.candidates.Recovery = &catalog.Recovery{}
	provider.candidates.Shortlist = []string{"b", "a"}
	provider.candidates.Layouts = []catalogdb.MatchingRelease{other, card}
	if result, err := searchWithoutSchedule(ctx, album, provider); err != nil || result.Target != card.ID {
		t.Fatalf("stable recovery result=%+v err=%v", result, err)
	}
	provider.candidates.Shortlist = []string{"a"}
	provider.candidates.Layouts = []catalogdb.MatchingRelease{card}
	provider.candidates.Recovery = nil
	for _, code := range []string{"local", "musicbrainz"} {
		search := publishedCatalogStub{code: code, candidates: provider.candidates}
		partial := album
		partial.Captures = slices.Clone(album.Captures)
		partial.Captures[1].Tags = json.RawMessage(`{"TITLE":["ZZZZZZZ"]}`)
		result, err := searchWithoutSchedule(ctx, partial, search)
		if err != nil || result.Target != card.ID || len(result.Pairs) != 1 ||
			result.Pairs[0].FileMemberID != first || result.Pairs[0].ProviderTrackID != card.Tracks[0].ID {
			t.Fatalf("%s partial match = %+v, %v", code, result, err)
		}
		partial.Captures[0].Tags = json.RawMessage(`{"TITLE":["YYYYYYY"]}`)
		if result, err := searchWithoutSchedule(ctx, partial, search); err != nil || result.Target != uuid.Nil || len(result.Pairs) != 0 {
			t.Fatalf("%s no usable pair = %+v, %v", code, result, err)
		}
	}
	album.AdmitEdition = func(string) error { return persistence.ErrEditionScoreBlocked }
	provider.candidates = catalog.Candidates{NoResult: true, Evidence: provider.candidates.Evidence}
	if result, err := searchWithoutSchedule(ctx, album, provider); err != nil || result.Target != uuid.Nil || len(result.Evidence) == 0 {
		t.Fatalf("accepted empty search result=%+v err=%v", result, err)
	}
	provider.candidates.Recovery = &catalog.Recovery{Truncated: true}
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, catalog.ErrIncomplete) {
		t.Fatalf("truncated recovery completed: %v", err)
	}
	provider.err = errors.New("catalog unavailable")
	if _, err := searchWithoutSchedule(ctx, album, provider); !errors.Is(err, provider.err) {
		t.Fatalf("lost retrieval failure: %v", err)
	}
}

func searchWithoutSchedule(ctx context.Context, album persistence.PublishedAlbum, provider catalog.CatalogProvider) (persistence.PublishedSearchResult, error) {
	return searchPublishedCatalog(ctx, album, provider, func(input persistence.PublishedAlbum, _ persistence.PublishedSearchResult, score persistence.PublishedChangeScorer) (persistence.PublishedSearchResult, error) {
		return score(ctx, provider.Code(), input)
	})
}
