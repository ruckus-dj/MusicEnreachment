package applemusic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestClientsShareBodyConcurrency(t *testing.T) {
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return testResponse(request, http.StatusOK, "text/plain", []byte("held")), nil
	})
	first := NewClient(&http.Client{Transport: transport})
	second := NewClient(&http.Client{Transport: transport})
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://music.apple.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := first.httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, "https://music.apple.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.httpClient.Do(request); !errors.Is(err, context.Canceled) {
		t.Fatalf("second client request error = %v, want cancellation", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	request, err = http.NewRequestWithContext(context.Background(), http.MethodGet, "https://music.apple.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = second.httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

func testResponse(request *http.Request, status int, contentType string, body []byte) *http.Response {
	return &http.Response{
		Request:       request,
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {contentType}},
		Body:          ioCloser{bytes.NewReader(body)},
		ContentLength: int64(len(body)),
	}
}

func redirectResponse(request *http.Request, location string) *http.Response {
	return &http.Response{
		Request:    request,
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": {location}},
		Body:       http.NoBody,
	}
}

type ioCloser struct{ *bytes.Reader }

func (ioCloser) Close() error { return nil }

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	image := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := 0; x < width; x++ {
		for y := 0; y < height; y++ {
			image.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 0x80, A: 0xff})
		}
	}
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, image, nil); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	image := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := 0; x < width; x++ {
		for y := 0; y < height; y++ {
			image.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 0x80, A: 0xff})
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestDownloadAlbumUsesTargetStructuredTemplate(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/1478281717?uo=4"
		fetchURL  = "https://music.apple.com/us/album/1478281717"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Music115/v4/45/d3/8f/asset/cover.jpg/3000x3000bb.jpg"
	)
	data := testJPEG(t, 2, 2)
	document := readFixture(t, "album.html")
	var pageRequests, imageRequests int
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case fetchURL:
			pageRequests++
			if got := request.Header.Get("Accept"); !strings.Contains(got, "text/html") {
				t.Errorf("page Accept = %q", got)
			}
			return testResponse(request, http.StatusOK, "text/html; charset=utf-8", document), nil
		case sourceURL:
			imageRequests++
			if got := request.Header.Get("Accept"); got != "image/jpeg, image/png" {
				t.Errorf("image Accept = %q", got)
			}
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})

	covers, err := client.FindCovers(t.Context(), pageURL)
	if err != nil || len(covers) != 1 || covers[0].OriginalURL != sourceURL || imageRequests != 0 {
		t.Fatalf("listing = %+v, downloads = %d, error = %v", covers, imageRequests, err)
	}
	image, err := client.DownloadCover(t.Context(), covers[0])
	if err != nil {
		t.Fatal(err)
	}
	if pageRequests != 1 || imageRequests != 1 {
		t.Fatalf("page requests=%d image requests=%d", pageRequests, imageRequests)
	}
	if image.MIME != "image/jpeg" || image.SourceURL != sourceURL || !bytes.Equal(image.Data, data) {
		t.Fatalf("image = MIME %q source %q bytes %d", image.MIME, image.SourceURL, len(image.Data))
	}
}

func TestDownloadArtistUsesSquarePortraitTemplate(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/ru/artist/%D0%BA%D0%B8%D1%81-%D0%BA%D0%B8%D1%81/1445549139"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages211/v4/f3/ad/8d/asset/portrait_cropped.png/2048x2048cc.png"
	)
	data := testPNG(t, 2, 2)
	document := readFixture(t, "artist.html")
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case pageURL:
			return testResponse(request, http.StatusOK, "text/html", document), nil
		case sourceURL:
			return testResponse(request, http.StatusOK, "image/png", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})

	image, err := client.DownloadArtist(t.Context(), pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if image.MIME != "image/png" || image.SourceURL != sourceURL || !bytes.Equal(image.Data, data) {
		t.Fatalf("image = MIME %q source %q bytes %d", image.MIME, image.SourceURL, len(image.Data))
	}
}

