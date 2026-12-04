package wrapper

import (
	"container/list"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/AMDL-Web/amcore-go/fairplay"
)

// SampleDecrypter decrypts one FairPlay sample in place: its 16-byte-aligned
// prefix is decrypted and any shorter tail is left unchanged. Must be safe for
// concurrent use.
type SampleDecrypter interface {
	DecryptSample(sample []byte)
}

// TemplateParser parses a /key response data object into a [SampleDecrypter].
type TemplateParser func(data []byte) (SampleDecrypter, error)

func parseFairPlayTemplate(data []byte) (SampleDecrypter, error) {
	t, err := fairplay.ParseTemplate(data)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// DecryptSession decrypts one track's samples fragment by fragment.
type DecryptSession interface {
	DecryptFragment(key string, samples [][]byte) ([][]byte, error)
	Close() error
}

const (
	// PrefetchKeyURI is the shared opening key of every Enhanced HLS track.
	// wrapper-lite serves it only with adamId=0, and the client pins its
	// template in memory for the lifetime of the process.
	PrefetchKeyURI = "skd://itunes.apple.com/P000000000/s1/e1"
	PrefetchAdamID = "0"

	minChunkBytes       = 32 << 10
	fastMinChunkBytes   = 512 << 10
	prefetchSubpriority = 1 << 40
)

var defaultKeyRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// NewDecryptSession returns a [DecryptSession] for adamID backed by c's key
// cache and parallel sample pool.
func (c *Client) NewDecryptSession(ctx context.Context, adamID string) (DecryptSession, error) {
	return &decryptSession{client: c, ctx: ctx, adamID: adamID}, nil
}

type decryptSession struct {
	client *Client
	ctx    context.Context
	adamID string
}

func (s *decryptSession) DecryptFragment(key string, samples [][]byte) ([][]byte, error) {
	if len(samples) == 0 {
		return nil, nil
	}
	if key == "" {
		return nil, errors.New("wrapper decrypt: fragment has no key URI")
	}
	if s.client.UsesDecryptSample(s.ctx) {
		for _, sample := range samples {
			plain, err := s.client.DecryptSample(s.ctx, s.adamID, key, sample)
			if err != nil {
				return nil, err
			}
			copy(sample, plain)
		}
		return samples, nil
	}
	dec, err := s.client.Key(s.ctx, s.adamID, key)
	if err != nil {
		return nil, err
	}
	s.client.samples.decrypt(dec, samples)
	return samples, nil
}

func (s *decryptSession) Close() error { return nil }

// UsesDecryptSample reports whether the wrapper advertises
// capabilities.key=false and capabilities.decryptSample=true so callers should
// use [Client.DecryptSample] instead of /key templates. Older wrappers without
// a capabilities block default to /key templates (false).
func (c *Client) UsesDecryptSample(ctx context.Context) bool {
	switch c.decryptMode.Load() {
	case 1:
		return false
	case 2:
		return true
	}
	body, err := c.fetchStatus(ctx)
	if err != nil {
		return false
	}
	c.observeKeyEpochs(body)
	if body.Capabilities == nil {
		c.recordStatusCapabilities(body)
		// Only cache legacy /key mode once at least one account is ready; while
		// booting, capabilities may not be populated yet.
		if body.Ready == nil || *body.Ready {
			c.decryptMode.CompareAndSwap(0, 1)
		}
		return false
	}
	c.recordCapabilities(body.Capabilities)
	return c.decryptMode.Load() == 2
}

// DecryptSample sends one encrypted media sample to POST /decrypt-sample and
// returns the decrypted sample bytes. Samples shorter than one 16-byte AES
// block are returned unchanged without a network call.
func (c *Client) DecryptSample(ctx context.Context, adamID, keyURI string, sample []byte) ([]byte, error) {
	if len(sample) < 16 {
		out := make([]byte, len(sample))
		copy(out, sample)
		return out, nil
	}
	if keyURI == PrefetchKeyURI {
		adamID = PrefetchAdamID
	}
	reqBody := struct {
		AdamID string `json:"adamId"`
		URI    string `json:"uri"`
		Sample string `json:"sample"`
	}{
		AdamID: adamID,
		URI:    keyURI,
		Sample: base64.StdEncoding.EncodeToString(sample),
	}
	for attempt := 0; ; attempt++ {
		var plain []byte
		err := c.withPlaybackPermits(ctx, "/decrypt-sample", []*semaphore{c.playbackLimit}, func() error {
			data, err := c.call(ctx, http.MethodPost, "/decrypt-sample", nil, reqBody)
			if err != nil {
				return err
			}
			var resp struct {
				Sample string `json:"sample"`
			}
			if err := json.Unmarshal(data, &resp); err != nil {
				return fmt.Errorf("%w: wrapper /decrypt-sample data: %v", ErrWrapperResponse, err)
			}
			dec, err := base64.StdEncoding.DecodeString(resp.Sample)
			if err != nil {
				return fmt.Errorf("%w: wrapper /decrypt-sample base64: %v", ErrWrapperResponse, err)
			}
			if len(dec) != len(sample) {
				return fmt.Errorf("%w: wrapper /decrypt-sample returned %d bytes, want %d", ErrWrapperResponse, len(dec), len(sample))
			}
			plain = dec
			return nil
		})
		if err == nil {
			return plain, nil
		}
		if attempt == len(c.retryDelays) || !keyRetryable(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("decrypt sample for %s (attempt %d): %w", keyURI, attempt+1, err)
		}
		timer := time.NewTimer(c.retryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("decrypt sample for %s (attempt %d): %w", keyURI, attempt+1, err)
		case <-timer.C:
		}
	}
}

// Key returns keyURI's [SampleDecrypter], serving from the in-memory LRU cache,
// then the optional persistent [TemplateStore], or fetching via GET /key with
// single-flight deduplication and retries.
func (c *Client) Key(ctx context.Context, adamID, keyURI string) (SampleDecrypter, error) {
	return c.templateFor(ctx, adamID, keyURI, true)
}

// InvalidateKey evicts keyURI from the in-memory LRU cache and removes any
// persisted copy from the [TemplateStore] so the next [Client.Key] call
// fetches a fresh template from the wrapper.
func (c *Client) InvalidateKey(keyURI string) {
	if keyURI == "" {
		return
	}
	c.templates.evict(keyURI)
	if c.store != nil {
		_ = c.store.Delete(keyURI)
	}
}

// PrepareKeys fetches any uncached keys for adamID at full priority, joining
// in-flight fetches and promoting speculative prefetches out of the manifest
// lane.
func (c *Client) PrepareKeys(ctx context.Context, adamID string, keys []string) error {
	return c.prepareKeys(ctx, adamID, keys, true)
}

// PrefetchKeys speculatively fetches keys for adamID in the manifest lane
// behind queued /m3u8 calls until [Client.PrepareKeys] or [Client.Key] needs
// them.
func (c *Client) PrefetchKeys(ctx context.Context, adamID string, keys []string) error {
	return c.prepareKeys(ctx, adamID, keys, false)
}

func (c *Client) prepareKeys(ctx context.Context, adamID string, keys []string, needed bool) error {
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		if key == "" || slices.Contains(keys[:i], key) {
			continue
		}
		wg.Add(1)
		go func(idx int, uri string) {
			defer wg.Done()
			_, errs[idx] = c.templateFor(ctx, adamID, uri, needed)
		}(i, key)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (c *Client) templateFor(ctx context.Context, adamID, key string, needed bool) (SampleDecrypter, error) {
	pinned := key == PrefetchKeyURI
	if pinned {
		adamID = PrefetchAdamID
	}
	return c.templates.get(ctx, key, pinned, needed, func(fetchCtx context.Context, neededCh <-chan struct{}) (SampleDecrypter, error) {
		if c.store != nil {
			if raw, ok := c.store.Load(key); ok {
				if dec, err := c.parse(raw); err == nil {
					return dec, nil
				}
				_ = c.store.Delete(key)
			}
		}
		fetchCtx, cancel := context.WithCancel(fetchCtx)
		defer cancel()
		stop := context.AfterFunc(c.life, cancel)
		defer stop()
		dec, raw, err := c.fetchTemplate(fetchCtx, adamID, key, neededCh)
		if err != nil {
			return nil, err
		}
		if c.store != nil && len(raw) > 0 {
			toSave := raw
			if compactable, ok := dec.(interface{ CompactJSON() ([]byte, bool) }); ok {
				if compact, ok := compactable.CompactJSON(); ok {
					toSave = compact
				}
			}
			_ = c.store.Save(key, toSave)
		}
		return dec, nil
	})
}

func (c *Client) fetchTemplate(ctx context.Context, adamID, key string, needed <-chan struct{}) (SampleDecrypter, []byte, error) {
	for attempt := 0; ; attempt++ {
		dec, raw, err := c.fetchTemplateOnce(ctx, adamID, key, needed)
		if err == nil {
			return dec, raw, nil
		}
		if attempt == len(c.retryDelays) || !keyRetryable(err) || ctx.Err() != nil {
			return nil, nil, fmt.Errorf("fetch key template for %s (attempt %d): %w", key, attempt+1, err)
		}
		timer := time.NewTimer(c.retryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, fmt.Errorf("fetch key template for %s (attempt %d): %w", key, attempt+1, err)
		case <-timer.C:
		}
	}
}

func (c *Client) fetchTemplateOnce(ctx context.Context, adamID, key string, needed <-chan struct{}) (SampleDecrypter, []byte, error) {
	var (
		dec SampleDecrypter
		raw []byte
	)
	err := c.withKeyPermits(ctx, needed, func() error {
		params := url.Values{"adamId": {adamID}, "uri": {key}}
		if c.SupportsCompactKey() {
			params.Set("format", "aes128cbc")
		}
		data, err := c.call(ctx, http.MethodGet, "/key", params, nil)
		if err != nil {
			return err
		}
		parsed, err := c.parse(data)
		if err != nil {
			return fmt.Errorf("parse key template: %w", err)
		}
		dec, raw = parsed, data
		return nil
	})
	return dec, raw, err
}

func (c *Client) withKeyPermits(ctx context.Context, needed <-chan struct{}, run func() error) error {
	wait := playbackWaitTimeouts * c.timeout
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case <-needed:
	default:
		sub, _ := SubpriorityFromContext(waitCtx)
		laneCtx, leaveLane := context.WithCancel(WithSubpriority(waitCtx, prefetchSubpriority+sub))
		stop := make(chan struct{})
		go func() {
			select {
			case <-needed:
				leaveLane()
			case <-stop:
			}
		}()
		release, err := c.manifestLimit.acquire(laneCtx)
		close(stop)
		leaveLane()
		if err == nil {
			defer release()
		} else if waitCtx.Err() != nil || !isClosed(needed) {
			return playbackWaitError(ctx, "/key", wait, err)
		}
	}
	release, err := c.playbackLimit.acquire(waitCtx)
	if err != nil {
		return playbackWaitError(ctx, "/key", wait, err)
	}
	defer release()
	return run()
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func keyRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, errPlaybackWait) || errors.Is(err, ErrUnauthorized) {
		return false
	}
	var reply *ReplyError
	if errors.As(err, &reply) {
		return !reply.clientFault()
	}
	return true
}

