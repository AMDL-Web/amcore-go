package amhelper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Parallel HTTP Range prefetch settings for Apple CDN media files.
// Apple's CDN (aod.itunes.apple.com) can throttle or experience single-flow
// drops below Hi-Res 96/24 bitrates (~3.5 Mbps); fetching bounded 1 MiB
// chunks concurrently over separate HTTP/1.1 connections keeps throughput well
// above real-time while bounding per-stream RAM to prefetchWindow * chunkSize.
var (
	prefetchChunkSize int64 = 1 << 20 // 1 MiB per Range chunk
	prefetchWorkers         = 4       // concurrent chunk fetchers
	prefetchWindow          = 6       // max in-flight + buffered chunks ahead of Read
)

// openSongMediaWithPrefix reuses an already-fetched byte-0 prefix (e.g. from
// prepare's loudness probe) so streaming starts immediately from RAM while
// background Range workers fetch the remainder in parallel.
func openSongMediaWithPrefix(ctx context.Context, client *http.Client, mediaURL, id string, prefix *mediaPrefix) (io.ReadCloser, int, error) {
	if prefix == nil || len(prefix.data) == 0 || prefix.total <= 0 {
		return openSongMedia(ctx, client, mediaURL, id)
	}
	if int64(len(prefix.data)) >= prefix.total {
		return io.NopCloser(bytes.NewReader(prefix.data)), http.StatusOK, nil
	}
	chunkSize := prefetchChunkSize
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}
	p := newParallelRangeBodyWithFirst(
		ctx, client, mediaURL, id, prefix.etag,
		io.NopCloser(bytes.NewReader(prefix.data)),
		int64(len(prefix.data)), prefix.total, chunkSize, prefetchWorkers, prefetchWindow,
	)
	return p, http.StatusPartialContent, nil
}

// openSongMedia opens mediaURL for sequential streaming. It requests the first
// chunk with HTTP Range so that servers supporting 206 Partial Content stream
// byte 0 immediately while background workers prefetch subsequent chunks in
// parallel. Servers that ignore Range (200 OK) or serve small files fall back
// to single-stream resumingBody with no background workers.
func openSongMedia(ctx context.Context, client *http.Client, mediaURL, id string) (io.ReadCloser, int, error) {
	chunkSize := prefetchChunkSize
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", chunkSize-1))
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}

	switch res.StatusCode {
	case http.StatusOK:
		return newResumingBody(ctx, client, mediaURL, id, res), res.StatusCode, nil

	case http.StatusPartialContent:
		start, end, total, ok := parseContentRange(res.Header.Get("Content-Range"))
		if !ok || start != 0 {
			_ = res.Body.Close()
			return openPlainMedia(ctx, client, mediaURL, id)
		}
		if end+1 >= total {
			return newResumingRangeBody(ctx, client, mediaURL, id, res, total-1), res.StatusCode, nil
		}
		return newParallelRangeBody(ctx, client, mediaURL, id, res, end, total, chunkSize, prefetchWorkers, prefetchWindow), res.StatusCode, nil

	case http.StatusRequestedRangeNotSatisfiable:
		_ = res.Body.Close()
		return openPlainMedia(ctx, client, mediaURL, id)

	default:
		status := res.StatusCode
		_ = res.Body.Close()
		return nil, status, fmt.Errorf("media: HTTP %d", status)
	}
}

func openPlainMedia(ctx context.Context, client *http.Client, mediaURL, id string) (io.ReadCloser, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, 0, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if res.StatusCode != http.StatusOK {
		status := res.StatusCode
		_ = res.Body.Close()
		return nil, status, fmt.Errorf("media: HTTP %d", status)
	}
	return newResumingBody(ctx, client, mediaURL, id, res), res.StatusCode, nil
}

// parseContentRange parses an HTTP Content-Range header of the form
// "bytes <start>-<end>/<total>" with a known total size.
func parseContentRange(h string) (start, end, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, totalStr, found := strings.Cut(rest, "/")
	if !found || totalStr == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(startStr, 10, 64)
	e, err2 := strconv.ParseInt(endStr, 10, 64)
	t, err3 := strconv.ParseInt(totalStr, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || s < 0 || e < s || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

// parallelRangeBody streams chunk 0 straight from the initial 206 response
// while a bounded pool of workers fetches chunks 1..N-1 concurrently and feeds
// them in strict sequential order to Read.
type parallelRangeBody struct {
	ctx       context.Context
	cancel    context.CancelFunc
	stopWatch func() bool
	client    *http.Client
	url       string
	id        string
	etag      string
	firstEnd  int64 // exclusive end of chunk 0
	total     int64
	chunkSize int64
	window    int

	// Chunk 0 streams directly from first without extra buffering.
	first     io.ReadCloser
	firstDone bool

	// Active chunk slice being drained by Read (for chunks >= 1).
	cur []byte

	mu           sync.Mutex
	cond         *sync.Cond
	nextChunk    int
	consumeChunk int
	totalChunks  int
	done         map[int][]byte
	err          error
	closed       bool

	wg sync.WaitGroup
}

func newParallelRangeBody(
	parent context.Context,
	client *http.Client,
	mediaURL, id string,
	firstRes *http.Response,
	firstEndInclusive, total, chunkSize int64,
	workers, window int,
) *parallelRangeBody {
	ctx, cancel := context.WithCancel(parent)
	first := newResumingRangeBody(ctx, client, mediaURL, id, firstRes, firstEndInclusive)
	return newParallelRangeBodyLocked(ctx, cancel, client, mediaURL, id, firstRes.Header.Get("ETag"), first, firstEndInclusive+1, total, chunkSize, workers, window)
}

func newParallelRangeBodyWithFirst(
	parent context.Context,
	client *http.Client,
	mediaURL, id, etag string,
	first io.ReadCloser,
	firstEnd, total, chunkSize int64,
	workers, window int,
) *parallelRangeBody {
	ctx, cancel := context.WithCancel(parent)
	return newParallelRangeBodyLocked(ctx, cancel, client, mediaURL, id, etag, first, firstEnd, total, chunkSize, workers, window)
}

func newParallelRangeBodyLocked(
	ctx context.Context,
	cancel context.CancelFunc,
	client *http.Client,
	mediaURL, id, etag string,
	first io.ReadCloser,
	firstEnd, total, chunkSize int64,
	workers, window int,
) *parallelRangeBody {
	if workers < 1 {
		workers = 1
	}
	if window < workers {
		window = workers
	}
	rem := total - firstEnd
	remChunks := int((rem + chunkSize - 1) / chunkSize)

	p := &parallelRangeBody{
		ctx:          ctx,
		cancel:       cancel,
		client:       client,
		url:          mediaURL,
		id:           id,
		etag:         etag,
		firstEnd:     firstEnd,
		total:        total,
		chunkSize:    chunkSize,
		window:       window,
		first:        first,
		nextChunk:    1,
		consumeChunk: 1,
		totalChunks:  1 + remChunks,
		done:         make(map[int][]byte, window),
	}
	p.cond = sync.NewCond(&p.mu)
	p.stopWatch = context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})

	nWorkers := min(workers, remChunks)
	p.wg.Add(nWorkers)
	for range nWorkers {
		go p.worker()
	}
	return p
}

