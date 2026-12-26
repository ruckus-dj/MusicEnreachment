package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestMatchingEvaluationDoesNotAdoptRevisionPublishedAfterBaseline(t *testing.T) {
	fileA, fileB, groupAID, groupBID := domain.MediaVariantID{1}, domain.MediaVariantID{2}, uuid.New(), uuid.New()
	workA, workB, analysisA, analysisB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	groupA := IncomingGroup{ID: groupAID, Revision: "group-a-r1", Members: domain.MediaMembers([]domain.MediaVariantID{fileA})}
	groupB := IncomingGroup{ID: groupBID, Revision: "group-b-r1", Members: domain.MediaMembers([]domain.MediaVariantID{fileB})}
	locationA := IncomingLocation{RootID: uuid.New(), WorkID: workA, LocationID: uuid.New(), ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "album-a/track.flac", SizeBytes: 10, Mtime: "1970-01-01T00:00:01Z"}
	locationB := IncomingLocation{RootID: uuid.New(), WorkID: workB, LocationID: uuid.New(), ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "album-b/track.flac", SizeBytes: 10, Mtime: "1970-01-01T00:00:01Z"}
	grouping := IncomingGroupingSnapshot{Epoch: 1, Groups: []IncomingGroup{groupA, groupB}, Files: []IncomingFile{
		{VariantID: fileA, CaptureAnalysisID: analysisA, CaptureIdentity: "capture-a-r1", Locations: []IncomingLocation{locationA}, Tags: map[string][]string{"ALBUM": {"Album A"}}},
		{VariantID: fileB, CaptureAnalysisID: analysisB, CaptureIdentity: "capture-b-r1", Locations: []IncomingLocation{locationB}, Tags: map[string][]string{"ALBUM": {"Album B"}}},
	}}
	provider := persistence.ProviderMatchingSnapshot{
		Source:                     persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
		Responses:                  map[string]*persistence.ProviderCachedResponse{"release-query": nil, "recording-query": nil},
		AcceptedProjectionRevision: "projection-r1",
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	store := &baselineRaceStore{
		headers: map[uuid.UUID]*persistence.IncomingMatchEvaluationHeader{groupAID: {EvaluationRevision: "revision-0-a"}, groupBID: {EvaluationRevision: "revision-0-b"}},
		candidates: map[uuid.UUID][]persistence.IncomingMatchCandidate{
			groupAID: {baselineRaceCandidate(fileA, provider.Source.ProviderID, provider.Source.ID, uuid.New(), .61)},
			groupBID: {baselineRaceCandidate(fileB, provider.Source.ProviderID, provider.Source.ID, uuid.New(), .62)},
		},
	}
	captures := &blockingMatchingCaptures{
		entered: entered, resume: resume,
		captures: []persistence.IncomingGroupingCapture{
			{WorkID: workA, VariantID: &fileA, CaptureAnalysisID: &analysisA, RootID: locationA.RootID, LocationID: locationA.LocationID, ConfiguredPath: locationA.ConfiguredPath, InventoryPath: locationA.InventoryPath, RelativePath: locationA.RelativePath, SizeBytes: locationA.SizeBytes, Mtime: time.Unix(1, 0), Tags: json.RawMessage(`{"ALBUM":["Album A"]}`), ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"), Ready: true},
			{WorkID: workB, VariantID: &fileB, CaptureAnalysisID: &analysisB, RootID: locationB.RootID, LocationID: locationB.LocationID, ConfiguredPath: locationB.ConfiguredPath, InventoryPath: locationB.InventoryPath, RelativePath: locationB.RelativePath, SizeBytes: locationB.SizeBytes, Mtime: time.Unix(1, 0), Tags: json.RawMessage(`{"ALBUM":["Album B"]}`), ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"), Ready: true},
		},
	}
	evaluator := newMatchingEvaluationService(
		staticMatchingGroups{snapshot: grouping}, captures,
		staticMatchingProvider{snapshot: provider}, store,
		staticMatchingConfig{config: settings.MusicBrainzConfig{Mode: "self-hosted", BaseURL: provider.Source.Endpoint, Identity: "config"}},
	)
	scope := MatchingEvaluationQueryScope{
		GroupIDs:          []uuid.UUID{groupAID, groupBID},
		ReleaseKeysByFile: map[domain.MediaVariantID][]string{fileA: {}, fileB: {}},
		SearchKeysByFile:  map[domain.MediaVariantID]MatchingSearchKeys{fileA: {Release: "release-query", Recording: "recording-query"}, fileB: {Release: "release-query", Recording: "recording-query"}},
	}
	aDone := make(chan error, 1)
	go func() { _, err := evaluator.EvaluateAndPersist(context.Background(), scope); aDone <- err }()
	<-entered // A captured both revisions before it began reading capture/provider inputs.
	if got := store.snapshotGetIDs(); len(got) != 2 || got[0] != groupAID || got[1] != groupBID {
		t.Fatalf("baseline reads before input loading = %v, want both requested groups", got)
	}
	newCandidateA := baselineRaceCandidate(fileA, provider.Source.ProviderID, provider.Source.ID, uuid.New(), .94)
	newCandidateB := baselineRaceCandidate(fileB, provider.Source.ProviderID, provider.Source.ID, uuid.New(), .93)
	bEvaluation := baselineRaceEvaluation(groupA, provider, newCandidateA)
	bEvaluation.Groups = append(bEvaluation.Groups, persistence.IncomingMatchGroupEvaluation{GroupID: groupBID, GroupRevision: groupB.Revision, Members: []persistence.IncomingMatchMemberFence{{FileMemberID: fileB, WorkID: workB}}, Candidates: []persistence.IncomingMatchCandidate{newCandidateB}})
	if err := store.ReplaceIfCurrent(context.Background(), bEvaluation, map[uuid.UUID]*string{groupAID: baselineRaceStringPointer("revision-0-a"), groupBID: baselineRaceStringPointer("revision-0-b")}); err != nil {
		t.Fatalf("publish evaluator B result: %v", err)
	}
	newState := make(map[uuid.UUID]struct {
		header     *persistence.IncomingMatchEvaluationHeader
		candidates []persistence.IncomingMatchCandidate
	}, 2)
	for _, groupID := range scope.GroupIDs {
		header, candidates, err := store.Get(context.Background(), groupID)
		if err != nil || header == nil || len(candidates) != 1 {
			t.Fatalf("B result for %s = %#v %#v err=%v", groupID, header, candidates, err)
		}
		newState[groupID] = struct {
			header     *persistence.IncomingMatchEvaluationHeader
			candidates []persistence.IncomingMatchCandidate
		}{header, candidates}
	}
	close(resume)
	if err := <-aDone; !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("A stale baseline result = %v, want conflict", err)
	}
	for _, groupID := range scope.GroupIDs {
		gotHeader, gotCandidates, err := store.Get(context.Background(), groupID)
		published := newState[groupID]
		if err != nil || gotHeader == nil || gotHeader.EvaluationRevision != published.header.EvaluationRevision || !equalRaceCandidates(gotCandidates, published.candidates) {
			t.Fatalf("A overwrote B's accepted group %s header/candidate positions: header=%#v candidates=%#v err=%v", groupID, gotHeader, gotCandidates, err)
		}
	}
}

func TestLiveMatchingEvaluationUsesOnlyGroupingWitnesses(t *testing.T) {
	workID, variantID, analysisID, groupID, fingerprintID := uuid.New(), domain.MediaVariantID{2}, uuid.New(), uuid.New(), uuid.New()
	fingerprint, namespace, version := "witness-fingerprint", "chromaprint", "1.5.1"
	algorithm, parser, duration := int16(1), 1, 120.0
	witness := persistence.IncomingGroupingCapture{
		WorkID: workID, VariantID: &variantID, CaptureAnalysisID: &analysisID, Ready: true,
		RootID: uuid.New(), LocationID: uuid.New(), ConfiguredPath: "/music", InventoryPath: "/music",
		RelativePath: "selected/track.flac", SizeBytes: 10, Mtime: time.Unix(1, 0),
		Tags: json.RawMessage(`{"ALBUM":["Album"]}`), ProbeResult: json.RawMessage(matchingAudioProbe),
		Fingerprint: &fingerprint, FingerprintWinner: &fingerprintID, FingerprintResultID: &fingerprintID,
		FingerprintAlgorithmNamespace: &namespace, FingerprintAlgorithmID: &algorithm, FingerprintVersion: &version,
		FingerprintParserVersion: &parser, FingerprintDuration: &duration,
	}
	location := incomingInventoryLocation(witness)
	var err error
	location.TechnicalIdentity, err = incomingTechnicalIdentity(witness)
	if err != nil {
		t.Fatal(err)
	}
	grouping := IncomingGroupingSnapshot{
		Epoch: 1, Groups: []IncomingGroup{{ID: groupID, Revision: "group-r1", Members: domain.MediaMembers([]domain.MediaVariantID{variantID})}},
		Files: []IncomingFile{{VariantID: variantID, CaptureAnalysisID: analysisID, Locations: []IncomingLocation{location}}},
	}
	key, err := persistence.AcoustIDRequestCacheKeyForCapture(witness)
	if err != nil {
		t.Fatal(err)
	}
	for _, foreignReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign-ready=%t", foreignReady), func(t *testing.T) {
			foreign := witness
			foreign.RootID, foreign.WorkID, foreign.LocationID = uuid.New(), uuid.New(), uuid.New()
			foreign.RelativePath = "foreign/track.flac"
			foreign.Ready = foreignReady
			otherFingerprint := "foreign-fingerprint"
			foreign.Fingerprint = &otherFingerprint
			if !foreignReady {
				foreign.Fingerprint = nil
			}
			providerSnapshot := persistence.ProviderMatchingSnapshot{
				Source:                     persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
				Responses:                  map[string]*persistence.ProviderCachedResponse{"release-query": nil, "recording-query": nil},
				AcceptedProjectionRevision: "projection-r1",
			}
			evaluator := newMatchingEvaluationService(
				staticMatchingGroups{snapshot: grouping}, staticMatchingCaptures{foreign, witness},
				staticMatchingProvider{snapshot: providerSnapshot},
				&baselineRaceStore{}, staticMatchingConfig{config: settings.MusicBrainzConfig{Mode: "self-hosted", BaseURL: "https://mb.example", Identity: "config"}},
			)
			scope := MatchingEvaluationQueryScope{
				GroupIDs: []uuid.UUID{groupID}, ReleaseKeysByFile: map[domain.MediaVariantID][]string{variantID: {}},
				SearchKeysByFile:   map[domain.MediaVariantID]MatchingSearchKeys{variantID: {Release: "release-query", Recording: "recording-query"}},
				AcoustIDKeysByFile: map[domain.MediaVariantID]string{variantID: key},
			}
			prepared, err := evaluator.Prepare(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			fences := prepared.evaluation.Provider.AcoustIDSources
			if len(fences) != 1 || len(fences[0].SourceInputs) != 1 || fences[0].SourceInputs[0].Capture.LocationID != witness.LocationID {
				t.Fatalf("AcoustID sources = %+v, want only selected witness", fences)
			}
			if got := prepared.evaluation.Groups[0].Members[0].WorkID; got != workID {
				t.Fatalf("member work = %s, want selected witness %s", got, workID)
			}
			releaseKey := uuid.NewString()
			providerSnapshot.Releases = []catalogdb.MatchingRelease{{
				ID: uuid.New(), ProviderKey: releaseKey, Name: "Album", Complete: true,
				Tracks: []catalogdb.MatchingReleaseTrack{{ID: uuid.New(), RecordingProviderKey: uuid.NewString(), RecordingTitle: "Track"}},
			}}
			reader := &sealedReleaseReader{}
			evaluator.WithReleaseReader(reader)
			sealed, err := evaluator.prepareManualSealed(t.Context(),
				scope.GroupIDs, []string{releaseKey},
				map[domain.MediaVariantID][]string{variantID: {"release-query"}},
				providerSnapshot,
			)
			if err != nil {
				t.Fatalf("prepare live sealed evaluation: %v", err)
			}
			if reader.providerID != providerSnapshot.Source.ProviderID || reader.releaseKey != releaseKey || reader.profile != domain.ReleaseMatching() {
				t.Fatalf("sealed evaluation did not use the injected reader for the accepted snapshot: %+v", reader)
			}
			if got := sealed.evaluation.Groups[0].Members[0].WorkID; got != workID {
				t.Fatalf("sealed member work = %s, want selected witness %s", got, workID)
			}
			evaluator.captures = staticMatchingCaptures{foreign}
			if _, err := evaluator.Prepare(t.Context(), scope); !errors.Is(err, ErrMatchingEvaluationDeferred) {
				t.Fatalf("missing witness = %v, want deferred instead of using foreign copy", err)
			}
		})
	}
}

