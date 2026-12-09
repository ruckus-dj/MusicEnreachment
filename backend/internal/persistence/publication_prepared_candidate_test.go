package persistence

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func validPreparedCandidateForTest(t *testing.T) PublicationPreparedCandidate {
	t.Helper()
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	size := int64(10)
	mtime := int64(20)
	return PublicationPreparedCandidate{
		OutputPath:    filepath.Clean(t.TempDir()),
		DirectoryName: uuid.NewString(),
		FileName:      "candidate.m4a",
		InputsDigest:  digest,
		Result: PublicationResult{
			Observation: PublicationStageObservation{
				Version:       1,
				RelativePath:  "album/track.m4a",
				PayloadSHA256: digest,
				Ownership:     ArtifactOwnership{ExpectedSize: &size},
				ActualAudio:   json.RawMessage(`{"version":1}`),
				ActualMetadata: json.RawMessage(
					`{"version":1}`,
				),
			},
			InstalledOwnership: PublicationCurrentOwnership{
				Version: PublicationCurrentOwnershipVersion,
				Identity: PublicationFileIdentity{
					SizeBytes: &size, MTime: &mtime, SHA256: digest,
				},
			},
		},
	}
}

func TestPublicationPreparedCandidateValidate(t *testing.T) {
	candidate := validPreparedCandidateForTest(t)
	if err := candidate.Validate(); err != nil {
		t.Fatalf("valid prepared candidate rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*PublicationPreparedCandidate)
	}{
		{name: "directory traversal", mutate: func(c *PublicationPreparedCandidate) { c.DirectoryName = "../escape" }},
		{name: "non canonical directory uuid", mutate: func(c *PublicationPreparedCandidate) { c.DirectoryName = strings.ToUpper(c.DirectoryName) }},
		{name: "file traversal", mutate: func(c *PublicationPreparedCandidate) { c.FileName = "../candidate.m4a" }},
		{name: "file backslash", mutate: func(c *PublicationPreparedCandidate) { c.FileName = `dir\candidate.m4a` }},
		{name: "relative output path", mutate: func(c *PublicationPreparedCandidate) { c.OutputPath = "output" }},
		{name: "unclean output path", mutate: func(c *PublicationPreparedCandidate) { c.OutputPath += string(filepath.Separator) + ".." }},
		{name: "invalid inputs digest", mutate: func(c *PublicationPreparedCandidate) { c.InputsDigest = "short" }},
		{name: "observation without payload digest", mutate: func(c *PublicationPreparedCandidate) { c.Result.Observation.PayloadSHA256 = "" }},
		{name: "observation without size", mutate: func(c *PublicationPreparedCandidate) { c.Result.Observation.Ownership.ExpectedSize = nil }},
		{name: "ownership mismatch", mutate: func(c *PublicationPreparedCandidate) {
			c.Result.InstalledOwnership.Identity.SHA256 = strings.Repeat("f", 64)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := validPreparedCandidateForTest(t)
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("invalid prepared candidate was accepted")
			}
		})
	}
}

func TestPublicationPreparedCandidateHasOnlyPathAndResultFields(t *testing.T) {
	candidate := validPreparedCandidateForTest(t)
	encoded, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"output_path", "directory_name", "file_name", "result", "inputs_digest"}
	if len(fields) != len(want) {
		t.Fatalf("prepared publication JSON has %d fields, want %d", len(fields), len(want))
	}
	for _, field := range want {
		if _, ok := fields[field]; !ok {
			t.Errorf("prepared publication JSON is missing %s", field)
		}
	}
}

