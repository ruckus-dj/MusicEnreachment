package coverart

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

const testMBID = "12345678-1234-1234-1234-123456789abc"

var png = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("original"), 90)...)

func TestDownloadFrontStreamsOriginalAndReturnsDigest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/release/"+testMBID+"/front" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Accept") != "image/png, image/jpeg" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	client, _ := newClientWithEndpoint(server.Client(), server.URL)
	var got bytes.Buffer
	result, err := client.DownloadFront(context.Background(), testMBID, &got)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(png)
	if !result.Found || result.MIME != "image/png" || result.Size != int64(len(png)) || result.SHA256 != hex.EncodeToString(digest[:]) || !bytes.Equal(got.Bytes(), png) {
		t.Fatalf("result=%+v bytes match=%v", result, bytes.Equal(got.Bytes(), png))
	}
}

func TestDownloadFrontNotFound(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client, _ := newClientWithEndpoint(server.Client(), server.URL)
	result, err := client.DownloadFront(context.Background(), testMBID, io.Discard)
	if err != nil || result.Found {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

type coverArtRoundTripFunc func(*http.Request) (*http.Response, error)

func (f coverArtRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDownloadFrontOriginalIdentity(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-"
	const mirror = "https://dn710208.ca.archive.org/0/items/mbid-" + testMBID + "/mbid-" + testMBID + "-"
	cases := []struct {
		name        string
		location    string
		finalURL    string
		status      int
		cached      bool
		wantID      string
		wantReused  bool
		finalStatus int
		wantProof   bool
	}{
		{name: "canonical original", location: prefix + "456.png", wantID: "456", wantProof: true},
		{name: "verified cache skips the body", location: prefix + "456.png", cached: true, wantID: "456", wantReused: true, wantProof: true},
		{name: "canonical original missing at archive", location: prefix + "456.png", wantID: "456", finalStatus: http.StatusNotFound},
		{name: "mirror preserves the same original", location: prefix + "456.png", finalURL: mirror + "456.png", wantID: "456", wantProof: true},
		{name: "mirror redirects to a different file", location: prefix + "456.png", finalURL: mirror + "789.png", wantID: "456"},
		{name: "response MIME disagrees with original filename", location: prefix + "456.jpg", wantID: "456"},
		{name: "thumbnail is not proof", location: prefix + "456_thumb250.jpg", cached: true},
		{name: "query is not proof", location: prefix + "456.png?size=250", cached: true},
		{name: "different edition is not proof", location: strings.ReplaceAll(prefix, testMBID, "a2345678-1234-1234-1234-123456789abc") + "456.png", cached: true},
		{name: "mirror is not proof", location: strings.Replace(prefix, "archive.org", "node.archive.org", 1) + "456.png", cached: true},
		{name: "unexpected redirect status is not proof", location: prefix + "456.png", status: http.StatusFound, cached: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			originalRequests := 0
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
				if req.URL.String() == officialEndpoint+"/release/"+testMBID+"/front" {
					resp.StatusCode = tc.status
					if resp.StatusCode == 0 {
						resp.StatusCode = http.StatusTemporaryRedirect
					}
					resp.Header.Set("Location", tc.location)
					return resp, nil
				}
				originalRequests++
				if tc.finalURL != "" && req.URL.String() == tc.location {
					resp.StatusCode = http.StatusFound
					resp.Header.Set("Location", tc.finalURL)
					return resp, nil
				}
				if req.URL.String() != tc.location && req.URL.String() != tc.finalURL {
					t.Errorf("unexpected original request: %s", req.URL)
				}
				if tc.finalStatus != 0 {
					resp.StatusCode = tc.finalStatus
					return resp, nil
				}
				resp.StatusCode = http.StatusOK
				resp.Header.Set("Content-Type", "image/png")
				resp.Body = io.NopCloser(bytes.NewReader(png))
				return resp, nil
			})})
			var body bytes.Buffer
			var checkedID string
			result, err := client.DownloadFrontWithCache(t.Context(), testMBID, &body, func(_ context.Context, id, mime string) (bool, error) {
				checkedID = id
				if mime != "image/png" && mime != "image/jpeg" {
					t.Errorf("unexpected MIME proof %q", mime)
				}
				return tc.cached, nil
			})
			if checkedID != tc.wantID {
				t.Fatalf("checked cache for ID %q, want %q", checkedID, tc.wantID)
			}
			switch {
			case tc.finalStatus != 0:
				if err == nil || result.Found || body.Len() != 0 || originalRequests != 1 {
					t.Fatalf("redirected 404: result=%+v err=%v bytes=%d requests=%d", result, err, body.Len(), originalRequests)
				}
			case tc.wantReused:
				if err != nil || !result.Found || !result.Reused || result.OriginalID != tc.wantID || body.Len() != 0 || originalRequests != 0 {
					t.Fatalf("cached result=%+v err=%v bytes=%d requests=%d", result, err, body.Len(), originalRequests)
				}
			default:
				wantRequests := 1
				if tc.finalURL != "" {
					wantRequests++
				}
				if err != nil || !result.Found || result.Reused || (result.OriginalID != "") != tc.wantProof ||
					(result.OriginalID != "" && result.OriginalID != tc.wantID) || !bytes.Equal(body.Bytes(), png) || originalRequests != wantRequests {
					t.Fatalf("downloaded result=%+v err=%v bytes=%d requests=%d", result, err, body.Len(), originalRequests)
				}
			}
		})
	}
}

