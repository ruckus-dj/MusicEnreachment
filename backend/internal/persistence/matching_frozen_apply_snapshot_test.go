package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
)

func TestBuildMatchingApplyInputSnapshotV2UsesSelectedAcceptedProjection(t *testing.T) {
	seal, context, decision, releaseA, releaseB := matchingApplySnapshotFixture()
	for _, tc := range []struct {
		key     string
		release MatchingRelease
		ordinal int
	}{{"release-a", releaseA, 0}, {"release-b", releaseB, 1}} {
		t.Run(tc.key, func(t *testing.T) {
			decision.Assignments[0].ProviderTrackID = tc.release.Tracks[0].ID
			decision.Assignments[1].ProviderTrackID = tc.release.Tracks[0].ID
			projection := ProviderMatchingSnapshot{Source: ProviderSource{ID: seal.SourceID, ProviderID: seal.ProviderID, Endpoint: seal.Endpoint, ConfigurationIdentity: seal.RunProviderConfiguration}, Releases: []MatchingRelease{tc.release}}
			context.LookupReceipts[tc.ordinal].AcceptedProjection = testJSON(projection)
			context.LookupReceipts[tc.ordinal].ProjectionSHA256 = testDigest(context.LookupReceipts[tc.ordinal].AcceptedProjection)
			context.LookupReceipts[tc.ordinal].Payload = json.RawMessage(`{"accepted":true}`)
			context.LookupReceipts[tc.ordinal].PayloadSHA256 = testDigest(context.LookupReceipts[tc.ordinal].Payload)
			context.Lookups[tc.ordinal].ReleaseID = tc.key
			context.Lookups[tc.ordinal].CacheKey = "release-lookup:" + tc.key
			context.LookupReceipts[tc.ordinal].CacheKey = "release-lookup:" + tc.key
			seal.FullEvaluationContext = testJSON(context)
			decision.SelectedRelease.ProviderReleaseID = tc.release.ID
			decision.SelectedRelease.ProviderReleaseKey = tc.key
			sealApplyFixtureDecision(&seal, decision)
			snapshot, digest, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
			if err != nil {
				t.Fatal(err)
			}
			if digest == "" || snapshot.Selected.ProviderKey != tc.key || snapshot.Selected.OriginalOrdinal != tc.ordinal {
				t.Fatalf("wrong selected release snapshot: %+v", snapshot.Selected)
			}
			if string(snapshot.Selected.Projection.Release.Fields) != string(tc.release.Fields) {
				t.Fatalf("selected release fields came from another lookup: %s", snapshot.Selected.Projection.Release.Fields)
			}
			if snapshot.Assignments[0].SourceSHA256 != strings.Repeat("12", 32) || snapshot.Assignments[0].Medium != 0 || snapshot.Assignments[0].Position != 0 {
				t.Fatalf("assignment did not preserve original zero-based source data: %+v", snapshot.Assignments[0])
			}
			again, repeatedDigest, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
			if err != nil || digest != repeatedDigest || !matchingJSONEqual(testJSON(snapshot), testJSON(again)) {
				t.Fatalf("snapshot digest is unstable: %v", err)
			}
			mutated := snapshot
			mutated.Selected.Projection.Release.Fields = json.RawMessage(`{"title":"tampered"}`)
			if err := ValidateMatchingApplyInputSnapshotV2(mutated, seal, context, "eval-rev", decision); err == nil {
				t.Fatal("tampered provider fields were accepted")
			}
			encoded := testJSON(snapshot)
			if _, err := DecodeMatchingApplyInputSnapshotV2(encoded); err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeMatchingApplyInputSnapshotV2([]byte(strings.TrimSuffix(string(encoded), "}") + `,"unknown":true}`)); err == nil {
				t.Fatal("unknown schema field was accepted")
			}
		})
	}
}

func TestMatchingApplyInputSnapshotV2RejectsNilSelectedRelease(t *testing.T) {
	seal, context, decision, _, _ := matchingApplySnapshotFixture()
	snapshot, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
	if err != nil {
		t.Fatal(err)
	}
	withoutSelected := decision
	withoutSelected.SelectedRelease = nil
	if err := ValidateMatchingApplyInputSnapshotV2(snapshot, seal, context, "eval-rev", withoutSelected); err == nil {
		t.Fatal("nil selected decision release was accepted")
	}
}

