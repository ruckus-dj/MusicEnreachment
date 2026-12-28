package persistence

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestMusicBrainzDirectLookupKey(t *testing.T) {
	const id = "b10bbbfc-cf9e-42e0-be17-e2c3e1d2600d"
	for _, tc := range []struct {
		key, kind string
		valid     bool
	}{
		{"artist-lookup:" + id, "artist", true},
		{"release-lookup:" + id, "release", true},
		{"recording-lookup:" + id, "recording", true},
		{"artist-search:" + id, "", false},
		{"artist-lookup:B10BBBFC-CF9E-42E0-BE17-E2C3E1D2600D", "artist", false},
		{"artist-lookup:00000000-0000-0000-0000-000000000000", "artist", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			kind, _, ok := musicBrainzDirectLookupKey(tc.key)
			if kind != tc.kind || ok != tc.valid {
				t.Fatalf("got %q, %v; want %q, %v", kind, ok, tc.kind, tc.valid)
			}
		})
	}

	i := RecordingIdentityIntent{
		ReleaseID: uuid.New(), RecordingID: uuid.New(), Provider: "musicbrainz", CurrentID: uuid.New(), TargetID: uuid.MustParse(id),
	}
	key := "recording-lookup:" + id
	fence := ProviderDeliveryFence{OperationID: uuid.New(), Attempt: 1, RiverJobID: 2, ExecutionEpoch: 3}
	ticket := ProviderRefreshTicket{CacheKey: key, recordingIdentity: &recordingIdentityReservation{i, fence}}
	plain := ProviderRefreshTicket{CacheKey: key}
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "recording_identity": i})
	if err != nil {
		t.Fatal(err)
	}
	delivery := providerDeliveryObservation{kind: "provider_recording_lookup", fence: fence, input: string(raw)}
	if err := delivery.checkRecordingIdentity(ticket); err != nil {
		t.Fatal(err)
	}
	ordinary := delivery
	ordinary.input = `{"schema_version":1,"mbid":"` + id + `"}`
	stale := delivery
	stale.fence.ExecutionEpoch++
	foreign := ticket
	foreign.CacheKey = "recording-lookup:" + i.CurrentID.String()
	for _, tc := range []struct {
		observation providerDeliveryObservation
		ticket      ProviderRefreshTicket
	}{
		{delivery, plain}, {ordinary, ticket}, {stale, ticket}, {delivery, foreign},
	} {
		if err := tc.observation.checkRecordingIdentity(tc.ticket); !errors.Is(err, ErrRecordingIdentityStale) {
			t.Fatalf("crossed delivery scope: %v", err)
		}
	}
	config, source := "configured", uuid.New()
	op := Operation{
		Kind: delivery.kind, ProviderSourceID: &source, ProviderConfigurationIdentity: &config,
		ProviderCacheKey: &key, InputSnapshot: raw,
	}
	for stage, want := range map[string]bool{
		"provider_entity_not_found": true, "provider_entity_replaced": true, MusicBrainzUnavailableStage: true,
		"recording_identity_blocked": false, "running": false,
	} {
		op.Stage = stage
		if recordingIdentityLookupFailed(&op) != want {
			t.Errorf("unexpected identity cooldown for %s", stage)
		}
	}
	op.Stage = MusicBrainzUnavailableStage
	op.InputSnapshot = json.RawMessage(ordinary.input)
	if recordingIdentityLookupFailed(&op) {
		t.Fatal("ordinary lookup acquired identity cooldown")
	}
}