func TestDownloadFrontCacheLookupSharesRequestDeadline(t *testing.T) {
	redirect := "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	httpClient := &http.Client{Timeout: 200 * time.Millisecond, Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "coverartarchive.org" {
			t.Errorf("unexpected original request: %s", req.URL)
		}
		return &http.Response{
			Request: req, StatusCode: http.StatusTemporaryRedirect, Body: http.NoBody,
			Header: http.Header{"Location": {redirect}},
		}, nil
	})}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	client := NewClient(httpClient)
	checked := false
	result, err := client.DownloadFrontWithCache(ctx, testMBID, io.Discard, func(cacheCtx context.Context, _, _ string) (bool, error) {
		checked = true
		deadline, ok := cacheCtx.Deadline()
		if !ok || time.Until(deadline) > httpClient.Timeout {
			t.Fatal("cache lookup did not inherit the HTTP budget")
		}
		<-cacheCtx.Done()
		return false, cacheCtx.Err()
	})
	if !checked || result.Found || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("checked=%v result=%+v err=%v", checked, result, err)
	}
}

func TestDownloadImageRecordsOnlyItsOwnCanonicalOriginal(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-"
	for _, tc := range []struct {
		name, target, wantID string
	}{
		{name: "matching ID", target: prefix + testImageID + ".png", wantID: testImageID},
		{name: "different ID", target: prefix + "789.png"},
		{name: "direct body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
				if tc.target != "" && req.URL.Host == "coverartarchive.org" {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", tc.target)
				} else {
					resp.StatusCode = http.StatusOK
					resp.Header.Set("Content-Type", "image/png")
					resp.Body = io.NopCloser(bytes.NewReader(png))
				}
				return resp, nil
			})})
			result, err := client.DownloadImage(t.Context(), testMBID, testImageID, io.Discard)
			if err != nil || !result.Found || result.OriginalID != tc.wantID {
				t.Fatalf("result=%+v err=%v, want proven ID %q", result, err, tc.wantID)
			}
		})
	}
}

