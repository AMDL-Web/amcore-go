package ampapi

import (
	"container/heap"
	"context"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// MaxCooldown caps the process-wide pause a single HTTP 429 Retry-After header
// can impose, preventing one malformed or oversized upstream header from
// stalling all API traffic for minutes.
const MaxCooldown = 60 * time.Second

type priorityKey struct{}
type subpriorityKey struct{}

// WithPriority tags ctx so contended RequestGate permits are granted to lower
// priority values first (and untagged interactive contexts outrank all tagged jobs).
func WithPriority(ctx context.Context, priority int64) context.Context {
	return context.WithValue(ctx, priorityKey{}, priority)
}

// WithSubpriority attaches a tie-breaker beneath WithPriority (e.g. track index
// within a download job). Lower values win when primary priorities match.
func WithSubpriority(ctx context.Context, subpriority int64) context.Context {
	return context.WithValue(ctx, subpriorityKey{}, subpriority)
}

// PriorityFromContext returns the priority attached via WithPriority, if any.
func PriorityFromContext(ctx context.Context) (int64, bool) {
	p, ok := ctx.Value(priorityKey{}).(int64)
	return p, ok
}

// SubpriorityFromContext returns the subpriority attached via WithSubpriority, if any.
func SubpriorityFromContext(ctx context.Context) (int64, bool) {
	sp, ok := ctx.Value(subpriorityKey{}).(int64)
	return sp, ok
}

type contextRank struct {
	priority    int64
	subpriority int64
}

func contextPriority(ctx context.Context) contextRank {
	p, ok := PriorityFromContext(ctx)
	if !ok {
		return contextRank{priority: math.MinInt64, subpriority: math.MinInt64}
	}
	sp, _ := SubpriorityFromContext(ctx)
	return contextRank{priority: p, subpriority: sp}
}

// Semaphore is a context-aware priority concurrency semaphore. Contended
// permits are awarded by primary priority, subpriority, then FIFO arrival.
type Semaphore struct {
	mu      sync.Mutex
	limit   int
	inUse   int
	arrival uint64
	waiters waiterHeap
}

type semaphoreWaiter struct {
	ready       chan struct{}
	priority    int64
	subpriority int64
	arrival     uint64
	index       int
}

type waiterHeap []*semaphoreWaiter

func (h waiterHeap) Len() int { return len(h) }

func (h waiterHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority < h[j].priority
	}
	if h[i].subpriority != h[j].subpriority {
		return h[i].subpriority < h[j].subpriority
	}
	return h[i].arrival < h[j].arrival
}

func (h waiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *waiterHeap) Push(x any) {
	w := x.(*semaphoreWaiter)
	w.index = len(*h)
	*h = append(*h, w)
}

func (h *waiterHeap) Pop() any {
	old := *h
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*h = old[:n-1]
	return w
}

// NewSemaphore creates a Semaphore allowing up to limit concurrent holders.
// Non-positive limits default to 1.
func NewSemaphore(limit int) *Semaphore {
	if limit <= 0 {
		limit = 1
	}
	return &Semaphore{limit: limit}
}

// Acquire waits for a permit and returns an idempotent release function.
func (s *Semaphore) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.inUse < s.limit && s.waiters.Len() == 0 {
		s.inUse++
		s.mu.Unlock()
		return s.releaseFunc(), nil
	}
	rank := contextPriority(ctx)
	w := &semaphoreWaiter{
		ready:       make(chan struct{}),
		priority:    rank.priority,
		subpriority: rank.subpriority,
		arrival:     s.arrival,
	}
	s.arrival++
	heap.Push(&s.waiters, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			s.mu.Lock()
			s.releaseLocked()
			s.mu.Unlock()
			return nil, err
		}
		return s.releaseFunc(), nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.index >= 0 {
			heap.Remove(&s.waiters, w.index)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		s.releaseLocked()
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Semaphore) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.inUse == 0 {
				panic("ampapi.Semaphore: release without acquire")
			}
			s.releaseLocked()
		})
	}
}

func (s *Semaphore) releaseLocked() {
	s.inUse--
	if s.waiters.Len() == 0 {
		return
	}
	w := heap.Pop(&s.waiters).(*semaphoreWaiter)
	s.inUse++
	close(w.ready)
}