type sealedReleaseReader struct {
	providerID uuid.UUID
	releaseKey string
	profile    domain.ReleaseProfile
}

func (r *sealedReleaseReader) LoadReleases(
	providerID uuid.UUID, rows []catalogdb.MatchingRelease, profile domain.ReleaseProfile,
) ([]domain.Release, error) {
	r.providerID, r.profile = providerID, profile
	if len(rows) == 1 {
		r.releaseKey = rows[0].ProviderKey
	}
	return (catalogdb.SnapshotReader{}).LoadReleases(providerID, rows, profile)
}

type staticMatchingGroups struct{ snapshot IncomingGroupingSnapshot }

func (groups staticMatchingGroups) Snapshot(context.Context) (IncomingGroupingSnapshot, error) {
	return groups.snapshot, nil
}

type staticMatchingCaptures []persistence.IncomingGroupingCapture

func (captures staticMatchingCaptures) CurrentCaptures(context.Context) ([]persistence.IncomingGroupingCapture, error) {
	return captures, nil
}

type blockingMatchingCaptures struct {
	entered, resume chan struct{}
	captures        []persistence.IncomingGroupingCapture
}

func (captures *blockingMatchingCaptures) CurrentCaptures(context.Context) ([]persistence.IncomingGroupingCapture, error) {
	close(captures.entered)
	<-captures.resume
	return captures.captures, nil
}