func TestDownloadFrontResumesVerifiedPrefix(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	node := "https://dn710208.ca.archive.org/0/items/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	split := 700
	if split <= 512 || split >= len(png) {
		t.Fatalf("invalid split %d for %d-byte fixture", split, len(png))
	}
	var requests int
	var nodeRequests int
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
		switch {
		case req.URL.String() == officialEndpoint+"/release/"+testMBID+"/front":
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", prefix)
		case req.URL.String() == prefix:
			requests++
			if requests == 1 {
				response.StatusCode = http.StatusOK
				response.Header.Set("Content-Type", "image/png")
				response.Header.Set("ETag", `"resume-1"`)
				response.ContentLength = int64(len(png))
				response.Body = &interruptedBody{reader: bytes.NewReader(png[:split]), err: io.ErrUnexpectedEOF}
				return response, nil
			}
			if got := req.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("Accept-Encoding = %q, want identity", got)
			}
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", node)
		case req.URL.String() == node:
			nodeRequests++
			if got := req.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("node Accept-Encoding = %q, want identity", got)
			}
			if got := req.Header.Get("Range"); got != "bytes=700-" {
				t.Errorf("Range = %q, want bytes=700-", got)
			}
			if got := req.Header.Get("If-Range"); got != `"resume-1"` {
				t.Errorf("If-Range = %q", got)
			}
			response.StatusCode = http.StatusPartialContent
			response.Header.Set("Content-Type", "image/png")
			response.Header.Set("ETag", `"resume-1"`)
			response.Header.Set("Content-Range", "bytes 700-727/728")
			response.ContentLength = int64(len(png) - split)
			response.Body = io.NopCloser(bytes.NewReader(png[split:]))
		default:
			t.Fatalf("unexpected request: %s", req.URL)
		}
		return response, nil
	})})

	var first bytes.Buffer
	firstResult, err := client.DownloadFront(t.Context(), testMBID, &first)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("interrupted download err = %v", err)
	}
	if firstResult.Found || firstResult.OriginalID != "456" || firstResult.ETag != `"resume-1"` ||
		firstResult.Total != int64(len(png)) || !bytes.Equal(first.Bytes(), png[:split]) {
		t.Fatalf("interrupted result = %+v, bytes=%d", firstResult, first.Len())
	}

	var resumed bytes.Buffer
	resumedResult, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &resumed, Options{
		Resume: ResumeHooks{Load: func(_ context.Context, imageID, mime string) (Resume, bool, error) {
			if imageID != "456" || mime != "image/png" {
				t.Fatalf("resume load = %q, %q", imageID, mime)
			}
			return savedTestResume(imageID, mime, "loaded", split), true, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(png)
	if !resumedResult.Found || resumedResult.Size != int64(len(png)) ||
		resumedResult.SHA256 != hex.EncodeToString(digest[:]) || !bytes.Equal(resumed.Bytes(), png) ||
		resumedResult.Witness != (ResumeWitness{ImageID: "456", MIME: "image/png", Generation: "loaded"}) {
		t.Fatalf("resumed result = %+v, bytes=%d", resumedResult, resumed.Len())
	}
	if nodeRequests != 1 {
		t.Fatalf("storage-node requests = %d, want 1", nodeRequests)
	}
}

func TestDownloadFrontRejectsMalformedResumeAndFallsBack(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	for _, tc := range []struct {
		name   string
		mutate func(*http.Response)
	}{
		{name: "wrong start", mutate: func(response *http.Response) {
			response.Header.Set("Content-Range", "bytes 699-727/728")
		}},
		{name: "wrong total", mutate: func(response *http.Response) {
			response.Header.Set("Content-Range", "bytes 700-727/729")
		}},
		{name: "weak ETag", mutate: func(response *http.Response) {
			response.Header.Set("ETag", `W/"resume-1"`)
		}},
		{name: "hostile content length", mutate: func(response *http.Response) {
			response.ContentLength = 99
		}},
		{name: "oversized total", mutate: func(response *http.Response) {
			response.Header.Set("Content-Range", "bytes 700-67108864/67108865")
		}},
		{name: "missing range", mutate: func(response *http.Response) {
			response.Header.Del("Content-Range")
		}},
		{name: "multiple ranges", mutate: func(response *http.Response) {
			response.Header.Add("Content-Range", "bytes 700-727/728")
		}},
		{name: "multiple validators", mutate: func(response *http.Response) {
			response.Header.Add("ETag", `"other"`)
		}},
		{name: "MIME mismatch", mutate: func(response *http.Response) {
			response.Header.Set("Content-Type", "image/jpeg")
		}},
		{name: "wrong encoding", mutate: func(response *http.Response) {
			response.Header.Set("Content-Encoding", "gzip")
		}},
		{name: "decoded encoding", mutate: func(response *http.Response) {
			response.Uncompressed = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotRange, gotIfRange string
			request := 0
			var log originalRequestLog
			var rangeClaim *originalRequestToken
			loaded := savedTestResume("456", "image/png", "loaded", 700)
			restored := savedTestResume("456", "image/png", "restored", 704)
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				response := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
				switch {
				case req.URL.String() == officialEndpoint+"/release/"+testMBID+"/front":
					response.StatusCode = http.StatusTemporaryRedirect
					response.Header.Set("Location", prefix)
				case req.URL.String() == prefix:
					request++
					if request == 1 {
						rangeClaim = log.last
						gotRange, gotIfRange = req.Header.Get("Range"), req.Header.Get("If-Range")
						response.StatusCode = http.StatusPartialContent
						response.Header.Set("Content-Type", "image/png")
						response.Header.Set("ETag", `"resume-1"`)
						response.Header.Set("Content-Range", "bytes 700-727/728")
						response.ContentLength = int64(len(png) - 700)
						response.Body = io.NopCloser(bytes.NewReader(png[700:]))
						tc.mutate(response)
						return response, nil
					}
					if request != 2 || req.Header.Get("Range") != "" || req.Header.Get("If-Range") != "" ||
						log.invalidated != loaded.Witness || log.invalidatedBy != rangeClaim {
						t.Fatalf("unsafe fallback: request=%d headers=%v settlement=%+v", request, req.Header, log.invalidated)
					}
					response.StatusCode = http.StatusOK
					response.Header.Set("Content-Type", "image/png")
					response.Header.Set("ETag", `"resume-1"`)
					response.ContentLength = int64(len(png))
					response.Body = io.NopCloser(bytes.NewReader(png))
				default:
					t.Fatalf("unexpected request: %s", req.URL)
				}
				return response, nil
			})})
			var body bytes.Buffer
			result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &body, Options{
				ReserveOriginal: log.reserve,
				Resume: ResumeHooks{
					Load: func(context.Context, string, string) (Resume, bool, error) {
						if request == 1 {
							return restored, true, nil
						}
						return loaded, true, nil
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if gotRange != "bytes=700-" || gotIfRange != `"resume-1"` || request != 2 {
				t.Fatalf("range=%q if-range=%q requests=%d", gotRange, gotIfRange, request)
			}
			if !result.Found || !bytes.Equal(body.Bytes(), png) || result.Witness != restored.Witness ||
				result.OriginalRequest != log.last || result.InvalidateResume {
				t.Fatalf("fallback result = %+v, bytes=%d", result, body.Len())
			}
		})
	}
}

func savedTestResume(id, mime, generation string, split int) Resume {
	return Resume{
		ImageID: id, MIME: mime, ETag: `"resume-1"`, Total: int64(len(png)), Data: png[:split],
		Witness: ResumeWitness{ImageID: id, MIME: mime, Generation: generation},
	}
}

func TestDownloadFrontLosesWitnessWhenRedirectBreaksProof(t *testing.T) {
	const alternate = budgetMirror + "789.png"
	var log originalRequestLog
	loads := 0
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case officialEndpoint + "/release/" + testMBID + "/front":
			return budgetResponse(req, http.StatusTemporaryRedirect, budgetCanonical), nil
		case budgetCanonical:
			if req.Header.Get("Range") != "bytes=700-" {
				t.Fatalf("canonical request headers = %v", req.Header)
			}
			return budgetResponse(req, http.StatusFound, alternate), nil
		case alternate:
			if req.Header.Get("Range") != "" || req.Header.Get("If-Range") != "" {
				t.Fatalf("unproven mirror request headers = %v", req.Header)
			}
			return budgetResponse(req, http.StatusRequestedRangeNotSatisfiable, ""), nil
		default:
			t.Fatalf("unexpected request %s", req.URL)
			return nil, nil
		}
	})})
	var dst bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &dst, Options{
		ReserveOriginal: log.reserve,
		Resume: ResumeHooks{Load: func(_ context.Context, id, mime string) (Resume, bool, error) {
			loads++
			return savedTestResume(id, mime, "loaded", 700), true, nil
		}},
	})
	if err == nil || result.Witness != (ResumeWitness{}) || result.InvalidateResume || result.OriginalID != "" ||
		result.OriginalRequest != log.last || log.last.id != "" || log.invalidatedBy != nil || loads != 1 || dst.Len() != 0 {
		t.Fatalf("result=%+v err=%v events=%v loads=%d bytes=%d", result, err, log.events, loads, dst.Len())
	}
}