func TestDownloadClampsRenditionToAdvertisedSquare(t *testing.T) {
	const (
		albumTarget  = "https://is1-ssl.mzstatic.com/image/thumb/Music115/v4/aa/asset/cover.jpg/1200x1200bb.jpg"
		artistTarget = "https://is1-ssl.mzstatic.com/image/thumb/Artist/v4/bb/asset/portrait.png/1024x1024cc.png"
	)
	cases := []struct {
		name     string
		kind     string
		id       string
		template string
		width    int
		height   int
		target   string
		mime     string
		data     []byte
		download func(*Client, string) (Image, error)
		pageURL  string
	}{
		{
			name: "album", kind: "album", id: "123", width: 1200, height: 1200,
			template: "https://is1-ssl.mzstatic.com/image/thumb/Music115/v4/aa/asset/cover.jpg/{w}x{h}bb.{f}",
			target:   albumTarget, mime: "image/jpeg", data: testJPEG(t, 2, 2),
			pageURL:  "https://music.apple.com/us/album/123",
			download: func(client *Client, page string) (Image, error) { return client.DownloadAlbum(t.Context(), page) },
		},
		{
			name: "artist", kind: "artist", id: "456", width: 1024, height: 1024,
			template: "https://is1-ssl.mzstatic.com/image/thumb/Artist/v4/bb/asset/portrait.png/{w}x{h}{c}.{f}",
			target:   artistTarget, mime: "image/png", data: testPNG(t, 2, 2),
			pageURL:  "https://music.apple.com/ru/artist/456",
			download: func(client *Client, page string) (Image, error) { return client.DownloadArtist(t.Context(), page) },
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			document := []byte(fmt.Sprintf(
				`<html><head><script type="application/json" id="serialized-server-data">`+
					`{"data":[{"data":{"sections":[{"items":[{"contentDescriptor":{"kind":%q,"identifiers":{"storeAdamID":%q}},`+
					`"artwork":{"dictionary":{"url":%q,"width":%d,"height":%d}}}]}]}}]}</script></head></html>`,
				test.kind, test.id, test.template, test.width, test.height,
			))
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				switch request.URL.String() {
				case test.pageURL:
					return testResponse(request, http.StatusOK, "text/html", document), nil
				case test.target:
					return testResponse(request, http.StatusOK, test.mime, test.data), nil
				default:
					t.Errorf("unexpected request: %s", request.URL)
					return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
				}
			})})
			image, err := test.download(client, test.pageURL)
			if err != nil {
				t.Fatal(err)
			}
			if image.MIME != test.mime || image.SourceURL != test.target {
				t.Fatalf("image = MIME %q source %q, want source %q", image.MIME, image.SourceURL, test.target)
			}
		})
	}
}

func TestDownloadFallsBackToOGImage(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Fallback/v4/aa/asset/cover.jpg/1200x630bb.jpg"
	)
	document := []byte(`<html><head>` +
		`<link rel="canonical" href="https://music.apple.com/us/album/123">` +
		`<meta property="og:image" content="https://evil.example/not-apple.jpg">` +
		`<meta property="og:image:secure_url" content="` + sourceURL + `">` +
		`<script type="application/json" id="serialized-server-data">{not json}</script>` +
		`</head></html>`)
	data := testJPEG(t, 2, 2)
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case pageURL:
			return testResponse(request, http.StatusOK, "text/html", document), nil
		case sourceURL:
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})
	image, err := client.DownloadAlbum(t.Context(), pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if image.SourceURL != sourceURL || !bytes.Equal(image.Data, data) {
		t.Fatalf("image source = %q, bytes=%d", image.SourceURL, len(image.Data))
	}
}