func TestPublicationPreparedCandidateInputsDigestCanonicalizesJSONBReadbacks(t *testing.T) {
	prepared := &PublicationPreparedLyrics{Source: "none"}
	first := &TrackPublicationAttempt{
		FrozenInputs:      json.RawMessage(`{"version":1,"format":"m4a","audio":{"size_bytes":1}}`),
		NamespaceManifest: json.RawMessage(`{"version":1,"nodes":[{"canonical_key":"a","relative_path":"a.m4a","node_kind":"file"}]}`),
		PreparedLyrics:    prepared,
	}
	second := &TrackPublicationAttempt{
		FrozenInputs:      json.RawMessage(`{ "audio": {"size_bytes": 1}, "format": "m4a", "version": 1 }`),
		NamespaceManifest: json.RawMessage(`{"nodes":[{"node_kind":"file","relative_path":"a.m4a","canonical_key":"a"}],"version":1}`),
		PreparedLyrics:    prepared,
	}
	firstDigest := PublicationPreparedCandidateInputsDigest(first)
	if firstDigest == "" || len(firstDigest) != 64 {
		t.Fatalf("inputs digest = %q, want canonical SHA-256", firstDigest)
	}
	if secondDigest := PublicationPreparedCandidateInputsDigest(second); secondDigest != firstDigest {
		t.Fatalf("jsonb readback digest = %q, want %q", secondDigest, firstDigest)
	}
	second.PreparedLyrics = &PublicationPreparedLyrics{Source: "lrclib", Lyrics: "[00:01.00]text"}
	if changed := PublicationPreparedCandidateInputsDigest(second); changed == firstDigest {
		t.Fatal("prepared lyrics change did not change the inputs digest")
	}
	second.PreparedLyrics = prepared
	second.NamespaceManifest = json.RawMessage(`{"version":1,"nodes":[]}`)
	if changed := PublicationPreparedCandidateInputsDigest(second); changed == firstDigest {
		t.Fatal("namespace change did not change the inputs digest")
	}
	if got := PublicationPreparedCandidateInputsDigest(nil); got != "" {
		t.Fatalf("nil attempt digest = %q, want empty", got)
	}
}

func TestSamePublicationPreparedResultRequiresCandidateMTime(t *testing.T) {
	prepared := validPreparedCandidateForTest(t).Result
	actual := prepared
	if !samePublicationPreparedResult(prepared, actual) {
		t.Fatal("identical prepared result was rejected")
	}
	changed := *prepared.InstalledOwnership.Identity.MTime + 1
	actual.InstalledOwnership.Identity.MTime = &changed
	if samePublicationPreparedResult(prepared, actual) {
		t.Fatal("changed candidate mtime was accepted")
	}
	actual.InstalledOwnership.Identity.MTime = nil
	if samePublicationPreparedResult(prepared, actual) {
		t.Fatal("missing candidate mtime was accepted")
	}
}

func TestPublicationPreparedCandidateInputsDigestBindsUpgradeCurrent(t *testing.T) {
	attempt := &TrackPublicationAttempt{
		FrozenInputs: json.RawMessage(`{"audio_upgrade":{"current":{"generation":"old","relative_path":"old.flac","ownership":{"size_bytes":10,"mtime":20,"sha256":"old"},"tags":{"TITLE":["old"]}}}}`),
	}
	digest := PublicationPreparedCandidateInputsDigest(attempt)
	for _, current := range []string{
		`{"generation":"new","relative_path":"old.flac","ownership":{"size_bytes":10,"mtime":20,"sha256":"old"},"tags":{"TITLE":["old"]}}`,
		`{"generation":"old","relative_path":"new.flac","ownership":{"size_bytes":10,"mtime":20,"sha256":"old"},"tags":{"TITLE":["old"]}}`,
		`{"generation":"old","relative_path":"old.flac","ownership":{"size_bytes":11,"mtime":20,"sha256":"old"},"tags":{"TITLE":["old"]}}`,
		`{"generation":"old","relative_path":"old.flac","ownership":{"size_bytes":10,"mtime":21,"sha256":"old"},"tags":{"TITLE":["old"]}}`,
		`{"generation":"old","relative_path":"old.flac","ownership":{"size_bytes":10,"mtime":20,"sha256":"new"},"tags":{"TITLE":["old"]}}`,
		`{"generation":"old","relative_path":"old.flac","ownership":{"size_bytes":10,"mtime":20,"sha256":"old"},"tags":{"TITLE":["new"]}}`,
	} {
		attempt.FrozenInputs = json.RawMessage(`{"audio_upgrade":{"current":` + current + `}}`)
		if got := PublicationPreparedCandidateInputsDigest(attempt); got == digest {
			t.Fatalf("changed current witness retained digest: %s", current)
		}
	}
}