func TestDownloadFrontInvalidPrefixReportsTerminalWitness(t *testing.T) {
	var log originalRequestLog
	loaded := savedTestResume("456", "image/png", "loaded", 700)
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "coverartarchive.org" {
			return budgetResponse(req, http.StatusTemporaryRedirect, budgetCanonical), nil
		}
		resp := budgetResponse(req, http.StatusOK, "")
		resp.Header.Set("ETag", loaded.ETag)
		resp.ContentLength = loaded.Total
		resp.Body = io.NopCloser(bytes.NewReader(make([]byte, loaded.Total)))
		return resp, nil
	})})
	var dst bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &dst, Options{
		ReserveOriginal: log.reserve,
		Resume: ResumeHooks{Load: func(context.Context, string, string) (Resume, bool, error) {
			return loaded, true, nil
		}},
	})
	if !errors.Is(err, errInvalidImagePrefix) || result.Found || result.Witness != loaded.Witness ||
		!result.InvalidateResume || result.OriginalRequest != log.last || dst.Len() != 0 {
		t.Fatalf("result=%+v err=%v bytes=%d", result, err, dst.Len())
	}
}

func TestDownloadFrontReplacesPrefixWithCompleteResponse(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	replacement := append(append([]byte(nil), png...), []byte("replacement")...)
	request := 0
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
		switch {
		case req.URL.String() == officialEndpoint+"/release/"+testMBID+"/front":
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", prefix)
		case req.URL.String() == prefix:
			request++
			if request == 1 {
				response.StatusCode = http.StatusOK
				response.Header.Set("Content-Type", "image/png")
				response.Header.Set("ETag", `"replacement-1"`)
				response.ContentLength = int64(len(replacement))
				response.Body = io.NopCloser(bytes.NewReader(replacement))
				return response, nil
			}
			t.Fatalf("unexpected second request: %s", req.URL)
		default:
			t.Fatalf("unexpected request: %s", req.URL)
		}
		return response, nil
	})})
	var body bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &body, Options{
		Resume: ResumeHooks{
			Load: func(_ context.Context, imageID, mime string) (Resume, bool, error) {
				return savedTestResume(imageID, mime, "loaded", 700), true, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.InvalidateResume || result.Witness != (ResumeWitness{ImageID: "456", MIME: "image/png", Generation: "loaded"}) {
		t.Fatal("superseded prefix was not marked for exact invalidation")
	}
	if !result.Found || result.Size != int64(len(replacement)) || !bytes.Equal(body.Bytes(), replacement) {
		t.Fatalf("replacement result = %+v, bytes=%d", result, body.Len())
	}
}

func TestDownloadFrontKeepsPrefixForSameCompleteRepresentation(t *testing.T) {
	const prefix = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
		switch {
		case req.URL.String() == officialEndpoint+"/release/"+testMBID+"/front":
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", prefix)
		case req.URL.String() == prefix:
			response.StatusCode = http.StatusOK
			response.Header.Set("Content-Type", "image/png")
			response.Header.Set("ETag", `"resume-1"`)
			response.ContentLength = int64(len(png))
			response.Body = &interruptedBody{reader: bytes.NewReader(png[:700]), err: io.ErrUnexpectedEOF}
		default:
			t.Fatalf("unexpected request: %s", req.URL)
		}
		return response, nil
	})})
	var body bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &body, Options{
		Resume: ResumeHooks{
			Load: func(_ context.Context, imageID, mime string) (Resume, bool, error) {
				return savedTestResume(imageID, mime, "loaded", 700), true, nil
			},
		},
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("same-representation interruption err = %v", err)
	}
	if result.InvalidateResume || result.Witness != (ResumeWitness{ImageID: "456", MIME: "image/png", Generation: "loaded"}) {
		t.Fatal("same validator and length did not retain the loaded witness")
	}
	if result.Found || result.Size != 700 || result.Total != int64(len(png)) || result.ETag != `"resume-1"` ||
		!bytes.Equal(body.Bytes(), png[:700]) {
		t.Fatalf("same-representation result = %+v, bytes=%d", result, body.Len())
	}
}