func TestDownloadFallbackRequiresMatchingPageIdentity(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Real/v4/aa/asset/cover.jpg/1200x630bb.jpg"
	)
	tests := []struct {
		name     string
		document string
	}{
		{
			name: "mismatched canonical",
			document: `<html><head>` +
				`<link rel="canonical" href="https://music.apple.com/us/album/999">` +
				`<meta property="og:image" content="` + sourceURL + `">` +
				`</head></html>`,
		},
		{
			name: "mismatched og url",
			document: `<html><head>` +
				`<meta property="og:url" content="https://music.apple.com/ru/album/123">` +
				`<meta property="og:image" content="` + sourceURL + `">` +
				`</head></html>`,
		},
		{
			name: "no page identity",
			document: `<html><head>` +
				`<meta property="og:image" content="` + sourceURL + `">` +
				`</head></html>`,
		},
		{
			name: "unrelated nested JSON-LD only",
			document: `<html><head>` +
				`<link rel="canonical" href="https://music.apple.com/us/album/123">` +
				`<script type="application/ld+json">{"@type":"MusicAlbum","url":"https://music.apple.com/us/album/999",` +
				`"image":"` + sourceURL + `","citation":[{"image":"` + sourceURL + `"}]}</script>` +
				`</head></html>`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			imageRequests := 0
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.URL.String() == pageURL {
					return testResponse(request, http.StatusOK, "text/html", []byte(test.document)), nil
				}
				imageRequests++
				return testResponse(request, http.StatusOK, "image/jpeg", testJPEG(t, 2, 2)), nil
			})})
			if _, err := client.DownloadAlbum(t.Context(), pageURL); err == nil {
				t.Fatal("fallback metadata with the wrong page identity was accepted")
			}
			if imageRequests != 0 {
				t.Fatalf("image requests = %d", imageRequests)
			}
		})
	}
}

func TestAlbumFallbackRejectsWideShareBanner(t *testing.T) {
	const pageURL = "https://music.apple.com/us/album/123"
	const imageURL = "https://is1-ssl.mzstatic.com/image/thumb/Music/v4/aa/asset/cover.jpg/1200x630cw.jpg"
	document := []byte(`<link rel="canonical" href="` + pageURL + `">` +
		`<meta property="og:image" content="` + imageURL + `">`)
	banner := testJPEG(t, 12, 6)
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == pageURL {
			return testResponse(request, http.StatusOK, "text/html", document), nil
		}
		return testResponse(request, http.StatusOK, "image/jpeg", banner), nil
	})})
	if _, err := client.DownloadAlbum(t.Context(), pageURL); err == nil {
		t.Fatal("accepted a wide share banner as an album cover")
	}
}

func TestDownloadFallbackUsesMatchingOGURLAndTopLevelJSONLD(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Real/v4/aa/asset/cover.jpg/1200x630bb.jpg"
	)
	document := []byte(`<html><head>` +
		`<meta property="og:url" content="https://music.apple.com/us/album/123?uo=4">` +
		`<script type="application/ld+json">{"@type":"MusicAlbum","url":"https://music.apple.com/us/album/123",` +
		`"image":"` + sourceURL + `","citation":[{"image":"https://is1-ssl.mzstatic.com/image/thumb/Other/v4/bb/other.jpg/1200x630bb.jpg"}]}</script>` +
		`</head></html>`)
	data := testJPEG(t, 2, 2)
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case pageURL:
			return testResponse(request, http.StatusOK, "text/html", document), nil
		case sourceURL:
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})
	image, err := client.DownloadAlbum(t.Context(), pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if image.SourceURL != sourceURL {
		t.Fatalf("source = %q", image.SourceURL)
	}
}

func TestDownloadIgnoresCommentedAndScriptTextMetaTags(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Real/v4/aa/asset/cover.jpg/1200x630bb.jpg"
		evilURL   = "https://evil.example/not-apple.jpg"
	)
	document := []byte(`<html><head>` +
		`<link rel="canonical" href="https://music.apple.com/us/album/123">` +
		`<!-- <meta property="og:image" content="` + evilURL + `"> -->` +
		`<script>window.fake = '<meta property="og:image" content="` + evilURL + `">';</script>` +
		`<meta property="og:image" content="` + sourceURL + `">` +
		`</head></html>`)
	data := testJPEG(t, 2, 2)
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case pageURL:
			return testResponse(request, http.StatusOK, "text/html", document), nil
		case sourceURL:
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})
	image, err := client.DownloadAlbum(t.Context(), pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if image.SourceURL != sourceURL {
		t.Fatalf("source = %q, want the real meta tag", image.SourceURL)
	}
}