type templateCache struct {
	mu      sync.Mutex
	limit   int
	entries map[string]*templateEntry
	lru     *list.List
}

type templateEntry struct {
	ready    chan struct{}
	dec      SampleDecrypter
	err      error
	elem     *list.Element
	loaded   bool
	waiters  int
	cancel   context.CancelFunc
	needed   chan struct{}
	isNeeded bool
}

func newTemplateCache(limit int) *templateCache {
	return &templateCache{limit: limit, entries: map[string]*templateEntry{}, lru: list.New()}
}

func (c *templateCache) evict(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	if entry.elem != nil {
		c.lru.Remove(entry.elem)
		entry.elem = nil
	}
}

func (c *templateCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]*templateEntry{}
	c.lru.Init()
}

func (c *templateCache) get(ctx context.Context, key string, pinned, needed bool, load func(context.Context, <-chan struct{}) (SampleDecrypter, error)) (SampleDecrypter, error) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && entry.loaded {
		if entry.elem != nil {
			c.lru.MoveToFront(entry.elem)
		}
		c.mu.Unlock()
		return entry.dec, entry.err
	}
	if !ok {
		fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		entry = &templateEntry{ready: make(chan struct{}), cancel: cancel, needed: make(chan struct{})}
		c.entries[key] = entry
		go c.fill(fetchCtx, key, entry, pinned, load)
	}
	if needed && !entry.isNeeded {
		entry.isNeeded = true
		close(entry.needed)
	}
	entry.waiters++
	c.mu.Unlock()
	select {
	case <-entry.ready:
		return entry.dec, entry.err
	case <-ctx.Done():
		c.leave(key, entry)
		return nil, ctx.Err()
	}
}