type interruptedBody struct {
	reader *bytes.Reader
	err    error
}

func (body *interruptedBody) Read(data []byte) (int, error) {
	count, err := body.reader.Read(data)
	if errors.Is(err, io.EOF) {
		return count, body.err
	}
	return count, err
}

func (body *interruptedBody) Close() error { return nil }

// Characterizes an interrupted 206 separately from interruption of the initial
// 200: the caller receives the old verified prefix plus newly read bytes, but
// no completed image.
func TestDownloadFrontInterruptedPartialResponse(t *testing.T) {
	const original = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
	const split = 600
	const next = 650
	requests := 0
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
		switch req.URL.String() {
		case officialEndpoint + "/release/" + testMBID + "/front":
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", original)
		case original:
			requests++
			if req.Header.Get("Range") != "bytes=600-" || req.Header.Get("If-Range") != `"resume-1"` {
				t.Fatalf("resume headers: %v", req.Header)
			}
			response.StatusCode = http.StatusPartialContent
			response.Header.Set("Content-Type", "image/png")
			response.Header.Set("ETag", `"resume-1"`)
			response.Header.Set("Content-Range", "bytes 600-727/728")
			response.ContentLength = int64(len(png) - split)
			response.Body = &interruptedBody{reader: bytes.NewReader(png[split:next]), err: context.DeadlineExceeded}
		default:
			t.Fatalf("unexpected request: %s", req.URL)
		}
		return response, nil
	})})
	var output bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &output, Options{
		Resume: ResumeHooks{Load: func(_ context.Context, imageID, mime string) (Resume, bool, error) {
			return savedTestResume(imageID, mime, "loaded", split), true, nil
		}},
	})
	if !errors.Is(err, context.DeadlineExceeded) || result.Found || result.OriginalID != "456" ||
		result.ETag != `"resume-1"` || result.Total != int64(len(png)) ||
		!bytes.Equal(output.Bytes(), png[:next]) || requests != 1 || result.InvalidateResume ||
		result.Witness != (ResumeWitness{ImageID: "456", MIME: "image/png", Generation: "loaded"}) {
		t.Fatalf("result=%+v err=%v bytes=%d requests=%d", result, err, output.Len(), requests)
	}
	facts := deliverydiagnostic.FactsOf(err)
	if facts.HTTPStatus != http.StatusPartialContent || facts.Reason != "http_deadline" ||
		facts.Action != deliverydiagnostic.ActionReadCoverBody || facts.Role != deliverydiagnostic.RoleCoverOriginal ||
		facts.DurationMS == nil || facts.DurationBasis != deliverydiagnostic.DurationBasisResponseBody {
		t.Fatalf("interrupted body diagnostic = %+v", facts)
	}
}

