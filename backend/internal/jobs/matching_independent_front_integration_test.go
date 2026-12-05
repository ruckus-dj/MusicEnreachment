//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func independentFrontArchive(t *testing.T, mbid string) (*coverart.Client, []byte, *bool, *int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(3, 5, color.RGBA{R: 220, G: 40, B: 90, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	front := encoded.Bytes()
	unavailable, requests := true, 0
	client := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		status, contentType := http.StatusOK, "image/png"
		var data []byte
		header := make(http.Header)
		base := "/release/" + mbid
		switch {
		case unavailable:
			status = http.StatusServiceUnavailable
		case request.URL.Host == "coverartarchive.org" && request.URL.Path == base:
			contentType = "application/json"
			data = []byte(`{"images":[{"id":1001,"front":true,"types":["Front"]}]}`)
		case request.URL.Host == "coverartarchive.org" && (request.URL.Path == base+"/front" || request.URL.Path == base+"/1001"):
			status = http.StatusTemporaryRedirect
			header.Set("Location", fmt.Sprintf("https://archive.org/download/mbid-%s/mbid-%s-1001.png", mbid, mbid))
		case request.URL.Host == "archive.org" && request.URL.Path == fmt.Sprintf("/download/mbid-%s/mbid-%s-1001.png", mbid, mbid):
			data = front
		default:
			t.Errorf("unexpected cover request %s", request.URL)
			status = http.StatusNotFound
		}
		header.Set("Content-Type", contentType)
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: request}, nil
	})})
	return client, front, &unavailable, &requests
}

func assertIndependentFront(t *testing.T, ctx context.Context, library *persistence.LibraryRepository, releaseID uuid.UUID, mbid string, expected []byte) {
	t.Helper()
	front, err := library.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !front.Found || !bytes.Equal(front.Data, expected) {
		t.Fatalf("exact edition front: %+v err=%v", front, err)
	}
	selected, err := library.ReadReleaseCover(ctx, releaseID)
	if err != nil || selected.SelectedGeneration == nil || !bytes.Equal(selected.SelectedBytes, expected) {
		t.Fatalf("exact edition selected cover: %+v err=%v", selected, err)
	}
	digest := sha256.Sum256(expected)
	derivative, err := library.ReadPublicationCoverDerivative(ctx, digest[:], true)
	if err != nil || derivative.State != persistence.PublicationCoverDerivativeReady {
		t.Fatalf("exact front derivative: %+v err=%v", derivative, err)
	}
	if _, err := png.Decode(bytes.NewReader(derivative.Bytes)); err != nil {
		t.Fatalf("decode exact front derivative: %v", err)
	}
}
