package settings_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestMediaPolicy(t *testing.T) {
	ctx := t.Context()
	store := &memoryStore{data: map[string]string{settings.LRCLIBEnabledKey: "false", settings.PublicationFormatKey: "mka"}}
	r := settings.New(store, nil)
	policy, err := r.GetMediaPolicy(ctx)
	if err != nil || len(policy.Lyrics) != 0 || policy.LyricsMode != "any" || policy.Covers[0] != "apple_music" || policy.ArtistImages[0] != "apple_music" {
		t.Fatalf("defaults: %+v %v", policy, err)
	}
	policy.Covers = []string{"caa", "apple_music"}
	policy.ArtistImages = []string{}
	policy.Lyrics = []string{"lrclib"}
	policy.LyricsMode = "synced"
	policy.RefreshHours["caa"] = 24
	if err := r.SetMediaPolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if got, err := r.GetMediaPolicy(ctx); err != nil || !reflect.DeepEqual(got, policy) || store.data[settings.PublicationFormatKey] != "mka" || store.data[settings.LRCLIBEnabledKey] != "true" {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	before, err := settings.ParsePublicationPlanningValues(store.data)
	if err != nil {
		t.Fatal(err)
	}
	policy.Covers = []string{"apple_music", "caa"}
	if err := r.SetMediaPolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if after, err := settings.ParsePublicationPlanningValues(store.data); err != nil || !reflect.DeepEqual(before, after) || after.LyricsMode != "synced" || !after.LRCLIBEnabled {
		t.Fatalf("reordering covers changed publication inputs: %+v %v", after, err)
	}
	if err := r.SetLRCLIBEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	policy.Lyrics = []string{}
	for _, order := range [][]string{nil, {"caa", "caa"}, {"wikimedia"}} {
		bad := policy
		bad.Covers = order
		if !errors.Is(r.SetMediaPolicy(ctx, bad), settings.ErrMediaPolicy) {
			t.Fatalf("accepted %v", order)
		}
	}
	if got, err := r.GetMediaPolicy(ctx); err != nil || !reflect.DeepEqual(got, policy) {
		t.Fatalf("existing switch: %+v %v", got, err)
	}
}
