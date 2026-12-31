package persistence

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMusicBrainzRefreshTagProjectionExplicitReleaseClears(t *testing.T) {
	ctx := publicationTagProjectionFixture()
	ctx.Release.Fields = json.RawMessage(`{"title":null,"date":" ","barcode":"","country":null,"status":"","label-info":[],"release-group":{"id":null,"first-release-date":"","primary-type":null,"secondary-types":[]}}`)
	ctx.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{
		"title": {}, "date": {}, "barcode": {}, "country": {}, "status": {}, "label-info": {}, "release-group": {},
	}
	projection, err := BuildMusicBrainzRefreshTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ALBUM", "RELEASEDATE", "BARCODE", "RELEASECOUNTRY", "RELEASESTATUS", "LABEL", "CATALOGNUMBER", "MUSICBRAINZ_RELEASEGROUPID", "ORIGINALDATE", "RELEASETYPE", "RELEASETYPES"} {
		values, ok := projection.Tags[key]
		if !ok || values == nil || len(values) != 0 {
			t.Errorf("%s = %#v, present=%v; want explicit empty", key, values, ok)
		}
	}
	ordinary, err := BuildPublicationProviderCanonicalTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordinary.Tags) != 0 {
		t.Fatalf("ordinary projection changed: %#v", ordinary.Tags)
	}
}

func TestMusicBrainzRefreshTagProjectionNoInferredClears(t *testing.T) {
	for _, test := range []struct {
		name     string
		fields   string
		evidence map[string]catalogdb.FieldEvidence
	}{
		{name: "zero group is not a clear", fields: `{"release-group":{"id":"00000000-0000-0000-0000-000000000000"}}`, evidence: map[string]catalogdb.FieldEvidence{"release-group": {}}},
		{name: "unread", fields: `{"title":"","date":null,"label-info":[],"release-group":null}`},
		{name: "omitted", fields: `{}`, evidence: map[string]catalogdb.FieldEvidence{"title": {}, "date": {}, "label-info": {}, "release-group": {}}},
		{name: "invalid date and incomplete objects", fields: `{"date":"not a date","label-info":[{}],"release-group":{}}`, evidence: map[string]catalogdb.FieldEvidence{"date": {}, "label-info": {}, "release-group": {}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := publicationTagProjectionFixture()
			ctx.Release.Fields = json.RawMessage(test.fields)
			ctx.Release.FieldEvidence = test.evidence
			projection, err := BuildMusicBrainzRefreshTagProjection(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(projection.Tags) != 0 {
				t.Fatalf("unexpected tags: %#v", projection.Tags)
			}
		})
	}
}

func TestMusicBrainzRefreshTagProjectionMediaRequiresExactEvidence(t *testing.T) {
	ctx := publicationTagProjectionFixture()
	ctx.Position.ID = uuid.New()
	ctx.Release.Tracks = []catalogdb.MatchingReleaseTrack{ctx.Position}
	ctx.Release.Fields = json.RawMessage(`{"media":[{"format":null,"title":""}]}`)
	ctx.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"media": {}}
	projection, err := BuildMusicBrainzRefreshTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"MEDIA": {}, "DISCSUBTITLE": {}, "DISCNUMBER": {"1"}}
	if !reflect.DeepEqual(projection.Tags, want) {
		t.Fatalf("tags = %#v, want %#v", projection.Tags, want)
	}
	ctx.Release.Tracks = nil
	projection, err = BuildMusicBrainzRefreshTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projection.Tags) != 0 {
		t.Fatalf("inexact position cleared media: %#v", projection.Tags)
	}
}

func TestMusicBrainzRefreshTagProjectionRecordingISRCIsBound(t *testing.T) {
	const id = "33333333-3333-4333-8333-333333333333"
	ctx := publicationTagProjectionFixture()
	ctx.Position.RecordingProviderKey = id
	ctx.RecordingBound = true
	ctx.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: id,
		Fields: json.RawMessage(`{"isrcs":[]}`), FieldEvidence: json.RawMessage(`{"isrcs":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}
	projection, err := BuildMusicBrainzRefreshTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if values, ok := projection.Tags["ISRC"]; !ok || values == nil || len(values) != 0 {
		t.Fatalf("ISRC = %#v, present=%v", values, ok)
	}
	ctx.RecordingBound = false
	projection, err = BuildMusicBrainzRefreshTagProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := projection.Tags["ISRC"]; ok {
		t.Fatalf("unbound recording cleared ISRC: %#v", projection.Tags)
	}
}