func TestDownloadRejectsMissingOrInvalidArtwork(t *testing.T) {
	tests := []struct {
		name      string
		document  string
		imageURL  string
		mime      string
		data      []byte
		status    int
		length    int64
		wantError string
	}{
		{
			name:      "missing artwork",
			document:  `<html><head></head></html>`,
			wantError: "no usable artwork",
		},
		{
			name:      "non-Apple template",
			document:  structuredAlbumPage("https://evil.example/image/thumb/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			wantError: "not allowlisted",
		},
		{
			name:      "wrong content descriptor falls through without meta",
			document:  structuredAlbumPageForID("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000, "999"),
			wantError: "no usable artwork",
		},
		{
			name:     "image status",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
			mime:     "image/jpeg", status: http.StatusNotFound,
			wantError: "status 404",
		},
		{
			name:     "image content type",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
			mime:     "text/html", data: testJPEG(t, 2, 2),
			wantError: "unsupported MIME",
		},
		{
			name:     "bytes do not match MIME",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
			mime:     "image/jpeg", data: testPNG(t, 2, 2),
			wantError: "do not match",
		},
		{
			name:     "truncated image",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
			mime:     "image/jpeg", data: testJPEG(t, 2, 2)[:20],
			wantError: "valid JPEG",
		},
		{
			name:     "image exceeds advertised dimensions",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 1, 1),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/1x1bb.jpg",
			mime:     "image/jpeg", data: testJPEG(t, 2, 2),
			wantError: "advertised",
		},
		{
			name:     "oversized image content length",
			document: structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000),
			imageURL: "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
			mime:     "image/jpeg", length: maxImageBytes + 1,
			wantError: "too large",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			imageRequests := 0
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				switch request.URL.String() {
				case "https://music.apple.com/us/album/123":
					return testResponse(request, http.StatusOK, "text/html", []byte(test.document)), nil
				case test.imageURL:
					imageRequests++
					response := testResponse(request, test.status, test.mime, test.data)
					if test.status == 0 {
						response.StatusCode = http.StatusOK
					}
					if test.length != 0 {
						response.ContentLength = test.length
					}
					return response, nil
				default:
					if test.imageURL == "" {
						t.Errorf("unexpected request: %s", request.URL)
					}
					return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
				}
			})})
			_, err := client.DownloadAlbum(t.Context(), "https://music.apple.com/us/album/123")
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want %q", err, test.wantError)
			}
			if test.imageURL == "" && imageRequests != 0 {
				t.Fatalf("unexpected image requests: %d", imageRequests)
			}
		})
	}
}

func structuredAlbumPage(template string, width, height int) string {
	return structuredAlbumPageForID(template, width, height, "123")
}

func structuredAlbumPageForID(template string, width, height int, id string) string {
	return fmt.Sprintf(
		`<html><head><script type="application/json" id="serialized-server-data">`+
			`{"data":[{"data":{"sections":[{"items":[{"contentDescriptor":{"kind":"album","identifiers":{"storeAdamID":%q}},`+
			`"artwork":{"dictionary":{"url":%q,"width":%d,"height":%d}}}]}]}}]}</script></head></html>`,
		id, template, width, height,
	)
}

func TestDownloadRejectsInvalidPageURLWithoutRequest(t *testing.T) {
	called := false
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		called = true
		return testResponse(request, http.StatusOK, "text/html", nil), nil
	})})
	for _, test := range []struct {
		name string
		url  string
		run  func(context.Context, string) (Image, error)
	}{
		{"artist passed to album", "https://music.apple.com/us/artist/foo/123", client.DownloadAlbum},
		{"album passed to artist", "https://music.apple.com/us/album/foo/123", client.DownloadArtist},
		{"song", "https://music.apple.com/us/song/foo/123", client.DownloadAlbum},
		{"non-Apple host", "https://itunes.apple.com/us/album/foo/123", client.DownloadAlbum},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := test.run(t.Context(), test.url); err == nil {
				t.Fatal("invalid URL was accepted")
			}
		})
	}
	if called {
		t.Fatal("invalid page URL made an HTTP request")
	}
}

