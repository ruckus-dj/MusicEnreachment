package persistence

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func validPreparedCandidateForTest() PublicationPreparedCandidate {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	size := int64(10)
	mtime := int64(20)
	return PublicationPreparedCandidate{
		DirectoryName: uuid.NewString(),
		FileName:      "candidate.m4a",
		OutputIdentity: PublicationDirectoryIdentity{
			Platform: "unix", Volume: "volume", FileID: "output",
		},
		DirectoryIdentity: PublicationDirectoryIdentity{
			Platform: "unix", Volume: "volume", FileID: "directory",
		},
		FileIdentity: PublicationDirectoryIdentity{
			Platform: "unix", Volume: "volume", FileID: "file",
		},
		InputsDigest: digest,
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
	candidate := validPreparedCandidateForTest()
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
		{name: "missing output identity", mutate: func(c *PublicationPreparedCandidate) { c.OutputIdentity.FileID = "" }},
		{name: "missing directory identity", mutate: func(c *PublicationPreparedCandidate) { c.DirectoryIdentity.Platform = "" }},
		{name: "missing file identity", mutate: func(c *PublicationPreparedCandidate) { c.FileIdentity.FileID = "" }},
		{name: "invalid inputs digest", mutate: func(c *PublicationPreparedCandidate) { c.InputsDigest = "short" }},
		{name: "observation without payload digest", mutate: func(c *PublicationPreparedCandidate) { c.Result.Observation.PayloadSHA256 = "" }},
		{name: "observation without size", mutate: func(c *PublicationPreparedCandidate) { c.Result.Observation.Ownership.ExpectedSize = nil }},
		{name: "ownership mismatch", mutate: func(c *PublicationPreparedCandidate) {
			c.Result.InstalledOwnership.Identity.SHA256 = strings.Repeat("f", 64)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := validPreparedCandidateForTest()
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("invalid prepared candidate was accepted")
			}
		})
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