type staticMatchingProvider struct {
	snapshot persistence.ProviderMatchingSnapshot
}

func (provider staticMatchingProvider) GetMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error) {
	return provider.snapshot, nil
}

type staticMatchingConfig struct{ config settings.MusicBrainzConfig }

func (config staticMatchingConfig) GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error) {
	return config.config, nil
}

type baselineRaceStore struct {
	mu         sync.Mutex
	headers    map[uuid.UUID]*persistence.IncomingMatchEvaluationHeader
	candidates map[uuid.UUID][]persistence.IncomingMatchCandidate
	getIDs     []uuid.UUID
	next       int
}

func (store *baselineRaceStore) Get(_ context.Context, id uuid.UUID) (*persistence.IncomingMatchEvaluationHeader, []persistence.IncomingMatchCandidate, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.getIDs = append(store.getIDs, id)
	header := store.headers[id]
	if header == nil {
		return nil, nil, nil
	}
	copyHeader := *header
	return &copyHeader, cloneRaceCandidates(store.candidates[id]), nil
}

func (store *baselineRaceStore) snapshotGetIDs() []uuid.UUID {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]uuid.UUID(nil), store.getIDs...)
}
func (store *baselineRaceStore) ReplaceIfCurrent(_ context.Context, evaluation persistence.IncomingMatchEvaluation, expected map[uuid.UUID]*string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, group := range evaluation.Groups {
		current := store.headers[group.GroupID]
		token := expected[group.GroupID]
		if current == nil {
			if token != nil {
				return persistence.ErrIncomingMatchConflict
			}
		} else if token == nil || current.EvaluationRevision != *token {
			return persistence.ErrIncomingMatchConflict
		}
	}
	for _, group := range evaluation.Groups {
		store.next++
		store.headers[group.GroupID] = &persistence.IncomingMatchEvaluationHeader{GroupID: group.GroupID, EvaluationRevision: fmt.Sprintf("revision-%d", store.next)}
		store.candidates[group.GroupID] = cloneRaceCandidates(group.Candidates)
	}
	return nil
}