func TestDownloadFrontOverlongPartialCannotFallBackAfterWriting(t *testing.T) {
	var log originalRequestLog
	loaded := savedTestResume("456", "image/png", "loaded", 700)
	requests := 0
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host == "coverartarchive.org" {
			return budgetResponse(req, http.StatusTemporaryRedirect, budgetCanonical), nil
		}
		resp := budgetResponse(req, http.StatusPartialContent, "")
		resp.Header.Set("Content-Type", loaded.MIME)
		resp.Header.Set("ETag", loaded.ETag)
		resp.Header.Set("Content-Range", "bytes 700-727/728")
		resp.ContentLength = -1
		resp.Body = io.NopCloser(bytes.NewReader(append(append([]byte(nil), png[700:]...), '!')))
		return resp, nil
	})})
	var dst bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &dst, Options{
		ReserveOriginal: log.reserve,
		Resume: ResumeHooks{Load: func(context.Context, string, string) (Resume, bool, error) {
			return loaded, true, nil
		}},
	})
	if err == nil || result.Found || !result.InvalidateResume || result.Witness != loaded.Witness ||
		result.OriginalRequest != log.last || !bytes.Equal(dst.Bytes(), png) || requests != 2 || log.invalidatedBy != nil {
		t.Fatalf("result=%+v err=%v bytes=%d requests=%d events=%v", result, err, dst.Len(), requests, log.events)
	}
}