func TestMatchingApplyInputSnapshotV2RejectsTamperedAuthorityBindings(t *testing.T) {
	seal, context, decision, _, _ := matchingApplySnapshotFixture()
	snapshot, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateMatchingApplyInputSnapshotV2(snapshot, seal, context, "eval-rev", decision); err != nil {
		t.Fatalf("original valid snapshot was rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*MatchingApplyInputSnapshotV2)
	}{
		{"execution_epoch", func(mutated *MatchingApplyInputSnapshotV2) { mutated.Authority.ExecutionEpoch++ }},
		{"decision_digest", func(mutated *MatchingApplyInputSnapshotV2) {
			mutated.Authority.DecisionDigest = strings.Repeat("0", 64)
		}},
		{"original_ordinal", func(mutated *MatchingApplyInputSnapshotV2) { mutated.Selected.OriginalOrdinal++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tampered := snapshot
			tc.mutate(&tampered)
			digest, err := MatchingApplyInputSnapshotV2Digest(tampered)
			if err != nil || digest == "" {
				t.Fatalf("recomputed snapshot digest failed: %v", err)
			}
			if err := ValidateMatchingApplyInputSnapshotV2(tampered, seal, context, "eval-rev", decision); err == nil {
				t.Fatal("tampered authority binding was accepted")
			}
		})
	}
}

func TestMatchingApplyInputSnapshotV2RequiresExplicitLeftoverSplit(t *testing.T) {
	seal, context, decision, release := matchingApplyLeftoverFixture()
	withoutFlag := decision
	withoutFlag.SplitLeftovers = false
	sealApplyFixtureDecision(&seal, withoutFlag)
	if _, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", withoutFlag); err == nil {
		t.Fatal("proper subset without explicit split authorization was accepted")
	}
	snapshot, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
	if err != nil {
		t.Fatalf("explicitly authorized album leftover was rejected: %v", err)
	}
	if len(snapshot.Omitted) != 1 || snapshot.Omitted[0].FileMemberID != seal.CapturedMetadata[2].MemberID {
		t.Fatalf("leftover omitted set = %+v, want member %s", snapshot.Omitted, seal.CapturedMetadata[2].MemberID)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*MatchingRelease)
	}{
		{"single", func(value *MatchingRelease) {
			value.Fields = json.RawMessage(`{"title":"A","release-group":{"primary-type":"Single"}}`)
		}},
		{"unknown primary type", func(value *MatchingRelease) {
			value.Fields = json.RawMessage(`{"title":"A"}`)
		}},
		{"one position", func(value *MatchingRelease) {
			value.Tracks = value.Tracks[:1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutatedSeal, mutatedContext := seal, context
			mutated := release
			mutated.Tracks = append([]MatchingReleaseTrack(nil), release.Tracks...)
			tc.mutate(&mutated)
			setMatchingApplySnapshotAcceptedRelease(&mutatedSeal, &mutatedContext, mutated)
			if _, _, err := BuildMatchingApplyInputSnapshotV2(mutatedSeal, mutatedContext, "eval-rev", decision); err == nil {
				t.Fatalf("%s release authorized a leftover split", tc.name)
			}
		})
	}
}

func TestMatchingApplyInputSnapshotV2RejectsInvalidDecisionAssignments(t *testing.T) {
	seal, context, decision, release, _ := matchingApplySnapshotFixture()
	projection := ProviderMatchingSnapshot{Source: ProviderSource{ID: seal.SourceID, ProviderID: seal.ProviderID, Endpoint: seal.Endpoint, ConfigurationIdentity: seal.RunProviderConfiguration}, Releases: []MatchingRelease{release}}
	context.LookupReceipts[0].AcceptedProjection = testJSON(projection)
	context.LookupReceipts[0].ProjectionSHA256 = testDigest(context.LookupReceipts[0].AcceptedProjection)
	context.LookupReceipts[0].PayloadSHA256 = testDigest([]byte(`{}`))
	context.Lookups[0].ReleaseID = release.ProviderKey
	context.Lookups[0].CacheKey = "release-lookup:" + release.ProviderKey
	context.LookupReceipts[0].CacheKey = context.Lookups[0].CacheKey
	seal.FullEvaluationContext = testJSON(context)
	decision.SelectedRelease.ProviderReleaseID = release.ID
	decision.SelectedRelease.ProviderReleaseKey = release.ProviderKey
	foreign := decision
	foreign.Assignments = slices.Clone(decision.Assignments)
	foreign.Assignments[0].FileMemberID = uuid.New()
	if _, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", foreign); err == nil {
		t.Fatal("foreign member assignment was accepted")
	}
	wrongLayout := decision
	wrongLayout.Assignments = slices.Clone(decision.Assignments)
	wrongLayout.Assignments[0].Position = 2
	if _, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", wrongLayout); err == nil {
		t.Fatal("out-of-layout coordinate was accepted")
	}
	wrongTrack := decision
	wrongTrack.Assignments = slices.Clone(decision.Assignments)
	wrongTrack.Assignments[0].ProviderTrackID = uuid.New()
	if _, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", wrongTrack); err == nil {
		t.Fatal("foreign provider track assignment was accepted")
	}
}