func (p *parallelRangeBody) worker() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		for !p.closed && p.err == nil && p.ctx.Err() == nil &&
			p.nextChunk < p.totalChunks && p.nextChunk >= p.consumeChunk+p.window {
			p.cond.Wait()
		}
		if p.closed || p.err != nil || p.ctx.Err() != nil || p.nextChunk >= p.totalChunks {
			p.mu.Unlock()
			return
		}
		idx := p.nextChunk
		p.nextChunk++
		p.mu.Unlock()

		start := p.firstEnd + int64(idx-1)*p.chunkSize
		end := min(start+p.chunkSize-1, p.total-1)
		data, err := p.fetchChunk(start, end)

		p.mu.Lock()
		if err != nil {
			if p.err == nil && !p.closed {
				p.err = err
				p.cancel()
			}
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		if !p.closed {
			p.done[idx] = data
			p.cond.Broadcast()
		}
		p.mu.Unlock()
	}
}

func (p *parallelRangeBody) fetchChunk(start, end int64) ([]byte, error) {
	want := int(end - start + 1)
	buf := make([]byte, want)
	got := 0
	failed := 0

	for got < want {
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		reqStart := start + int64(got)
		n, err := p.fetchRangeOnce(reqStart, end, buf[got:])
		got += n
		if got == want {
			return buf, nil
		}
		if n > 0 {
			failed = 0
		}
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}
		var changed errFileChanged
		if errors.As(err, &changed) {
			return nil, err
		}
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if failed >= len(resumeWaits) {
			return nil, fmt.Errorf("chunk %d-%d broke at %d/%d bytes: %w", start, end, reqStart+int64(n), p.total, err)
		}
		wait := resumeWaits[failed]
		failed++
		log.Printf("amhelper: song %s: range %d-%d broke at %d/%d bytes (%v); retrying (%d)",
			p.id, start, end, start+int64(got), p.total, err, failed)
		select {
		case <-time.After(wait):
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		}
	}
	return buf, nil
}

func (p *parallelRangeBody) fetchRangeOnce(start, end int64, dst []byte) (int, error) {
	req, err := http.NewRequestWithContext(p.ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	if p.etag != "" {
		req.Header.Set("If-Range", p.etag)
	}
	res, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusPartialContent {
		if res.StatusCode == http.StatusOK {
			return 0, errFileChanged{res.StatusCode}
		}
		return 0, fmt.Errorf("range prefetch: HTTP %d", res.StatusCode)
	}
	if !strings.HasPrefix(res.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(start, 10)+"-") {
		return 0, errFileChanged{res.StatusCode}
	}

	n, err := io.ReadFull(res.Body, dst)
	if err == io.ErrUnexpectedEOF {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (p *parallelRangeBody) Read(dst []byte) (int, error) {
	if !p.firstDone {
		n, err := p.first.Read(dst)
		if err == io.EOF {
			p.firstDone = true
			_ = p.first.Close()
			if n > 0 {
				return n, nil
			}
		} else {
			return n, err
		}
	}

	for len(p.cur) == 0 {
		p.mu.Lock()
		for {
			if p.closed {
				p.mu.Unlock()
				return 0, io.ErrClosedPipe
			}
			if data, ok := p.done[p.consumeChunk]; ok {
				delete(p.done, p.consumeChunk)
				p.consumeChunk++
				p.cond.Broadcast()
				p.mu.Unlock()
				p.cur = data
				break
			}
			if p.consumeChunk >= p.totalChunks {
				p.mu.Unlock()
				return 0, io.EOF
			}
			if p.err != nil {
				err := p.err
				p.mu.Unlock()
				return 0, err
			}
			if err := p.ctx.Err(); err != nil {
				p.mu.Unlock()
				return 0, err
			}
			p.cond.Wait()
		}
	}

	n := copy(dst, p.cur)
	p.cur = p.cur[n:]
	return n, nil
}

func (p *parallelRangeBody) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.done = nil
	p.cond.Broadcast()
	p.mu.Unlock()

	p.cancel()
	if p.stopWatch != nil {
		p.stopWatch()
	}
	err := p.first.Close()
	p.wg.Wait()
	return err
}
