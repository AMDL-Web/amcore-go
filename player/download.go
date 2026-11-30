package player

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

// DefaultUserAgent is the agent downloads use where the caller doesn't give
// one. Apps embedding the engine should set their own.
const DefaultUserAgent = "amcore-player/1.0"

// DownloadOptions are how a download reaches its server. Header is copied;
// Client nil is http.DefaultClient, and UserAgent empty is DefaultUserAgent.
type DownloadOptions struct {
	Client    *http.Client
	Header    http.Header
	UserAgent string
}

// A Download fetches a song as it plays: readers wait for the bytes they
// need, so playback starts with the first ones. The song can come into a
// cache file, which keeps it once it has all come in, or into memory. The
// last reader or writer to close it releases its file or memory.
type Download struct {
	mu     sync.Mutex
	cond   sync.Cond
	file   *os.File // where the song is, or nil: then data
	data   []byte
	n      int64 // the bytes in so far
	size   int64 // expected, or 0 if unknown
	done   bool
	err    error
	cancel context.CancelFunc
	// part is the file's path until the cache keeps it, which keep does
	// once the song has all come in: the path it is at then.
	part string
	keep func(part string, n int64) (string, bool)
	// users counts what reads or writes the song: the stream decoding it,
	// until it closes, and the goroutine fetching it. The last to go
	// closes the file, and removes it unless the cache kept it.
	users  int
	closed bool
}

// StartDownload fetches url, of size bytes if known, into part, a file that
// keep keeps once it has all come in; or into memory, without one. Closing
// the download cancels ctx's child, not ctx itself.
func StartDownload(parent context.Context, url string, size int64, part *os.File, keep func(string, int64) (string, bool), opts DownloadOptions) *Download {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	d := &Download{size: size, cancel: cancel, users: 2}
	d.cond.L = &d.mu
	switch {
	case part != nil:
		d.file, d.part, d.keep = part, part.Name(), keep
	case size > 0:
		d.data = make([]byte, 0, prealloc(size))
	}
	go d.run(ctx, url, opts)
	return d
}

// maxPrealloc is the most memory set aside for a song before its bytes come
// in: the size it is said to be is the server's word, which a song that turns
// out longer only outgrows.
const maxPrealloc = 32 << 20

func prealloc(size int64) int64 { return min(size, maxPrealloc) }

// opened returns a download that has all of the file f in already, of size
// bytes, as a song from the cache.
func opened(f *os.File, size int64) *Download {
	d := &Download{file: f, n: size, size: size, done: true, cancel: func() {}, users: 1}
	d.cond.L = &d.mu
	return d
}

func (d *Download) run(ctx context.Context, url string, opts DownloadOptions) {
	defer d.release()
	finish := func(err error) {
		d.mu.Lock()
		d.done = true
		if d.err == nil {
			d.err = err
		}
		d.cond.Broadcast()
		d.mu.Unlock()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		finish(err)
		return
	}
	agent := opts.UserAgent
	if agent == "" {
		agent = DefaultUserAgent
	}
	req.Header.Set("User-Agent", agent)
	for k, vals := range opts.Header {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		finish(err)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		finish(errors.New(res.Status))
		return
	}
	if res.ContentLength > 0 {
		d.mu.Lock()
		if d.size <= 0 {
			d.size = res.ContentLength
		}
		if d.file == nil && cap(d.data) == 0 {
			d.data = make([]byte, 0, prealloc(d.size))
		}
		d.mu.Unlock()
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			d.write(buf[:n])
		}
		if err == io.EOF {
			// Whole if as long as promised: the cache's.
			if d.part != "" && (d.size <= 0 || d.n == d.size) {
				d.hand()
			}
			finish(nil)
			return
		}
		if err != nil {
			finish(err)
			return
		}
	}
}

// write adds b to what is in. Only run writes, so it reads the file and what
// is in without the lock, which guards them from readers.
func (d *Download) write(b []byte) {
	if d.file != nil {
		if _, err := d.file.Write(b); err != nil {
			d.toMemory()
		}
	}
	d.mu.Lock()
	if d.file == nil {
		d.data = append(d.data, b...)
	}
	d.n += int64(len(b))
	d.cond.Broadcast()
	d.mu.Unlock()
}