type rejectingCoverWriter struct{ err error }

func (w rejectingCoverWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCoverBodyWriteFailureIsNotClassifiedAsNetworkRead(t *testing.T) {
	t.Parallel()

	cause := errors.New("injected destination write failure")
	n, err := copyTo(t.Context(), rejectingCoverWriter{err: cause}, io.Discard, nil, bytes.NewReader(png), http.StatusPartialContent)
	if n != 0 || !errors.Is(err, cause) {
		t.Fatalf("copied %d bytes, error %v", n, err)
	}
	facts := deliverydiagnostic.FactsOf(err)
	if facts.HTTPStatus != http.StatusPartialContent || facts.Action != deliverydiagnostic.ActionWriteCoverBody || facts.Reason != "" {
		t.Fatalf("destination writer diagnostic = %+v", facts)
	}
}

func TestDownloadFrontRejectsIncompleteHTTPBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "during sniff", body: png[:16]},
		{name: "after sniff", body: png},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Content-Length", "2000")
				_, _ = w.Write(tc.body)
			}))
			defer server.Close()
			client, _ := newClientWithEndpoint(server.Client(), server.URL)
			result, err := client.DownloadFront(t.Context(), testMBID, io.Discard)
			if result.Found || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestDownloadFrontTimeoutAfterStartingBodyIsTemporary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png[:16])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	httpClient := server.Client()
	httpClient.Timeout = 200 * time.Millisecond
	client, _ := newClientWithEndpoint(httpClient, server.URL)
	result, err := client.DownloadFront(t.Context(), testMBID, io.Discard)
	if result.Found || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestDownloadFrontRedirectBackToExactURLIsNotAbsence(t *testing.T) {
	path := "/release/" + testMBID + "/front"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/mirror":
			http.Redirect(w, r, path, http.StatusTemporaryRedirect)
		case strings.HasSuffix(r.Referer(), "/mirror"):
			http.NotFound(w, r)
		default:
			http.Redirect(w, r, "/mirror", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	client, _ := newClientWithEndpoint(server.Client(), server.URL)
	if result, err := client.DownloadFront(t.Context(), testMBID, io.Discard); result.Found || err == nil || !strings.Contains(err.Error(), "not found after redirect") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestDownloadFrontRedirectAllowAndReject(t *testing.T) {
	var start *httptest.Server
	start = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/image" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
			return
		}
		http.Redirect(w, r, start.URL+"/image", http.StatusFound)
	}))
	defer start.Close()
	client, _ := newClientWithEndpoint(start.Client(), start.URL)
	if result, err := client.DownloadFront(context.Background(), testMBID, io.Discard); err != nil || !result.Found {
		t.Fatalf("allowed redirect: result=%+v err=%v", result, err)
	}
	blocked := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/image", http.StatusFound)
	}))
	defer blocked.Close()
	client, _ = newClientWithEndpoint(blocked.Client(), blocked.URL)
	if _, err := client.DownloadFront(context.Background(), testMBID, io.Discard); err == nil || !strings.Contains(err.Error(), "request failed") {
		t.Fatalf("rejected redirect error = %v", err)
	}
}

func TestDownloadNotFoundAfterRedirectIsTemporary(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cdn/") {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, server.URL+"/cdn"+r.URL.Path, http.StatusFound)
	}))
	defer server.Close()
	client, err := newClientWithEndpoint(server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := client.DownloadFront(context.Background(), testMBID, io.Discard); err == nil || result.Found {
		t.Fatalf("front: result=%+v err=%v", result, err)
	}
	if result, err := client.DownloadImage(context.Background(), testMBID, testImageID, io.Discard); err == nil || result.Found {
		t.Fatalf("image: result=%+v err=%v", result, err)
	}
}

