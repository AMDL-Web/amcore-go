package amhelper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in              string
		start, end, tot int64
		ok              bool
	}{
		{"bytes 0-1048575/10485760", 0, 1048575, 10485760, true},
		{"bytes 0-0/1", 0, 0, 1, true},
		{"bytes 0-1023/*", 0, 0, 0, false},
		{"items 0-10/100", 0, 0, 0, false},
		{"bytes 10-5/100", 0, 0, 0, false},
		{"bytes 0-100/100", 0, 0, 0, false},
		{"", 0, 0, 0, false},
	}
	for _, tc := range cases {
		s, e, tot, ok := parseContentRange(tc.in)
		if ok != tc.ok || s != tc.start || e != tc.end || tot != tc.tot {
			t.Errorf("parseContentRange(%q) = (%d,%d,%d,%v), want (%d,%d,%d,%v)",
				tc.in, s, e, tot, ok, tc.start, tc.end, tc.tot, tc.ok)
		}
	}
}

func makeDeterministicPayload(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i*131 + i/257) & 0xff)
	}
	return out
}

func TestParallelRangeBodyOutOfOrderAndConcurrency(t *testing.T) {
	origChunk := prefetchChunkSize
	origWorkers := prefetchWorkers
	origWindow := prefetchWindow
	prefetchChunkSize = 4096
	prefetchWorkers = 4
	prefetchWindow = 6
	defer func() {
		prefetchChunkSize = origChunk
		prefetchWorkers = origWorkers
		prefetchWindow = origWindow
	}()

	payload := makeDeterministicPayload(4096*7 + 1337)
	var inflight, maxInflight atomic.Int32
	var rangeReqs atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeReqs.Add(1)
		rng := r.Header.Get("Range")
		if rng != "bytes=0-4095" {
			cur := inflight.Add(1)
			for {
				prev := maxInflight.Load()
				if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inflight.Add(-1)
			// Make chunk 1 slower than chunks 2..4 to verify out-of-order reassembly.
			if rng == "bytes=4096-8191" {
				time.Sleep(60 * time.Millisecond)
			} else {
				time.Sleep(25 * time.Millisecond)
			}
		}
		w.Header().Set("ETag", `"etag-v1"`)
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()

	client, err := cdnClient("")
	if err != nil {
		t.Fatal(err)
	}
	body, status, err := openSongMedia(context.Background(), client, srv.URL+"/track.mp4", "t1")
	if err != nil {
		t.Fatalf("openSongMedia: %v (status %d)", err, status)
	}
	defer body.Close()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if maxInflight.Load() < 2 {
		t.Fatalf("expected parallel chunk fetches, maxInflight = %d", maxInflight.Load())
	}
	if rangeReqs.Load() != 8 {
		t.Fatalf("expected 8 range requests (7 full + 1 tail), got %d", rangeReqs.Load())
	}
}

func TestParallelRangeBodyRetriesTransientAndTruncation(t *testing.T) {
	origChunk := prefetchChunkSize
	origWaits := resumeWaits
	prefetchChunkSize = 4096
	resumeWaits = []time.Duration{0, time.Millisecond, time.Millisecond}
	defer func() {
		prefetchChunkSize = origChunk
		resumeWaits = origWaits
	}()

	payload := makeDeterministicPayload(4096*4 + 500)
	var chunk0Dropped atomic.Bool
	var chunk1Failed atomic.Bool
	var chunk2Truncated atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"etag-retry"`)
		rng := r.Header.Get("Range")
		switch {
		case rng == "bytes=0-4095" && chunk0Dropped.CompareAndSwap(false, true):
			// Drop chunk 0 halfway through.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-4095/%d", len(payload)))
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:2000])
			return
		case rng == "bytes=4096-8191" && chunk1Failed.CompareAndSwap(false, true):
			// Transient 503 on chunk 1.
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		case rng == "bytes=8192-12287" && chunk2Truncated.CompareAndSwap(false, true):
			// Truncated body on chunk 2: must resume from byte 8192+1500.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 8192-12287/%d", len(payload)))
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[8192 : 8192+1500])
			return
		}
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()

	body, _, err := openSongMedia(context.Background(), srv.Client(), srv.URL+"/track.mp4", "t-retry")
	if err != nil {
		t.Fatalf("openSongMedia: %v", err)
	}
	defer body.Close()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("retry payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestOpenSongMediaFallbackWhenServerIgnoresRange(t *testing.T) {
	origChunk := prefetchChunkSize
	prefetchChunkSize = 4096
	defer func() { prefetchChunkSize = origChunk }()

	payload := makeDeterministicPayload(12000)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	body, status, err := openSongMedia(context.Background(), srv.Client(), srv.URL+"/plain.mp4", "t-plain")
	if err != nil || status != http.StatusOK {
		t.Fatalf("openSongMedia = (%v, %d, %v)", body, status, err)
	}
	defer body.Close()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("fallback payload mismatch")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 GET for 200 OK fallback, got %d", hits.Load())
	}
}

func TestParallelRangeBodyFailsOnETagChange(t *testing.T) {
	origChunk := prefetchChunkSize
	origWaits := resumeWaits
	prefetchChunkSize = 4096
	resumeWaits = []time.Duration{0, time.Millisecond}
	defer func() {
		prefetchChunkSize = origChunk
		resumeWaits = origWaits
	}()

	payload := makeDeterministicPayload(4096 * 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-4095" {
			w.Header().Set("ETag", `"v1"`)
			http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(payload))
			return
		}
		// Simulate ETag mismatch: If-Range does not match, so server returns 200 OK.
		if !strings.Contains(r.Header.Get("If-Range"), `"v1"`) {
			t.Errorf("missing If-Range header: %q", r.Header.Get("If-Range"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	body, _, err := openSongMedia(context.Background(), srv.Client(), srv.URL+"/changed.mp4", "t-changed")
	if err != nil {
		t.Fatalf("openSongMedia: %v", err)
	}
	defer body.Close()

	_, err = io.ReadAll(body)
	var changed errFileChanged
	if !errors.As(err, &changed) {
		t.Fatalf("expected errFileChanged, got %v", err)
	}
}

func TestParallelRangeBodyCloseCancelsWorkers(t *testing.T) {
	origChunk := prefetchChunkSize
	prefetchChunkSize = 4096
	defer func() { prefetchChunkSize = origChunk }()

	payload := makeDeterministicPayload(4096 * 10)
	block := make(chan struct{})
	defer close(block)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-4095" {
			http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(payload))
			return
		}
		select {
		case <-r.Context().Done():
		case <-block:
		}
	}))
	defer srv.Close()

	body, _, err := openSongMedia(context.Background(), srv.Client(), srv.URL+"/slow.mp4", "t-cancel")
	if err != nil {
		t.Fatalf("openSongMedia: %v", err)
	}
	buf := make([]byte, 128)
	if _, err := io.ReadFull(body, buf); err != nil {
		t.Fatalf("read head: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- body.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung waiting for blocked range workers")
	}
}

func TestOpenSongMediaWithPrefix(t *testing.T) {
	oldChunk, oldWorkers, oldWindow := prefetchChunkSize, prefetchWorkers, prefetchWindow
	prefetchChunkSize, prefetchWorkers, prefetchWindow = 4096, 3, 4
	t.Cleanup(func() {
		prefetchChunkSize, prefetchWorkers, prefetchWindow = oldChunk, oldWorkers, oldWindow
	})

	payload := make([]byte, 20000)
	for i := range payload {
		payload[i] = byte(i*17 + 5)
	}
	prefixLen := 3000

	var byte0Requested atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			byte0Requested.Store(true)
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "track.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()

	prefix := &mediaPrefix{
		data:  append([]byte(nil), payload[:prefixLen]...),
		total: int64(len(payload)),
		etag:  `"v1"`,
		at:    time.Now(),
	}
	body, status, err := openSongMediaWithPrefix(context.Background(), srv.Client(), srv.URL+"/track.mp4", "t-prefix", prefix)
	if err != nil {
		t.Fatalf("openSongMediaWithPrefix: %v (status %d)", err, status)
	}
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if byte0Requested.Load() {
		t.Fatal("expected byte 0 prefix to be reused without requesting bytes=0-*")
	}

	// Whole-file prefix must make zero HTTP requests.
	var wholeReqs atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wholeReqs.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv2.Close()
	whole := &mediaPrefix{
		data:  append([]byte(nil), payload[:1024]...),
		total: 1024,
		at:    time.Now(),
	}
	body2, status2, err := openSongMediaWithPrefix(context.Background(), srv2.Client(), srv2.URL+"/tiny.mp4", "t-tiny", whole)
	if err != nil || status2 != http.StatusOK {
		t.Fatalf("whole-file openSongMediaWithPrefix = (%d, %v)", status2, err)
	}
	got2, err := io.ReadAll(body2)
	_ = body2.Close()
	if err != nil || !bytes.Equal(got2, payload[:1024]) {
		t.Fatalf("whole-file mismatch: err=%v len=%d", err, len(got2))
	}
	if wholeReqs.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for whole-file prefix, got %d", wholeReqs.Load())
	}
}