func TestDownloadPageRedirectKeepsIdentity(t *testing.T) {
	const (
		startURL = "https://music.apple.com/us/album/foo/1478281717"
		redirect = "https://music.apple.com/us/album/corrected-slug/1478281717"
		imageURL = "https://is1-ssl.mzstatic.com/image/thumb/Music115/v4/45/d3/8f/asset/cover.jpg/3000x3000bb.jpg"
	)
	data := testJPEG(t, 2, 2)
	document := readFixture(t, "album.html")
	var pageRequests int
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case startURL:
			pageRequests++
			return redirectResponse(request, redirect), nil
		case redirect:
			pageRequests++
			return testResponse(request, http.StatusOK, "text/html", document), nil
		case imageURL:
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})
	image, err := client.DownloadAlbum(t.Context(), startURL)
	if err != nil {
		t.Fatal(err)
	}
	if pageRequests != 2 || image.SourceURL != imageURL {
		t.Fatalf("page requests=%d source=%q", pageRequests, image.SourceURL)
	}
}

func TestDownloadPageRedirectRejectsChangedRoute(t *testing.T) {
	const startURL = "https://music.apple.com/us/album/foo/123"
	for _, location := range []string{
		"https://music.apple.com/us/album/foo/456",
		"https://music.apple.com/ru/album/foo/123",
		"https://music.apple.com/us/song/foo/123",
		"https://music.apple.com/us/artist/foo/123",
		"http://music.apple.com/us/album/foo/123",
		"https://evil.example/us/album/foo/123",
	} {
		t.Run(location, func(t *testing.T) {
			requests := 0
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if requests == 1 {
					return redirectResponse(request, location), nil
				}
				t.Errorf("redirect target was requested: %s", request.URL)
				return testResponse(request, http.StatusOK, "text/html", nil), nil
			})})
			if _, err := client.DownloadAlbum(t.Context(), startURL); err == nil {
				t.Fatal("changed page identity was followed")
			}
			if requests != 1 {
				t.Fatalf("requests = %d", requests)
			}
		})
	}
}

func TestDownloadImageRedirectKeepsAppleCDNPath(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg"
		movedURL  = "https://is2-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg"
	)
	document := structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000)
	data := testJPEG(t, 2, 2)
	var imageRequests int
	client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case pageURL:
			return testResponse(request, http.StatusOK, "text/html", []byte(document)), nil
		case sourceURL:
			imageRequests++
			return redirectResponse(request, movedURL), nil
		case movedURL:
			imageRequests++
			return testResponse(request, http.StatusOK, "image/jpeg", data), nil
		default:
			t.Errorf("unexpected request: %s", request.URL)
			return testResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
	})})
	image, err := client.DownloadAlbum(t.Context(), pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if imageRequests != 2 || image.SourceURL != movedURL {
		t.Fatalf("image requests=%d source=%q", imageRequests, image.SourceURL)
	}
}

func TestDownloadImageRedirectRejectsChangedIdentity(t *testing.T) {
	const (
		pageURL   = "https://music.apple.com/us/album/123"
		sourceURL = "https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg"
	)
	document := structuredAlbumPage("https://is1-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/{w}x{h}bb.{f}", 3000, 3000)
	for _, location := range []string{
		"https://is2-ssl.mzstatic.com/image/thumb/Asset/v4/aa/other.jpg/3000x3000bb.jpg",
		"https://evil.example/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
		"https://is2-ssl.mzstatic.com.evil.example/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
		"http://is2-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg",
		"https://is2-ssl.mzstatic.com/image/thumb/Asset/v4/aa/asset.jpg/3000x3000bb.jpg?token=x",
	} {
		t.Run(location, func(t *testing.T) {
			imageRequests := 0
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				switch request.URL.String() {
				case pageURL:
					return testResponse(request, http.StatusOK, "text/html", []byte(document)), nil
				case sourceURL:
					imageRequests++
					return redirectResponse(request, location), nil
				default:
					t.Errorf("redirect target was requested: %s", request.URL)
					return testResponse(request, http.StatusOK, "image/jpeg", testJPEG(t, 2, 2)), nil
				}
			})})
			if _, err := client.DownloadAlbum(t.Context(), pageURL); err == nil {
				t.Fatal("changed image identity was followed")
			}
			if imageRequests != 1 {
				t.Fatalf("image requests = %d", imageRequests)
			}
		})
	}
}

