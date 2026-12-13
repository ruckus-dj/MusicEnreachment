package metadata

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseFLACPictureBoundsAndDigest(t *testing.T) {
	b := make([]byte, 0)
	append32 := func(v uint32) { var raw [4]byte; binary.BigEndian.PutUint32(raw[:], v); b = append(b, raw[:]...) }
	append32(3) // front cover
	append32(10)
	b = append(b, "image/jpeg"...)
	append32(4)
	b = append(b, "test"...)
	for range 4 {
		append32(1)
	}
	append32(3)
	b = append(b, 1, 2, 3)
	got, err := parseFLACPicture(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.typ != 3 || got.mime != "image/jpeg" || got.description != "test" {
		t.Fatalf("picture = %#v", got)
	}
	for _, malformed := range [][]byte{nil, b[:len(b)-1], append(append([]byte(nil), b...), 0)} {
		if _, err := parseFLACPicture(malformed); err == nil {
			t.Fatalf("accepted malformed picture %x", malformed)
		}
	}
	for _, typ := range []uint32{0, 20, 127} {
		candidate := append([]byte(nil), b...)
		binary.BigEndian.PutUint32(candidate[:4], typ)
		if _, err := parseFLACPicture(candidate); err == nil {
			t.Errorf("accepted picture type %d", typ)
		}
	}
	linked := append([]byte(nil), b...)
	binary.BigEndian.PutUint32(linked[4:8], 3)
	copy(linked[8:11], "-->")
	if _, err := parseFLACPicture(linked); err == nil {
		t.Fatal("accepted linked-image MIME")
	}
}

func TestParseVorbisCommentsCaseInsensitiveIncludingEmpty(t *testing.T) {
	for _, value := range []string{"METADATA_BLOCK_PICTURE", "CoverArt", "coverartmime"} {
		found, err := parseVorbisComments(vorbisComment(value, ""))
		if err != nil || !found {
			t.Errorf("artwork comment %q: found=%t err=%v", value, found, err)
		}
	}
	found, err := parseVorbisComments(vorbisComment("TITLE", "ordinary coverart metadata_block_picture"))
	if err != nil || found {
		t.Fatalf("ordinary comment classified as artwork: found=%t err=%v", found, err)
	}
	for name, malformed := range map[string][]byte{
		"length":       {1, 0},
		"invalid utf8": vorbisComment("TITLE", string([]byte{0xff})),
		"empty key":    vorbisComment("", "coverart"),
	} {
		if found, err := parseVorbisComments(malformed); err == nil || found {
			t.Errorf("accepted malformed %s: found=%t err=%v", name, found, err)
		}
	}
}

func TestSnapshotRejectsMissingLastMetadataBlock(t *testing.T) {
	data := append([]byte("fLaC"), 0x00, 0x00, 0x00, 34)
	data = append(data, make([]byte, 34)...)
	path := writeMetadataFixture(t, ".flac", data)
	if _, err := SnapshotFlacArtwork(t.Context(), path); err == nil || !strings.Contains(err.Error(), "read FLAC metadata header") {
		t.Fatalf("snapshot of stream missing its final metadata block: %v", err)
	}
}

func TestSnapshotFlacArtworkRejectsLinks(t *testing.T) {
	fixture := mustReadFile(t, filepath.Join("testdata", "eg.flac"))
	path := writeMetadataFixture(t, ".flac", fixture)
	for _, test := range []struct {
		name   string
		target string
		suffix string
	}{
		{name: "file", target: path},
		{name: "parent", target: filepath.Dir(path), suffix: filepath.Base(path)},
	} {
		t.Run(test.name, func(t *testing.T) {
			link := filepath.Join(filepath.Dir(path), test.name+".link")
			if err := os.Symlink(test.target, link); err != nil {
				t.Skip(err)
			}
			if _, err := SnapshotFlacArtwork(t.Context(), filepath.Join(link, test.suffix)); err == nil {
				t.Fatal("snapshot followed a symlink")
			}
		})
	}
}

func TestFLACMetadataBudgetCountsEveryHeader(t *testing.T) {
	var budget uint64
	for range maxFLACMetadataBytes / 4 {
		var ok bool
		budget, ok = addFLACMetadataBudget(budget, 0)
		if !ok {
			t.Fatal("zero-length metadata header unexpectedly exceeded budget")
		}
	}
	if _, ok := addFLACMetadataBudget(budget, 0); ok {
		t.Fatal("accepted metadata header beyond the byte budget")
	}
}

func TestSnapshotRejectsReservedBlockType127(t *testing.T) {
	data := append([]byte("fLaC"), 0x00, 0x00, 0x00, 34)
	data = append(data, make([]byte, 34)...)
	data = append(data, 0xff, 0, 0, 0)
	path := writeMetadataFixture(t, ".flac", data)
	if _, err := SnapshotFlacArtwork(t.Context(), path); err == nil || !strings.Contains(err.Error(), "reserved FLAC metadata block type") {
		t.Fatalf("snapshot of stream with reserved metadata block type 127: %v", err)
	}
}

func vorbisComment(key, value string) []byte {
	var out []byte
	appendString := func(s string) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		out = append(out, n[:]...)
		out = append(out, s...)
	}
	appendString("test vendor")
	var count [4]byte
	binary.LittleEndian.PutUint32(count[:], 1)
	out = append(out, count[:]...)
	appendString(key + "=" + value)
	return out
}

func TestWriteFlacTagsPreservingArtworkRejectsZeroSnapshot(t *testing.T) {
	if _, err := WriteFlacTagsPreservingArtwork(t.Context(), "some.flac", nil, FlacArtworkSnapshot{}); err == nil {
		t.Fatal("zero snapshot accepted")
	}
	if _, err := writeFlacTagsPreservingArtwork(t.Context(), "some.flac", nil, FlacArtworkSnapshot{}, nil, nil); err == nil {
		t.Fatal("zero snapshot accepted by metadata-only writer")
	}
}

func TestEqualTagsExceptLyricsIsOtherwiseExact(t *testing.T) {
	expected := map[string][]string{"TITLE": {"title"}, "LYRICS": {"requested"}}
	if !equalTagsExceptLyrics(map[string][]string{"TITLE": {"title"}, "LYRICS": {"omitted"}}, expected) {
		t.Fatal("optional LYRICS mismatch was rejected")
	}
	for _, actual := range []map[string][]string{
		{"TITLE": {"different"}},
		{"TITLE": {"title"}, "ARTIST": {"unexpected"}},
		{},
	} {
		if equalTagsExceptLyrics(actual, expected) {
			t.Errorf("accepted non-LYRICS mismatch: %#v", actual)
		}
	}
}
