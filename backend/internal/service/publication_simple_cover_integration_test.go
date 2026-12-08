//go:build integration

package service

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func simpleCoverPNG(t *testing.T, pixel color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.SetRGBA(0, 0, pixel)
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func simpleCoverFLACFrames(t *testing.T, contents []byte) []byte {
	t.Helper()
	if len(contents) < 4 || string(contents[:4]) != "fLaC" {
		t.Fatal("invalid FLAC fixture")
	}
	for offset := 4; offset+4 <= len(contents); {
		last := contents[offset]&0x80 != 0
		size := int(contents[offset+1])<<16 | int(contents[offset+2])<<8 | int(contents[offset+3])
		offset += 4 + size
		if offset > len(contents) {
			t.Fatal("truncated FLAC metadata")
		}
		if last {
			return contents[offset:]
		}
	}
	t.Fatal("missing FLAC metadata terminator")
	return nil
}
