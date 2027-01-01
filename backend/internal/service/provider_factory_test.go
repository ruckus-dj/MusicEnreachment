package service_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type providerFactoryStore struct{ values map[string]string }

func (s *providerFactoryStore) Get(_ context.Context, key string) (string, bool, error) {
	value, ok := s.values[key]
	return value, ok, nil
}
func (s *providerFactoryStore) Set(_ context.Context, key, value string) error {
	s.values[key] = value
	return nil
}
func (s *providerFactoryStore) SetMany(_ context.Context, values map[string]string) error {
	for key, value := range values {
		s.values[key] = value
	}
	return nil
}
func (s *providerFactoryStore) SetIfAbsent(ctx context.Context, key, value string) (string, error) {
	if current, ok, _ := s.Get(ctx, key); ok {
		return current, nil
	}
	return value, s.Set(ctx, key, value)
}
func (s *providerFactoryStore) InitializePlatform(_ context.Context, goos, goarch string) (string, string, bool, error) {
	return goos, goarch, true, nil
}

type revisionedProviderFactoryStore struct {
	*providerFactoryStore
	revision string
}

func (s *revisionedProviderFactoryStore) ReadAcoustIDCredentials(context.Context) (settings.AcoustIDCredentials, error) {
	return settings.AcoustIDCredentials{
		ApplicationKey: s.values[settings.AcoustIDApplicationKey],
		UserKey:        s.values[settings.AcoustIDUserKey],
		Verified:       s.values[settings.AcoustIDKeysVerifiedKey] == "true",
		Revision:       s.revision,
	}, nil
}

func (s *revisionedProviderFactoryStore) SaveAcoustIDCredentials(_ context.Context, _ string, applicationKey, userKey string) error {
	s.values[settings.AcoustIDApplicationKey] = applicationKey
	s.values[settings.AcoustIDUserKey] = userKey
	s.values[settings.AcoustIDKeysVerifiedKey] = "true"
	return nil
}

func (s *revisionedProviderFactoryStore) DeleteAcoustIDApplicationKey(context.Context) error {
	delete(s.values, settings.AcoustIDApplicationKey)
	delete(s.values, settings.AcoustIDKeysVerifiedKey)
	return nil
}

func (s *revisionedProviderFactoryStore) DeleteAcoustIDUserKey(context.Context) error {
	delete(s.values, settings.AcoustIDUserKey)
	delete(s.values, settings.AcoustIDKeysVerifiedKey)
	return nil
}

type providerFactoryWaiter struct{ calls atomic.Int32 }

func (w *providerFactoryWaiter) Wait(context.Context) error {
	w.calls.Add(1)
	return nil
}

type providerFactoryRoundTripper struct{ calls atomic.Int32 }

func (rt *providerFactoryRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       http.NoBody, Request: request,
	}, nil
}

func TestProviderFactoryReadsCurrentMusicBrainzConfiguration(t *testing.T) {
	ctx := context.Background()
	var firstCalls, secondCalls atomic.Int32
	var recordingCalls atomic.Int32
	const release = "10000000-0000-4000-8000-000000000001"
	const recording = "10000000-0000-4000-8000-000000000002"
	const track = "10000000-0000-4000-8000-000000000003"
	newServer := func(calls *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			calls.Add(1)
			writer.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(request.URL.Path, "/release/"+release) {
				_, _ = fmt.Fprintf(writer, `{"id":%q,"title":"Album","artist-credit":[],"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":%q,"title":"Track title","number":"1","position":1,"recording":{"id":%q,"title":"Embedded title"}}]}]}`, release, track, recording)
				return
			}
			if strings.HasSuffix(request.URL.Path, "/recording/"+recording) {
				recordingCalls.Add(1)
				_, _ = fmt.Fprintf(writer, `{"id":%q,"title":"Direct title","artist-credit":[],"releases":[]}`, recording)
				return
			}
			_, _ = writer.Write([]byte(`{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[]}`))
		}))
	}
	first := newServer(&firstCalls)
	defer first.Close()
	second := newServer(&secondCalls)
	defer second.Close()

	registry := settings.New(&providerFactoryStore{values: make(map[string]string)}, nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", first.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, musicbrainz.NewPublicRateGate(), new(musicbrainz.SelfHostedRateGate), &http.Client{Timeout: 10 * time.Second}, nil)
	provider, err := factory.MusicBrainz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchReleases(ctx, "test", 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", second.URL); err != nil {
		t.Fatal(err)
	}
	provider, err = factory.MusicBrainz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchReleases(ctx, "test", 0, 1); err != nil {
		t.Fatal(err)
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("request counts = (%d, %d), want (1, 1)", firstCalls.Load(), secondCalls.Load())
	}
	cache := make(service.RecoveryRecordings)
	for i := 0; i < 2; i++ {
		snapshot, err := cache.FetchRecoverySnapshot(ctx, provider, " "+strings.ToUpper(release)+" ")
		if err != nil {
			t.Fatalf("recovery snapshot %d: %v", i, err)
		}
		if len(snapshot.Releases) != 1 || len(snapshot.Releases[0].Tracks) != 1 || len(snapshot.ProjectionEntities) != 1 {
			t.Fatalf("recovery snapshot %d: unexpected contents: %+v", i, snapshot)
		}
		got := snapshot.Releases[0].Tracks[0]
		if got.RecordingProviderKey != recording || got.RecordingTitle != "Direct title" || got.TrackTitle != "Track title" ||
			got.Medium != 0 || got.Position != 0 || got.DisplayedNumber != "1" {
			t.Fatalf("recovery snapshot %d: unexpected track: %+v", i, got)
		}
		if snapshot.ProjectionEntities[0].ProviderKey != recording {
			t.Fatalf("recovery snapshot %d: unexpected recording: %+v", i, snapshot.ProjectionEntities[0])
		}
	}
	if recordingCalls.Load() != 1 || firstCalls.Load() != 1 || secondCalls.Load() != 4 {
		t.Fatalf("recovery requests: recordings=%d first=%d second=%d", recordingCalls.Load(), firstCalls.Load(), secondCalls.Load())
	}
}

