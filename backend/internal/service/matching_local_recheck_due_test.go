package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type exactLocalRecheckRepositoryStub struct {
	matchingLocalRecheckRepository
	target     *persistence.MatchingLocalRecheckTarget
	dispatches int
	retains    int
	saves      int

	id      uuid.UUID
	due     time.Time
	retired bool
	read    bool
	err     error
}

func (stub *exactLocalRecheckRepositoryStub) RetireExactSupersededMatchingLocalRecheck(_ context.Context, id uuid.UUID, due time.Time) (bool, error) {
	stub.id, stub.due = id, due
	return stub.retired, stub.err
}

func (stub *exactLocalRecheckRepositoryStub) ReadExactDueMatchingLocalRecheck(_ context.Context, id uuid.UUID, due time.Time) (*persistence.MatchingLocalRecheckTarget, error) {
	stub.id, stub.due, stub.read = id, due, true
	return stub.target, nil
}

func (stub *exactLocalRecheckRepositoryStub) DispatchMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, persistence.AutomaticFallbackProviderSource, persistence.RiverInserter) error {
	stub.dispatches++
	return nil
}

func (stub *exactLocalRecheckRepositoryStub) ReadMatchingLocalRecheckHandoffTarget(context.Context, uuid.UUID, time.Time, persistence.AutomaticFallbackProviderSource) (*persistence.MatchingLocalRecheckTarget, *persistence.MatchingLocalRecheckHandoff, error) {
	return stub.target, nil, nil
}

func (stub *exactLocalRecheckRepositoryStub) RetainMatchingLocalAssignment(_ context.Context, target persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence, _ string) error {
	if target.ID != stub.id || !target.Next.Equal(stub.due) || len(evidence) != 0 {
		return errors.New("expected policy-only retention of the due assignment")
	}
	stub.retains++
	return nil
}

func (stub *exactLocalRecheckRepositoryStub) SaveMatchingLocalRecheckHandoff(_ context.Context, _ persistence.MatchingLocalRecheckTarget, _ persistence.AutomaticFallbackProviderSource, data json.RawMessage, failure string, _ persistence.RiverInserter) error {
	if failure != "" || len(data) == 0 {
		return errors.New("expected accepted MusicBrainz evidence")
	}
	stub.saves++
	return nil
}

type exactLocalRecheckRetrieverStub struct {
	matchingLocalRecheckMusicBrainzRetriever
	provider *mbcatalog.Catalog
	resolved int
	fetched  int
}

func (stub *exactLocalRecheckRetrieverStub) ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error) {
	stub.resolved++
	source := stub.provider.Scope.Source
	return persistence.AutomaticFallbackProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}, nil
}

func (stub *exactLocalRecheckRetrieverStub) RetrieveMatchingLocalRecheckMusicBrainzAtSource(ctx context.Context, captures []persistence.IncomingGroupingCapture, _ float64, _ persistence.AutomaticFallbackProviderSource) (catalog.Candidates, error) {
	stub.fetched++
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return catalog.Candidates{}, err
	}
	return stub.provider.Candidates(ctx, members, domain.Default)
}