func TestSnapshotAssignmentsEnforcesFolderScopedInjectivity(t *testing.T) {
	seal, _, decision, release, _ := matchingApplySnapshotFixture()
	originalCapture := append(json.RawMessage(nil), seal.Target.Capture...)
	if _, _, err := snapshotAssignments(seal, release, decision); err != nil {
		t.Fatalf("same provider position in distinct folders should be allowed: %v", err)
	}

	var target struct {
		Members []struct {
			VariantID uuid.UUID `json:"variant_id"`
			SourceSHA string    `json:"source_sha256"`
			Locations []struct {
				RootID       uuid.UUID `json:"root_id"`
				RelativePath string    `json:"relative_path"`
			} `json:"locations"`
		} `json:"members"`
	}
	if err := json.Unmarshal(seal.Target.Capture, &target); err != nil {
		t.Fatal(err)
	}
	rootA, rootB := target.Members[0].Locations[0].RootID, target.Members[1].Locations[0].RootID
	tests := []struct {
		name      string
		mutate    func()
		wantError bool
	}{
		{name: "different folders allow reuse", mutate: func() {
			target.Members[1].Locations[0].RootID = rootA
			target.Members[1].Locations[0].RelativePath = "folder-b/track.flac"
		}},
		{name: "same variant across locations counts once", mutate: func() {
			location := target.Members[0].Locations[0]
			location.RelativePath = "one/another-track.flac"
			target.Members[0].Locations = append(target.Members[0].Locations, location)
		}},
		{name: "different roots allow reuse", mutate: func() {
			target.Members[1].Locations[0].RootID = rootB
			target.Members[1].Locations[0].RelativePath = target.Members[0].Locations[0].RelativePath
		}},
		{name: "same root and folder reject different variants", wantError: true, mutate: func() {
			target.Members[1].Locations[0].RootID = rootA
			target.Members[1].Locations[0].RelativePath = target.Members[0].Locations[0].RelativePath
		}},
		{name: "missing location is rejected", wantError: true, mutate: func() {
			target.Members[1].Locations = nil
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original, _ := json.Marshal(target)
			defer func() { _ = json.Unmarshal(original, &target) }()
			tc.mutate()
			seal.Target.Capture = testJSON(target)
			_, _, err := snapshotAssignments(seal, release, decision)
			if (err != nil) != tc.wantError {
				t.Fatalf("snapshotAssignments error = %v, wantError %v", err, tc.wantError)
			}
		})
	}

	// The accepted projection may contain provider tracks that are not assigned.
	seal.Target.Capture = originalCapture
	extraTrack := release.Tracks[0]
	extraTrack.ID = uuid.New()
	extraTrack.Position = 1
	release.Tracks = append(release.Tracks, extraTrack)
	if _, _, err := snapshotAssignments(seal, release, decision); err != nil {
		t.Fatalf("unused provider track should not require assignment: %v", err)
	}
	if _, _, err := snapshotAssignments(seal, release, persistedMatchingDecision{GroupID: decision.GroupID, PolicyVersion: decision.PolicyVersion,
		SelectedRelease: decision.SelectedRelease, Assignments: decision.Assignments[:1], SplitLeftovers: true}); err == nil {
		t.Fatal("missing complete selected tracklist was accepted as leftover")
	}
}

