package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestAcoustIDCommandAndIdentificationCandidates(t *testing.T) {
	workID := uuid.New()
	command := fmt.Sprintf(`{"schema_version":1,"work_id":%q}`, workID.String())
	intent, err := persistence.DecodeAcoustIDLookupIntent([]byte(command))
	if err != nil || intent.WorkID != workID {
		t.Fatalf("read AcoustID command: %v, %v", intent, err)
	}
	withFingerprint := fmt.Sprintf(`{"schema_version":1,"work_id":%q,"winner_fingerprint":"stale"}`, workID.String())
	if _, err := persistence.DecodeAcoustIDLookupIntent([]byte(withFingerprint)); err == nil {
		t.Fatal("AcoustID command accepted an obsolete snapshot of its inputs")
	}

	recording, release := uuid.NewString(), uuid.NewString()
	candidates := acoustIDCandidates(acoustid.LookupResult{Available: true, Matches: []acoustid.Match{{
		RecordingIDs: []string{recording}, ReleaseIDs: []string{release},
		TrackIDs: []string{uuid.NewString()}, ReleaseGroupIDs: []string{uuid.NewString()},
		Score: new(0.0),
	}}})
	if len(candidates) != 1 || len(candidates[0].RecordingIDs) != 1 || len(candidates[0].ReleaseIDs) != 1 ||
		candidates[0].RecordingIDs[0] != (domain.ExternalID{Namespace: "musicbrainz", ID: recording}) ||
		candidates[0].ReleaseIDs[0] != (domain.ExternalID{Namespace: "musicbrainz", ID: release}) ||
		candidates[0].Score == nil || *candidates[0].Score != 0 {
		t.Fatalf("Identify lost the explicit zero or mixed identifier spaces: %+v", candidates)
	}

	file := domain.IdentificationFile{FileID: "track", WorkID: workID, VariantID: uuid.New()}
	files := []domain.IdentificationFile{file}
	captures := []persistence.IncomingGroupingCapture{{VariantID: file.VariantID, WorkID: workID, SourceSHA256: new(domain.MediaVariantID)}}
	a := identificationStub{"acoustid", uuid.New(), domain.IdentificationResult{State: domain.IdentificationReady, Candidates: candidates}}
	b := identificationStub{"other", uuid.New(), domain.IdentificationResult{State: domain.IdentificationFailed, OperationID: uuid.New()}}
	results, err := identifyVariants(t.Context(), files, captures, nil, a, b)
	if err != nil || len(results) != 2 {
		t.Fatalf("Identify providers: %+v, %v", results, err)
	}
	bySource := map[uuid.UUID]domain.IdentificationResult{}
	for _, r := range results {
		bySource[r.ProviderSourceID] = r
	}
	if got, failed := bySource[a.id], bySource[b.id]; got.State != domain.IdentificationReady || len(got.Candidates) != 1 || failed.State != domain.IdentificationFailed || len(failed.Candidates) != 0 {
		t.Fatalf("provider outcomes mixed: %+v", results)
	}
	if _, err := identifyVariants(t.Context(), files, captures, results, a); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("dropped provider: %v", err)
	}
	// A different file can still be waiting while this variant is refreshed.
	settled := bySource[a.id]
	settled.CacheKey = "accepted"
	cached := acoustIDIdentifier{keys: map[domain.MediaVariantID]string{*captures[0].SourceSHA256: settled.CacheKey}}
	for _, state := range []domain.IdentificationState{domain.IdentificationReady, domain.IdentificationFailed, domain.IdentificationCancelled, domain.IdentificationSkipped} {
		settled.State = state
		if state != domain.IdentificationReady {
			settled.Candidates = nil
		}
		retained, err := cached.Identify(t.Context(), IdentificationVariant{MediaVariant: *captures[0].Variant(), Previous: settled})
		if err != nil || retained.State != state || len(retained.Candidates) != len(settled.Candidates) {
			t.Fatalf("lost settled member: %+v, %v", retained, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := identifyVariants(ctx, files, captures, nil, a); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Identify: %v", err)
	}
}

type identificationStub struct {
	code   string
	id     uuid.UUID
	result domain.IdentificationResult
}

func (p identificationStub) Name() string        { return p.code }
func (p identificationStub) Code() string        { return p.code }
func (p identificationStub) SourceID() uuid.UUID { return p.id }
func (p identificationStub) Identify(context.Context, IdentificationVariant) (domain.IdentificationResult, error) {
	return p.result, nil
}