func TestPreparedUpgradeResultSeparatesCleanupProof(t *testing.T) {
	input := PublicationInputs{AudioUpgrade: &PublicationAudioUpgradeInput{}}
	prepared := validPreparedCandidateForTest(t).Result
	actual := prepared
	actual.ObsoleteOutputCleanup = &ObsoletePublicationOutputCleanupAdmission{}
	if err := validateUpgradeCandidateResult(input, prepared); err != nil {
		t.Fatal(err)
	}
	if !samePreparedResultForInput(input, prepared, actual) {
		t.Fatal("installer cleanup proof changed candidate projection")
	}
	if samePreparedResultForInput(PublicationInputs{}, prepared, actual) {
		t.Fatal("first audio accepted installer-only evidence")
	}
	if err := validateUpgradeCandidateResult(input, actual); err == nil {
		t.Fatal("persisted upgrade candidate accepted cleanup proof")
	}
	actual = prepared
	actual.InitialLyrics = &PublicationInitialLyricsProjection{}
	if err := validateUpgradeCandidateResult(input, actual); err == nil {
		t.Fatal("persisted upgrade candidate accepted lyrics outcome")
	}
	if samePreparedResultForInput(input, prepared, actual) {
		t.Fatal("upgrade accepted changed lyrics projection")
	}
	for _, test := range []struct {
		name   string
		mutate func(*PublicationResult)
	}{
		{"absence", func(r *PublicationResult) { r.ObsoleteOutputAbsent = &PublicationObsoleteOutputAbsent{} }},
		{"cover", func(r *PublicationResult) { r.CoverEmbedding = &PublicationCoverEmbeddingProjection{} }},
		{"republish", func(r *PublicationResult) {
			r.SourceRepublishOptionalResult = &PublicationSourceRepublishOptionalResult{}
		}},
		{"preserved audio", func(r *PublicationResult) { r.PreservedAudioSHA256 = strings.Repeat("a", 64) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := prepared
			test.mutate(&result)
			if err := validateUpgradeCandidateResult(input, result); err == nil {
				t.Fatal("upgrade receipt accepted unrelated evidence")
			}
		})
	}
}

func TestAudioUpgradeObservationEligibility(t *testing.T) {
	input := publicationAudioUpgradeFixture(t)
	input.AudioUpgrade.Current.AudioFacts.ChannelLayout = "stereo"
	input.AudioUpgrade.Current.AudioFacts.SampleRate = intPointer(44100)
	facts := input.AudioUpgrade.Current.AudioFacts
	facts.BitDepth = intPointer(24)
	facts.SampleRate = intPointer(48000)
	observation := PublicationStageObservation{
		ActualAudio:    mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: facts}),
		ActualMetadata: mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: input.DesiredTags}),
		ActualAssets:   mustPublicationJSON(input.AudioUpgrade.Current.Assets),
	}
	if !audioUpgradeObservationEligible(input, observation) {
		t.Fatal("strictly improved and preserved observation rejected")
	}
	for _, test := range []struct {
		name   string
		mutate func(*PublicationStageObservation)
	}{
		{"tags", func(o *PublicationStageObservation) {
			o.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: map[string][]string{"title": {"other"}}})
		}},
		{"assets", func(o *PublicationStageObservation) {
			o.ActualAssets = mustPublicationJSON(PublicationAssetOutcomes{Version: 1})
		}},
		{"equal quality", func(o *PublicationStageObservation) {
			o.ActualAudio = mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: input.AudioUpgrade.Current.AudioFacts})
		}},
		{"invalid audio", func(o *PublicationStageObservation) { o.ActualAudio = json.RawMessage(`{}`) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := observation
			test.mutate(&changed)
			if audioUpgradeObservationEligible(input, changed) {
				t.Fatal("ineligible observation accepted")
			}
		})
	}
}