// RequestGate combines a shared priority concurrency limit, a token bucket for
// rate-limited API endpoints, and a process-wide cooldown triggered by HTTP 429.
// It is safe for concurrent use.
type RequestGate struct {
	concurrency *Semaphore
	limiter     *rate.Limiter

	cooldownMu    sync.Mutex
	cooldownUntil time.Time
}

// NewRequestGate returns a gate admitting maxParallel concurrent requests and,
// for rate-limited ones, requestsPerSecond with burst. Non-positive values default to 1.
func NewRequestGate(maxParallel, requestsPerSecond, burst int) *RequestGate {
	if requestsPerSecond <= 0 {
		requestsPerSecond = 1
	}
	if burst <= 0 {
		burst = 1
	}
	return &RequestGate{
		concurrency: NewSemaphore(maxParallel),
		limiter:     rate.NewLimiter(rate.Limit(requestsPerSecond), burst),
	}
}

// Acquire waits for any active 429 cooldown, a concurrency permit, and (when
// rateLimited is true) a token-bucket slot.
func (g *RequestGate) Acquire(ctx context.Context, rateLimited bool) (func(), error) {
	for {
		if err := g.waitCooldown(ctx); err != nil {
			return nil, err
		}
		release, err := g.concurrency.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		if g.coolingDown() {
			release()
			continue
		}
		if rateLimited {
			if err := g.limiter.Wait(ctx); err != nil {
				release()
				return nil, err
			}
			if g.coolingDown() {
				release()
				continue
			}
		}
		return release, nil
	}
}

// Do executes req through client while holding a gate permit until resp.Body is closed.
func (g *RequestGate) Do(ctx context.Context, client *http.Client, req *http.Request, rateLimited bool) (*http.Response, error) {
	release, err := g.Acquire(ctx, rateLimited)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		release()
		return nil, err
	}
	if resp.Body == nil {
		release()
		return resp, nil
	}
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, release: release}
	return resp, nil
}

// DoWith429Retry executes req like Do, penalizing all callers via the shared
// cooldown on HTTP 429 and automatically retrying once if the request body can
// be rewound via req.GetBody (or has no body).
func (g *RequestGate) DoWith429Retry(
	ctx context.Context,
	client *http.Client,
	req *http.Request,
	rateLimited bool,
	retryDelay func(http.Header) time.Duration,
) (*http.Response, error) {
	if retryDelay == nil {
		retryDelay = DefaultRetryDelay
	}
	for attempt := 0; ; attempt++ {
		resp, err := g.Do(ctx, client, req, rateLimited)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}
		g.Penalize(retryDelay(resp.Header))
		if attempt == 1 {
			return resp, nil
		}
		next, ok := rewindRequest(req)
		if !ok {
			return resp, nil
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		req = next
	}
}

func rewindRequest(req *http.Request) (*http.Request, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return req, true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	next := req.Clone(req.Context())
	next.Body = body
	return next, true
}

// DefaultRetryDelay parses Retry-After (delta-seconds or HTTP-date). When
// omitted or unparseable, it returns 1s + [0, 250ms) jitter.
func DefaultRetryDelay(header http.Header) time.Duration {
	if raw := strings.TrimSpace(header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
		if at, err := http.ParseTime(raw); err == nil {
			if delay := time.Until(at); delay > 0 {
				return delay
			}
			return 0
		}
	}
	return time.Second + rand.N(250*time.Millisecond)
}

// Penalize extends the shared cooldown by delay, clamped to MaxCooldown.
func (g *RequestGate) Penalize(delay time.Duration) {
	if delay <= 0 {
		return
	}
	if delay > MaxCooldown {
		slog.Default().Warn("upstream retry delay exceeds cooldown cap; clamping",
			"component", "ampapi", "requested", delay, "applied", MaxCooldown)
		delay = MaxCooldown
	}
	until := time.Now().Add(delay)
	g.cooldownMu.Lock()
	if until.After(g.cooldownUntil) {
		g.cooldownUntil = until
	}
	g.cooldownMu.Unlock()
}

func (g *RequestGate) waitCooldown(ctx context.Context) error {
	for {
		g.cooldownMu.Lock()
		until := g.cooldownUntil
		g.cooldownMu.Unlock()
		delay := time.Until(until)
		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (g *RequestGate) coolingDown() bool {
	g.cooldownMu.Lock()
	defer g.cooldownMu.Unlock()
	return time.Now().Before(g.cooldownUntil)
}

type releaseOnClose struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *releaseOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
