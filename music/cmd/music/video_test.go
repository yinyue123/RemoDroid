package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestVideoStreamProxyRangeCacheAndRefresh(t *testing.T) {
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	var rejectOld atomic.Bool
	var resolveCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("gen") == "1" && rejectOld.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") == "bytes=0-9" {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-9/36")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:10])
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	vp := newVideoStreamProxy("", 512, "", nil, func() string { return "tun-nl-music" }, nil)
	vp.resolveFn = func(ctx context.Context, videoID, ifaceKey string) (*videoResolvedSet, error) {
		gen := resolveCalls.Add(1)
		genStr := "1"
		if gen > 1 {
			genStr = "2"
		}
		return &videoResolvedSet{
			Progressive: &videoFormatSpec{
				URL:         upstream.URL + "/video?gen=" + genStr,
				ContentType: "video/mp4",
				Headers:     map[string]string{"User-Agent": "TestAgent/1.0"},
				Height:      360,
				FormatID:    "18",
			},
			ExpiresAt: time.Now().Add(time.Hour),
			IfaceKey:  ifaceKey,
		}, nil
	}

	// 1. Invalid video ID -> 400
	reqBad := httptest.NewRequest(http.MethodGet, "/api/video/bad!id", nil)
	recBad := httptest.NewRecorder()
	vp.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid id, got %d", recBad.Code)
	}

	// 2. Range request -> 206 Partial Content
	req1 := httptest.NewRequest(http.MethodGet, "/api/video/6eCIQSHY8UI", nil)
	req1.Header.Set("Range", "bytes=0-9")
	rec1 := httptest.NewRecorder()
	vp.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec1.Code)
	}
	if got := rec1.Body.String(); got != "0123456789" {
		t.Fatalf("unexpected range body: %q", got)
	}
	if rec1.Header().Get("Content-Range") != "bytes 0-9/36" {
		t.Fatalf("unexpected Content-Range: %q", rec1.Header().Get("Content-Range"))
	}

	// 3. Second request hits cache (resolveCalls stays 1)
	req2 := httptest.NewRequest(http.MethodGet, "/api/video/6eCIQSHY8UI", nil)
	rec2 := httptest.NewRecorder()
	vp.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec2.Code)
	}
	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("expected cached URL reuse (resolveCalls=1), got %d", got)
	}

	// 4. Simulate expired URL (403 on gen=1) -> proxy invalidates, re-resolves gen=2, succeeds!
	rejectOld.Store(true)
	req3 := httptest.NewRequest(http.MethodGet, "/api/video/6eCIQSHY8UI", nil)
	req3.Header.Set("Range", "bytes=0-9")
	rec3 := httptest.NewRecorder()
	vp.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusPartialContent {
		body, _ := io.ReadAll(rec3.Body)
		t.Fatalf("expected 206 after 403 refresh, got %d (%s)", rec3.Code, string(body))
	}
	if got := resolveCalls.Load(); got != 2 {
		t.Fatalf("expected refresh resolveCalls=2, got %d", got)
	}
}