func TestDownloadFrontRejectsProtocolDowngrade(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("downgrade target was requested") }))
	defer plain.Close()
	start := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, plain.URL, http.StatusFound) }))
	defer start.Close()
	client, _ := newClientWithEndpoint(start.Client(), start.URL)
	if _, err := client.DownloadFront(context.Background(), testMBID, io.Discard); err == nil {
		t.Fatal("expected downgrade rejection")
	}
}

func TestDownloadFrontRejectsContentTypesAndBadImage(t *testing.T) {
	for _, test := range []struct {
		mime string
		data []byte
	}{{"text/html", png}, {"image/jpeg", png}, {"image/png", []byte("not an image")}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", test.mime)
			_, _ = w.Write(test.data)
		}))
		client, _ := newClientWithEndpoint(server.Client(), server.URL)
		if _, err := client.DownloadFront(context.Background(), testMBID, io.Discard); err == nil {
			t.Errorf("accepted %s data %q", test.mime, test.data)
		}
		server.Close()
	}
}

func TestDownloadFrontInvalidIDMakesNoRequest(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer server.Close()
	client, _ := newClientWithEndpoint(server.Client(), server.URL)
	if _, err := client.DownloadFront(context.Background(), "https://example.com/", io.Discard); err == nil || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDownloadFrontReturnsWriterAndCancellationErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	client, _ := newClientWithEndpoint(server.Client(), server.URL)
	want := errors.New("disk full")
	if result, err := client.DownloadFront(context.Background(), testMBID, failingWriter{want}); !errors.Is(err, want) || result.Found {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.DownloadFront(ctx, testMBID, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error=%v", err)
	}
}

func TestAllowedRedirectRequiresHTTPSAndApprovedHosts(t *testing.T) {
	for _, raw := range []string{"https://coverartarchive.org/front", "https://images.archive.org/front", "https://archive.org/front"} {
		u, _ := http.NewRequest(http.MethodGet, raw, nil)
		if !allowedRedirect(u.URL, "") {
			t.Errorf("rejected %s", raw)
		}
	}
	for _, raw := range []string{"http://coverartarchive.org/front", "https://user@archive.org/", "https://archive.org.evil.test/", "https://evil.test/"} {
		u, _ := http.NewRequest(http.MethodGet, raw, nil)
		if allowedRedirect(u.URL, "") {
			t.Errorf("allowed %s", raw)
		}
	}
}

func TestDownloadFrontPreservesCallerRedirectRestrictions(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/image" {
			t.Error("caller-forbidden redirect target was requested")
			return
		}
		http.Redirect(w, r, server.URL+"/image", http.StatusFound)
	}))
	defer server.Close()
	caller := server.Client()
	checks := 0
	caller.CheckRedirect = func(*http.Request, []*http.Request) error {
		checks++
		return errors.New("caller disallows redirects")
	}
	client, err := newClientWithEndpoint(caller, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.DownloadFront(context.Background(), testMBID, io.Discard)
	if err == nil || result.Found || checks != 1 {
		t.Fatalf("caller redirect restriction ignored: %+v, %v, checks=%d", result, err, checks)
	}
	if err := caller.CheckRedirect(nil, nil); err == nil || checks != 2 {
		t.Fatal("shared caller redirect policy was mutated")
	}
}

func TestTestRedirectSeamAllowsOnlyExactTLSOrigin(t *testing.T) {
	for _, raw := range []string{"https://127.0.0.1:8443/image", "https://127.0.0.1:9443/image", "http://127.0.0.1:8443/image"} {
		request, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := raw == "https://127.0.0.1:8443/image"
		if got := allowedRedirect(request.URL, "127.0.0.1:8443"); got != want {
			t.Fatalf("test redirect %s = %v, want %v", raw, got, want)
		}
	}
}