func baselineRaceEvaluation(group IncomingGroup, provider persistence.ProviderMatchingSnapshot, candidate persistence.IncomingMatchCandidate) persistence.IncomingMatchEvaluation {
	return persistence.IncomingMatchEvaluation{ExpectedGroupsRevision: "groups-r1", ExpectedGroupingEpoch: 1, Provider: persistence.IncomingMatchProviderFence{ProviderID: provider.Source.ProviderID, ProviderSourceID: provider.Source.ID, Namespace: provider.Source.Namespace, Endpoint: provider.Source.Endpoint, ConfigurationIdentity: provider.Source.ConfigurationIdentity, CacheKey: "release-query", AcceptedProjectionRevision: provider.AcceptedProjectionRevision, ReleaseKeys: []string{}}, Groups: []persistence.IncomingMatchGroupEvaluation{{GroupID: group.ID, GroupRevision: group.Revision, Members: []persistence.IncomingMatchMemberFence{{FileMemberID: candidate.FileMemberID, WorkID: uuid.New()}}, Candidates: []persistence.IncomingMatchCandidate{candidate}}}}
}
func baselineRaceCandidate(file domain.MediaVariantID, provider, source, release uuid.UUID, score float64) persistence.IncomingMatchCandidate {
	return persistence.IncomingMatchCandidate{FileMemberID: file, ProviderID: provider, ProviderSourceID: source, ReleaseID: release, Score: score, Evidence: json.RawMessage(`{"kind":"race-test"}`), Positions: []persistence.IncomingMatchPosition{{TrackID: uuid.New(), Medium: 0, Position: 0}}}
}
func baselineRaceStringPointer(value string) *string { return &value }
func cloneRaceCandidates(values []persistence.IncomingMatchCandidate) []persistence.IncomingMatchCandidate {
	result := append([]persistence.IncomingMatchCandidate(nil), values...)
	for i := range result {
		result[i].Positions = append([]persistence.IncomingMatchPosition(nil), values[i].Positions...)
	}
	return result
}
func equalRaceCandidates(a, b []persistence.IncomingMatchCandidate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ReleaseID != b[i].ReleaseID || a[i].FileMemberID != b[i].FileMemberID || a[i].Score != b[i].Score || len(a[i].Positions) != len(b[i].Positions) {
			return false
		}
		for j := range a[i].Positions {
			if a[i].Positions[j] != b[i].Positions[j] {
				return false
			}
		}
	}
	return true
}