func TestMatchingApplySnapshotAllowsMissingSourceSHAAndBindsPresentSHA(t *testing.T) {
	seal, context, decision, _, _ := matchingApplySnapshotFixture()
	var capture struct {
		Members []struct {
			VariantID    uuid.UUID         `json:"variant_id"`
			SourceSHA256 string            `json:"source_sha256"`
			Locations    json.RawMessage   `json:"locations"`
			Captures     []json.RawMessage `json:"captures"`
		} `json:"members"`
	}
	if err := json.Unmarshal(seal.Target.Capture, &capture); err != nil {
		t.Fatal(err)
	}
	for index := range capture.Members {
		capture.Members[index].SourceSHA256 = ""
	}
	seal.Target.Capture = testJSON(capture)
	snapshot, _, err := BuildMatchingApplyInputSnapshotV2(seal, context, "eval-rev", decision)
	if err != nil {
		t.Fatalf("build digestless source snapshot: %v", err)
	}
	for _, assignment := range snapshot.Assignments {
		if assignment.SourceSHA256 != "" || assignment.WorkID == uuid.Nil || assignment.FileMemberID == uuid.Nil {
			t.Fatalf("digestless assignment lost required identity or gained a digest: %+v", assignment)
		}
	}

	presentSeal, presentContext, presentDecision, _, _ := matchingApplySnapshotFixture()
	present, _, err := BuildMatchingApplyInputSnapshotV2(presentSeal, presentContext, "eval-rev", presentDecision)
	if err != nil {
		t.Fatalf("build source snapshot with captured digests: %v", err)
	}
	present.Assignments[0].SourceSHA256 = strings.Repeat("0", 64)
	if err := ValidateMatchingApplyInputSnapshotV2(present, presentSeal, presentContext, "eval-rev", presentDecision); err == nil {
		t.Fatal("assignment with a digest different from the original capture was accepted")
	}
}

// matchingApplyLeftoverFixture accepts an Album with two positions and three
// captured ready members: two assignments cover the tracklist, one member is the
// provable leftover.
func matchingApplyLeftoverFixture() (MatchingFallbackSealAuthority, MatchingFallbackCalculationContext, persistedMatchingDecision, MatchingRelease) {
	seal, context, decision, release, _ := matchingApplySnapshotFixture()
	memberC, workC := uuid.New(), uuid.New()
	var capture struct {
		SchemaVersion int               `json:"schema_version"`
		GroupID       uuid.UUID         `json:"group_id"`
		Members       []json.RawMessage `json:"members"`
	}
	if err := json.Unmarshal(seal.Target.Capture, &capture); err != nil {
		panic(err)
	}
	capture.Members = append(capture.Members, testJSON(struct {
		VariantID    uuid.UUID `json:"variant_id"`
		SourceSHA256 string    `json:"source_sha256"`
		Locations    []struct {
			RootID       uuid.UUID `json:"root_id"`
			RelativePath string    `json:"relative_path"`
		} `json:"locations"`
	}{VariantID: memberC, SourceSHA256: strings.Repeat("34", 32), Locations: []struct {
		RootID       uuid.UUID `json:"root_id"`
		RelativePath string    `json:"relative_path"`
	}{{RootID: uuid.New(), RelativePath: "three/track.flac"}}}))
	seal.Target.Capture = testJSON(capture)
	seal.CapturedMetadata = append(seal.CapturedMetadata, MatchingAcquisitionCapturedMember{MemberID: memberC, WorkID: workC, Tags: json.RawMessage(`{}`)})
	second := release.Tracks[0]
	second.ID = uuid.New()
	second.Position = 1
	second.RecordingProviderKey = "recording-b"
	second.RecordingTitle = "Track B"
	release.Tracks = append(release.Tracks, second)
	release.Fields = json.RawMessage(`{"title":"A","release-group":{"primary-type":"Album"}}`)
	release.Complete = true
	decision.SelectedRelease.ProviderReleaseID = release.ID
	decision.SelectedRelease.ProviderReleaseKey = release.ProviderKey
	decision.Assignments = []FrozenMatchingAssignment{
		{FileMemberID: seal.CapturedMetadata[0].MemberID, ProviderTrackID: release.Tracks[0].ID, Medium: 1, Position: 1},
		{FileMemberID: seal.CapturedMetadata[1].MemberID, ProviderTrackID: second.ID, Medium: 1, Position: 2},
	}
	decision.SplitLeftovers = true
	sealApplyFixtureDecision(&seal, decision)
	setMatchingApplySnapshotAcceptedRelease(&seal, &context, release)
	return seal, context, decision, release
}

