package amhelper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// resumeWaits controls backoff between HTTP Range recovery attempts when an
// upstream Apple CDN media stream disconnects mid-track.
var resumeWaits = []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// resumingBody wraps an HTTP media response body and transparently reconnects
// with HTTP Range + If-Range (ETag) when a connection breaks mid-stream.
// When end >= 0, reads stop cleanly at inclusive byte offset end.
type resumingBody struct {
	ctx    context.Context
	client *http.Client
	url    string
	id     string
	etag   string
	size   int64 // expected exclusive end offset, or -1 when unknown
	end    int64 // inclusive Range end when bounded, or -1 for open-ended
	body   io.ReadCloser
	offset int64
	failed int
}

func newResumingBody(ctx context.Context, client *http.Client, mediaURL, id string, res *http.Response) *resumingBody {
	return &resumingBody{
		ctx:    ctx,
		client: client,
		url:    mediaURL,
		id:     id,
		etag:   res.Header.Get("ETag"),
		size:   res.ContentLength,
		end:    -1,
		body:   res.Body,
	}
}

func newResumingRangeBody(ctx context.Context, client *http.Client, mediaURL, id string, res *http.Response, endInclusive int64) *resumingBody {
	return &resumingBody{
		ctx:    ctx,
		client: client,
		url:    mediaURL,
		id:     id,
		etag:   res.Header.Get("ETag"),
		size:   endInclusive + 1,
		end:    endInclusive,
		body:   res.Body,
	}
}

func (b *resumingBody) Read(p []byte) (int, error) {
	for {
		if b.end >= 0 {
			rem := b.size - b.offset
			if rem <= 0 {
				return 0, io.EOF
			}
			if int64(len(p)) > rem {
				p = p[:rem]
			}
		}
		n, err := b.body.Read(p)
		b.offset += int64(n)
		if n > 0 {
			b.failed = 0
		}
		switch {
		case err == nil:
			if b.end >= 0 && b.offset >= b.size {
				return n, nil
			}
			return n, nil
		case err == io.EOF && (b.size < 0 || b.offset >= b.size):
			return n, io.EOF
		case b.ctx.Err() != nil:
			return n, b.ctx.Err()
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if rerr := b.resume(err); rerr != nil {
			return n, rerr
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (b *resumingBody) resume(cause error) error {
	_ = b.body.Close()
	b.body = io.NopCloser(strings.NewReader(""))
	for b.failed < len(resumeWaits) {
		wait := resumeWaits[b.failed]
		b.failed++
		log.Printf("amhelper: song %s: stream broke at %d/%d bytes (%v); retrying range (%d)", b.id, b.offset, b.size, cause, b.failed)
		select {
		case <-time.After(wait):
		case <-b.ctx.Done():
			return b.ctx.Err()
		}
		body, err := b.rest()
		if err == nil {
			b.body = body
			return nil
		}
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		var changed errFileChanged
		if errors.As(err, &changed) {
			return err
		}
		cause = err
	}
	return fmt.Errorf("stream broke at %d/%d bytes and recovery failed: %w", b.offset, b.size, cause)
}

type errFileChanged struct{ status int }

func (e errFileChanged) Error() string {
	return fmt.Sprintf("range recovery returned HTTP %d (resource changed)", e.status)
}

func (b *resumingBody) rest() (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(b.ctx, http.MethodGet, b.url, nil)
	if err != nil {
		return nil, err
	}
	rangeHdr := "bytes=" + strconv.FormatInt(b.offset, 10) + "-"
	if b.end >= 0 {
		rangeHdr += strconv.FormatInt(b.end, 10)
	}
	req.Header.Set("Range", rangeHdr)
	if b.etag != "" {
		req.Header.Set("If-Range", b.etag)
	}
	res, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusPartialContent {
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return nil, errFileChanged{res.StatusCode}
		}
		return nil, fmt.Errorf("range recovery: HTTP %d", res.StatusCode)
	}
	if !strings.HasPrefix(res.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(b.offset, 10)+"-") {
		_ = res.Body.Close()
		return nil, errFileChanged{res.StatusCode}
	}
	return res.Body, nil
}

func (b *resumingBody) Close() error { return b.body.Close() }