// toMemory moves the song into memory from a file that takes no more, as on a
// full disk: it plays on, but is not kept.
func (d *Download) toMemory() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.data = make([]byte, d.n, max(prealloc(d.size), d.n))
	got, _ := d.file.ReadAt(d.data, 0)
	d.data = d.data[:got]
	d.n = int64(got)
	d.file.Close()
	os.Remove(d.part)
	d.file, d.part = nil, ""
}

// hand gives the song, all in, to the cache, and reads it from where it is
// kept. Windows moves no file that is open: it closes the file first, and
// opens it again where it went, while no one reads it.
func (d *Download) hand() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.file.Close()
	path, ok := d.keep(d.part, d.n)
	f, err := os.Open(path)
	if err != nil {
		d.file, d.n, d.done, d.err = nil, 0, true, err
		return
	}
	d.file = f
	if ok {
		d.part = ""
	}
}

// Close stops the download and wakes its readers: the stream lets the song go.
func (d *Download) Close() {
	d.cancel()
	d.mu.Lock()
	if !d.done {
		d.done, d.err = true, context.Canceled
	}
	d.cond.Broadcast()
	closed := d.closed
	d.closed = true
	d.mu.Unlock()
	if !closed {
		d.release()
	}
}

// release lets the song go for one of its users. With none left, nothing
// reads it any more: its file closes, and goes unless the cache kept it.
func (d *Download) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.users--; d.users > 0 {
		return
	}
	if d.file != nil {
		d.file.Close()
	}
	if d.part != "" {
		os.Remove(d.part)
	}
	d.file, d.data, d.n, d.part = nil, nil, 0, ""
}

// Progress returns the share of the song downloaded so far.
func (d *Download) Progress() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done && d.err == nil {
		return 1
	}
	if d.size <= 0 {
		return 0
	}
	return float64(d.n) / float64(d.size)
}

// waitFor waits until n bytes are in, or the download ended, and returns how
// many there are.
func (d *Download) waitFor(n int64) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.n < n && !d.done {
		d.cond.Wait()
	}
	return d.n
}

// waitForUntil waits until n bytes are in, the download ends, or maxWait
// elapses, and returns how many bytes are in. A non-positive maxWait waits
// without a deadline.
func (d *Download) waitForUntil(n int64, maxWait time.Duration) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.n >= n || d.done {
		return d.n
	}
	if maxWait <= 0 {
		for d.n < n && !d.done {
			d.cond.Wait()
		}
		return d.n
	}
	timedOut := false
	timer := time.AfterFunc(maxWait, func() {
		d.mu.Lock()
		timedOut = true
		d.cond.Broadcast()
		d.mu.Unlock()
	})
	defer timer.Stop()
	for d.n < n && !d.done && !timedOut {
		d.cond.Wait()
	}
	return d.n
}

// readAt reads into b what is in from off, as much as fits. Its caller holds
// the lock.
func (d *Download) readAt(b []byte, off int64) (int, error) {
	n := min(int64(len(b)), d.n-off)
	if n <= 0 {
		return 0, nil
	}
	if d.file == nil {
		return copy(b, d.data[off:d.n]), nil
	}
	return d.file.ReadAt(b[:n], off)
}

// A downloadReader reads a download from an offset, waiting for its bytes.
type downloadReader struct {
	d   *Download
	pos int64
}

func (r *downloadReader) Read(p []byte) (int, error) {
	d := r.d
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.n <= r.pos && !d.done {
		d.cond.Wait()
	}
	if d.n <= r.pos {
		if d.err != nil {
			return 0, d.err
		}
		return 0, io.EOF
	}
	n, err := d.readAt(p, r.pos)
	if n == 0 {
		return 0, cmp.Or(err, io.ErrUnexpectedEOF)
	}
	r.pos += int64(n)
	return n, nil
}