func setMatchingApplySnapshotAcceptedRelease(seal *MatchingFallbackSealAuthority, context *MatchingFallbackCalculationContext, release MatchingRelease) {
	projection := ProviderMatchingSnapshot{
		Source:   ProviderSource{ID: seal.SourceID, ProviderID: seal.ProviderID, Endpoint: seal.Endpoint, ConfigurationIdentity: seal.RunProviderConfiguration},
		Releases: []MatchingRelease{release},
	}
	context.LookupReceipts[0].AcceptedProjection = testJSON(projection)
	context.LookupReceipts[0].ProjectionSHA256 = testDigest(context.LookupReceipts[0].AcceptedProjection)
	context.Lookups[0].ReleaseID = release.ProviderKey
	context.Lookups[0].CacheKey = "release-lookup:" + release.ProviderKey
	context.LookupReceipts[0].CacheKey = context.Lookups[0].CacheKey
	seal.FullEvaluationContext = testJSON(*context)
}

func matchingApplySnapshotFixture() (MatchingFallbackSealAuthority, MatchingFallbackCalculationContext, persistedMatchingDecision, MatchingRelease, MatchingRelease) {
	runID, groupID, sourceID, providerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	memberA, memberB, workA, workB, trackA, trackB := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	releaseA := MatchingRelease{ID: uuid.New(), ProviderKey: "release-a", Name: "A", Complete: true, Fields: json.RawMessage(`{"title":"A"}`), FieldEvidence: map[string]ProviderFieldEvidence{}, Tracks: []MatchingReleaseTrack{{ID: trackA, Medium: 0, Position: 0, RecordingProviderKey: "recording-a", RecordingTitle: "Track A"}}}
	releaseB := MatchingRelease{ID: uuid.New(), ProviderKey: "release-b", Name: "B", Complete: true, Fields: json.RawMessage(`{"title":"B"}`), FieldEvidence: map[string]ProviderFieldEvidence{}, Tracks: []MatchingReleaseTrack{{ID: trackB, Medium: 0, Position: 0, RecordingProviderKey: "recording-b", RecordingTitle: "Track B"}}}
	seal := MatchingFallbackSealAuthority{SchemaVersion: MatchingFrozenAuthorityVersion, Disposition: "qualified", RunID: runID, WaitRevision: 5,
		Intent:           MatchingAcquisitionIntent{SchemaVersion: matchingAutomaticFallbackAcquisitionIntentVersion, PolicyVersion: matchingpolicy.CurrentVersion},
		Target:           MatchingRunFenceSnapshot{Version: 2, GroupID: groupID, GroupRevision: "group-rev", CaptureDigest: strings.Repeat("a", 64), Capture: json.RawMessage(`{"schema_version":2,"group_id":"` + groupID.String() + `","members":[{"variant_id":"` + memberA.String() + `","source_sha256":"` + strings.Repeat("12", 32) + `","locations":[{"root_id":"` + uuid.NewString() + `","relative_path":"one/track.flac"}]},{"variant_id":"` + memberB.String() + `","source_sha256":"` + strings.Repeat("12", 32) + `","locations":[{"root_id":"` + uuid.NewString() + `","relative_path":"two/track.flac"}]}]}`)},
		CapturedMetadata: []MatchingAcquisitionCapturedMember{{MemberID: memberA, WorkID: workA, Tags: json.RawMessage(`{}`)}, {MemberID: memberB, WorkID: workB, Tags: json.RawMessage(`{}`)}},
		SourceID:         sourceID, ProviderID: providerID, Endpoint: "https://provider.invalid", SourceConfiguration: "source-config", RunProviderConfiguration: "source-config", Digest: strings.Repeat("b", 64)}
	lookupA, lookupB := uuid.New(), uuid.New()
	ctx := MatchingFallbackCalculationContext{RunID: runID, Intent: seal.Intent, SearchReceipt: MatchingFallbackSearchReceipt{ExecutionEpoch: 9},
		RunSourceID: sourceID, RunProviderID: providerID, RunEndpoint: seal.Endpoint, RunConfiguration: seal.RunProviderConfiguration,
		Lookups:        []MatchingFallbackCalculationLookupAuthority{{RequestID: lookupA, ReleaseID: releaseA.ProviderKey, ProviderSourceID: sourceID, ProviderID: providerID, Endpoint: seal.Endpoint, Configuration: seal.RunProviderConfiguration, CacheKey: "release-lookup:release-a"}, {RequestID: lookupB, ReleaseID: releaseB.ProviderKey, ProviderSourceID: sourceID, ProviderID: providerID, Endpoint: seal.Endpoint, Configuration: seal.RunProviderConfiguration, CacheKey: "release-lookup:release-b"}},
		LookupReceipts: []MatchingFallbackLookupReceipt{{RunID: runID, RequestID: lookupA, ProviderSourceID: sourceID, ConfigurationIdentity: seal.RunProviderConfiguration, CacheKey: "release-lookup:release-a", PayloadSHA256: strings.Repeat("c", 64), ProjectionSHA256: strings.Repeat("d", 64)}, {RunID: runID, RequestID: lookupB, ProviderSourceID: sourceID, ConfigurationIdentity: seal.RunProviderConfiguration, CacheKey: "release-lookup:release-b", PayloadSHA256: strings.Repeat("e", 64), ProjectionSHA256: strings.Repeat("f", 64)}}}
	for i, release := range []MatchingRelease{releaseA, releaseB} {
		projection := ProviderMatchingSnapshot{Source: ProviderSource{ID: sourceID, ProviderID: providerID, Endpoint: seal.Endpoint, ConfigurationIdentity: seal.RunProviderConfiguration}, Releases: []MatchingRelease{release}}
		ctx.LookupReceipts[i].Payload = json.RawMessage(`{}`)
		ctx.LookupReceipts[i].PayloadSHA256 = testDigest(ctx.LookupReceipts[i].Payload)
		ctx.LookupReceipts[i].AcceptedProjection = testJSON(projection)
		ctx.LookupReceipts[i].ProjectionSHA256 = testDigest(ctx.LookupReceipts[i].AcceptedProjection)
	}
	seal.FullEvaluationContext = testJSON(ctx)
	decision := persistedMatchingDecision{Version: 1, GroupID: groupID, PolicyVersion: matchingpolicy.CurrentVersion, Outcome: "unique",
		SelectedRelease: &struct {
			ProviderReleaseID  uuid.UUID `json:"provider_release_id"`
			ProviderReleaseKey string    `json:"provider_release_key"`
		}{ProviderReleaseKey: releaseA.ProviderKey},
		Assignments: []FrozenMatchingAssignment{
			{FileMemberID: memberA, ProviderTrackID: trackA, Medium: 1, Position: 1},
			{FileMemberID: memberB, ProviderTrackID: trackA, Medium: 1, Position: 1},
		}}
	decision.SelectedRelease.ProviderReleaseID = releaseA.ID
	sealApplyFixtureDecision(&seal, decision)
	return seal, ctx, decision, releaseA, releaseB
}

func sealApplyFixtureDecision(seal *MatchingFallbackSealAuthority, decision persistedMatchingDecision) {
	release := decision.SelectedRelease.ProviderReleaseID
	layout := &MatchingLayoutDecision{
		SchemaVersion: MatchingLayoutDecisionSchemaVersion, PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: "0.7",
		Status: MatchingLayoutDecisionSelected, ProviderReleaseID: &release,
	}
	for _, a := range decision.Assignments {
		layout.Assignments = append(layout.Assignments, MatchingLayoutDecisionAssignment{FileMemberID: a.FileMemberID, ProviderTrackID: a.ProviderTrackID})
	}
	digest, err := layout.Digest()
	if err != nil {
		panic(err)
	}
	seal.LayoutDecision = layout
	seal.SelectedCalculation = &MatchingFallbackSealCalculationReference{DecisionDigest: digest}
}

func testJSON(value any) []byte { encoded, _ := json.Marshal(value); return encoded }
func testDigest(raw []byte) string {
	canonical, err := canonicalMatchingJSON(raw)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}
