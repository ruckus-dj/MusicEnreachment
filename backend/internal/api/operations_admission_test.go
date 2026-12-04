package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
)

func TestOperationReadAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		router := chi.NewRouter()
		api := New(router)
		pipeline := newOperationReadAdmission(1)
		current := newOperationReadAdmission(2)
		release := make(chan struct{})
		var pipelineReads, currentReads atomic.Int32
		register := func(path string, admission *operationReadAdmission, reads *atomic.Int32) {
			huma.Register(api, huma.Operation{
				OperationID: path, Method: http.MethodGet, Path: path,
				Middlewares: huma.Middlewares{admission.middleware(api)},
			}, func(ctx context.Context, _ *struct{}) (*struct{ Body struct{ Read int32 } }, error) {
				n := reads.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &struct{ Body struct{ Read int32 } }{Body: struct{ Read int32 }{Read: n}}, nil
			})
		}
		register("/pipeline", pipeline, &pipelineReads)
		register("/current", current, &currentReads)

		request := func(ctx context.Context, path string) <-chan *httptest.ResponseRecorder {
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
				result <- recorder
			}()
			synctest.Wait()
			return result
		}
		ctx := context.Background()
		first := request(ctx, "/pipeline")
		cancelCtx, cancel := context.WithCancel(ctx)
		canceled := request(cancelCtx, "/pipeline")
		waiting := request(ctx, "/pipeline")
		overload := <-request(ctx, "/pipeline")
		if overload.Code != http.StatusServiceUnavailable || overload.Header().Get("Cache-Control") != "no-store" ||
			overload.Header().Get("Retry-After") != "1" {
			t.Fatalf("overload status=%d headers=%v", overload.Code, overload.Header())
		}
		cancel()
		synctest.Wait()
		<-canceled
		// A canceled waiter gives its place back; this request must time out
		// rather than being rejected immediately.
		timed := request(ctx, "/pipeline")
		select {
		case <-timed:
			t.Fatal("canceled waiter did not release its place")
		default:
		}
		current1 := request(ctx, "/current")
		current2 := request(ctx, "/current")
		if currentReads.Load() != 2 || pipelineReads.Load() != 1 {
			t.Fatalf("reads: pipeline=%d current=%d", pipelineReads.Load(), currentReads.Load())
		}
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if response := <-timed; response.Code != http.StatusServiceUnavailable ||
			response.Header().Get("Retry-After") != "1" || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("timed admission status=%d headers=%v", response.Code, response.Header())
		}
		if got := (<-waiting).Code; got != http.StatusServiceUnavailable {
			t.Fatalf("waiting admission status=%d", got)
		}
		close(release)
		for _, result := range []<-chan *httptest.ResponseRecorder{first, current1, current2} {
			if got := (<-result).Code; got != http.StatusOK {
				t.Fatalf("admitted status=%d", got)
			}
		}
		// A request after completion is a fresh read, never a shared snapshot.
		fresh := <-request(ctx, "/pipeline")
		if fresh.Code != http.StatusOK || pipelineReads.Load() != 2 {
			t.Fatalf("fresh status=%d reads=%d", fresh.Code, pipelineReads.Load())
		}
	})
}
