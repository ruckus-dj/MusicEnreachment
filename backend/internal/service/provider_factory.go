package service

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// ProviderFactory builds request-scoped immutable adapters from saved runtime
// settings while retaining application-wide request budgets.
type ProviderFactory struct {
	registry       *settings.Registry
	publicGate     *musicbrainz.PublicRateGate
	selfHostedGate *musicbrainz.SelfHostedRateGate
	httpClient     *http.Client
	acoustID       *acoustid.Client
	musicBrainzMu  sync.Mutex
}

func NewProviderFactory(registry *settings.Registry, publicGate *musicbrainz.PublicRateGate, selfHostedGate *musicbrainz.SelfHostedRateGate, httpClient *http.Client, acoustIDClient *acoustid.Client) *ProviderFactory {
	return &ProviderFactory{
		registry: registry, publicGate: publicGate, selfHostedGate: selfHostedGate,
		httpClient: httpClient, acoustID: acoustIDClient,
	}
}

func (f *ProviderFactory) MusicBrainz(ctx context.Context) (*musicbrainz.Provider, error) {
	// Serialize configuration snapshots through shared-gate configuration so an
	// older snapshot can never finish construction after a newer one and reset it.
	f.musicBrainzMu.Lock()
	defer f.musicBrainzMu.Unlock()
	config, err := f.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	return f.musicBrainzForConfig(ctx, config)
}

func (f *ProviderFactory) LookupReleaseURLRelations(ctx context.Context, mbid string) ([]musicbrainz.URLRelation, error) {
	provider, err := f.MusicBrainz(ctx)
	if err != nil {
		return nil, err
	}
	return provider.LookupReleaseURLRelations(ctx, mbid)
}

func (f *ProviderFactory) musicBrainzForConfig(ctx context.Context, config settings.MusicBrainzConfig) (*musicbrainz.Provider, error) {
	auth, err := f.registry.ReadMusicBrainzBasicAuth(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz credential configuration: %w", err)
	}
	throttle, delay, err := f.registry.GetMusicBrainzProviderSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider settings: %w", err)
	}
	baseURL := config.BaseURL
	if config.Mode == "self-hosted" && baseURL == "" {
		return nil, fmt.Errorf("self-hosted MusicBrainz base URL is not configured")
	}
	if config.Mode != "self-hosted" {
		baseURL = musicbrainz.OfficialWebsite
	}
	if config.Mode == "self-hosted" && throttle && f.selfHostedGate != nil {
		f.selfHostedGate.Configure(delay)
	}
	return musicbrainz.NewProvider(musicbrainz.ProviderOptions{
		BaseURL: baseURL, PublicGate: f.publicGate, HTTPClient: f.httpClient,
		ConfigurationIdentity:  config.Identity,
		BasicAuth:              auth,
		SelfHostedThrottle:     config.Mode == "self-hosted" && throttle,
		SelfHostedDelaySeconds: delay, SelfHostedRateGate: f.selfHostedGate,
	})
}

// MusicBrainzForConfig creates an adapter for the caller's immutable saved
// configuration snapshot. A later config change is rejected by cache fencing.
func (f *ProviderFactory) MusicBrainzForConfig(ctx context.Context, config settings.MusicBrainzConfig) (*musicbrainz.Provider, error) {
	f.musicBrainzMu.Lock()
	defer f.musicBrainzMu.Unlock()
	return f.musicBrainzForConfig(ctx, config)
}

// LookupAcoustID never sends a request without a verified pair.
func (f *ProviderFactory) LookupAcoustID(ctx context.Context, fingerprint string, durationSeconds int) (acoustid.LookupResult, error) {
	snapshot, err := f.registry.ReadAcoustIDCredentials(ctx)
	if err != nil {
		return acoustid.LookupResult{}, fmt.Errorf("read AcoustID credential configuration: %w", err)
	}
	return f.lookupAcoustIDSnapshot(ctx, snapshot, snapshot.Revision, fingerprint, durationSeconds)
}

// LookupAcoustIDUnderRevision executes only against the saved credential
// snapshot matching expectedRevision. A stale or absent credential never sends
// an HTTP request; the secret remains confined to this call frame.
func (f *ProviderFactory) LookupAcoustIDUnderRevision(ctx context.Context, expectedRevision, fingerprint string, durationSeconds int) (acoustid.LookupResult, error) {
	snapshot, err := f.registry.ReadAcoustIDCredentials(ctx)
	if err != nil {
		return acoustid.LookupResult{}, fmt.Errorf("read AcoustID credential configuration: %w", err)
	}
	return f.lookupAcoustIDSnapshot(ctx, snapshot, expectedRevision, fingerprint, durationSeconds)
}

func (f *ProviderFactory) lookupAcoustIDSnapshot(ctx context.Context, snapshot settings.AcoustIDCredentials, expectedRevision, fingerprint string, durationSeconds int) (acoustid.LookupResult, error) {
	if !snapshot.Ready() || snapshot.Revision != expectedRevision || f.acoustID == nil {
		return acoustid.LookupResult{Available: false}, nil
	}
	ctx = guardAcoustIDSnapshot(ctx, f.registry, snapshot)
	return f.acoustID.Lookup(ctx, snapshot.ApplicationKey, snapshot.UserKey, fingerprint, durationSeconds)
}

// Re-read even on an apparently unchanged revision. In particular, a legacy
// client may have no pair proof yet when a user key is being verified.
func guardAcoustIDSnapshot(ctx context.Context, registry *settings.Registry, snapshot settings.AcoustIDCredentials) context.Context {
	return acoustid.WithCredentialCheck(ctx, func(ctx context.Context) (bool, error) {
		current, err := registry.ReadAcoustIDCredentials(ctx)
		return current == snapshot, err
	})
}