func TestRunMatchingLocalRecheckDue(t *testing.T) {
	id, due := uuid.New(), time.Unix(100, 0).UTC()
	for _, retired := range []bool{false, true} {
		repo := &exactLocalRecheckRepositoryStub{retired: retired}
		service := NewMatchingLocalRecheckService(repo, &exactLocalRecheckRetrieverStub{})
		if err := service.RunMatchingLocalRecheckDue(context.Background(), id, due); err != nil {
			t.Fatal(err)
		}
		if repo.id != id || !repo.due.Equal(due) || repo.read == retired {
			t.Fatalf("retired=%v: id=%s due=%s read=%v", retired, repo.id, repo.due, repo.read)
		}
	}
	want := errors.New("retirement failed")
	repo := &exactLocalRecheckRepositoryStub{err: want}
	service := NewMatchingLocalRecheckService(repo, &exactLocalRecheckRetrieverStub{})
	if err := service.RunMatchingLocalRecheckDue(context.Background(), id, due); !errors.Is(err, want) || repo.read {
		t.Fatalf("retirement failure: err=%v read=%v", err, repo.read)
	}

	t.Run("catalog policy before dispatch and at queued fetch", func(t *testing.T) {
		capture := matchingLayoutRecheckCapture(domain.MediaVariantID{1}, uuid.New(), "Track", 1)
		capture.Tags = json.RawMessage(fourStageTags)
		captures := []persistence.IncomingGroupingCapture{capture}
		members, err := MatchingLayoutRetrievalMembers(captures)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := mbcatalog.AlbumPlan(members)
		if err != nil || len(plan.Stages) != 4 {
			t.Fatalf("expected four searches: %+v, %v", plan, err)
		}
		var searches []string
		for i, kind := range []string{"album", "isrc", "track", "artist_releases"} {
			stage := plan.Stages[i]
			if stage.Kind != kind {
				t.Fatalf("stage %d = %s, want %s", i, stage.Kind, kind)
			}
			operation := "provider_release_search"
			if kind == "isrc" || kind == "track" {
				operation = "provider_recording_search"
			}
			searches = append(searches, operation+":"+stage.Query)
		}
		source := persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), ConfigurationIdentity: "config", Endpoint: musicbrainz.OfficialEndpoint}
		scope := &mbcatalog.Scope{Source: source}
		scope.Config.Identity = source.ConfigurationIdentity
		cache := &directMissCatalog{deps: &persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity},
			Entities:      []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		}}
		for _, enabled := range []bool{true, false} {
			// With Local enabled and lower priority, persistence projects the switch into MusicBrainzPreferred.
			target := &persistence.MatchingLocalRecheckTarget{ID: id, Next: due, Captures: captures, Threshold: 0.8, MusicBrainzPreferred: enabled}
			transport := &coldDiscography{}
			retriever := &exactLocalRecheckRetrieverStub{provider: &mbcatalog.Catalog{Scope: scope, Cache: cache, Transport: transport}}
			store := &exactLocalRecheckRepositoryStub{target: target}
			recheck := NewMatchingLocalRecheckService(store, retriever).WithPublicationAdmission(nil, reconcileRiverStub{})
			if enabled {
				target.Captures = nil
				if err := recheck.RunMatchingLocalRecheckDue(t.Context(), id, due); err != nil ||
					store.dispatches != 0 || store.retains != 0 || retriever.resolved != 0 {
					t.Fatalf("dispatched before audio readiness: %+v, %v", store, err)
				}
				target.Captures = captures
			}
			if err := recheck.RunMatchingLocalRecheckDue(t.Context(), id, due); err != nil {
				t.Fatal(err)
			}
			if enabled {
				if store.dispatches != 1 || store.retains != 0 || retriever.resolved != 1 {
					t.Fatal("enabled recheck did not dispatch")
				}
			} else if store.dispatches != 0 || store.retains != 1 || retriever.resolved != 0 {
				t.Fatal("disabled recheck must retain Local before source resolution")
			}

			// Independently exercise a fetch queued before the policy was read.
			store.retains = 0
			args := persistence.MatchingLocalRecheckFetchArgs{RecheckID: id, Due: due}
			if err := recheck.ExecuteMatchingLocalRecheckFetch(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			if enabled {
				if retriever.fetched != 1 || !slices.Equal(transport.searches, searches) || store.saves != 1 || store.retains != 0 {
					t.Fatalf("enabled fetch: searches=%v saves=%d retains=%d", transport.searches, store.saves, store.retains)
				}
			} else if retriever.fetched != 0 || len(transport.searches) != 0 || store.saves != 0 || store.retains != 1 {
				t.Fatalf("disabled fetch: searches=%v saves=%d retains=%d", transport.searches, store.saves, store.retains)
			}
		}
	})
}