func TestDownloadRejectsOversizedAndWrongPageType(t *testing.T) {
	for _, test := range []struct {
		name        string
		contentType string
		length      int64
		body        []byte
		wantError   string
	}{
		{name: "wrong content type", contentType: "application/json", body: []byte(`{}`), wantError: "unsupported content type"},
		{name: "oversized content length", contentType: "text/html", length: maxPageBytes + 1, wantError: "too large"},
		{name: "oversized body", contentType: "text/html", body: bytes.Repeat([]byte(" "), maxPageBytes+1), wantError: "too large"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := testResponse(request, http.StatusOK, test.contentType, test.body)
				if test.length != 0 {
					response.ContentLength = test.length
				}
				return response, nil
			})})
			_, err := client.DownloadAlbum(t.Context(), "https://music.apple.com/us/album/123")
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestDownloadPreservesCallerRedirectPolicy(t *testing.T) {
	const (
		pageURL  = "https://music.apple.com/us/album/foo/123"
		redirect = "https://music.apple.com/us/album/bar/123"
	)
	caller := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == pageURL {
			return redirectResponse(request, redirect), nil
		}
		t.Errorf("redirect target was requested: %s", request.URL)
		return testResponse(request, http.StatusOK, "text/html", nil), nil
	})}
	checks := 0
	caller.CheckRedirect = func(*http.Request, []*http.Request) error {
		checks++
		return errors.New("caller disallows redirects")
	}
	client := NewClient(caller)
	if _, err := client.DownloadAlbum(t.Context(), pageURL); err == nil || checks != 1 {
		t.Fatalf("caller policy checks=%d err=%v", checks, err)
	}
	if err := caller.CheckRedirect(nil, nil); err == nil || checks != 2 {
		t.Fatal("caller redirect policy was mutated")
	}
}

func TestDownloadHonorsCancellation(t *testing.T) {
	client := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("cancelled request reached the transport")
		return nil, nil
	})})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.DownloadAlbum(ctx, "https://music.apple.com/us/album/123"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}

func TestLiveAppleMusicArtwork(t *testing.T) {
	if os.Getenv("APPLEMUSIC_LIVE_TEST") != "1" {
		t.Skip("set APPLEMUSIC_LIVE_TEST=1 to run public Apple Music live checks")
	}
	client := NewClient(&http.Client{Timeout: 30 * time.Second})
	album, err := client.DownloadAlbum(t.Context(), "https://music.apple.com/ru/album/1714857466")
	if err != nil {
		t.Fatal(err)
	}
	albumConfig, err := jpeg.DecodeConfig(bytes.NewReader(album.Data))
	if err != nil {
		t.Fatalf("live album decode: %v", err)
	}
	if album.MIME != "image/jpeg" || albumConfig.Width != 3000 || albumConfig.Height != 3000 {
		t.Fatalf("live album = %s %dx%d", album.MIME, albumConfig.Width, albumConfig.Height)
	}
	artist, err := client.DownloadArtist(t.Context(), "https://music.apple.com/ru/artist/%D0%BA%D0%B8%D1%81-%D0%BA%D0%B8%D1%81/1445549139")
	if err != nil {
		t.Fatal(err)
	}
	artistConfig, err := png.DecodeConfig(bytes.NewReader(artist.Data))
	if err != nil {
		t.Fatalf("live artist decode: %v", err)
	}
	if artist.MIME != "image/png" || artistConfig.Width != 2048 || artistConfig.Height != 2048 {
		t.Fatalf("live artist = %s %dx%d", artist.MIME, artistConfig.Width, artistConfig.Height)
	}
}

func (c *Client) DownloadAlbum(ctx context.Context, pageURL string) (Image, error) {
	covers, err := c.FindCovers(ctx, pageURL)
	if err != nil {
		return Image{}, err
	}
	if len(covers) == 0 {
		return Image{}, ErrArtworkNotFound
	}
	return c.DownloadCover(ctx, covers[0])
}

func (c *Client) DownloadArtist(ctx context.Context, pageURL string) (Image, error) {
	images, err := c.FindArtistImages(ctx, pageURL)
	if err != nil {
		return Image{}, err
	}
	if len(images) == 0 {
		return Image{}, ErrArtworkNotFound
	}
	return c.DownloadArtistImage(ctx, images[0])
}