func TestMatchingEvaluationDefersWholeSnapshotWhenAnyGroupUnready(t *testing.T) {
	readyID, pendingID := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	snapshot := MatchingEvaluationSnapshot{Grouping: IncomingGroupingSnapshot{Epoch: 1, Groups: []IncomingGroup{
		{ID: uuid.New(), Revision: "ready", Members: []domain.IncomingMemberID{domain.MediaMember(readyID)}},
		{ID: uuid.New(), Revision: "pending", Members: []domain.IncomingMemberID{domain.MediaMember(pendingID)}, UnreadyMembers: []domain.IncomingMemberID{domain.MediaMember(pendingID)}},
	}, Files: []IncomingFile{
		{VariantID: readyID, CaptureAnalysisID: uuid.New(), CaptureIdentity: "ready-capture", Locations: []IncomingLocation{{RootID: uuid.New(), RelativePath: "ready/track.flac"}}},
		{VariantID: pendingID, CaptureAnalysisID: uuid.New(), CaptureIdentity: "pending-capture", Locations: []IncomingLocation{{RootID: uuid.New(), RelativePath: "pending/track.flac"}}},
	}}}
	results, err := EvaluateMatchingSnapshot(context.Background(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %#v", results)
	}
	for _, result := range results {
		if result.Decision != MatchingDecisionDeferred || len(result.Result.Groups) != 0 {
			t.Fatalf("partial publication possible: %#v", result)
		}
	}
}

func syntheticMatchingInput(file domain.MediaVariantID, release string, medium, position int, releaseScore, assignmentScore float64) MatchingInput {
	return MatchingInput{FileID: file, ReleaseID: release, RecordingID: "recording", Medium: medium, Track: position,
		ReleaseScore:    matching.MatchingScore{Profile: matching.ReleaseMatchingProfile, Confidence: releaseScore},
		AssignmentScore: matching.MatchingScore{Profile: matching.RecordingReleaseMatchingProfile, Confidence: assignmentScore}}
}

func (staticMatchingConfig) ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error) {
	return settings.RuntimeSettings{MatchingPairThreshold: matching.TrialThreshold}, nil
}
