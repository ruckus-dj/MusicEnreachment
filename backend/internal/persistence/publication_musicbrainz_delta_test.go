package persistence

import "testing"

func TestPublicationMusicBrainzDeltaDigest(t *testing.T) {
	left := &PublicationMusicBrainzDelta{BeforeTags: map[string][]string{"B": {}, "A": {"old"}}}
	right := &PublicationMusicBrainzDelta{BeforeTags: map[string][]string{"A": {"old"}, "B": {}}}
	if left.Digest() == "" || left.Digest() != right.Digest() {
		t.Fatal("digest must be stable across map insertion order")
	}
	delete(right.BeforeTags, "B")
	if left.Digest() == right.Digest() {
		t.Fatal("missing and explicitly empty values must differ")
	}
	var absent *PublicationMusicBrainzDelta
	if absent.Digest() != "" {
		t.Fatal("absent evidence must not have a digest")
	}
}