func TestProviderFactoryPublicModeUsesOfficialWebsiteWithDerivedAPISegment(t *testing.T) {
	ctx := context.Background()
	registry := settings.New(&providerFactoryStore{values: make(map[string]string)}, nil)
	if err := registry.SetMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, musicbrainz.NewPublicRateGate(), nil, &http.Client{Timeout: 10 * time.Second}, nil)
	provider, err := factory.MusicBrainz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := provider.Endpoint(); got != "https://musicbrainz.org/ws/2" {
		t.Fatalf("endpoint = %q, want the official API base without a doubled segment", got)
	}
}

func TestProviderFactoryDoesNotLookupAcoustIDWithoutSavedKey(t *testing.T) {
	store := &revisionedProviderFactoryStore{
		providerFactoryStore: &providerFactoryStore{values: make(map[string]string)},
		revision:             "no-credential-revision",
	}
	registry := settings.New(store, nil)
	waiter := new(providerFactoryWaiter)
	transport := new(providerFactoryRoundTripper)
	client := acoustid.NewClient(&http.Client{Transport: transport, Timeout: acoustid.RequestTimeout}, waiter)
	factory := service.NewProviderFactory(registry, nil, nil, nil, client)
	result, err := factory.LookupAcoustID(context.Background(), "fingerprint", 123)
	if err != nil {
		t.Fatal(err)
	}
	if result.Available || waiter.calls.Load() != 0 || transport.calls.Load() != 0 {
		t.Fatalf("result=%#v waiter calls=%d requests=%d", result, waiter.calls.Load(), transport.calls.Load())
	}
}

func TestProviderFactoryRejectsStaleAcoustIDRevision(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"status":"ok","results":[]}`))
	}))
	defer server.Close()

	store := &revisionedProviderFactoryStore{
		providerFactoryStore: &providerFactoryStore{values: map[string]string{settings.AcoustIDApplicationKey: "replacement-secret", settings.AcoustIDUserKey: "user-secret", settings.AcoustIDKeysVerifiedKey: "true"}},
		revision:             "revision-after-replacement",
	}
	registry := settings.New(store, nil)
	client := acoustid.NewClientWithEndpoint(server.Client(), nil, server.URL)
	factory := service.NewProviderFactory(registry, nil, nil, nil, client)
	result, err := factory.LookupAcoustIDUnderRevision(context.Background(), "revision-before-replacement", "fingerprint", 123)
	if err != nil {
		t.Fatal(err)
	}
	if result.Available || requests.Load() != 0 {
		t.Fatalf("result=%#v requests=%d; stale revision must not dispatch", result, requests.Load())
	}
}

type credentialChangeWaiter func()

func (change credentialChangeWaiter) Wait(context.Context) error { change(); return nil }

func TestAcoustIDRechecksSavedPairBeforeSending(t *testing.T) {
	for _, route := range []string{"lookup", "delivery", "user-only", "client-only"} {
		t.Run(route, func(t *testing.T) {
			values := map[string]string{settings.AcoustIDApplicationKey: "installed-client", settings.AcoustIDUserKey: "saved-user", settings.AcoustIDKeysVerifiedKey: "true"}
			if route == "user-only" {
				delete(values, settings.AcoustIDUserKey)
				delete(values, settings.AcoustIDKeysVerifiedKey)
			}
			store := &revisionedProviderFactoryStore{providerFactoryStore: &providerFactoryStore{values: values}, revision: "original"}
			registry := settings.New(store, nil)
			transport := new(providerFactoryRoundTripper)
			change := credentialChangeWaiter(func() {
				// For delivery, simulate ABA with unchanged key values.
				store.revision = "changed"
				switch route {
				case "lookup", "client-only":
					delete(values, settings.AcoustIDUserKey)
				case "user-only":
					delete(values, settings.AcoustIDApplicationKey)
				}
			})
			client := acoustid.NewClient(&http.Client{Transport: transport}, change)
			factory := service.NewProviderFactory(registry, nil, nil, nil, client)
			var err error
			want := acoustid.ErrCredentialsChanged
			switch route {
			case "lookup":
				_, err = factory.LookupAcoustID(t.Context(), "fingerprint", 123)
			case "delivery":
				_, err = factory.LookupAcoustIDUnderRevision(t.Context(), store.revision, "fingerprint", 123)
			default:
				setup := service.NewSetup(store, registry, settings.PlatformState{}, nil, nil).WithAcoustIDVerifier(client)
				want = settings.ErrAcoustIDConfigurationChanged
				if route == "user-only" {
					err = setup.SetAcoustIDKeys(t.Context(), nil, new("candidate-user"))
				} else {
					err = setup.SetAcoustIDKeys(t.Context(), new("candidate-client"), nil)
				}
			}
			if !errors.Is(err, want) || store.revision != "changed" || transport.calls.Load() != 0 || values[settings.AcoustIDApplicationKey] == "candidate-client" || values[settings.AcoustIDUserKey] == "candidate-user" {
				t.Fatal("stale credentials were sent, accepted or misclassified")
			}
		})
	}
}