func (c *templateCache) leave(key string, entry *templateEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.waiters--
	if entry.waiters > 0 || entry.loaded {
		return
	}
	if c.entries[key] == entry {
		delete(c.entries, key)
	}
	entry.cancel()
}

func (c *templateCache) fill(ctx context.Context, key string, entry *templateEntry, pinned bool, load func(context.Context, <-chan struct{}) (SampleDecrypter, error)) {
	dec, err := load(ctx, entry.needed)
	entry.cancel()
	c.mu.Lock()
	entry.dec, entry.err, entry.loaded = dec, err, true
	switch {
	case c.entries[key] != entry:
	case err != nil:
		delete(c.entries, key)
	case !pinned:
		entry.elem = c.lru.PushFront(key)
		for c.lru.Len() > c.limit {
			oldest := c.lru.Back()
			c.lru.Remove(oldest)
			delete(c.entries, oldest.Value.(string))
		}
	}
	c.mu.Unlock()
	close(entry.ready)
}

type samplePool struct {
	size  int
	slots chan struct{}
}

func newSamplePool(size int) *samplePool {
	size = max(size, 1)
	return &samplePool{size: size, slots: make(chan struct{}, size)}
}

func (p *samplePool) decrypt(dec SampleDecrypter, samples [][]byte) {
	minBytes := minChunkBytes
	if fp, ok := dec.(interface{ FastPath() bool }); ok && fp.FastPath() {
		minBytes = fastMinChunkBytes
	}
	chunks := splitSamples(samples, p.size, minBytes)
	if len(chunks) == 1 {
		decryptAll(dec, chunks[0])
		return
	}
	var wg sync.WaitGroup
	for _, chunk := range chunks {
		p.slots <- struct{}{}
		wg.Add(1)
		go func(batch [][]byte) {
			defer wg.Done()
			defer func() { <-p.slots }()
			decryptAll(dec, batch)
		}(chunk)
	}
	wg.Wait()
}

func decryptAll(dec SampleDecrypter, samples [][]byte) {
	for _, sample := range samples {
		dec.DecryptSample(sample)
	}
}

func splitSamples(samples [][]byte, parts, minBytes int) [][][]byte {
	total := 0
	for _, sample := range samples {
		total += len(sample)
	}
	parts = min(parts, len(samples), total/minBytes)
	if parts <= 1 {
		return [][][]byte{samples}
	}
	chunks := make([][][]byte, 0, parts)
	start, done := 0, 0
	for i, sample := range samples {
		done += len(sample)
		if len(chunks) < parts-1 && done*parts >= total*(len(chunks)+1) {
			chunks = append(chunks, samples[start:i+1])
			start = i + 1
		}
	}
	if start < len(samples) {
		chunks = append(chunks, samples[start:])
	}
	return chunks
}
